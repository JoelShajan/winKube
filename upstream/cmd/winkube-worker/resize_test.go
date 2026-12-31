package main

import (
	"context"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/utils/ptr"
)

func TestCompetingResizes(t *testing.T) {
	pods := map[string]*v1.Pod{"low": testWork("low", 250, 0), "high": testWork("high", 250, 0)}
	w := worker{slots: map[string]*podSlot{}}
	for id, p := range pods {
		w.slots[id] = &podSlot{admitted: true, allocation: resourcesOf(p.DeepCopy())}
		p.Spec.Containers[0].Resources.Requests[v1.ResourceCPU] = resource.MustParse("750m")
	}
	pods["high"].Spec.Priority = ptr.To(int32(1))
	pool := quantities(1000, 256<<20, 3)
	w.admission(pods, nil, pool)
	if w.slots["high"].resize != nil || w.slots["low"].resize == nil || w.slots["low"].resize.Reason != v1.PodReasonDeferred {
		t.Fatal("priority or shared capacity ignored")
	}
	if got := w.slots["low"].allocation.pod(pods["low"]); got.Spec.Containers[0].Resources.Requests.Cpu().MilliValue() != 250 {
		t.Fatal("deferred resize displaced current grant")
	}
	pods["high"].Status.Phase = v1.PodSucceeded
	w.admission(pods, nil, pool)
	if w.slots["low"].resize != nil {
		t.Fatal("deferred request never retried")
	}
	pods["low"].Spec.Containers[0].Resources.Requests = v1.ResourceList{v1.ResourceCPU: resource.MustParse("2")}
	w.admission(pods, nil, pool)
	if c := w.slots["low"].resize; c == nil || c.Reason != v1.PodReasonInfeasible {
		t.Fatal("impossible request admitted")
	}
}

func TestReservationUntilConfirmed(t *testing.T) {
	p := testWork("current", 750, 0)
	actual := p.Spec.Containers[0].Resources.DeepCopy()
	p.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "app", Resources: actual, AllocatedResources: actual.Requests}}
	p.Spec.Containers[0].Resources.Requests[v1.ResourceCPU] = resource.MustParse("250m")
	w := worker{slots: map[string]*podSlot{"current": {admitted: true}}}
	pods := map[string]*v1.Pod{"current": p, "other": testWork("other", 500, 0)}
	pool := quantities(1000, 256<<20, 3)
	for range 2 {
		if bad := w.admission(pods, nil, pool); bad["other"] != v1.ResourceCPU {
			t.Fatal("admitted before decrease was confirmed", bad)
		}
	}
	p.Status.ContainerStatuses[0].Resources = p.Spec.Containers[0].Resources.DeepCopy()
	p.Status.ContainerStatuses[0].AllocatedResources = p.Spec.Containers[0].Resources.Requests
	if bad := w.admission(pods, nil, pool); len(bad) != 0 {
		t.Fatal("confirmed capacity unavailable", bad)
	}
}

type resizeRuntime struct {
	cri.RuntimeServiceClient
	state     *cri.ContainerStatus
	confirmed *cri.ContainerStatus
	updates   int
}

func (r *resizeRuntime) ContainerStatus(context.Context, *cri.ContainerStatusRequest, ...grpc.CallOption) (*cri.ContainerStatusResponse, error) {
	return &cri.ContainerStatusResponse{Status: r.state}, nil
}

func (r *resizeRuntime) UpdateContainerResources(_ context.Context, req *cri.UpdateContainerResourcesRequest, _ ...grpc.CallOption) (*cri.UpdateContainerResourcesResponse, error) {
	r.updates++
	r.state = r.confirmed
	return &cri.UpdateContainerResourcesResponse{}, nil
}

func TestResizeNeedsRuntimeConfirmation(t *testing.T) {
	want := testWork("a", 500, 0).Spec.Containers[0].Resources
	current := testWork("a", 250, 0).Spec.Containers[0].Resources
	state := func(id string, r v1.ResourceRequirements) *cri.ContainerStatus {
		return &cri.ContainerStatus{Id: id, State: cri.ContainerState_CONTAINER_RUNNING, Resources: &cri.ContainerResources{Linux: linuxResources(r)}}
	}
	for _, tc := range []struct {
		name  string
		after *cri.ContainerStatus
		ok    bool
	}{
		{"confirmed", state("live", want), true}, {"missing", nil, false}, {"wrong attempt", state("another", want), false}, {"unchanged", state("live", current), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &resizeRuntime{state: state("live", current), confirmed: tc.after}
			err := updateResources(t.Context(), rt, "live", want)
			if (err == nil) != tc.ok || rt.updates != 1 {
				t.Fatal(err, rt.updates)
			}
		})
	}
	rt := &resizeRuntime{state: state("old", current)}
	if updateResources(t.Context(), rt, "new", want) == nil || rt.updates != 0 {
		t.Fatal("updated a replacement")
	}
	rt.state = state("live", want)
	if err := updateResources(t.Context(), rt, "live", want); err != nil || rt.updates != 0 {
		t.Fatal("replayed an acknowledged update")
	}
	rt.state.Resources = nil
	if err := updateResources(t.Context(), rt, "live", want); status.Code(err) != codes.Unimplemented || rt.updates != 0 {
		t.Fatal("unverifiable update", err)
	}
}

func TestResizeFailureKeepsPreviousResources(t *testing.T) {
	p := testWork("a", 500, 0)
	c := p.Spec.Containers[0]
	prev := testWork("a", 250, 0).Spec.Containers[0].Resources
	old := v1.ContainerStatus{ContainerID: "test://live", Resources: &prev, State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}}
	live := &cri.Container{Id: "live", State: cri.ContainerState_CONTAINER_RUNNING}
	done := make(chan error, 1)
	done <- status.Error(codes.Unimplemented, "private provider error")
	s := &slot{resources: resourceState{id: "live", applied: &prev, task: &resizeTask{id: "live", target: c.Resources, done: done}}}
	w := worker{engine: "test"}
	next := old
	condition := w.syncResources(p, c, s, live, old, &next)
	if condition == nil || condition.Reason != v1.PodReasonInfeasible || next.Resources.Requests.Cpu().MilliValue() != 250 || next.AllocatedResources.Cpu().MilliValue() != 250 {
		t.Fatal("false resource acknowledgement", condition)
	}
}

func TestResizeCancellationAndReservation(t *testing.T) {
	p := testWork("current", 250, 0)
	inFlight := testWork("current", 750, 0)
	canceled := false
	done := make(chan error, 1)
	member := &slot{resources: resourceState{task: &resizeTask{id: "attempt", done: done, cancel: func() { canceled = true }}}}
	s := &podSlot{admitted: true, allocation: resourcesOf(inFlight), members: map[string]*slot{"app": member}}
	w := worker{slots: map[string]*podSlot{"current": s}}
	got := w.admission(map[string]*v1.Pod{"current": p, "new": testWork("new", 500, 0)}, nil, quantities(1000, 256<<20, 3))
	if got["new"] != v1.ResourceCPU || s.resize == nil || s.resize.Reason != v1.PodReasonDeferred {
		t.Fatal("released a pending reservation", got)
	}
	if !s.drainStarts(true, nil) || !canceled {
		t.Fatal("cleanup raced a pending resize")
	}
	done <- context.Canceled
	if s.drainStarts(true, nil) || member.resources.task != nil {
		t.Fatal("failed to drain resize")
	}
}

func TestScalarAdmission(t *testing.T) {
	const key v1.ResourceName = "example.org/seat"
	n := &v1.Node{Status: v1.NodeStatus{Capacity: v1.ResourceList{key: resource.MustParse("2")}, Allocatable: v1.ResourceList{key: resource.MustParse("1")}}}
	capacity, pool := quantities(1000, 256<<20, 3), quantities(1000, 256<<20, 3)
	extendedCapacity(n, capacity, pool)
	p := testWork("a", 0, 0)
	c := &p.Spec.Containers[0]
	c.Resources.Requests[key] = resource.MustParse("1")
	if validate(p, contract.Features{Resources: true}) == nil {
		t.Fatal("accepted missing extended limit")
	}
	c.Resources.Limits = v1.ResourceList{key: resource.MustParse("1")}
	if err := validate(p, contract.Features{Resources: true}); err != nil {
		t.Fatal(err)
	}
	other := p.DeepCopy()
	other.UID = "b"
	w := worker{}
	pods := map[string]*v1.Pod{"a": p, "b": other}
	if bad := w.admission(pods, nil, pool); bad["b"] != key || len(bad) != 1 {
		t.Fatal("scalar overcommit", bad)
	}
	delete(pool, key)
	if bad := w.admission(pods, nil, pool); len(bad) != 2 {
		t.Fatal("accepted unknown resource")
	}
	c.Resources.Requests[key] = resource.MustParse("500m")
	c.Resources.Limits[key] = resource.MustParse("500m")
	if validate(p, contract.Features{Resources: true}) == nil {
		t.Fatal("accepted fractional counter")
	}
}
