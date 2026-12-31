package docker

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/JoelShajan/winKube/internal/network"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/utils/keymutex"
)

func TestStartLocksRespectPolicy(t *testing.T) {
	g := guardState{}
	release := g.lockStart()
	if g.TryLock() {
		t.Fatal("policy changed during startup")
	}
	if !g.TryRLock() {
		t.Fatal("unfiltered starts serialized")
	}
	g.RUnlock()
	release()
	g.desired = map[string]network.Policy{"pod": {Ingress: network.Direction{Isolated: true}}}
	release = g.lockStart()
	if g.TryRLock() {
		t.Fatal("concurrent filter update")
	}
	release()
	g.desired = nil
	g.installed = map[string]installedFilter{"sandbox": {}}
	release = g.lockStart()
	if g.TryRLock() {
		t.Fatal("filter removal raced start")
	}
	release()
}

// Block Docker at start. The inventory must not observe a partially created
// holder. An automatic allocation must leave other keys free to progress.
func TestSandboxPublication(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ids := []string{"a", "b"}
			d := dockerRuntime{owner: "lab", bridge: &bridge{name: "test"}, pauses: map[string]string{}, pauseKeys: keymutex.NewHashed(len(ids))}
			if fixed {
				d.options.fixedIPs = []string{"10.128.3.130"}
			}
			resume := make(chan struct{})
			entered := make(chan struct{}, len(ids))
			done := make(chan error, len(ids))
			d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				body := ""
				switch {
				case strings.HasSuffix(r.URL.Path, "/create"):
					name := r.URL.Query().Get("name")
					body = `{"Id":"` + strings.Repeat(name[len(name)-1:], 64) + `"}`
				case strings.HasSuffix(r.URL.Path, "/start"):
					entered <- struct{}{}
					<-resume
				default:
					return nil, io.ErrUnexpectedEOF
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			count := len(ids)
			if fixed {
				count = 1
			}
			for _, uid := range ids[:count] {
				go func() { done <- d.ensurePause(t.Context(), uid, &cri.PodSandboxConfig{}, true) }()
			}
			synctest.Wait()
			if len(entered) != count || d.pauseID(ids[0]) != "" || d.pauseGate.TryLock() {
				t.Fatal("partial inventory or serialized creation")
			}
			if d.pauseGate.TryRLock() {
				d.pauseGate.RUnlock()
				if fixed {
					t.Fatal("fixed allocation allowed another reservation")
				}
			}
			close(resume)
			for range count {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			for _, uid := range ids[:count] {
				if d.pauseID(uid) != strings.Repeat(uid, 64) {
					t.Fatal("missing holder", uid)
				}
				if err := d.ensurePause(t.Context(), uid, &cri.PodSandboxConfig{}, true); err != nil {
					t.Fatal(err)
				}
			}
			if fixed && d.freeAddress() != "" {
				t.Fatal("fixed IP was not reserved")
			}
			if len(entered) != count {
				t.Fatal("created a duplicate holder")
			}
		})
	}
}
