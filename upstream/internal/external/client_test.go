package external

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type fakeRuntime struct {
	cri.UnimplementedRuntimeServiceServer
	cri.UnimplementedImageServiceServer
	version   string
	ready     bool
	failImage bool
	enforcing bool
}

func (f *fakeRuntime) Version(context.Context, *cri.VersionRequest) (*cri.VersionResponse, error) {
	return &cri.VersionResponse{RuntimeName: "lab", RuntimeApiVersion: f.version}, nil
}
func (f *fakeRuntime) Status(context.Context, *cri.StatusRequest) (*cri.StatusResponse, error) {
	conditions := []*cri.RuntimeCondition{{Type: "RuntimeReady", Status: true}, {Type: "NetworkReady", Status: f.ready}}
	if f.enforcing {
		conditions = append(conditions, &cri.RuntimeCondition{Type: "winkube.local/SELinuxEnforcing", Status: true})
	}
	return &cri.StatusResponse{Status: &cri.RuntimeStatus{Conditions: conditions}, RuntimeHandlers: []*cri.RuntimeHandler{{Name: "lab"}}}, nil
}
func (f *fakeRuntime) ImageStatus(context.Context, *cri.ImageStatusRequest) (*cri.ImageStatusResponse, error) {
	if f.failImage {
		return nil, status.Error(codes.PermissionDenied, "secret-value")
	}
	return &cri.ImageStatusResponse{}, nil
}

func TestLocalEndpointSyntax(t *testing.T) {
	for _, endpoint := range []string{"tcp://127.0.0.1:1234", "npipe://host/pipe/test", "npipe://./pipe/../socket", "npipe://./pipe/", "npipe://./pipe/a?token=secret"} {
		if _, err := pipePath(endpoint); err == nil {
			t.Fatal(endpoint)
		}
	}
	for _, endpoint := range []string{"npipe://./pipe/lab", "npipe:////./pipe/lab"} {
		if path, err := pipePath(endpoint); err != nil || path != `\\.\pipe\lab` {
			t.Fatal(path, err)
		}
	}
}
func TestHandshake(t *testing.T) {
	for _, tc := range []struct {
		version, handler                string
		ready, failImage, ok, enforcing bool
	}{
		{version: "v1", handler: "lab", ready: true, ok: true},
		{version: "v1", handler: "lab", ready: true, ok: true, enforcing: true},
		{version: "v1alpha2", ready: true},
		{version: "v1"},
		{version: "v1", handler: "unknown", ready: true},
		{version: "v1", ready: true, failImage: true},
	} {
		f := &fakeRuntime{version: tc.version, ready: tc.ready, failImage: tc.failImage, enforcing: tc.enforcing}
		p, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			t.Fatal(err)
		}
		endpoint := "npipe://./pipe/winkube-unit-" + time.Now().Format("150405.000000000")
		path, _ := pipePath(endpoint)
		listener, err := winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: "D:P(A;;GA;;;" + p.User.Sid.String() + ")"})
		if err != nil {
			t.Fatal(err)
		}
		s := grpc.NewServer()
		cri.RegisterRuntimeServiceServer(s, f)
		cri.RegisterImageServiceServer(s, f)
		go func() { _ = s.Serve(listener) }()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		client, err := New(ctx, Config{Endpoint: endpoint, Handler: tc.handler}, "", false)
		cancel()
		if client != nil {
			features := client.Capabilities()
			client.Close()
			if features.SELinux != tc.enforcing || features.SELinuxRelabel || features.ResourceMetrics || features.NetworkPolicy || features.PersistentVolumes || features.MultiNode || !features.CRILogFiles {
				t.Fatal(features)
			}
		}
		s.Stop()
		_ = listener.Close()
		if (err == nil) != tc.ok || (err != nil && strings.Contains(err.Error(), "secret-value")) {
			t.Fatal(tc, err)
		}
	}
}

func TestNoErrorBodyDisclosure(t *testing.T) {
	err := bounded(t.Context(), "/runtime.v1.ImageService/PullImage", nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
		return status.Error(codes.Unauthenticated, "private-credential")
	})
	if status.Code(err) != codes.Unauthenticated || strings.Contains(err.Error(), "private-credential") {
		t.Fatal(err)
	}
}

func TestImageIdentity(t *testing.T) {
	c := &client{config: Config{Handler: "linux"}}
	ref := &cri.ImageSpec{Image: "alpine"}
	for range 2 {
		if err := c.image(ref); err != nil {
			t.Fatal(err)
		}
		if ref.Image != "docker.io/library/alpine:latest" || ref.RuntimeHandler != "linux" || ref.UserSpecifiedImage != "alpine" {
			t.Fatal(ref)
		}
	}
	if err := c.image(&cri.ImageSpec{Image: "invalid host/hello"}); err == nil {
		t.Fatal("accepted invalid reference")
	}
}

type testImages struct {
	cri.ImageServiceClient
	request *cri.PullImageRequest
}

func (f *testImages) PullImage(_ context.Context, r *cri.PullImageRequest, _ ...grpc.CallOption) (*cri.PullImageResponse, error) {
	f.request = r
	return &cri.PullImageResponse{ImageRef: "id"}, nil
}

func TestPullAndSandboxOwnership(t *testing.T) {
	images := &testImages{}
	c := &client{ImageServiceClient: images, config: Config{Handler: "selected"}, cluster: "owner", files: &logFiles{dir: t.TempDir()}}
	sb := &cri.PodSandboxConfig{Metadata: &cri.PodSandboxMetadata{Uid: "pod"}, Labels: map[string]string{contract.Cluster: "foreign", contract.PodUID: "pod"}, PortMappings: []*cri.PortMapping{{ContainerPort: 8080}}}
	r := &cri.PullImageRequest{Image: &cri.ImageSpec{Image: "localhost:6000/app:1"}, Auth: &cri.AuthConfig{Username: "lab"}, SandboxConfig: sb}
	if _, err := c.PullImage(t.Context(), r); err == nil || images.request != nil {
		t.Fatal("foreign pull forwarded")
	}
	sb.Labels[contract.Cluster] = "owner"
	if _, err := c.PullImage(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	got := images.request
	if got.Auth.Username != "lab" || got.Image.RuntimeHandler != "selected" || got.Image.Image != "localhost:6000/app:1" || len(got.SandboxConfig.PortMappings) != 0 || got.SandboxConfig.LogDirectory != c.files.dir {
		t.Fatal("wrong pull context")
	}
}

func TestUnknownStreams(t *testing.T) {
	c := &client{files: &logFiles{}}
	if _, err := c.StreamExec(t.Context(), "unknown", nil, contract.Session{}); err == nil {
		t.Fatal("unknown exec accepted")
	}
	if err := c.Logs(t.Context(), "unknown", contract.LogOptions{}, nil); err == nil {
		t.Fatal("unknown logs accepted")
	}
	if _, err := c.RemoveContainer(t.Context(), &cri.RemoveContainerRequest{ContainerId: "unknown"}); err == nil {
		t.Fatal("unknown removal accepted")
	}
}
