package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
	"github.com/JoelShajan/winKube/internal/selinux"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	"k8s.io/kubernetes/third_party/forked/golang/expansion"
)

type plan struct {
	config  *cri.ContainerConfig
	volumes map[string]contract.Volume
	images  map[string]v1.Volume
	paths   map[string]map[string]string
	policy  v1.PullPolicy
	auth    *cri.AuthConfig
}

func capability(ok bool, feature string) error {
	if !ok {
		return fmt.Errorf("provider lacks %s support", feature)
	}
	return nil
}

// Check every init and application container before starting the first one.
// A later unsupported member must not leave a partially running Pod.
func validate(p *v1.Pod, f contract.Features) error {
	s := &p.Spec
	if err := validateSysctls(p, f); err != nil {
		return err
	}
	if err := checkLabel(sandboxLabel(p), f); err != nil {
		return err
	}
	if err := validateProfiles(p, f); err != nil {
		return err
	}
	if s.Resources != nil {
		return errors.New("use per-container CPU and memory resources")
	}
	if len(s.Containers) == 0 {
		return errors.New("expected at least one application container")
	}
	if len(s.Containers) > 1 && !f.MultiContainer {
		return capability(false, "multi-container Pod")
	}
	if len(s.InitContainers) > 0 && !f.InitContainers {
		return capability(false, "init container")
	}
	for group, containers := range [][]v1.Container{s.InitContainers, s.Containers} {
		for _, c := range containers {
			if group == 0 && podutil.IsRestartableInitContainer(&c) {
				if !f.MultiContainer {
					return capability(false, "concurrent Pod containers")
				}
				// The worker owns the restart policy. Validate all other fields.
				c.RestartPolicy = nil
			}
			if err := validateMemberLabel(p, &c, f); err != nil {
				return err
			}
			if _, err := securityContext(p, c, nil); err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
			if err := validateContainer(c, f); err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
		}
	}
	if s.HostNetwork && !f.NodeNetwork {
		return capability(false, "isolated node network")
	}
	if s.HostPID || s.HostIPC || s.ShareProcessNamespace != nil || s.RuntimeClassName != nil || s.HostUsers != nil {
		return errors.New("host namespaces and custom runtimes are unsupported")
	}
	if s.Subdomain != "" && !f.PodDomain {
		return capability(false, "Pod subdomain")
	}
	if err := validateResolver(p, f); err != nil {
		return err
	}
	if psc := s.SecurityContext; psc != nil && !f.SecurityContext && (psc.RunAsUser != nil || psc.RunAsGroup != nil || psc.RunAsNonRoot != nil) {
		return capability(false, "security context")
	}
	return validateVolumes(s, f)
}

// Debug containers are appended to an existing Pod. Reject only the new
// member so a bad debugging request cannot tear down a running workload.
func validateDebugger(p *v1.Pod, e v1.EphemeralContainer, f contract.Features) error {
	if !f.MultiContainer {
		return capability(false, "multi-container Pod")
	}
	if e.TargetContainerName != "" {
		return errors.New("target process namespaces are unsupported")
	}
	c := v1.Container(e.EphemeralContainerCommon)
	if err := validateMemberLabel(p, &c, f); err != nil {
		return err
	}
	if _, err := securityContext(p, c, nil); err != nil {
		return err
	}
	if c.Stdin || c.TTY || c.StdinOnce {
		if !f.ContainerTTY {
			return capability(false, "container terminal")
		}
		c.Stdin, c.TTY, c.StdinOnce = false, false, false
	}
	return validateContainer(c, f)
}

func validateContainer(c v1.Container, f contract.Features) error {
	if needsPodIP(c) && !f.PodNetwork {
		return capability(false, "Pod address")
	}
	if c.RestartPolicy != nil || len(c.RestartPolicyRules) > 0 {
		return errors.New("per-container restart policies are unsupported")
	}
	if _, _, _, err := contract.Image(c.Image); err != nil {
		return err
	}
	if err := validateMessagePath(c, f); err != nil {
		return err
	}
	if err := validateHooks(c, f); err != nil {
		return err
	}
	if c.Stdin || c.TTY || c.StdinOnce || len(c.VolumeDevices) > 0 || len(c.Resources.Claims) > 0 {
		return errors.New("attached consoles and devices are unsupported")
	}
	for _, port := range c.Ports {
		if port.HostPort != 0 && !f.HostPort {
			return capability(false, "hostPort")
		}
		if port.HostPort < 0 || port.HostPort > 65535 || (port.HostPort == 0 && port.HostIP != "") || (port.Protocol != v1.ProtocolTCP && port.Protocol != v1.ProtocolUDP) {
			return errors.New("only TCP and UDP container ports are supported")
		}
		if port.Protocol == v1.ProtocolUDP {
			if !f.PodNetwork {
				return capability(false, "UDP networking")
			}
			continue
		}
		if err := capability(f.TCP || f.PodNetwork, "TCP"); err != nil {
			return err
		}
	}
	for _, probe := range []*v1.Probe{c.ReadinessProbe, c.LivenessProbe, c.StartupProbe} {
		if probe == nil {
			continue
		}
		switch {
		case probe.Exec != nil:
			if err := capability(f.Exec, "exec probes"); err != nil {
				return err
			}
		case probe.HTTPGet != nil || probe.TCPSocket != nil || probe.GRPC != nil:
			if _, err := probePort(probe, c); err != nil {
				return err
			}
			if err := capability(f.TCP, "network probes"); err != nil {
				return err
			}
		default:
			return errors.New("unsupported probe type")
		}
	}

	for _, resources := range []v1.ResourceList{c.Resources.Requests, c.Resources.Limits} {
		for key, quantity := range resources {
			if key != v1.ResourceCPU && key != v1.ResourceMemory {
				if !extended(key) {
					return errors.New("unsupported native resource")
				}
				if !wholeUnits(quantity) {
					return errors.New("extended resources require whole units")
				}
				request, requested := c.Resources.Requests[key]
				limit, limited := c.Resources.Limits[key]
				if !requested || !limited || request.Cmp(limit) != 0 {
					return errors.New("extended resource requests and limits must match")
				}
				continue
			}
			// Check before the conversion to millicores and CFS microseconds.
			if quantity.Sign() < 0 || (key == v1.ResourceCPU && quantity.Cmp(*resource.NewMilliQuantity(math.MaxInt64/100, resource.DecimalSI)) > 0) || (key == v1.ResourceMemory && quantity.CmpInt64(math.MaxInt64) > 0) {
				return errors.New("resource quantity exceeds runtime range")
			}
			if err := capability(f.Resources, "resources"); err != nil {
				return err
			}
		}
	}

	if sc := c.SecurityContext; sc != nil {
		if sc.SeccompProfile != nil && !f.RuntimeDefaultSeccomp {
			return capability(false, "RuntimeDefault seccomp")
		}
		if enabled(sc.Privileged) || enabled(sc.AllowPrivilegeEscalation) || sc.WindowsOptions != nil || sc.ProcMount != nil || sc.AppArmorProfile != nil || (sc.Capabilities != nil && len(sc.Capabilities.Add) > 0) {
			return errors.New("unsupported security context or elevated privileges")
		}
		if !f.SecurityContext {
			return capability(false, "security context")
		}
	}

	for _, m := range c.VolumeMounts {
		if (m.SubPath != "" || m.SubPathExpr != "") && !f.SubPath {
			return capability(false, "volume subpath")
		}
		if len(m.BindMountOptions) != 0 || m.RecursiveReadOnly != nil || m.MountPropagation != nil || !path.IsAbs(m.MountPath) || path.Clean(m.MountPath) != m.MountPath || m.MountPath == "/" {
			return errors.New("unsupported volume mount")
		}
	}
	return nil
}

func validateVolumes(s *v1.PodSpec, f contract.Features) error {
	if len(s.ImagePullSecrets) > 0 && !f.RegistryAuth {
		return capability(false, "registry credentials")
	}
	if psc := s.SecurityContext; psc != nil {
		if psc.FSGroup != nil && (!f.FileGroup || !contract.ValidLinuxID(psc.FSGroup)) {
			return errors.New("unsupported volume group")
		}
		if psc.SupplementalGroupsPolicy != nil || psc.FSGroupChangePolicy != nil || len(psc.SupplementalGroups) > 0 || psc.WindowsOptions != nil || psc.AppArmorProfile != nil {
			return errors.New("unsupported Pod security context")
		}
	}
	for _, v := range s.Volumes {
		switch {
		case v.HostPath != nil:
			if !f.HostPath {
				return capability(false, "isolated hostPath")
			}
			target := nodePath(v.HostPath, s.NodeName)
			if !target.Valid() {
				return errors.New("unsupported logical node path or file type")
			}
			for _, group := range [][]v1.Container{s.InitContainers, s.Containers} {
				for _, c := range group {
					if _, err := nodeMounts(c, v.Name); err != nil {
						return err
					}
				}
			}
		case v.PersistentVolumeClaim != nil:
			if s.SecurityContext != nil && s.SecurityContext.FSGroup != nil {
				return errors.New("persistent volume ownership changes unsupported")
			}
			if !f.PersistentVolumes {
				return capability(false, "persistent volume")
			}
		case v.EmptyDir != nil:
			if !f.Volume {
				return capability(false, "emptyDir")
			}
			if v.EmptyDir.Medium == v1.StorageMediumMemory && f.MemoryEmptyDir {
				continue
			}
			if v.EmptyDir.Medium != "" || v.EmptyDir.SizeLimit != nil {
				return errors.New("emptyDir medium and size limits are unsupported")
			}
		case v.Image != nil:
			if !f.ImageVolume {
				return capability(false, "image volume")
			}
			if _, _, _, err := contract.Image(v.Image.Reference); err != nil {
				return errors.New("invalid volume image")
			}
			switch v.Image.PullPolicy {
			case v1.PullAlways, v1.PullIfNotPresent, v1.PullNever:
			default:
				return errors.New("unsupported image volume pull policy")
			}
		case fileVolume(v):
			if !f.Files || !f.LiveFiles {
				return capability(false, "live file projection")
			}
			if privateVolume(v) && !f.IdentityFiles {
				return capability(false, "memory-backed identity projection")
			}
			list, _, _ := sources(v)
			for _, s := range list {
				if s.ConfigMap == nil && s.Secret == nil && s.DownwardAPI == nil && s.ServiceAccountToken == nil && s.PodCertificate == nil && s.ClusterTrustBundle == nil {
					return errors.New("unsupported credential or trust projection")
				}
			}
		default:
			return errors.New("unsupported volume source")
		}
	}
	return nil
}

func enabled(p *bool) bool { return p != nil && *p }

func sandbox(p *v1.Pod) *cri.PodSandboxConfig {
	cfg := &cri.PodSandboxConfig{Metadata: &cri.PodSandboxMetadata{Uid: string(p.UID), Name: p.Name, Namespace: p.Namespace}, Hostname: p.Spec.Hostname, Labels: map[string]string{contract.PodUID: string(p.UID)}}
	if values := podSysctls(p); len(values) > 0 {
		cfg.Linux = &cri.LinuxPodSandboxConfig{Sysctls: values}
	}
	if opts := sandboxLabel(p); opts != nil {
		if cfg.Linux == nil {
			cfg.Linux = &cri.LinuxPodSandboxConfig{}
		}
		cfg.Linux.SecurityContext = &cri.LinuxSandboxSecurityContext{SelinuxOptions: opts}
	}
	if cfg.Hostname == "" {
		cfg.Hostname = strings.TrimRight(p.Name[:min(63, len(p.Name))], ".-")
	}
	// An ephemeral container can join after the first application starts.
	// Reserve the same namespace for the lifetime of the sandbox.
	cfg.Annotations = map[string]string{contract.SharedSandbox: "true"}
	if p.Spec.HostNetwork {
		cfg.Annotations[contract.NodeNetwork] = "true"
	}
	if p.Spec.Subdomain != "" {
		cfg.Annotations[contract.PodDomain] = p.Spec.Subdomain + "." + p.Namespace + ".svc." + network.Domain
	}
	seen := map[int32]bool{}
	add := func(n int32) {
		if !seen[n] {
			cfg.PortMappings = append(cfg.PortMappings, &cri.PortMapping{ContainerPort: n, Protocol: cri.Protocol_TCP, HostIp: "127.0.0.1"})
			seen[n] = true
		}
	}
	for _, c := range slices.Concat(p.Spec.InitContainers, p.Spec.Containers) {
		if c.Lifecycle != nil {
			for _, h := range []*v1.LifecycleHandler{c.Lifecycle.PostStart, c.Lifecycle.PreStop} {
				if h != nil && h.HTTPGet != nil {
					if port, err := httpPort(h.HTTPGet, c); err == nil {
						add(port)
					}
				}
			}
		}
		for _, port := range c.Ports {
			if port.HostPort != 0 && !p.Spec.HostNetwork {
				protocol := cri.Protocol_TCP
				if port.Protocol == v1.ProtocolUDP {
					protocol = cri.Protocol_UDP
				}
				cfg.PortMappings = append(cfg.PortMappings, &cri.PortMapping{Protocol: protocol, ContainerPort: port.ContainerPort, HostPort: port.HostPort, HostIp: port.HostIP})
			}
			if port.Protocol != v1.ProtocolUDP {
				add(port.ContainerPort)
			}
		}
		for _, pr := range []*v1.Probe{c.StartupProbe, c.ReadinessProbe, c.LivenessProbe} {
			if pr != nil && pr.Exec == nil {
				if n, err := probePort(pr, c); err == nil {
					add(n)
				}
			}
		}
	}
	return cfg
}

func securityContext(p *v1.Pod, c v1.Container, annotations map[string]string) (*cri.LinuxContainerSecurityContext, error) {
	// Never downgrade a privileged request to an ordinary sandbox.
	if c.SecurityContext != nil && enabled(c.SecurityContext.Privileged) {
		return nil, errors.New("elevated privileges require a dedicated isolated provider")
	}
	sc := &cri.LinuxContainerSecurityContext{NoNewPrivs: true, SelinuxOptions: memberLabel(p, &c)}
	if err := selinux.Check(sc.SelinuxOptions); err != nil {
		return nil, err
	}
	if err := applySeccomp(p, c, sc); err != nil {
		return nil, err
	}
	var uid, gid *int64
	var nonroot *bool
	if s := p.Spec.SecurityContext; s != nil {
		uid, gid, nonroot = s.RunAsUser, s.RunAsGroup, s.RunAsNonRoot
	}
	if s := c.SecurityContext; s != nil {
		if s.RunAsUser != nil {
			uid = s.RunAsUser
		}
		if s.RunAsGroup != nil {
			gid = s.RunAsGroup
		}
		if s.RunAsNonRoot != nil {
			nonroot = s.RunAsNonRoot
		}
		sc.ReadonlyRootfs = enabled(s.ReadOnlyRootFilesystem)
		if s.Capabilities != nil {
			sc.Capabilities = &cri.Capability{}
			for _, v := range s.Capabilities.Drop {
				sc.Capabilities.DropCapabilities = append(sc.Capabilities.DropCapabilities, string(v))
			}
		}
	}
	if !contract.ValidLinuxID(uid) || !contract.ValidLinuxID(gid) {
		return nil, errors.New("invalid Linux user or group ID")
	}
	if enabled(nonroot) {
		if uid != nil && *uid == 0 {
			return nil, errors.New("runAsNonRoot conflicts with UID 0")
		}
		if annotations != nil {
			annotations["winkube.local/non-root"] = "true"
		}
	}
	if uid != nil {
		sc.RunAsUser = &cri.Int64Value{Value: *uid}
	}
	if gid != nil {
		if uid == nil {
			return nil, errors.New("runAsGroup requires runAsUser")
		}
		sc.RunAsGroup = &cri.Int64Value{Value: *gid}
	}

	if group := groupFor(p); group != nil {
		sc.SupplementalGroups = []int64{*group}
	}
	return sc, nil
}

// The Windows build uses the Linux kubelet conversions in pkg/kubelet/cm/helpers_linux.go
// for both creation and in-place updates.
func linuxResources(resources v1.ResourceRequirements) *cri.LinuxContainerResources {
	res := &cri.LinuxContainerResources{MemoryLimitInBytes: resources.Limits.Memory().Value()}
	if cpu := resources.Limits.Cpu().MilliValue(); cpu > 0 {
		res.CpuPeriod = 100000
		res.CpuQuota = max(int64(1000), cpu*100)
	}
	// Linux assigns a minimum CPU weight to containers without a request.
	req := resources.Requests.Cpu().MilliValue()
	res.CpuShares = max(int64(2), min(req, 256000)*1024/1000)
	return res
}

func containerConfig(p *v1.Pod, c v1.Container, attempt uint32, env map[string]string) (*cri.ContainerConfig, error) {
	res := linuxResources(c.Resources)
	annotations := map[string]string{}
	sc, err := securityContext(p, c, annotations)
	if err != nil {
		return nil, err
	}
	cfg := &cri.ContainerConfig{Stdin: c.Stdin, StdinOnce: c.StdinOnce, Tty: c.TTY, Metadata: &cri.ContainerMetadata{Name: c.Name, Attempt: attempt},
		Image: &cri.ImageSpec{Image: c.Image}, WorkingDir: c.WorkingDir, Labels: map[string]string{contract.PodUID: string(p.UID)},
		Annotations: annotations, Linux: &cri.LinuxContainerConfig{Resources: res, SecurityContext: sc}}
	expand := expansion.MappingFuncFor(env)
	for _, s := range c.Command {
		cfg.Command = append(cfg.Command, expansion.Expand(s, expand))
	}
	for _, s := range c.Args {
		cfg.Args = append(cfg.Args, expansion.Expand(s, expand))
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.ContainsAny(k, "=\x00") || strings.ContainsRune(env[k], 0) {
			return nil, errors.New("invalid environment entry")
		}
		cfg.Envs = append(cfg.Envs, &cri.KeyValue{Key: k, Value: []byte(env[k])})
	}
	return cfg, nil
}

var errMount = errors.New("volume setup failed")

func (w *worker) translate(ctx context.Context, p *v1.Pod, c v1.Container, attempt uint32, podIP string) (*plan, error) {
	env, err := w.environment(ctx, p, c, podIP)
	if err != nil {
		return nil, err
	}
	cfg, err := containerConfig(p, c, attempt, env)
	if err != nil {
		return nil, err
	}
	if w.backend.Capabilities().TerminationFile && c.TerminationMessagePath != "" {
		cfg.Annotations[contract.TerminationPath] = c.TerminationMessagePath
	}
	if !w.backend.Capabilities().Resources {
		cfg.Linux.Resources = nil
	}
	paths, err := resolveSubPaths(c, env)
	if err != nil {
		return nil, err
	}
	volumes, err := w.volumes(ctx, p, c, paths)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errMount, err)
	}
	var auth *cri.AuthConfig
	if len(p.Spec.ImagePullSecrets) > 0 {
		auth, err = w.auth(ctx, p, c.Image)
		if err != nil {
			return nil, err
		}
	}
	images := map[string]v1.Volume{}
	for _, v := range p.Spec.Volumes {
		if v.Image != nil {
			images[v.Name] = v
		}
	}
	return &plan{config: cfg, images: images, paths: paths, volumes: volumes, policy: c.ImagePullPolicy, auth: auth}, nil
}
