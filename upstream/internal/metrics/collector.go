// Package metrics serves local workload usage through the Kubernetes
// resource metrics API. It has no dependency on the container engine.
package metrics

import (
	"context"
	"math"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	api "k8s.io/metrics/pkg/apis/metrics"
)

const (
	interval = 5 * time.Second
	expiry   = 3 * interval
)

// Container associates a Pod member name with a single runtime attempt.
type Container struct{ Name, ID string }

// Pod identifies the running application containers to sample together.
type Pod struct {
	Metadata   meta.ObjectMeta
	Node       string
	Containers []Container
}

// Inventory is a snapshot of assigned Pods and their local Nodes.
type Inventory struct {
	Nodes []meta.ObjectMeta
	Pods  []Pod
}

type counter struct {
	stamp       int64
	cpu, memory uint64
}
type usage struct {
	cpu, memory int64
	window      time.Duration
}

// Collector samples runtime counters and serves recent, complete measurements.
// It tracks CPU deltas by runtime ID so a restart starts a new series.
type Collector struct {
	client    cri.RuntimeServiceClient
	mu        sync.RWMutex
	inventory Inventory
	observed  time.Time
	samples   map[string]usage
	sampled   time.Time
	previous  map[string]counter // owned by the single sampling goroutine
}

// New creates a collector. Call Replace to supply the initial inventory.
func New(client cri.RuntimeServiceClient) *Collector { return &Collector{client: client} }

// Replace takes ownership of an immutable, validated inventory. Never
// use a Pod name as a key for counters across restarts.
func (c *Collector) Replace(inventory Inventory) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inventory = inventory
	c.observed = time.Now()
}

// Run samples the current inventory until the context is canceled.
func (c *Collector) Run(ctx context.Context) {
	timer := time.NewTicker(interval)
	defer timer.Stop()
	for {
		c.collect(ctx)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

func (c *Collector) read(ctx context.Context, id string) (counter, bool) {
	response, err := c.client.ContainerStats(ctx, &cri.ContainerStatsRequest{ContainerId: id})
	s := response.GetStats()
	if err != nil || s.GetAttributes().GetId() != id || s.GetCpu().GetUsageCoreNanoSeconds() == nil || s.GetMemory().GetWorkingSetBytes() == nil {
		return counter{}, false
	}
	if s.Cpu.Timestamp <= 0 || s.Memory.Timestamp <= 0 || s.Memory.WorkingSetBytes.Value > math.MaxInt64 {
		return counter{}, false
	}
	return counter{s.Cpu.Timestamp, s.Cpu.UsageCoreNanoSeconds.Value, s.Memory.WorkingSetBytes.Value}, true
}

func delta(old, now counter) (usage, bool) {
	elapsed := time.Duration(now.stamp - old.stamp)
	if old.stamp <= 0 || elapsed <= 0 || elapsed > expiry || now.cpu < old.cpu {
		return usage{}, false
	}
	nano := float64(now.cpu-old.cpu) * float64(time.Second) / float64(elapsed)
	if nano >= math.MaxInt64 {
		return usage{}, false
	}
	return usage{int64(nano), int64(now.memory), elapsed}, true
}

func (c *Collector) collect(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	c.mu.RLock()
	inventory := c.inventory
	c.mu.RUnlock()
	ids := make(map[string]struct{})
	for _, pod := range inventory.Pods {
		for _, item := range pod.Containers {
			if item.ID != "" {
				ids[item.ID] = struct{}{}
			}
		}
	}
	jobs := make(chan string, len(ids))
	for id := range ids {
		jobs <- id
	}
	close(jobs)
	var wg sync.WaitGroup
	var mu sync.Mutex
	current := map[string]counter{}
	values := map[string]usage{}
	// Bound concurrent engine requests independently of the node count.
	for range min(8, len(ids)) {
		wg.Go(func() {
			for id := range jobs {
				if ctx.Err() != nil {
					return
				}
				point, ok := c.read(ctx, id)
				if !ok {
					continue
				}
				u, valid := delta(c.previous[id], point)
				mu.Lock()
				current[id] = point
				if valid {
					values[id] = u
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	c.previous = current
	c.mu.Lock()
	c.samples = values
	c.sampled = time.Now()
	c.mu.Unlock()
}

func quantities(u usage) v1.ResourceList {
	return v1.ResourceList{
		v1.ResourceCPU:    *resource.NewScaledQuantity(u.cpu, resource.Nano),
		v1.ResourceMemory: *resource.NewQuantity(u.memory, resource.BinarySI),
	}
}

type snapshot struct {
	pods  []api.PodMetrics
	nodes []api.NodeMetrics
}

// Never present missing readings as zero to the autoscaler. Node values
// total the assigned workloads, excluding shared control-plane overhead.
func (c *Collector) snapshot() snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if time.Since(c.observed) > expiry || time.Since(c.sampled) > expiry {
		return snapshot{}
	}
	stamp := meta.NewTime(c.sampled.UTC())
	totals := map[string]usage{}
	incomplete := map[string]bool{}
	var result snapshot
	for _, pod := range c.inventory.Pods {
		m := api.PodMetrics{ObjectMeta: pod.Metadata, Timestamp: stamp}
		total := totals[pod.Node]
		for _, item := range pod.Containers {
			u, ok := c.samples[item.ID]
			if !ok {
				incomplete[pod.Node] = true
				break
			}
			if total.cpu > math.MaxInt64-u.cpu || total.memory > math.MaxInt64-u.memory {
				incomplete[pod.Node] = true
				break
			}
			total.cpu += u.cpu
			total.memory += u.memory
			m.Window.Duration = max(m.Window.Duration, u.window)
			m.Containers = append(m.Containers, api.ContainerMetrics{Name: item.Name, Usage: quantities(u)})
		}
		if len(m.Containers) == 0 || len(m.Containers) != len(pod.Containers) {
			continue
		}
		total.window = max(total.window, m.Window.Duration)
		totals[pod.Node] = total
		result.pods = append(result.pods, m)
	}
	for _, n := range c.inventory.Nodes {
		if incomplete[n.Name] {
			continue
		}
		u := totals[n.Name]
		if u.window == 0 {
			u.window = interval
		}
		result.nodes = append(result.nodes, api.NodeMetrics{ObjectMeta: n, Timestamp: stamp, Window: meta.Duration{Duration: u.window}, Usage: quantities(u)})
	}
	return result
}
