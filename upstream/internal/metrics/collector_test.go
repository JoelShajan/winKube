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
	at           int64
	memoryOffset time.Duration
	missing      string
}

func (r *fakeRuntime) ContainerStats(_ context.Context, req *cri.ContainerStatsRequest, _ ...grpc.CallOption) (*cri.ContainerStatsResponse, error) {
	id := req.ContainerId
	if r.missing == id {
		return nil, errors.New("unavailable")
	}
	return &cri.ContainerStatsResponse{Stats: &cri.ContainerStats{
		Attributes: &cri.ContainerAttributes{Id: id},
		Cpu:        &cri.CpuUsage{Timestamp: r.at, UsageCoreNanoSeconds: &cri.UInt64Value{Value: uint64(r.at / 4)}},
		Memory:     &cri.MemoryUsage{Timestamp: r.at + int64(r.memoryOffset), WorkingSetBytes: &cri.UInt64Value{Value: 8 << 20}},
	}}, nil
}
func fixture() Inventory {
	return Inventory{Nodes: []meta.ObjectMeta{{Name: "first"}, {Name: "second"}}, Pods: []Pod{
		{Metadata: meta.ObjectMeta{Name: "web", Namespace: "a", Labels: map[string]string{"app": "web"}}, Node: "first", Containers: []Container{{Name: "main", ID: "id1"}, {Name: "side", ID: "id2"}}},
		{Metadata: meta.ObjectMeta{Name: "web", Namespace: "b", Labels: map[string]string{"app": "other"}}, Node: "second", Containers: []Container{{Name: "other", ID: "id3"}}},
	}}
}

func newFixture() (*Collector, *fakeRuntime) {
	r := &fakeRuntime{at: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).UnixNano()}
	c := New(r)
	c.now = func() time.Time { return time.Unix(0, r.at) }
	c.Replace(fixture())
	return c, r
}

func TestCollection(t *testing.T) {
	c, runtime := newFixture()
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
	c.sampled = c.now().Add(-2 * expiry)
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
	a := counter{stamp: 100, memoryStamp: 100, cpu: 40}
	for _, b := range []counter{{stamp: 101, cpu: 30}, {stamp: 100, cpu: 41}, {stamp: 99, cpu: 40}, {stamp: 100 + int64(expiry) + 1, cpu: 50}} {
		b.memoryStamp = 101
		if _, ok := delta(a, b); ok {
			t.Fatal("invalid counter pair accepted")
		}
	}
	u, ok := delta(a, counter{stamp: 110, memoryStamp: 110, cpu: 60, memory: 11})
	q := quantities(u)
	if !ok || q.Cpu().MilliValue() != 2000 || q.Memory().Value() != 11 {
		t.Fatal("multi-core conversion")
	}
}

func TestProviderTimestamps(t *testing.T) {
	for _, tc := range []struct {
		name              string
		cpuAge, memoryAge time.Duration
	}{
		{"old counter pair", time.Minute, time.Minute},
		{"old CPU", expiry + time.Second, expiry - time.Second},
		{"old memory", expiry - time.Second, expiry + time.Second},
		{"future CPU", -2 * futureSkew, 0},
		{"future memory", 0, -2 * futureSkew},
		{"inconsistent clocks", 0, interval + time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, r := newFixture()
			r.memoryOffset = tc.cpuAge - tc.memoryAge
			c.now = func() time.Time { return time.Unix(0, r.at).Add(tc.cpuAge) }
			c.Replace(fixture())
			c.collect(t.Context())
			r.at += int64(interval)
			c.collect(t.Context())
			if s := c.snapshot(); len(s.pods) != 0 || len(s.nodes) != 0 {
				t.Fatal("invalid provider readings published")
			}
			if len(c.previous) != 0 {
				t.Fatal("invalid counter retained")
			}
		})
	}
}

func TestFrozenMemoryAndSourceExpiry(t *testing.T) {
	c, r := newFixture()
	c.collect(t.Context())
	r.at += int64(interval)
	r.memoryOffset = -interval
	c.collect(t.Context())
	if s := c.snapshot(); len(s.pods) != 0 || len(s.nodes) != 0 {
		t.Fatal("frozen memory published")
	}
	r.at += int64(interval)
	c.collect(t.Context())
	s := c.snapshot()
	want := r.at - int64(interval)
	if len(s.pods) != 2 || len(s.nodes) != 2 || s.pods[0].Timestamp.UnixNano() != want || s.nodes[0].Timestamp.UnixNano() != want {
		t.Fatal("source timestamp lost")
	}
	// The inventory remains current and collection finished less than expiry
	// ago, but the memory readings have since become too old.
	r.at += int64(expiry - interval + time.Millisecond)
	c.Replace(fixture())
	if s := c.snapshot(); len(s.pods) != 0 || len(s.nodes) != 0 {
		t.Fatal("expired provider readings published")
	}
}

func TestUnavailableMemberWithholdsNodeTotal(t *testing.T) {
	c, r := newFixture()
	c.collect(t.Context())
	r.at += int64(interval)
	c.collect(t.Context())
	v := fixture()
	v.Pods[0].Containers[1].ID = ""
	c.Replace(v)
	if s := c.snapshot(); len(s.pods) != 1 || len(s.nodes) != 1 || s.nodes[0].Name != "second" {
		t.Fatal("partial Pod contributed a zero node total")
	}
}
