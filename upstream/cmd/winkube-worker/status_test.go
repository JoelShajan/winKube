package main

import (
	"context"
	"errors"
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

type unavailableSandbox struct{ cri.RuntimeServiceClient }

func (unavailableSandbox) StopPodSandbox(context.Context, *cri.StopPodSandboxRequest, ...grpc.CallOption) (*cri.StopPodSandboxResponse, error) {
	return nil, errors.New("stop unavailable")
}

func TestRejectedRestartClearsStaleStatus(t *testing.T) {
	for _, resource := range placementResources {
		p := sample()
		started := true
		active := v1.ContainerStatus{Name: "app", ContainerID: "old", Ready: true, Started: &started, State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}, LastTerminationState: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ContainerID: "previous"}}}
		p.Status = v1.PodStatus{Phase: v1.PodRunning, PodIP: "10.128.3.130", PodIPs: []v1.PodIP{{IP: "10.128.3.130"}},
			ContainerStatuses:     []v1.ContainerStatus{active},
			InitContainerStatuses: []v1.ContainerStatus{{Name: "init", State: active.LastTerminationState}},
			Conditions:            []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}, {Type: v1.ContainersReady, Status: v1.ConditionTrue}, {Type: v1.PodReadyToStartContainers, Status: v1.ConditionTrue}}}
		api := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
		api.AddReactor("update", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
			got := a.(ktest.UpdateAction).GetObject().(*v1.Pod)
			s := got.Status
			c := s.ContainerStatuses[0]
			if s.Phase != v1.PodFailed || s.Reason != "OutOf"+string(resource) || s.PodIP != "" || len(s.PodIPs) != 0 || c.Ready || c.Started == nil || *c.Started || c.State.Running != nil || c.ContainerID != "" {
				t.Fatal("stale rejection", s)
			}
			if c.LastTerminationState.Terminated.ContainerID != "previous" || s.InitContainerStatuses[0].State.Terminated.ContainerID != "previous" {
				t.Fatal("lost termination history")
			}
			for _, condition := range s.Conditions {
				if condition.Status != v1.ConditionFalse {
					t.Fatal(condition)
				}
			}
			return true, got, nil
		})
		w := worker{client: api}
		if err := w.rejectPlacement(t.Context(), p, resource); err != nil || len(api.Actions()) != 1 || p.Status.Phase != v1.PodRunning {
			t.Fatal(err, api.Actions())
		}
	}
}

func TestCompletedSandboxRelease(t *testing.T) {
	p := sample()
	p.Status.Phase = v1.PodSucceeded
	uid := string(p.UID)
	box := &cri.PodSandbox{Id: "box"}
	c := &cri.Container{State: cri.ContainerState_CONTAINER_RUNNING}
	view := &nodeView{pods: map[string]*v1.Pod{uid: p}, boxes: map[string]*cri.PodSandbox{uid: box}, live: map[string]members{uid: {"app": c}}}
	r := &snapshotRuntime{}
	w := worker{slots: map[string]*podSlot{}, backend: &contract.Provider{Runtime: r}}
	for _, state := range []cri.ContainerState{cri.ContainerState_CONTAINER_RUNNING, cri.ContainerState_CONTAINER_UNKNOWN, cri.ContainerState_CONTAINER_CREATED} {
		c.State = state
		if err := w.stopCompleted(t.Context(), view); err != nil || r.stopped != "" {
			t.Fatal("stopped unconfirmed member", err)
		}
	}
	c.State = cri.ContainerState_CONTAINER_EXITED
	done := make(chan *failure, 1)
	w.slots[uid].members["app"] = &slot{pending: done}
	done <- nil
	if err := w.stopCompleted(t.Context(), view); err != nil || r.stopped != "" {
		t.Fatal("stale inventory", err)
	}
	w.backend.Runtime = unavailableSandbox{}
	if err := w.stopCompleted(t.Context(), view); err == nil {
		t.Fatal("lost stop error")
	}
	w.backend.Runtime = r
	if err := w.stopCompleted(t.Context(), view); err != nil || r.stopped != box.Id || r.removed != "" {
		t.Fatal("lost logs or held network", err)
	}
	r.stopped = ""
	if err := w.stopCompleted(t.Context(), view); err != nil || r.stopped != "" {
		t.Fatal("duplicate stop", err)
	}
}

func TestDeletionStatusWithFinalizer(t *testing.T) {
	for _, mode := range []string{"pending", "running", "completed", "conflict", "stop failure"} {
		t.Run(mode, func(t *testing.T) {
			p := sample()
			now := meta.Now()
			p.DeletionTimestamp = &now
			p.Generation = 3
			p.ResourceVersion = "5"
			p.Finalizers = []string{"batch.kubernetes.io/job-tracking"}
			p.Status.Phase = v1.PodPending
			if mode == "completed" {
				p.Status.Phase = v1.PodSucceeded
			}
			if mode == "running" {
				p.Status.Phase = v1.PodRunning
				p.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				p.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "app", Ready: true, State: v1.ContainerState{Running: &v1.ContainerStateRunning{StartedAt: now}}}}
			}
			api := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
			api.AddReactor("update", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
				got := a.(ktest.UpdateAction).GetObject().(*v1.Pod)
				if a.GetSubresource() != "status" || got.UID != p.UID || got.ResourceVersion != "5" || len(got.Finalizers) != 1 ||
					got.Finalizers[0] != p.Finalizers[0] || got.Status.Phase != v1.PodFailed || got.Status.ObservedGeneration != 3 {
					t.Fatal("changed identity or incorrect terminal status")
				}
				if mode == "running" && (got.Status.ContainerStatuses[0].Ready || got.Status.ContainerStatuses[0].State.Running != nil || got.Status.Conditions[0].Status == v1.ConditionTrue) {
					t.Fatal("stale running status")
				}
				if mode == "conflict" {
					return true, nil, errors.New("stale version")
				}
				return true, got, nil
			})
			api.AddReactor("delete", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
				opts := a.(ktest.DeleteAction).GetDeleteOptions()
				if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != p.UID {
					t.Fatal("unsafe deletion")
				}
				return true, nil, nil
			})
			w := worker{client: api, lifetime: t.Context(), backend: &contract.Provider{Runtime: unavailableSandbox{}}}
			id := ""
			if mode == "stop failure" {
				id = "sandbox"
			}
			err := w.retire(p, nil, id, nil)
			counts := map[string]int{"pending": 2, "running": 2, "conflict": 1, "completed": 1, "stop failure": 0}
			if (err != nil) != (mode == "conflict" || mode == "stop failure") || len(api.Actions()) != counts[mode] {
				t.Fatal(err, api.Actions())
			}
		})
	}
}
