package docker

import (
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/runtimepipe"
	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestDockerPipeSyntax(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "")
	for _, endpoint := range []string{"npipe:////remote/pipe/engine", "npipe:////./pipe/..", "npipe:////./pipe/engine?token=private"} {
		t.Setenv("DOCKER_HOST", endpoint)
		if provider, err := New(t.Context(), "test", Options{LocalSlots: 110, LogMiB: 4, LogFiles: 5}); err == nil {
			provider.Close()
			t.Fatal("invalid endpoint accepted")
		}
	}
}

func TestDockerPipeHandshake(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "npipe:////./pipe/winkube-docker-test-" + rand.Text()
	path, err := runtimepipe.Path(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: "D:P(A;;GA;;;" + user.User.Sid.String() + ")"})
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != "/v1.47/version" {
			t.Errorf("unexpected Docker request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Connection", "close")
		_, _ = w.Write([]byte(`{"Os":"linux"}`))
	})}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", endpoint)
	// The server closes every response. The second request must reconnect.
	checkLinuxEngine(t, 2)
}

// TestLocalDockerEngine runs only when requested on a Docker Desktop host.
// It checks the active context with a read-only API call.
func TestLocalDockerEngine(t *testing.T) {
	if os.Getenv("WINKUBE_TEST_DOCKER_PIPE") != "1" {
		t.Skip("set WINKUBE_TEST_DOCKER_PIPE=1 to check the local Linux engine")
	}
	checkLinuxEngine(t, 1)
}

func checkLinuxEngine(t *testing.T, count int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	provider, err := New(ctx, "test", Options{LocalSlots: 110, LogMiB: 4, LogFiles: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	for range count {
		if _, err := provider.Runtime.Status(ctx, &cri.StatusRequest{}); err != nil {
			t.Fatal(err)
		}
	}
}
