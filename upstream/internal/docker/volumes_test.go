package docker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestProjectionRetirement(t *testing.T) {
	for _, tc := range []struct {
		name, member string
		removeStatus int
		wantDelete   bool
	}{
		{"owned", "app", 204, true},
		{"foreign member", "side", 204, false},
		{"failed removal", "app", 500, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dockerRuntime{owner: "lab", owned: map[string]string{"id": "pod"}, mounts: map[mountKey]bool{}}
			key := mountKey{"pod", "app", d.volumePrefix("pod") + "files-private"}
			d.mounts[key] = true
			d.trackProjection("id", key)
			d.trackProjection("id", key)
			d.trackProjection("id", mountKey{"pod", "app", d.volumePrefix("pod") + "empty-data"})
			d.trackProjection("id", mountKey{"pod", "app", "winkube-pvc-lab-claim"})
			deleted := 0
			d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v1.47/containers/id":
					if r.Method != "DELETE" {
						t.Fatal(r.Method)
					}
					return engineReply(tc.removeStatus, ""), nil
				case "/v1.47/volumes/" + key.source:
					if r.Method == "DELETE" {
						if r.URL.RawQuery != "" {
							t.Fatal("forced removal")
						}
						deleted++
						return engineReply(204, ""), nil
					}
					data, _ := json.Marshal(volumeInfo{Name: key.source, Driver: "local", Labels: map[string]string{ownerKey: "lab", podKey: "pod", kindKey: "projection", projectionMember: tc.member}})
					return engineReply(200, string(data)), nil
				default:
					t.Fatal("unexpected volume request", r.URL.Path)
					return nil, nil
				}
			})}
			_, err := d.RemoveContainer(t.Context(), &cri.RemoveContainerRequest{ContainerId: "id"})
			if (err == nil) != (tc.removeStatus == 204) || deleted > 1 || (deleted == 1) != tc.wantDelete {
				t.Fatal(err, deleted)
			}
			if d.allowedMount("pod", "app", key.source, true) != (err != nil) {
				t.Fatal("unexpected mount lifetime")
			}
		})
	}
}

func TestProjectionIsolation(t *testing.T) {
	secret := contract.Volume{Container: "server", Name: "keys", ReadOnly: true}
	_, a := ephemeralID(secret)
	_, b := ephemeralID(secret)
	_, c := ephemeralID(contract.Volume{Name: "keys-projection-0"})
	if a == b || a == c || !strings.HasPrefix(a, "files-") || !strings.HasPrefix(c, "empty-") {
		t.Fatal("projection alias")
	}
	d := dockerRuntime{mounts: map[mountKey]bool{{"one", "server", a}: true}}
	if !d.allowedMount("one", "server", a, true) || d.allowedMount("one", "server", a, false) || d.allowedMount("two", "server", a, true) || d.allowedMount("one", "peer", a, true) || d.allowedMount("one", "server", "/tmp", true) {
		t.Fatal("invalid mount authorized")
	}
}

func TestRefuseForeignStorage(t *testing.T) {
	name := "winkube-pvc-lab-uid"
	for _, tc := range []struct {
		driver, owner, claim string
		opts                 map[string]string
		ok                   bool
	}{
		{"local", "lab", "uid", nil, true}, {"external", "lab", "uid", nil, false}, {"local", "other", "uid", nil, false}, {"local", "lab", "other", nil, false}, {"local", "lab", "uid", map[string]string{"type": "none"}, false},
	} {
		d := dockerRuntime{owner: "lab", client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/volumes/"+name) {
				t.Fatal("unexpected volume request")
			}
			data, _ := json.Marshal(volumeInfo{Name: name, Driver: tc.driver, Labels: map[string]string{ownerKey: tc.owner, claimKey: tc.claim, kindKey: "persistent"}, Options: tc.opts})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
		})}}
		if _, err := d.persistent(context.Background(), "uid", false); (err == nil) != tc.ok {
			t.Fatal(tc, err)
		}
		if _, err := d.persistent(context.Background(), "../other", false); err == nil {
			t.Fatal("unsafe handle")
		}
	}
}
