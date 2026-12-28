package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	"google.golang.org/grpc"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	ktest "k8s.io/client-go/testing"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Only expose the requests used by these tests. An unexpected mutation is
// a test failure rather than a successful call to an empty implementation.
type snapshotRuntime struct {
	cri.RuntimeServiceClient
	state            *cri.ContainerStatus
	statusErr        error
	instances        []*cri.Container
	boxes            []*cri.PodSandbox
	removed, stopped string
}

func (r *snapshotRuntime) ContainerStatus(context.Context, *cri.ContainerStatusRequest, ...grpc.CallOption) (*cri.ContainerStatusResponse, error) {
	return &cri.ContainerStatusResponse{Status: r.state}, r.statusErr
}
func (r *snapshotRuntime) ListContainers(context.Context, *cri.ListContainersRequest, ...grpc.CallOption) (*cri.ListContainersResponse, error) {
	return &cri.ListContainersResponse{Containers: r.instances}, nil
}
func (r *snapshotRuntime) ListPodSandbox(context.Context, *cri.ListPodSandboxRequest, ...grpc.CallOption) (*cri.ListPodSandboxResponse, error) {
	return &cri.ListPodSandboxResponse{Items: r.boxes}, nil
}
func (r *snapshotRuntime) StopPodSandbox(_ context.Context, req *cri.StopPodSandboxRequest, _ ...grpc.CallOption) (*cri.StopPodSandboxResponse, error) {
	r.stopped = req.PodSandboxId
	return &cri.StopPodSandboxResponse{}, nil
}
func (r *snapshotRuntime) RemovePodSandbox(_ context.Context, req *cri.RemovePodSandboxRequest, _ ...grpc.CallOption) (*cri.RemovePodSandboxResponse, error) {
	r.removed = req.PodSandboxId
	return &cri.RemovePodSandboxResponse{}, nil
}

func TestAttemptNeedsConfirmedExit(t *testing.T) {
	exited, running := cri.ContainerState_CONTAINER_EXITED, cri.ContainerState_CONTAINER_RUNNING
	p := sample()
	for _, tc := range []struct {
		name      string
		inventory cri.ContainerState
		status    *cri.ContainerStatus
		err       error
		success   bool
	}{
		{"confirmed", exited, &cri.ContainerStatus{Id: "i", State: exited}, nil, true},
		{"unknown", cri.ContainerState_CONTAINER_UNKNOWN, &cri.ContainerStatus{Id: "i", State: exited}, nil, false},
		{"missing", exited, nil, nil, false},
		{"different instance", exited, &cri.ContainerStatus{Id: "foreign", State: exited}, nil, false},
		{"inconsistent", exited, &cri.ContainerStatus{Id: "i", State: running}, nil, false},
		{"missing state", exited, &cri.ContainerStatus{Id: "i"}, nil, false},
		{"unavailable", exited, nil, context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &snapshotRuntime{state: tc.status, statusErr: tc.err}
			w := worker{engine: "example", backend: &contract.Provider{Runtime: r}}
			i := &cri.Container{Id: "i", State: tc.inventory, Metadata: &cri.ContainerMetadata{Name: "app"}}
			prev := v1.ContainerStatus{Name: "app", Ready: true}
			got, err := w.syncContainer(t.Context(), p, p.Spec.Containers[0], &slot{}, i, prev, v1.RestartPolicyNever)
			if err != nil || got.Ready || tc.success != (got.State.Terminated != nil) || (!tc.success && (got.State.Waiting == nil || got.State.Waiting.Reason != "ContainerStatusUnknown")) {
				t.Fatal(got, err)
			}
		})
	}
}

func TestSandboxRefresh(t *testing.T) {
	r := &snapshotRuntime{}
	w := worker{backend: &contract.Provider{Runtime: r}}
	s := &podSlot{box: sandboxRef{id: "old"}, members: map[string]*slot{"app": {failures: 4}}}
	ready := &cri.PodSandbox{Id: "replacement", State: cri.PodSandboxState_SANDBOX_READY}
	s.box.mu.Lock()
	ok, err := w.refreshSandbox(t.Context(), s, nil, nil)
	s.box.mu.Unlock()
	if err != nil || ok || s.box.id != "old" {
		t.Fatal("in-flight sandbox overwritten")
	}
	pending := make(chan *failure, 1)
	s.members["app"].pending = pending
	if ok, err = w.refreshSandbox(t.Context(), s, ready, nil); err != nil || ok || s.box.id != "old" {
		t.Fatal("in-flight member overwritten")
	}
	pending <- nil
	if ok, err = w.refreshSandbox(t.Context(), s, ready, nil); err != nil || ok {
		t.Fatal("did not wait for a fresh inventory")
	}
	if ok, err = w.refreshSandbox(t.Context(), s, ready, nil); err != nil || !ok || s.box.id != "replacement" || len(s.members) > 0 || r.removed != "" {
		t.Fatal("replacement was not adopted")
	}
	if ok, err = w.refreshSandbox(t.Context(), s, nil, nil); err != nil || !ok || s.box.id != "" || r.removed != "" {
		t.Fatal("lost sandbox cached or removed")
	}
	ready.State = cri.PodSandboxState_SANDBOX_NOTREADY
	if ok, err = w.refreshSandbox(t.Context(), s, ready, nil); err != nil || ok || s.box.id != "" || r.removed != "replacement" || r.stopped != r.removed {
		t.Fatal("unready sandbox reused", err)
	}
}

func TestIncompleteInventoryBlocksCleanup(t *testing.T) {
	labels := map[string]string{contract.Cluster: "lab", contract.PodUID: "pod"}
	box := &cri.PodSandbox{Id: "box", Labels: labels}
	member := &cri.Container{Id: "inst", PodSandboxId: "box", Metadata: &cri.ContainerMetadata{Name: "app"}, Labels: labels}
	for _, tc := range []struct {
		name  string
		boxes []*cri.PodSandbox
		items []*cri.Container
	}{
		{"no sandbox", nil, []*cri.Container{member}},
		{"wrong sandbox", []*cri.PodSandbox{{Id: "another", Labels: labels}}, []*cri.Container{member}},
		{"duplicate sandbox", []*cri.PodSandbox{box, box}, nil},
		{"duplicate member", []*cri.PodSandbox{box}, []*cri.Container{member, member}},
		{"missing member UID", []*cri.PodSandbox{box}, []*cri.Container{{Id: "inst", Labels: map[string]string{contract.Cluster: "lab"}}}},
		{"nil member", []*cri.PodSandbox{box}, []*cri.Container{nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &snapshotRuntime{instances: tc.items, boxes: tc.boxes}
			w := worker{owner: "lab", backend: &contract.Provider{Runtime: r}}
			if w.cleanup(t.Context()) == nil || r.removed != "" || r.stopped != "" {
				t.Fatal("cleanup continued with an incomplete inventory")
			}
		})
	}
}

func TestPodReadinessGates(t *testing.T) {
	for _, status := range []v1.ConditionStatus{"", v1.ConditionFalse, v1.ConditionUnknown, v1.ConditionTrue} {
		p := sample()
		p.Spec.ReadinessGates = []v1.PodReadinessGate{{ConditionType: "lab.example/ready"}}
		if status != "" {
			p.Status.Conditions = []v1.PodCondition{{Type: "lab.example/ready", Status: status}}
		}
		api := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
		api.AddReactor("update", "pods", func(ktest.Action) (bool, runtime.Object, error) { return true, p, nil })
		w := worker{client: api}
		if err := w.report(t.Context(), p, p.Status, true, true, "ContainersReady", ""); err != nil {
			t.Fatal(err)
		}
		got := map[v1.PodConditionType]v1.ConditionStatus{}
		for _, c := range p.Status.Conditions {
			got[c.Type] = c.Status
		}
		if got["lab.example/ready"] != status || got[v1.ContainersReady] != v1.ConditionTrue || (got[v1.PodReady] == v1.ConditionTrue) != (status == v1.ConditionTrue) {
			t.Fatal(status, got)
		}
	}
}

func TestCurrentStreamIdentity(t *testing.T) {
	r := route{uid: "abc", id: "current", container: "app", previous: "test://old"}
	api := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	pod := sample()
	pod.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "app", ContainerID: "test://current", State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}, LastTerminationState: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ContainerID: r.previous}}}}
	var readErr error
	api.AddReactor("get", "pods", func(ktest.Action) (bool, runtime.Object, error) { return true, pod.DeepCopy(), readErr })
	api.AddReactor("list", "pods", func(ktest.Action) (bool, runtime.Object, error) { return true, nil, errors.New("missing inventory") })
	rt := &snapshotRuntime{state: &cri.ContainerStatus{Id: "current", State: cri.ContainerState_CONTAINER_RUNNING}}
	w := worker{client: api, engine: "test", routes: map[string]route{"lab/demo/app": r, "lab/demo/": r}, backend: &contract.Provider{Runtime: rt}}
	req := httptest.NewRequest("GET", "/", nil)
	req.SetPathValue("namespace", "lab")
	req.SetPathValue("pod", "demo")
	req.SetPathValue("container", "app")
	check := func(want bool) {
		t.Helper()
		if _, ok := w.lookup(req); ok != want {
			t.Fatal("unexpected logs authorization", ok)
		}
		if _, ok := w.authorizeRoute(t.Context(), req, true, false); ok != want {
			t.Fatal("unexpected exec authorization", ok)
		}
		req.SetPathValue("container", "")
		if _, ok := w.authorizeRoute(t.Context(), req, true, false); ok != want {
			t.Fatal("unexpected forwarding authorization", ok)
		}
		req.SetPathValue("container", "app")
	}
	check(true)
	pod.UID = "reused"
	check(false)
	pod.UID = "abc"
	pod.Spec.NodeName = "another"
	check(false)
	pod.Spec.NodeName = nodeName
	pod.DeletionTimestamp = &meta.Time{}
	check(false)
	pod.DeletionTimestamp = nil
	pod.Status.ContainerStatuses[0].ContainerID = "test://new"
	check(false)
	pod.Status.ContainerStatuses[0].ContainerID = "test://current"
	readErr = context.DeadlineExceeded
	check(false)
	readErr = nil
	rt.state.Id = "wrong"
	check(false)
	rt.state = nil
	check(false)
	req.URL.RawQuery = "previous=true"
	if _, ok := w.lookup(req); !ok {
		t.Fatal("valid previous log requires removed runtime attempt")
	}
	pod.Status.ContainerStatuses[0].LastTerminationState.Terminated.ContainerID = "test://new"
	if _, ok := w.lookup(req); ok {
		t.Fatal("stale archive permitted")
	}
	group := workerGroup{nodes: []*worker{&w}}
	if group.reconcile(t.Context()) == nil || w.routes != nil {
		t.Fatal("failed inventory left stale routes")
	}
}
