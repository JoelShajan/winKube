package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	ktest "k8s.io/client-go/testing"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type measuredProvider struct {
	testProvider
	capacity contract.Capacity
	err      error
}

func (m *measuredProvider) Capabilities() contract.Features {
	return contract.Features{NodeCapacity: true}
}
func (m *measuredProvider) Capacity(context.Context) (contract.Capacity, error) {
	return m.capacity, m.err
}
func (m *measuredProvider) Status(context.Context, *cri.StatusRequest) (*cri.StatusResponse, error) {
	return &cri.StatusResponse{Status: &cri.RuntimeStatus{Conditions: []*cri.RuntimeCondition{{Type: "RuntimeReady", Status: true}}}}, nil
}

func TestCapacityHeartbeat(t *testing.T) {
	provider := &measuredProvider{capacity: contract.Capacity{CPUMillis: 2500, MemoryBytes: 3 << 30, MaxPods: 8}}
	backend, err := contract.Local(provider, provider, provider)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	node := &v1.Node{ObjectMeta: meta.ObjectMeta{Name: nodeName, Labels: map[string]string{"winkube.local/worker": "http", "lab": "a"}}, Spec: v1.NodeSpec{Unschedulable: true, Taints: []v1.Taint{{Key: "reserved", Effect: v1.TaintEffectNoSchedule}}}}
	client := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	client.AddReactor("get", "nodes", func(a ktest.Action) (bool, runtime.Object, error) { return true, node.DeepCopy(), nil })
	client.AddReactor("update", "nodes", func(a ktest.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "status" {
			t.Fatal("changed Node spec")
		}
		node = a.(ktest.UpdateAction).GetObject().(*v1.Node)
		return true, node, nil
	})
	w := worker{client: client, backend: backend, budget: nodeBudget{cpu: 750, memory: 512, pods: 12}}
	beat := func() {
		t.Helper()
		if err := w.heartbeat(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !node.Spec.Unschedulable || len(node.Spec.Taints) != 1 || node.Labels["lab"] != "a" {
			t.Fatal("lost user scheduling state")
		}
	}
	beat()
	assertResources(t, node.Status.Capacity, 2500, 3<<30, 8)
	assertResources(t, node.Status.Allocatable, 750, 512<<20, 8)
	first := node.Status.Conditions[0].LastTransitionTime
	provider.capacity.CPUMillis = 500
	beat()
	assertResources(t, node.Status.Allocatable, 500, 512<<20, 8)
	if !node.Status.Conditions[0].LastTransitionTime.Equal(&first) {
		t.Fatal("changed transition on successful refresh")
	}
	provider.err = errors.New("unavailable")
	beat()
	if w.allocatable.Load() != nil || node.Status.Conditions[0].Status != v1.ConditionFalse {
		t.Fatal("capacity unavailable but node ready")
	}
	assertResources(t, node.Status.Allocatable, 0, 0, 0)
	provider.err = nil
	beat()
	if w.allocatable.Load() == nil || node.Status.Conditions[0].Status != v1.ConditionTrue {
		t.Fatal("failed to recover")
	}
}

func assertResources(t *testing.T, r v1.ResourceList, cpu, mem, pods int64) {
	t.Helper()
	count := r[v1.ResourcePods]
	if r.Cpu().MilliValue() != cpu || r.Memory().Value() != mem || count.Value() != pods {
		t.Fatalf("got %v, expected %dm %d bytes %d pods", r, cpu, mem, pods)
	}
}

func TestInvalidCapacity(t *testing.T) {
	for _, c := range []contract.Capacity{{CPUMillis: 0, MemoryBytes: 1, MaxPods: 1}, {CPUMillis: 1, MemoryBytes: -1, MaxPods: 1}, {CPUMillis: 1, MemoryBytes: 1, MaxPods: 0}} {
		if _, _, err := (nodeBudget{}).apply(c); err == nil {
			t.Fatal("invalid capacity accepted")
		}
	}
	c := contract.Capacity{CPUMillis: 1000, MemoryBytes: 1 << 30, MaxPods: 10}
	_, a, err := (nodeBudget{}).apply(c)
	if err != nil {
		t.Fatal(err)
	}
	assertResources(t, a, 1000, 1<<30, 10)
}

func testWork(uid string, cpu, mem int64) *v1.Pod {
	p := sample()
	p.UID = types.UID(uid)
	p.Spec.Containers[0].Resources.Requests = v1.ResourceList{
		v1.ResourceCPU:    *resource.NewMilliQuantity(cpu, resource.DecimalSI),
		v1.ResourceMemory: *resource.NewQuantity(mem, resource.BinarySI),
	}
	return p
}

func TestEffectiveRequestsAndLimits(t *testing.T) {
	p := testWork("a", 125, 64<<20)
	p.Spec.Containers = append(p.Spec.Containers, testWork("b", 250, 64<<20).Spec.Containers[0])
	p.Spec.InitContainers = []v1.Container{testWork("c", 500, 32<<20).Spec.Containers[0], testWork("d", 10, 40<<20).Spec.Containers[0]}
	p.Spec.Containers[0].Resources.Limits = v1.ResourceList{v1.ResourceCPU: resource.MustParse("2")}
	p.Spec.Overhead = v1.ResourceList{v1.ResourceCPU: resource.MustParse("25m")}
	completed := testWork("e", 1000, 256<<20)
	completed.Status.Phase = v1.PodSucceeded
	failed := completed.DeepCopy()
	failed.Status.Phase = v1.PodFailed
	unbound := testWork("u", 2000, 1<<30)
	unbound.Spec.NodeName = ""
	other := unbound.DeepCopy()
	other.Spec.NodeName = "another"
	n := &v1.Node{ObjectMeta: meta.ObjectMeta{Name: nodeName}, Status: v1.NodeStatus{Capacity: quantities(2000, 1<<30, 10), Allocatable: quantities(1000, 256<<20, 4)}}
	result := summarize(n, []v1.Pod{*p, *completed, *failed, *unbound, *other})
	assertResources(t, result.Requested, 525, 128<<20, 1)
	assertResources(t, result.Remaining, 475, 128<<20, 3)
	assertResources(t, n.Status.Allocatable, 1000, 256<<20, 4)
	if result.Limits.Cpu().MilliValue() != 2025 {
		t.Fatal(result.Limits)
	}
	var out bytes.Buffer
	if err := result.print(&out, false); err != nil || !strings.Contains(out.String(), "475m") {
		t.Fatal(out.String(), err)
	}
}

func TestBoundPodAdmission(t *testing.T) {
	w := worker{slots: map[string]*podSlot{"z": {admitted: true}}}
	pods := map[string]*v1.Pod{
		"z": testWork("z", 400, 80), "a": testWork("a", 600, 20),
		"b": testWork("b", 1, 0), "c": testWork("c", 0, 1), "d": testWork("d", 0, 0),
	}
	for range 20 {
		bad := w.admission(pods, nil, quantities(1000, 100, 2))
		if len(bad) != 3 || bad["b"] != v1.ResourceCPU || bad["c"] != v1.ResourceMemory || bad["d"] != v1.ResourcePods {
			t.Fatal(bad)
		}
	}
	pods["z"].Status.Phase = v1.PodSucceeded
	bad := w.admission(pods, map[string]members{"b": {"app": {}}}, quantities(1, 100, 3))
	if bad["a"] != v1.ResourceCPU || bad["b"] != "" {
		t.Fatal("failed to preserve live container", bad)
	}
}

func TestRuntimeCPUWeightsAndBounds(t *testing.T) {
	for _, tc := range []struct{ milli, shares int64 }{{0, 2}, {1, 2}, {250, 256}, {300000, 262144}} {
		p := testWork("app", tc.milli, 0)
		cfg, err := containerConfig(p, p.Spec.Containers[0], 0, nil)
		if err != nil || cfg.Linux.Resources.CpuShares != tc.shares {
			t.Fatal(tc, err)
		}
	}
	p := sample()
	p.Spec.Containers[0].Resources.Limits = v1.ResourceList{v1.ResourceCPU: resource.MustParse("1000000000000000")}
	if validate(p, contract.Features{Resources: true}) == nil {
		t.Fatal("overflowing CPU limit accepted")
	}
	p = sample()
	p.Spec.Resources = &v1.ResourceRequirements{Limits: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")}}
	if validate(p, contract.Features{Resources: true}) == nil {
		t.Fatal("unsupported Pod resource limits accepted")
	}
}

func TestMissingCapacityProvider(t *testing.T) {
	engine := &measuredProvider{}
	b, err := contract.Local(engine, engine, &testProvider{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	w := worker{backend: b}
	if _, _, err := w.nodeResources(t.Context()); err == nil {
		t.Fatal("invented capacity for provider")
	}
}
