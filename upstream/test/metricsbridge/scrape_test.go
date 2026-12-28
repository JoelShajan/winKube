package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestScrapeAuthorization(t *testing.T) {
	h := authenticated("fixture", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	for value, want := range map[string]int{"": 401, "fixture": 401, "Bearer other": 401, "Bearer fixture": 200} {
		req := httptest.NewRequest("GET", "/metrics/resource", nil)
		req.Header.Set("Authorization", value)
		reply := httptest.NewRecorder()
		h.ServeHTTP(reply, req)
		if reply.Code != want {
			t.Fatal(reply.Code, want)
		}
	}
}

func TestInstanceIdentity(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: meta.ObjectMeta{UID: "current"}, Spec: v1.PodSpec{NodeName: "local"}}
	status := v1.ContainerStatus{Name: "app", ContainerID: "docker://active", State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}}
	c := &cri.Container{Id: "active", State: cri.ContainerState_CONTAINER_RUNNING, Metadata: &cri.ContainerMetadata{Name: "app"},
		Labels: map[string]string{contract.PodUID: "current", contract.Cluster: "lab", contract.Node: "local"}}
	if !matches(c, "lab", pod, status) {
		t.Fatal("valid instance rejected")
	}
	for _, k := range []string{contract.PodUID, contract.Cluster, contract.Node} {
		original := c.Labels[k]
		c.Labels[k] = "other"
		if matches(c, "lab", pod, status) {
			t.Fatal("accepted incorrect", k)
		}
		c.Labels[k] = original
	}
	status.ContainerID = "docker://replaced"
	if matches(c, "lab", pod, status) {
		t.Fatal("replaced attempt")
	}
}

func TestCounterSource(t *testing.T) {
	now := time.Unix(100, 0)
	s := &cri.ContainerStats{Attributes: &cri.ContainerAttributes{Id: "a"},
		Cpu:    &cri.CpuUsage{Timestamp: now.UnixNano(), UsageCoreNanoSeconds: &cri.UInt64Value{Value: 1250000000}},
		Memory: &cri.MemoryUsage{Timestamp: now.Add(-time.Second).UnixNano(), WorkingSetBytes: &cri.UInt64Value{Value: 512}}}
	v, err := reading(s, "a", now)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	v.write(&out, "node", "")
	if out.String() != "node_cpu_usage_seconds_total 1.250000000 99000\nnode_memory_working_set_bytes 512 99000\n" {
		t.Fatal(out.String())
	}
	if _, err = reading(s, "other", now); err == nil {
		t.Fatal("wrong ID")
	}
	if _, err = reading(nil, "a", now); err == nil {
		t.Fatal("missing stats")
	}
	for _, seconds := range []int{-16, -6, 2} {
		s.Memory.Timestamp = now.Add(time.Duration(seconds) * time.Second).UnixNano()
		if _, err = reading(s, "a", now); err == nil {
			t.Fatal("invalid memory time", seconds)
		}
	}
	s.Cpu.Timestamp = now.Add(-16 * time.Second).UnixNano()
	s.Memory.Timestamp = s.Cpu.Timestamp
	if _, err = reading(s, "a", now); err == nil {
		t.Fatal("stale pair")
	}
}
