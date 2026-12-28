// Package external connects the worker to a user-managed CRI v1 server.
// A local pipe with a trusted Windows owner is the only supported transport.
package external

import (
	"context"
	"errors"
	"net"
	"regexp"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

var localPipe = regexp.MustCompile(`^npipe://(?://)?[.]/pipe/([a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,239})$`)

func pipePath(endpoint string) (string, error) {
	match := localPipe.FindStringSubmatch(endpoint)
	if match == nil {
		return "", errors.New("expected a local npipe://./pipe/NAME endpoint")
	}
	return `\\.\pipe\` + match[1], nil
}

func verifyPipe(conn net.Conn) error {
	handle, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return errors.New("pipe handle unavailable")
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(handle.Fd()), windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if owner == nil || !(owner.Equals(user.User.Sid) || owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid)) {
		return errors.New("untrusted runtime pipe owner")
	}
	return nil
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
		// Anonymous impersonation prevents the server from using our token.
		conn, err := winio.DialPipeAccessImpLevel(ctx, path, windows.GENERIC_READ|windows.GENERIC_WRITE, winio.PipeImpLevelAnonymous)
		if err != nil {
			return nil, err
		}
		if err := verifyPipe(conn); err != nil {
			conn.Close()
			return nil, err
		}
		return conn, nil
	}
	// No DNS, TCP fallback or proxy. Windows enforces the local pipe ACL.
	return grpc.NewClient("passthrough:///cri", grpc.WithContextDialer(dialer),
		grpc.WithNoProxy(), grpc.WithDisableServiceConfig(), grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.Config{BaseDelay: 200 * time.Millisecond, Multiplier: 1.5, Jitter: .2, MaxDelay: 2 * time.Second}, MinConnectTimeout: 3 * time.Second}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16<<20)), grpc.WithUnaryInterceptor(bounded))
}
