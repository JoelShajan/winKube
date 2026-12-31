package external

import (
	"context"
	"errors"
	"net/netip"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func namespaces() *cri.NamespaceOption {
	return &cri.NamespaceOption{Network: cri.NamespaceMode_POD, Ipc: cri.NamespaceMode_POD, Pid: cri.NamespaceMode_CONTAINER}
}
func (c *client) configure(ctx context.Context, sb *cri.PodSandboxConfig, member *cri.SELinuxOption) error {
	if sb.GetMetadata().GetUid() == "" || sb.Labels[contract.PodUID] != sb.Metadata.Uid || sb.Labels[contract.Cluster] != c.cluster {
		return errors.New("invalid sandbox owner")
	}
	label := sb.GetLinux().GetSecurityContext().GetSelinuxOptions()
	if err := c.checkLabels(ctx, label, member); err != nil {
		return err
	}
	sb.LogDirectory = c.files.dir
	// CRI port mappings request host publication. A containerPort declaration
	// is only metadata. The external runtime owns its network namespace.
	sb.PortMappings = nil
	values := sb.GetLinux().GetSysctls()
	if err := contract.CheckSysctls(values, c.features.Sysctls, false); err != nil {
		return err
	}
	sb.Linux = &cri.LinuxPodSandboxConfig{Sysctls: values, SecurityContext: &cri.LinuxSandboxSecurityContext{NamespaceOptions: namespaces(), SelinuxOptions: label}}
	return nil
}

// RunPodSandbox applies the selected handler and the lab's log directory.
func (c *client) RunPodSandbox(ctx context.Context, r *cri.RunPodSandboxRequest, opts ...grpc.CallOption) (*cri.RunPodSandboxResponse, error) {
	if err := c.configure(ctx, r.Config, nil); err != nil {
		return nil, err
	}
	r.RuntimeHandler = c.config.Handler
	return c.RuntimeServiceClient.RunPodSandbox(ctx, r, opts...)
}

// CreateContainer checks ownership and applies Linux isolation settings
// before recording the assigned log path under the returned instance ID.
func (c *client) CreateContainer(ctx context.Context, r *cri.CreateContainerRequest, opts ...grpc.CallOption) (*cri.CreateContainerResponse, error) {
	label := r.GetConfig().GetLinux().GetSecurityContext().GetSelinuxOptions()
	if err := c.configure(ctx, r.SandboxConfig, label); err != nil {
		return nil, err
	}
	cfg := r.Config
	uid := r.SandboxConfig.Metadata.Uid
	if cfg.GetMetadata().GetName() == "" || cfg.Labels[contract.Cluster] != c.cluster || cfg.Labels[contract.PodUID] != uid || len(cfg.Mounts) != 0 || len(cfg.Devices) != 0 {
		return nil, errors.New("invalid container identity or mounts")
	}
	if err := c.image(cfg.Image); err != nil {
		return nil, err
	}
	if err := contract.CheckLinuxSecurity(cfg); err != nil {
		return nil, err
	}
	sc := cfg.Linux.SecurityContext
	if r.SandboxConfig.Linux.SecurityContext.SelinuxOptions != nil && label == nil {
		return nil, errors.New("missing effective container SELinux label")
	}
	if cfg.Annotations["winkube.local/non-root"] == "true" && sc.RunAsUser == nil {
		image, err := c.ImageStatus(ctx, &cri.ImageStatusRequest{Image: cfg.Image})
		uid := image.GetImage().GetUid().GetValue()
		if err != nil || uid <= 0 || !contract.ValidLinuxID(&uid) {
			return nil, status.Error(codes.FailedPrecondition, "cannot verify non-root image user")
		}
		sc.RunAsUser = image.Image.Uid
	}
	sc.NamespaceOptions = namespaces()
	sc.Seccomp = &cri.SecurityProfile{ProfileType: cri.SecurityProfile_RuntimeDefault}
	if sc.Capabilities == nil {
		sc.Capabilities = &cri.Capability{}
	}
	sc.Capabilities.DropCapabilities = append(sc.Capabilities.DropCapabilities, "NET_ADMIN", "NET_RAW")
	cfg.LogPath = logName(uid, cfg.Metadata)
	result, err := c.RuntimeServiceClient.CreateContainer(ctx, r, opts...)
	if err != nil {
		return nil, err
	}
	if result.GetContainerId() == "" {
		return nil, errors.New("missing runtime container ID")
	}
	if label != nil {
		c.labeled.Store(result.ContainerId, struct{}{})
	}
	c.files.track(result.ContainerId, cfg.LogPath)
	return result, nil
}

// UpdateContainerResources forwards updates only for tracked attempts.
// CRI v1 has no non-mutating capability probe for this method.
func (c *client) UpdateContainerResources(ctx context.Context, r *cri.UpdateContainerResourcesRequest, opts ...grpc.CallOption) (*cri.UpdateContainerResourcesResponse, error) {
	if c.files == nil || !c.files.owns(r.GetContainerId()) {
		return nil, status.Error(codes.NotFound, "untracked container")
	}
	return c.RuntimeServiceClient.UpdateContainerResources(ctx, r, opts...)
}

// RemoveContainer forgets an attempt's log after removal or confirmed absence.
func (c *client) RemoveContainer(ctx context.Context, r *cri.RemoveContainerRequest, opts ...grpc.CallOption) (*cri.RemoveContainerResponse, error) {
	if !c.files.owns(r.ContainerId) {
		return nil, errors.New("unknown runtime container")
	}
	result, err := c.RuntimeServiceClient.RemoveContainer(ctx, r, opts...)
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, err
	}
	c.labeled.Delete(r.ContainerId)
	return result, c.files.forget(r.ContainerId)
}

// ListContainers resolves running members through PodSandboxStatus.
// Only an owned sandbox can supply the Pod IP used by the worker.
func (c *client) ListContainers(ctx context.Context, r *cri.ListContainersRequest, opts ...grpc.CallOption) (*cri.ListContainersResponse, error) {
	list, err := c.RuntimeServiceClient.ListContainers(ctx, r, opts...)
	if err != nil {
		return nil, err
	}
	addresses := map[string]string{}
	for _, item := range list.Containers {
		uid := item.GetLabels()[contract.PodUID]
		if uid == "" || item.Labels[contract.Cluster] != c.cluster {
			continue
		}
		if item.Id == "" || item.PodSandboxId == "" || item.GetMetadata().GetName() == "" {
			return nil, errors.New("invalid CRI member")
		}
		delete(item.Annotations, network.PodAddress)
		if item.State != cri.ContainerState_CONTAINER_RUNNING {
			continue
		}
		addr, seen := addresses[item.PodSandboxId]
		if !seen {
			result, err := c.PodSandboxStatus(ctx, &cri.PodSandboxStatusRequest{PodSandboxId: item.PodSandboxId})
			if err != nil {
				return nil, err
			}
			sb := result.GetStatus()
			if sb.GetId() != item.PodSandboxId || sb.GetMetadata().GetUid() != uid || sb.Labels[contract.Cluster] != c.cluster || sb.Labels[contract.PodUID] != uid {
				return nil, errors.New("sandbox identity mismatch")
			}
			if ip, err := netip.ParseAddr(sb.GetNetwork().GetIp()); err == nil && ip.Is4() && ip.IsGlobalUnicast() {
				addr = ip.String()
			}
			addresses[item.PodSandboxId] = addr
		}
		if item.Annotations == nil {
			item.Annotations = map[string]string{}
		}
		item.Annotations[network.PodAddress] = addr
	}
	for _, item := range list.Containers {
		if item.GetLabels()[contract.Cluster] == c.cluster && item.Labels[contract.PodUID] != "" {
			c.files.track(item.Id, logName(item.Labels[contract.PodUID], item.Metadata))
		}
	}
	return list, nil
}

// ListPodSandbox verifies that each local sandbox label matches its metadata.
func (c *client) ListPodSandbox(ctx context.Context, r *cri.ListPodSandboxRequest, opts ...grpc.CallOption) (*cri.ListPodSandboxResponse, error) {
	list, err := c.RuntimeServiceClient.ListPodSandbox(ctx, r, opts...)
	if err != nil {
		return nil, err
	}
	for _, item := range list.Items {
		if item.GetLabels()[contract.Cluster] != c.cluster {
			continue
		}
		if item.Id == "" || item.GetMetadata().GetUid() == "" || item.Metadata.Uid != item.Labels[contract.PodUID] {
			return nil, errors.New("invalid external sandbox identity")
		}
	}
	return list, nil
}
