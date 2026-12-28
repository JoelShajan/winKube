package metrics

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type fakeRuntime struct {
	cri.RuntimeServiceClient
	at      int64
	missing string
}

func (r *fakeRuntime) ContainerStats(_ context.Context, req *cri.ContainerStatsRequest, _ ...grpc.CallOption) (*cri.ContainerStatsResponse, error) {
	id := req.ContainerId
	if r.missing == id {
		return nil, errors.New("unavailable")
	}
	return &cri.ContainerStatsResponse{Stats: &cri.ContainerStats{
		Attributes: &cri.ContainerAttributes{Id: id},
		Cpu:        &cri.CpuUsage{Timestamp: r.at, UsageCoreNanoSeconds: &cri.UInt64Value{Value: uint64(r.at / 4)}},
		Memory:     &cri.MemoryUsage{Timestamp: r.at, WorkingSetBytes: &cri.UInt64Value{Value: 8 << 20}},
	}}, nil
}
func fixture() Inventory {
	return Inventory{Nodes: []meta.ObjectMeta{{Name: "first"}, {Name: "second"}}, Pods: []Pod{
		{Metadata: meta.ObjectMeta{Name: "web", Namespace: "a", Labels: map[string]string{"app": "web"}}, Node: "first", Containers: []Container{{Name: "main", ID: "id1"}, {Name: "side", ID: "id2"}}},
		{Metadata: meta.ObjectMeta{Name: "web", Namespace: "b", Labels: map[string]string{"app": "other"}}, Node: "second", Containers: []Container{{Name: "other", ID: "id3"}}},
	}}
}

func TestCollection(t *testing.T) {
	runtime := &fakeRuntime{at: int64(time.Second)}
	c := New(runtime)
	c.Replace(fixture())
	c.collect(t.Context())
	if len(c.snapshot().pods) != 0 {
		t.Fatal("invented CPU before the second reading")
	}
	runtime.at += int64(interval)
	c.collect(t.Context())
	s := c.snapshot()
	if len(s.pods) != 2 || len(s.nodes) != 2 {
		t.Fatal("missing data")
	}
	if s.nodes[0].Usage.Cpu().MilliValue() != 500 || s.nodes[0].Usage.Memory().Value() != 16<<20 || s.nodes[1].Usage.Cpu().MilliValue() != 250 {
		t.Fatal("incorrect node totals")
	}
	if s.pods[0].Window.Duration != interval || len(s.pods[0].Containers) != 2 {
		t.Fatal("wrong sample window or member count")
	}
	runtime.missing = "id2"
	runtime.at += int64(interval)
	c.collect(t.Context())
	s = c.snapshot()
	if len(s.pods) != 1 || s.pods[0].Namespace != "b" || len(s.nodes) != 1 || s.nodes[0].Name != "second" {
		t.Fatal("partial data published")
	}
	fresh := fixture()
	fresh.Pods[1].Containers[0].ID = "replacement"
	c.Replace(fresh)
	if len(c.snapshot().pods) != 0 {
		t.Fatal("replacement inherited prior readings")
	}
	c.Replace(fixture())
	c.sampled = time.Now().Add(-2 * expiry)
	if len(c.snapshot().nodes) != 0 {
		t.Fatal("stale data published")
	}
	c.Replace(Inventory{})
	c.collect(t.Context())
	if len(c.previous) != 0 || len(c.samples) != 0 {
		t.Fatal("deleted counters retained")
	}
}

func TestCounterReset(t *testing.T) {
	a := counter{stamp: 100, cpu: 40}
	for _, b := range []counter{{stamp: 101, cpu: 30}, {stamp: 100, cpu: 41}, {stamp: 99, cpu: 40}, {stamp: 100 + int64(expiry) + 1, cpu: 50}} {
		if _, ok := delta(a, b); ok {
			t.Fatal("invalid counter pair accepted")
		}
	}
	u, ok := delta(a, counter{stamp: 110, cpu: 60, memory: 11})
	q := quantities(u)
	if !ok || q.Cpu().MilliValue() != 2000 || q.Memory().Value() != 11 {
		t.Fatal("multi-core conversion")
	}
}
