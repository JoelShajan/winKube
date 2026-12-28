// Package contract contains the worker-facing CRI clients and provider extensions.
// It must not depend on Kubernetes Pod types or a specific container engine.
package contract

import (
	"context"
	"io"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const Cluster = "io.winkube.cluster"
const Node = "io.winkube.node"
const PodUID = "io.kubernetes.pod.uid"

const SharedSandbox = "io.winkube.shared-sandbox"

type Features struct {
	InteractiveExec, CRILogFiles                                       bool
	NetworkPolicy                                                      bool
	ResourceMetrics                                                    bool
	MultiNode                                                          bool
	NodeCapacity                                                       bool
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
type LogSink func(LogRecord) error
type LogOptions struct {
	Follow bool
	Tail   int64 // -1 reads all available lines
	Since  time.Time
}
type Size struct{ Width, Height uint16 }
type Session struct {
	In       io.Reader
	Out, Err io.Writer
	TTY      bool
	Resize   <-chan Size
}
type File struct {
	Path string
	Mode int64
	Data []byte
}

// Volume is internal provider storage, never an arbitrary user host path.
type Volume struct {
	Name      string
	ClaimUID  string
	Container string
	Files     []File
	ReadOnly  bool
}

// PersistentStorage scopes opaque claim IDs to one cluster. Provision and
// Reclaim must be idempotent. Prepare must refuse missing backing storage.
type PersistentStorage interface {
	Provision(context.Context, string) error
	Reclaim(context.Context, string) error
}

type Extensions interface {
	Capabilities() Features
	Dial(context.Context, string, int32) (net.Conn, error)
	Logs(context.Context, string, LogOptions, LogSink) error
	StreamExec(context.Context, string, []string, Session) (int, error)
	Prepare(context.Context, string, string, Volume) (string, error)
}
type Provider struct {
	Runtime cri.RuntimeServiceClient
	Images  cri.ImageServiceClient
	Extensions
	Close func()
}

// Local runs the same protobuf/gRPC calls as an external provider without
// opening a host socket. Do not use these transport credentials off-process.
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
