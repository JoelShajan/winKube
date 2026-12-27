package main

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/kubernetes/third_party/forked/golang/expansion"
)

type plan struct {
	sandbox *cri.PodSandboxConfig
	config  *cri.ContainerConfig
	volumes map[string]contract.Volume
	policy  v1.PullPolicy
	auth    *cri.AuthConfig
}

func capability(ok bool, feature string) error {
	if !ok {
		return fmt.Errorf("provider lacks %s support", feature)
	}
	return nil
}

func validate(p *v1.Pod, f contract.Features) error {
	s := &p.Spec
	if len(s.Containers) != 1 || len(s.InitContainers) > 0 || len(s.EphemeralContainers) > 0 {
		return errors.New("one regular container per Pod is supported")
	}
	if s.HostNetwork || s.HostPID || s.HostIPC || s.ShareProcessNamespace != nil || s.RuntimeClassName != nil || s.HostUsers != nil {
		return errors.New("host namespaces and custom runtimes are unsupported")
	}
	if s.DNSConfig != nil || s.DNSPolicy == v1.DNSNone {
		return errors.New("custom DNS settings are unsupported")
	}
	c := s.Containers[0]
	if _, _, _, err := contract.Image(c.Image); err != nil {
		return err
	}
	if c.Lifecycle != nil || c.Stdin || c.TTY || len(c.VolumeDevices) > 0 || len(c.Resources.Claims) > 0 {
		return errors.New("lifecycle hooks, attached consoles and devices are unsupported")
	}
	for _, port := range c.Ports {
		if port.HostPort != 0 || port.HostIP != "" || (port.Protocol != v1.ProtocolTCP && port.Protocol != v1.ProtocolUDP) {
			return errors.New("only TCP and UDP container ports are supported")
		}
		if port.Protocol == v1.ProtocolUDP {
			if !f.PodNetwork {
				return capability(false, "UDP networking")
			}
			continue
		}
		if err := capability(f.TCP, "TCP"); err != nil {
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
		case probe.HTTPGet != nil || probe.TCPSocket != nil:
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
	if len(s.ImagePullSecrets) > 0 && !f.RegistryAuth {
		return capability(false, "registry credentials")
	}
	for _, resources := range []v1.ResourceList{c.Resources.Requests, c.Resources.Limits} {
		for key := range resources {
			if key != v1.ResourceCPU && key != v1.ResourceMemory {
				return errors.New("only CPU and memory resources are supported")
			}
			if err := capability(f.Resources, "resources"); err != nil {
				return err
			}
		}
	}
	if psc := s.SecurityContext; psc != nil {
		if psc.FSGroup != nil || len(psc.SupplementalGroups) > 0 || psc.SELinuxOptions != nil || psc.WindowsOptions != nil || len(psc.Sysctls) > 0 || psc.AppArmorProfile != nil || psc.SeccompProfile != nil {
			return errors.New("unsupported Pod security context")
		}
	}
	if sc := c.SecurityContext; sc != nil {
		if enabled(sc.Privileged) || enabled(sc.AllowPrivilegeEscalation) || sc.SELinuxOptions != nil || sc.WindowsOptions != nil || sc.ProcMount != nil || sc.AppArmorProfile != nil || sc.SeccompProfile != nil || (sc.Capabilities != nil && len(sc.Capabilities.Add) > 0) {
			return errors.New("unsupported security context or elevated privileges")
		}
		if !f.SecurityContext {
			return capability(false, "security context")
		}
	}
	for _, v := range s.Volumes {
		switch {
		case v.Projected != nil && strings.HasPrefix(v.Name, "kube-api-access-"):
			continue
		case v.EmptyDir != nil:
			if !f.Volume {
				return capability(false, "emptyDir")
			}
			if v.EmptyDir.Medium != "" || v.EmptyDir.SizeLimit != nil {
				return errors.New("emptyDir medium and size limits are unsupported")
			}
		case v.ConfigMap != nil || v.Secret != nil:
			if !f.Files {
				return capability(false, "projected file")
			}
			if (v.ConfigMap != nil && len(v.ConfigMap.Items) > 0) || (v.Secret != nil && len(v.Secret.Items) > 0) {
				return errors.New("volume item selection unsupported")
			}
		default:
			return errors.New("only emptyDir, ConfigMap and Secret volumes are supported")
		}
	}
	for _, m := range c.VolumeMounts {
		if m.SubPath != "" || m.SubPathExpr != "" || m.MountPropagation != nil || !path.IsAbs(m.MountPath) || path.Clean(m.MountPath) != m.MountPath || m.MountPath == "/" {
			return errors.New("unsupported volume mount")
		}
	}
	return nil
}

func enabled(p *bool) bool { return p != nil && *p }

func sandbox(p *v1.Pod) *cri.PodSandboxConfig {
	c := p.Spec.Containers[0]
	cfg := &cri.PodSandboxConfig{Metadata: &cri.PodSandboxMetadata{Uid: string(p.UID), Name: p.Name, Namespace: p.Namespace}, Hostname: p.Spec.Hostname, Labels: map[string]string{contract.PodUID: string(p.UID)}}
	if cfg.Hostname == "" {
		cfg.Hostname = strings.TrimRight(p.Name[:min(63, len(p.Name))], ".-")
	}
	seen := map[int32]bool{}
	add := func(n int32) {
		if !seen[n] {
			cfg.PortMappings = append(cfg.PortMappings, &cri.PortMapping{ContainerPort: n, Protocol: cri.Protocol_TCP, HostIp: "127.0.0.1"})
			seen[n] = true
		}
	}
	for _, port := range c.Ports {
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
	return cfg
}

func containerConfig(p *v1.Pod, attempt uint32, env map[string]string) (*cri.ContainerConfig, error) {
	c := p.Spec.Containers[0]
	res := &cri.LinuxContainerResources{MemoryLimitInBytes: c.Resources.Limits.Memory().Value()}
	if cpu := c.Resources.Limits.Cpu().MilliValue(); cpu > 0 {
		res.CpuPeriod = 100000
		res.CpuQuota = max(int64(1000), cpu*100)
	}
	if req := c.Resources.Requests.Cpu().MilliValue(); req > 0 {
		res.CpuShares = max(int64(2), req*1024/1000)
	}
	sc := &cri.LinuxContainerSecurityContext{NoNewPrivs: true}
	cfg := &cri.ContainerConfig{Metadata: &cri.ContainerMetadata{Name: c.Name, Attempt: attempt},
		Image: &cri.ImageSpec{Image: c.Image}, WorkingDir: c.WorkingDir, Labels: map[string]string{contract.PodUID: string(p.UID)},
		Annotations: map[string]string{}, Linux: &cri.LinuxContainerConfig{Resources: res, SecurityContext: sc}}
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
	if enabled(nonroot) {
		if uid != nil && *uid == 0 {
			return nil, errors.New("runAsNonRoot conflicts with UID 0")
		}
		cfg.Annotations["winkube.local/non-root"] = "true"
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

func (w *worker) translate(ctx context.Context, p *v1.Pod, attempt uint32) (*plan, error) {
	env, err := w.environment(ctx, p)
	if err != nil {
		return nil, err
	}
	cfg, err := containerConfig(p, attempt, env)
	if err != nil {
		return nil, err
	}
	volumes, err := w.volumes(ctx, p)
	if err != nil {
		return nil, err
	}
	var auth *cri.AuthConfig
	if len(p.Spec.ImagePullSecrets) > 0 {
		auth, err = w.auth(ctx, p)
		if err != nil {
			return nil, err
		}
	}
	return &plan{sandbox: sandbox(p), config: cfg, volumes: volumes, policy: p.Spec.Containers[0].ImagePullPolicy, auth: auth}, nil
}
