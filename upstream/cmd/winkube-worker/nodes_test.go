package main

import (
	"context"
	"errors"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	ktest "k8s.io/client-go/testing"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestNodeShares(t *testing.T) {
	raw := contract.Capacity{CPUMillis: 3751, MemoryBytes: 123456789, MaxPods: 110}
	for count := 1; count <= 8; count++ {
		sum := contract.Capacity{}
		for index := range count {
			c := share(raw, nodeID(index), count)
			sum.CPUMillis += c.CPUMillis
			sum.MemoryBytes += c.MemoryBytes
			sum.MaxPods += c.MaxPods
			if c.MaxPods > raw.MaxPods/int64(count)+1 {
				t.Fatal("uneven split")
			}
			_, available, err := (nodeBudget{cpu: 200, memory: 10, pods: 3}).apply(c)
			if err != nil {
				t.Fatal(err)
			}
			assertResources(t, available, 200, 10<<20, 3)
		}
		if sum != raw {
			t.Fatal("capacity changed", sum, raw)
		}
	}
}

func TestClaimTable(t *testing.T) {
	makePod := func(uid, ns, node string, claims ...string) *v1.Pod {
		p := sample()
		p.UID, p.Namespace, p.Spec.NodeName = types.UID(uid), ns, node
		for _, c := range claims {
			p.Spec.Volumes = append(p.Spec.Volumes, v1.Volume{VolumeSource: v1.VolumeSource{PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: c}}})
		}
		return p
	}
	table := claimTable{}
	a := makePod("1", "lab", "one", "shared")
	b := makePod("2", "lab", "one", "shared")
	c := makePod("3", "lab", "two", "fresh", "shared")
	if !table.reserve(a) || !table.reserve(a) || !table.reserve(b) || table.reserve(c) {
		t.Fatal("invalid ReadWriteOnce ownership")
	}
	if !table.reserve(makePod("4", "another", "two", "shared")) {
		t.Fatal("namespace collision")
	}
	if !table.reserve(makePod("5", "lab", "one", "fresh")) {
		t.Fatal("failed reservation held a partial set")
	}
	delete(table, "5")
	delete(table, "1")
	if table.reserve(c) {
		t.Fatal("second holder ignored")
	}
	delete(table, "2")
	if !table.reserve(c) {
		t.Fatal("released claim blocked")
	}
}

type groupProvider struct {
	testProvider
	criCalls int
	label    string
}

func (p *groupProvider) ListContainers(context.Context, *cri.ListContainersRequest) (*cri.ListContainersResponse, error) {
	p.criCalls++
	return &cri.ListContainersResponse{Containers: []*cri.Container{{Id: "runtime-b", PodSandboxId: "box-b", Metadata: &cri.ContainerMetadata{Name: "app"}, Labels: map[string]string{contract.PodUID: "b", contract.Node: p.label, contract.Cluster: "test"}}}}, nil
}
func (p *groupProvider) ListPodSandbox(context.Context, *cri.ListPodSandboxRequest) (*cri.ListPodSandboxResponse, error) {
	return &cri.ListPodSandboxResponse{Items: []*cri.PodSandbox{{Id: "box-b", Labels: map[string]string{contract.PodUID: "b", contract.Cluster: "test"}}}}, nil
}

func TestGroupRequiresCompleteInventory(t *testing.T) {
	engine := &groupProvider{label: nodeID(1).name()}
	backend, err := contract.Local(engine, engine, engine)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	group := workerGroup{}
	fail := false
	for index, uid := range []string{"a", "b"} {
		id := nodeID(index)
		client := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
		client.AddReactor("list", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
			if a.(ktest.ListAction).GetListRestrictions().Fields.String() != "spec.nodeName="+id.name() {
				t.Fatal("wrong node selector")
			}
			if fail && index == 1 {
				return true, nil, errors.New("list failed")
			}
			p := sample()
			p.Spec.NodeName = id.name()
			p.UID = types.UID(uid)
			return true, &v1.PodList{Items: []v1.Pod{*p}}, nil
		})
		group.nodes = append(group.nodes, &worker{id: id, owner: "test", client: client, backend: backend})
	}
	views, all, err := group.observe(t.Context())
	if err != nil || len(all) != 2 || len(views[0].live) != 0 || views[1].live["b"]["app"].Id != "runtime-b" {
		t.Fatal("inventory misrouted", err)
	}
	fail = true
	if _, _, err = group.observe(t.Context()); err == nil || engine.criCalls != 1 {
		t.Fatal("partial API read reached runtime")
	}
	fail = false
	engine.label = nodeName
	if _, _, err = group.observe(t.Context()); err == nil {
		t.Fatal("foreign runtime ownership accepted")
	}
}

func TestMaintenanceClosesAdmission(t *testing.T) {
	id := nodeID(1)
	n := &v1.Node{ObjectMeta: meta.ObjectMeta{Name: id.name(), Labels: map[string]string{"winkube.local/worker": "http"}}}
	client := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	client.AddReactor("get", "nodes", func(a ktest.Action) (bool, runtime.Object, error) { return true, n.DeepCopy(), nil })
	client.AddReactor("update", "nodes", func(a ktest.Action) (bool, runtime.Object, error) {
		n = a.(ktest.UpdateAction).GetObject().(*v1.Node)
		return true, n, nil
	})
	w := worker{id: id, client: client}
	cap := quantities(1000, 1024, 2)
	if err := w.publish(t.Context(), cap, cap, nil, true); err != nil {
		t.Fatal(err)
	}
	if w.allocatable.Load() != nil || n.Status.Conditions[0].Reason != "Maintenance" {
		t.Fatal("stopped node admitted a Pod")
	}
	assertResources(t, n.Status.Allocatable, 0, 0, 0)
	if err := w.publish(t.Context(), cap, cap, nil, false); err != nil {
		t.Fatal(err)
	}
	if w.allocatable.Load() == nil || n.Status.Conditions[0].Status != v1.ConditionTrue {
		t.Fatal("node did not recover")
	}
	assertResources(t, n.Status.Allocatable, 1000, 1024, 2)
}
