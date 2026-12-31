package external

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Config selects the local CRI services and the single node's scheduling pool.
// An empty ImageEndpoint shares the runtime pipe. An empty Handler selects
// the runtime default.
type Config struct {
	Endpoint, ImageEndpoint, Handler string
	Capacity                         contract.Capacity
}
type client struct {
	cri.RuntimeServiceClient
	cri.ImageServiceClient
	config   Config
	cluster  string
	features contract.Features
	// Remember labeled attempts until removal so a start retry rechecks policy.
	labeled sync.Map
	files   *logFiles
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

// New connects to an existing CRI v1 service. Cleanup only needs the runtime
// pipe so an unavailable image service cannot prevent removal. The caller
// must close the returned provider.
func New(ctx context.Context, cfg Config, cluster string, cleanup bool) (*contract.Provider, error) {
	if cfg.Handler != "" && !identifier.MatchString(cfg.Handler) {
		return nil, errors.New("invalid CRI runtime handler")
	}
	runtimeConn, err := dial(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	imageConn := runtimeConn
	c := &client{RuntimeServiceClient: cri.NewRuntimeServiceClient(runtimeConn), config: cfg, cluster: cluster}
	closeAll := sync.OnceFunc(func() {
		if c.files != nil {
			c.files.close()
		}
		if imageConn != nil && imageConn != runtimeConn {
			_ = imageConn.Close()
		}
		_ = runtimeConn.Close()
	})
	ok := false
	defer func() {
		if !ok {
			closeAll()
		}
	}()
	if !cleanup && cfg.ImageEndpoint != "" && cfg.ImageEndpoint != cfg.Endpoint {
		imageConn, err = dial(cfg.ImageEndpoint)
		if err != nil {
			return nil, err
		}
	}
	c.ImageServiceClient = cri.NewImageServiceClient(imageConn)
	if err = c.negotiate(ctx, cleanup); err != nil {
		return nil, err
	}
	if cluster != "" {
		c.files, err = openLogs("cri-logs")
		if err != nil {
			return nil, err
		}
	}
	ok = true
	return &contract.Provider{Runtime: c, Images: c, Extensions: c, Close: closeAll}, nil
}

func (c *client) negotiate(ctx context.Context, cleanup bool) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	v, err := c.Version(ctx, &cri.VersionRequest{Version: "v1"}, grpc.WaitForReady(true))
	if err != nil {
		return errors.New("cannot reach CRI v1 runtime. Check the pipe name, owner and permissions")
	}
	if v.GetRuntimeApiVersion() != "v1" || !identifier.MatchString(v.GetRuntimeName()) {
		return errors.New("invalid CRI v1 runtime identity")
	}
	if cleanup {
		return nil
	}
	health, err := c.Status(ctx, &cri.StatusRequest{})
	if err != nil {
		return err
	}
	// Probe the image service separately. No image is pulled by discovery.
	if _, err := c.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: "example.invalid/winkube/probe:local"}}, grpc.WaitForReady(true)); err != nil && status.Code(err) != codes.NotFound {
		return errors.New("CRI v1 image service did not answer ImageStatus")
	}
	c.features = contract.Features{Sysctls: contract.SafeSysctls(""), RuntimeDefaultSeccomp: true, CRILogFiles: true, NodeCapacity: true, PodNetwork: true, Exec: true, ContainerTTY: true, ContainerResize: true, CustomDNS: true, MultiContainer: true, InitContainers: true, Resources: true, RegistryAuth: true, SecurityContext: true}
	c.features.SELinux = enforcing(health)
	// Ask about an absent ID. This checks the same RPC the collector
	// uses without reading another application's usage.
	_, err = c.ContainerStats(ctx, &cri.ContainerStatsRequest{ContainerId: "winkube-metrics-probe"})
	c.features.ResourceMetrics = status.Code(err) == codes.NotFound
	return nil
}

// Status checks both readiness conditions and any advertised handler list.
func (c *client) Status(ctx context.Context, req *cri.StatusRequest, opts ...grpc.CallOption) (*cri.StatusResponse, error) {
	response, err := c.RuntimeServiceClient.Status(ctx, req, opts...)
	if err != nil {
		return nil, err
	}
	for _, kind := range []string{"RuntimeReady", "NetworkReady"} {
		if !slices.ContainsFunc(response.GetStatus().GetConditions(), func(cond *cri.RuntimeCondition) bool { return cond.GetType() == kind && cond.GetStatus() }) {
			return nil, fmt.Errorf("external runtime is missing a healthy %s condition", kind)
		}
	}
	if h := c.config.Handler; h != "" && len(response.RuntimeHandlers) > 0 && !slices.ContainsFunc(response.RuntimeHandlers, func(item *cri.RuntimeHandler) bool { return item.GetName() == h }) {
		return nil, errors.New("requested runtime handler is unavailable")
	}
	return response, nil
}

// Capacity returns the user-declared budget. CRI has no host capacity RPC.
func (c *client) Capacity(context.Context) (contract.Capacity, error) {
	// CRI has no portable host capacity RPC. Use the declared profile budget.
	return c.config.Capacity, nil
}

// Capabilities returns the feature set negotiated when the client connected.
func (c *client) Capabilities() contract.Features { return c.features }

// Prepare rejects volume staging because the client has no shared mount store.
func (c *client) Prepare(context.Context, string, string, contract.Volume) (string, error) {
	return "", errors.New("external volume staging unsupported")
}

// StreamExec runs a bounded, non-interactive command through ExecSync.
// The runtime returns both output streams after the command exits.
func (c *client) StreamExec(ctx context.Context, id string, cmd []string, s contract.Session) (int, error) {
	if s.TTY || s.In != nil {
		return 1, errors.New("external exec does not accept stdin or a terminal")
	}
	if !c.files.owns(id) {
		return 1, errors.New("unknown container")
	}
	result, err := c.ExecSync(ctx, &cri.ExecSyncRequest{ContainerId: id, Cmd: cmd, Timeout: 60})
	if err != nil {
		return 1, err
	}
	if s.Out != nil {
		if _, err = s.Out.Write(result.Stdout); err != nil {
			return 1, err
		}
	}
	if s.Err != nil {
		if _, err = s.Err.Write(result.Stderr); err != nil {
			return 1, err
		}
	}
	return int(result.ExitCode), nil
}
