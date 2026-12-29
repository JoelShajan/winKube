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
