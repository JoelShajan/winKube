package docker

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
)

func TestPrivateProjectionRequiresMemory(t *testing.T) {
	d := &dockerRuntime{owner: "lab"}
	v := contract.Volume{Name: "access", Container: "reader", Sensitive: true, ReadOnly: true}
	labels := projectionLabels("pod", d.owner, v)
	info := volumeInfo{Driver: "local", Name: "mount", Labels: labels, Options: projectionOptions(true)}
	d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Path != "/v1.47/volumes/mount" {
			t.Fatal("unexpected mutation")
		}
		body, _ := json.Marshal(info)
		return engineReply(200, string(body)), nil
	})}
	if info.Options["type"] != "tmpfs" || labels[privateProjection] != "true" {
		t.Fatal("missing memory volume options")
	}
	check := func() error { return d.localVolume(t.Context(), "mount", labels, projectionOptions(true), false) }
	if err := check(); err != nil {
		t.Fatal(err)
	}
	info.Options = nil
	if check() == nil {
		t.Fatal("accepted disk storage for credentials")
	}
	info.Options = projectionOptions(true)
	info.Labels = projectionLabels("other", d.owner, v)
	if check() == nil {
		t.Fatal("accepted another Pod's mount")
	}
}

func TestPrivateHolderRelease(t *testing.T) {
	key := mountKey{"pod", "app", "source"}
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		owner, pod, source string
		want               bool
	}{
		{"lab", "pod", "source", true},
		{"other", "pod", "source", false},
		{"lab", "other", "source", false},
		{"lab", "pod", "data", false},
	} {
		d := &dockerRuntime{owner: "lab"}
		removed := false
		d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == "GET" && r.URL.Path == "/v1.47/containers/source-holder/json":
				labels := map[string]string{ownerKey: tc.owner, podKey: tc.pod, kindKey: "memory-holder"}
				body, _ := json.Marshal(map[string]any{"Id": id, "Config": map[string]any{"Labels": labels}, "Mounts": []map[string]string{{"Name": tc.source}}})
				return engineReply(200, string(body)), nil
			case r.Method == "DELETE" && r.URL.Path == "/v1.47/containers/"+id:
				removed = true
				return engineReply(204, ""), nil
			default:
				t.Fatal("unexpected holder request", r.Method, r.URL.Path)
				return nil, nil
			}
		})}
		err := d.releasePrivateHolder(t.Context(), key)
		if (err == nil) != tc.want || removed != tc.want {
			t.Fatal("incorrect holder retirement", tc, err)
		}
	}
}
