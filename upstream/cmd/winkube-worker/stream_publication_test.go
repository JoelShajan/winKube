package main

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// A watch can deliver the stored status before the writer receives its reply.
type watchedStatus struct {
	core.CoreV1Interface
	core.PodInterface
	stored  *v1.Pod
	onStore func()
	onRead  func()
}

func (a *watchedStatus) Pods(string) core.PodInterface { return a }

func (a *watchedStatus) Get(context.Context, string, meta.GetOptions) (*v1.Pod, error) {
	if a.onRead != nil {
		a.onRead()
	}
	return a.stored.DeepCopy(), nil
}

func (a *watchedStatus) UpdateStatus(_ context.Context, p *v1.Pod, _ meta.UpdateOptions) (*v1.Pod, error) {
	a.stored = p.DeepCopy()
	a.onStore()
	return a.stored.DeepCopy(), nil
}

func TestStreamRejectsReplacementDuringLookup(t *testing.T) {
	p := sample()
	p.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "app", ContainerID: "test://first"}}
	api := &watchedStatus{stored: p}
	rt := &snapshotRuntime{state: &cri.ContainerStatus{Id: "first", State: cri.ContainerState_CONTAINER_EXITED}}
	w := worker{client: api, engine: "test", backend: &contract.Provider{Runtime: rt}}
	w.publishPodRoutes(p, &p.Status, members{"app": {Id: "first", State: cri.ContainerState_CONTAINER_EXITED}})
	req := httptest.NewRequest("GET", "/", nil)
	req.SetPathValue("namespace", p.Namespace)
	req.SetPathValue("pod", p.Name)
	req.SetPathValue("container", "app")

	// The API read and runtime lookup can both confirm the original attempt
	// while reconciliation has already observed its replacement.
	api.onRead = func() {
		w.publishPodRoutes(p, &p.Status, members{"app": {Id: "second", State: cri.ContainerState_CONTAINER_RUNNING}})
	}
	if _, ok := w.lookup(req); ok {
		t.Fatal("authorized the old attempt after route replacement")
	}
	api.onRead = nil
	rt.state = &cri.ContainerStatus{Id: "second", State: cri.ContainerState_CONTAINER_RUNNING}
	if _, ok := w.lookup(req); ok {
		t.Fatal("authorized the new attempt before its status was stored")
	}
	p.Status.ContainerStatuses[0].ContainerID = "test://second"
	if r, ok := w.lookup(req); !ok || r.id != "second" {
		t.Fatal("new attempt unavailable after status publication")
	}
}

func TestStreamsAtStatusPublication(t *testing.T) {
	for _, state := range []cri.ContainerState{cri.ContainerState_CONTAINER_EXITED, cri.ContainerState_CONTAINER_RUNNING} {
		t.Run(state.String(), func(t *testing.T) {
			p := sample()
			p.Spec.RestartPolicy = v1.RestartPolicyNever
			rt := &snapshotRuntime{state: &cri.ContainerStatus{Id: "current", State: state}}
			api := &watchedStatus{}
			provider := &logProvider{records: []contract.LogRecord{line("abc\n")}}
			w := worker{client: api, engine: "test", slots: map[string]*podSlot{},
				backend: &contract.Provider{Runtime: rt, Extensions: provider}}
			w.allocatable.Store(&v1.ResourceList{})
			view := nodeView{
				pods:  map[string]*v1.Pod{"abc": p},
				boxes: map[string]*cri.PodSandbox{"abc": {Id: "box", State: cri.PodSandboxState_SANDBOX_READY}},
				live:  map[string]members{"abc": {"app": {Id: "current", State: state, Metadata: &cri.ContainerMetadata{Name: "app"}}}},
			}
			api.onStore = func() {
				req := httptest.NewRequest("GET", "/", nil)
				req.SetPathValue("namespace", p.Namespace)
				req.SetPathValue("pod", p.Name)
				req.SetPathValue("container", "app")
				out := httptest.NewRecorder()
				w.logs(out, req)
				if out.Code != 200 || out.Body.String() != "abc\n" {
					t.Errorf("first log read at %s: HTTP %d", api.stored.Status.Phase, out.Code)
				}
				wantRunning := state == cri.ContainerState_CONTAINER_RUNNING
				for _, name := range []string{"app", ""} {
					req.SetPathValue("container", name)
					if _, ok := w.authorizeRoute(t.Context(), req, true, false); ok != wantRunning {
						t.Errorf("container %q running stream authorized = %t", name, ok)
					}
				}
			}
			if err := w.reconcile(t.Context(), &view, claimTable{}, true); err != nil || api.stored == nil {
				t.Fatalf("status was not published: %v", err)
			}
		})
	}
}
