package docker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
)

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
