// Package contract contains the worker-facing CRI clients and provider extensions.
// It must not depend on Kubernetes Pod types or a specific container engine.
package contract

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/JoelShajan/winKube/internal/projection"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Cluster labels runtime objects with a fingerprint of the lab's CA.
const Cluster = "io.winkube.cluster"

// Node records the worker assignment so that a restart preserves ownership.
const Node = "io.winkube.node"

// PodUID identifies one Pod lifetime, even when a name is reused.
const PodUID = "io.kubernetes.pod.uid"

// PodDomain carries the Kubernetes DNS suffix for a sandbox hosts entry.
const PodDomain = "io.winkube.pod-domain"

// SharedSandbox requests a namespace that survives individual member exits.
const SharedSandbox = "io.winkube.shared-sandbox"

// NodeLoopback identifies the local node's Windows publication address.
const NodeLoopback = "io.winkube.node-loopback"

// NodeNetwork requests a provider-owned logical node namespace. Never
// substitute the physical machine's network for this namespace.
const NodeNetwork = "io.winkube.node-network"

// Features describes operations available to the worker. A zero value leaves
// all optional operations disabled. Check support before starting a Pod.
type Features struct {
	// HostPath resolves Linux paths only inside a provider-owned node filesystem.
	HostPath     bool
	ManagedHosts bool
	// Privileged requires a dedicated host boundary. Neither shared adapter provides it.
	Privileged bool
	// SELinux requires enforcement for both the sandbox and its members.
	// SELinuxRelabel also covers private volume contents and later updates.
	SELinux, SELinuxRelabel bool
	// Sysctls lists the safe, namespaced settings supported by this provider.
	Sysctls                                                      []string
	HostPort, NodeNetwork, ResolverFiles, HostAliases, CustomDNS bool
	ClusterEgress, PodDomain                                     bool
	IdentityFiles                                                bool
	LiveFiles, SubPath, FileGroup, MemoryEmptyDir, ImageVolume   bool
	TerminationFile                                              bool
	RuntimeDefaultSeccomp                                        bool
	InteractiveExec, CRILogFiles                                 bool
	NetworkPolicy                                                bool
	ResourceMetrics                                              bool
	MultiNode                                                    bool
	NodeCapacity                                                 bool
	// ContainerTTY covers CRI terminal creation and the corresponding log format.
	ContainerTTY bool
	// ContainerResize enables the CRI update path. Each runtime must confirm the applied settings.
	ContainerResize                                                    bool
	MultiContainer, InitContainers, PersistentVolumes                  bool
	PodNetwork, Services, DNS                                          bool
	TCP, Exec, Volume, Files, Resources, RegistryAuth, SecurityContext bool
}

// Capacity is the runtime's total scheduling envelope, independent of current
// use. Zero is invalid. The worker can apply a smaller per-lab budget.
type Capacity struct {
	CPUMillis   int64
	MemoryBytes int64
	MaxPods     int64
}

// CapacityProvider reports the scheduling pool before per-node limits.
// The worker stops new placements when the provider cannot refresh the pool.
type CapacityProvider interface {
	Capacity(context.Context) (Capacity, error)
}

// LogRecord carries a timestamped fragment from one output stream. Data
// includes the terminating newline, if any, and is borrowed during Emit.
type LogRecord struct {
	Time   time.Time
	Stream string
	Data   []byte
}

// LogSink consumes a borrowed fragment. Return an error to stop delivery.
type LogSink func(LogRecord) error

// LogOptions selects the tail and time range of a container's output.
// Follow keeps the stream open for new records while the container runs.
type LogOptions struct {
	Follow bool
	Tail   int64 // -1 reads all available lines
	Since  time.Time
}

// Size gives the terminal dimensions in character cells.
type Size struct{ Width, Height uint16 }

// Session carries the requested exec streams. A nil stream is disabled.
// Resize delivers terminal size changes for interactive sessions.
type Session struct {
	In       io.Reader
	Out, Err io.Writer
	TTY      bool
	Resize   <-chan Size
}

// File describes one projected volume entry relative to the volume root.
type File = projection.File

// ProjectionBatcher can prepare all private file mounts for one attempt
// in a single operation. A failure releases the entire unpublished batch.
type ProjectionBatcher interface {
	PrepareFiles(context.Context, string, []Volume) (map[string]string, error)
}

// ProjectionUpdater atomically replaces a running attempt's read-only files.
// The implementation must reject unknown or replaced sandbox and member IDs.
type ProjectionUpdater interface {
	RefreshVolume(ctx context.Context, sandbox, instance string, volume Volume) error
}

// Volume is internal provider storage, never an arbitrary user host path.
type Volume struct {
	NodePath    *projection.NodePath
	NodeTargets map[string]bool   // destination to read-only requirement for this node path
	Sensitive   bool              // requires memory-backed staging and a read-only mount
	SubPaths    map[string]string // container destination to relative path
	FSGroup     *int64
	MemoryBytes int64
	Name        string
	ClaimUID    string
	Container   string
	Files       []File
	ReadOnly    bool
}

// PreparedVolumeReleaser rolls back transient mount sources on a failed
// start. Implementations must preserve shared volumes and active mounts.
type PreparedVolumeReleaser interface {
	DiscardPrepared(sandbox, container string, sources []string)
}

// NodeStorage owns the private filesystem of each logical node. Release it
// after member teardown on cluster shutdown, never on individual Pod deletion.
type NodeStorage interface {
	ReleaseNodeStorage(context.Context) error
}

// PersistentStorage scopes opaque claim IDs to one cluster. Provision and
// Reclaim must be idempotent. Prepare must refuse missing backing storage.
type PersistentStorage interface {
	Provision(context.Context, string) error
	Reclaim(context.Context, string) error
}

// Extensions supplies worker operations outside the CRI runtime and image
// services. Callers must check Capabilities before using optional operations.
type Extensions interface {
	Capabilities() Features
	Logs(context.Context, string, LogOptions, LogSink) error
	StreamExec(context.Context, string, []string, Session) (int, error)
	Prepare(context.Context, string, string, Volume) (string, error)
}

// Provider binds the CRI clients to the same runtime as their extensions.
// Call Close after stopping all users of these clients.
type Provider struct {
	Runtime cri.RuntimeServiceClient
	Images  cri.ImageServiceClient
	Extensions
	Close func()
}

// Local connects both services to a private in-memory gRPC listener.
// The transport credentials are valid only inside this process.
func Local(runtime cri.RuntimeServiceServer, images cri.ImageServiceServer, ext Extensions) (*Provider, error) {
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	cri.RegisterRuntimeServiceServer(server, runtime)
	cri.RegisterImageServiceServer(server, images)
	go func() { _ = server.Serve(listener) }()
	conn, err := grpc.NewClient("passthrough:///local",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		server.Stop()
		listener.Close()
		return nil, err
	}
	return &Provider{Runtime: cri.NewRuntimeServiceClient(conn), Images: cri.NewImageServiceClient(conn), Extensions: ext,
		Close: func() { _ = conn.Close(); server.Stop(); _ = listener.Close() }}, nil
}
