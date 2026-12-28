package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestProviderFailureAfterLogFilter(t *testing.T) {
	for _, tc := range []struct {
		query, body, expected string
		status                int
	}{
		{"stream=Stderr", "hidden\n", "container log unavailable\n", http.StatusBadGateway},
		{"sinceTime=2099-01-01T00:00:00Z", "old\n", "container log unavailable\n", http.StatusBadGateway},
		{"", "", "container log unavailable\n", http.StatusBadGateway},
		{"stream=Stdout", "shown\n", "shown\n", http.StatusOK},
		{"limitBytes=2", "visible\n", "vi", http.StatusOK},
	} {
		t.Run(tc.query, func(t *testing.T) {
			fake := &logProvider{records: []contract.LogRecord{line(tc.body)}, failure: errors.New("private provider response")}
			w := worker{backend: &contract.Provider{Extensions: fake}}
			out := httptest.NewRecorder()
			w.serveLogs(out, httptest.NewRequest(http.MethodGet, "/?"+tc.query, nil), route{id: "app"})
			if out.Code != tc.status || out.Body.String() != tc.expected {
				t.Fatalf("status %d, body %q", out.Code, out.Body)
			}
		})
	}
}

func TestMetricsInventoryDuringSidecarRestart(t *testing.T) {
	w := &worker{}
	w.metadata.Store(&meta.ObjectMeta{Name: w.name()})
	resources := emptyResources()
	w.allocatable.Store(&resources)
	group := workerGroup{nodes: []*worker{w}}
	pod := sample()
	pod.Spec.Containers = []v1.Container{{Name: "main"}, {Name: "side"}}
	uid := string(pod.UID)
	live := members{"main": {Id: "active", State: cri.ContainerState_CONTAINER_RUNNING}, "side": {Id: "exited", State: cri.ContainerState_CONTAINER_EXITED}}
	views := []nodeView{{pods: map[string]*v1.Pod{uid: pod}, live: map[string]members{uid: live}}}
	for _, state := range []string{"exited", "missing", "restarted", "pending"} {
		switch state {
		case "missing":
			delete(live, "side")
		case "restarted":
			live["side"] = &cri.Container{Id: "new", State: cri.ContainerState_CONTAINER_RUNNING}
		case "pending":
			clear(live)
		}
		inventory := group.metricsInventory(views)
		if len(inventory.Nodes) != 1 {
			t.Fatal("missing node")
		}
		if state == "pending" {
			if len(inventory.Pods) != 0 {
				t.Fatal("reported a Pod with no running members")
			}
			continue
		}
		if len(inventory.Pods) != 1 || len(inventory.Pods[0].Containers) != 2 {
			t.Fatalf("missing partial inventory for %s", state)
		}
		c := inventory.Pods[0].Containers
		expected := ""
		if state == "restarted" {
			expected = "new"
		}
		if c[0].ID != "active" || c[1].ID != expected {
			t.Fatalf("invalid sample IDs for %s", state)
		}
	}
}
