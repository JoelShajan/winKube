package docker

import (
	"io"
	"net/http"
	"strings"
	"testing"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestStopReleasesOnlyCompletedNamespace(t *testing.T) {
	const uid = "completed"
	holder := strings.Repeat("a", 64)
	member := strings.Repeat("b", 64)
	var removed bool
	d := &dockerRuntime{
		owned:     map[string]string{member: uid, "other": "running"},
		pauses:    map[string]string{uid: holder, "running": "leave"},
		sandboxes: map[string]*cri.PodSandboxConfig{uid: {}},
		client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			code := http.StatusNoContent
			switch r.Method + " " + r.URL.Path {
			case "POST /v1.47/containers/" + member + "/stop":
				code = http.StatusNotModified
			case "DELETE /v1.47/containers/" + holder:
				if removed {
					t.Fatal("removed twice")
				}
				removed = true
			default:
				t.Fatal(r.Method, r.URL)
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(""))}, nil
		})},
	}
	for range 2 {
		if _, err := d.StopPodSandbox(t.Context(), &cri.StopPodSandboxRequest{PodSandboxId: uid}); err != nil {
			t.Fatal(err)
		}
	}
	if !removed || d.pauseID(uid) != "" || d.pauseID("running") != "leave" || d.owned[member] != uid || d.sandboxes[uid] == nil {
		t.Fatal("incorrect sandbox lifetime")
	}
}
