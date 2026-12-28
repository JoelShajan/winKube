// Package external connects the worker to a user-managed CRI v1 server.
// A local pipe with a trusted Windows owner is the only supported transport.
package external

import (
	"context"
	"net"
	"time"

	"github.com/JoelShajan/winKube/internal/runtimepipe"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func pipePath(endpoint string) (string, error) {
	return runtimepipe.Path(endpoint)
}

// Keep runtime error bodies out of logs. Image services may include
// credential material in an error. Preserve the gRPC code for callers.
func bounded(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	timeout := 15 * time.Second
	switch method {
	case "/runtime.v1.ImageService/PullImage":
		timeout = 4 * time.Minute
	case "/runtime.v1.RuntimeService/StopContainer":
		timeout = 2 * time.Minute
	case "/runtime.v1.RuntimeService/ExecSync":
		timeout = 65 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := invoke(ctx, method, req, reply, conn, opts...)
	if err == nil {
		return nil
	}
	code := status.Code(err)
	if code == codes.OK {
		code = codes.Unknown
	}
	return status.Error(code, method+" failed")
}

func dial(endpoint string) (*grpc.ClientConn, error) {
	path, err := pipePath(endpoint)
	if err != nil {
		return nil, err
	}
	dialer := func(ctx context.Context, _ string) (net.Conn, error) {
		return runtimepipe.Dial(ctx, path)
	}
	// No DNS, TCP fallback or proxy. Windows enforces the local pipe ACL.
	return grpc.NewClient("passthrough:///cri", grpc.WithContextDialer(dialer),
		grpc.WithNoProxy(), grpc.WithDisableServiceConfig(), grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.Config{BaseDelay: 200 * time.Millisecond, Multiplier: 1.5, Jitter: .2, MaxDelay: 2 * time.Second}, MinConnectTimeout: 3 * time.Second}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16<<20)), grpc.WithUnaryInterceptor(bounded))
}
