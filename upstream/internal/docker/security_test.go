package docker

import (
	"io"
	"net/http"
	"strings"
	"testing"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Direct CRI requests must also fail before an engine call. The zero
// client deliberately has no transport.
func TestSELinuxRequiresEnforcement(t *testing.T) {
	d := dockerRuntime{sandboxes: map[string]*cri.PodSandboxConfig{}}
	label := &cri.SELinuxOption{Level: "s0"}
	sb := &cri.PodSandboxConfig{Metadata: &cri.PodSandboxMetadata{Uid: "demo"}, Linux: &cri.LinuxPodSandboxConfig{SecurityContext: &cri.LinuxSandboxSecurityContext{SelinuxOptions: label}}}
	if _, err := d.RunPodSandbox(t.Context(), &cri.RunPodSandboxRequest{Config: sb}); err == nil || len(d.sandboxes) != 0 {
		t.Fatal("accepted sandbox label")
	}
	d.sandboxes["demo"] = sb
	sc := &cri.LinuxContainerSecurityContext{NoNewPrivs: true}
	cfg := &cri.ContainerConfig{Metadata: &cri.ContainerMetadata{Name: "app"}, Image: &cri.ImageSpec{Image: "lab"}, Linux: &cri.LinuxContainerConfig{SecurityContext: sc}}
	req := &cri.CreateContainerRequest{PodSandboxId: "demo", SandboxConfig: sb, Config: cfg}
	if _, err := d.CreateContainer(t.Context(), req); err == nil {
		t.Fatal("ignored sandbox label")
	}
	sb.Linux = nil
	sc.SelinuxOptions = label
	if _, err := d.CreateContainer(t.Context(), req); err == nil {
		t.Fatal("ignored container label")
	}
	sc.SelinuxOptions = nil
	cfg.Mounts = []*cri.Mount{{SelinuxRelabel: true}}
	if _, err := d.CreateContainer(t.Context(), req); err == nil {
		t.Fatal("ignored volume relabel")
	}
}

func TestBuiltinSeccomp(t *testing.T) {
	const ok = "name=seccomp,profile=builtin"
	if !hasBuiltinSeccomp([]string{"name=cgroupns", ok}) {
		t.Fatal("built-in profile unavailable")
	}
	for _, opts := range [][]string{nil, {"name=seccomp"}, {"name=seccomp,profile=custom"}, {"name=seccomp,profile=unconfined"}, {ok, ok}, {ok, "name=seccomp,profile=custom"}, {ok + ",extra"}} {
		if hasBuiltinSeccomp(opts) {
			t.Fatal("ambiguous profile accepted", opts)
		}
	}
}

// The daemon can change after preflight. Reject the request before image
// inspection, sandbox mutation or an application container create request.
func TestSeccompRecheck(t *testing.T) {
	for _, data := range []string{"{}", "invalid", `{"SecurityOptions":["name=seccomp,profile=custom"]}`} {
		calls := 0
		d := dockerRuntime{client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Method != "GET" || r.URL.Path != "/v1.47/info" {
				t.Fatal("unexpected engine operation", r.URL)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
		})}}
		d.runtimeDefault.Store(true)
		sb := &cri.PodSandboxConfig{Metadata: &cri.PodSandboxMetadata{Uid: "demo"}}
		d.sandboxes = map[string]*cri.PodSandboxConfig{"demo": sb}
		sc := &cri.LinuxContainerSecurityContext{NoNewPrivs: true, Seccomp: &cri.SecurityProfile{ProfileType: cri.SecurityProfile_RuntimeDefault}}
		cfg := &cri.ContainerConfig{Metadata: &cri.ContainerMetadata{Name: "app"}, Image: &cri.ImageSpec{Image: "lab"}, Linux: &cri.LinuxContainerConfig{SecurityContext: sc}}
		_, err := d.CreateContainer(t.Context(), &cri.CreateContainerRequest{PodSandboxId: "demo", SandboxConfig: sb, Config: cfg})
		if err == nil || calls != 1 {
			t.Fatal("failed open or missed engine check", err, calls)
		}
	}
}
