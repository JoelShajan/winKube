package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
)

// Model an engine which would create an unlabelled volume if the source
// disappeared while the reader was preparing to mount it.
func TestMessageReadExcludesVolumeRemoval(t *testing.T) {
	const uid = "pod"
	name := "winkube-lab-pod-term-test"
	id := strings.Repeat("a", 64)
	d := dockerRuntime{owner: "lab", bridge: &bridge{image: "helper"}, owned: map[string]string{"member": uid}, messages: map[string]string{"member": name}}
	var mu sync.Mutex
	deleted, attached, removed := false, false, false
	reading := make(chan struct{})
	resume := make(chan struct{})
	var pause sync.Once
	d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/v1.47") {
		case "GET /volumes/" + name:
			pause.Do(func() { close(reading); <-resume })
			info, _ := json.Marshal(volumeInfo{Name: name, Driver: "local", Labels: d.messageLabels(uid)})
			return engineReply(200, string(info)), nil
		case "POST /containers/create":
			var body struct {
				HostConfig struct {
					Mounts []struct {
						Source        string
						VolumeOptions struct{ Labels map[string]string }
					}
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				return nil, err
			}
			m := body.HostConfig.Mounts[0]
			mu.Lock()
			defer mu.Unlock()
			if deleted || m.Source != name || m.VolumeOptions.Labels[ownerKey] != "lab" || m.VolumeOptions.Labels[kindKey] != "termination" {
				t.Error("unsafe helper attachment")
			}
			attached = true
			return engineReply(201, `{"ID":"`+id+`"}`), nil
		case "GET /containers/" + id + "/archive":
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			if err := tw.WriteHeader(&tar.Header{Name: "message", Size: 2}); err != nil {
				return nil, err
			}
			if _, err := tw.Write([]byte("ok")); err != nil {
				return nil, err
			}
			if err := tw.Close(); err != nil {
				return nil, err
			}
			return engineReply(200, buf.String()), nil
		case "DELETE /containers/" + id:
			mu.Lock()
			removed = true
			mu.Unlock()
		case "DELETE /volumes/" + name:
			mu.Lock()
			if !attached || !removed {
				t.Error("reader not finished")
			}
			deleted = true
			mu.Unlock()
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		return engineReply(204, ""), nil
	})}
	done := make(chan string, 1)
	go func() { done <- d.ReadTerminationMessage(t.Context(), "member") }()
	<-reading
	if d.volumeGate.TryLock() {
		d.volumeGate.Unlock()
		t.Error("cleanup could race ownership check")
	}
	retired := make(chan struct{})
	go func() { d.discardMessage(uid, name); close(retired) }()
	close(resume)
	if got := <-done; got != "ok" {
		t.Fatal("lost termination message", got)
	}
	<-retired
	if !deleted {
		t.Fatal("owned message not removed")
	}
}

func TestRefreshRefusesStaleOrForeignAttempt(t *testing.T) {
	d := dockerRuntime{owner: "lab", owned: map[string]string{"current": "pod"}}
	v := contract.Volume{Name: "data", Container: "app", ReadOnly: true}
	for _, pair := range [][2]string{{"pod", "old"}, {"other", "current"}, {"pod", "current"}} {
		if d.RefreshVolume(context.Background(), pair[0], pair[1], v) == nil {
			t.Fatal(pair)
		}
	}
}
