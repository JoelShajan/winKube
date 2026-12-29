package main

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"google.golang.org/grpc"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	ktest "k8s.io/client-go/testing"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestStatusRetryIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*v1.Pod)
	}{
		{"metadata", nil},
		{"replacement", func(p *v1.Pod) { p.UID = "new" }},
		{"spec", func(p *v1.Pod) { p.Generation++ }},
		{"assignment", func(p *v1.Pod) { p.Spec.NodeName = "other" }},
		{"deletion", func(p *v1.Pod) { p.DeletionTimestamp = &meta.Time{} }},
		{"attempt", func(p *v1.Pod) { p.Status.ContainerStatuses[0].ContainerID = "test://new" }},
		{"completed", func(p *v1.Pod) { p.Status.Phase = v1.PodSucceeded }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sample()
			p.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "app", ContainerID: "test://old"}}
			fresh := p.DeepCopy()
			fresh.ResourceVersion = "2"
			gate := v1.PodCondition{Type: "lab.example/ready", Status: v1.ConditionTrue}
			fresh.Status.Conditions = []v1.PodCondition{gate}
			if tc.change != nil {
				tc.change(fresh)
			}
			api := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
			api.AddReactor("get", "pods", func(ktest.Action) (bool, runtime.Object, error) { return true, fresh, nil })
			writes := 0
			api.AddReactor("update", "pods", func(action ktest.Action) (bool, runtime.Object, error) {
				writes++
				if writes == 1 {
					return true, nil, apierrors.NewConflict(v1.Resource("pods"), p.Name, errors.New("metadata changed"))
				}
				got := action.(ktest.UpdateAction).GetObject().(*v1.Pod)
				if tc.change != nil || got.ResourceVersion != "2" || got.Status.Conditions[0].Type != gate.Type || got.Status.Phase != v1.PodRunning {
					t.Fatalf("unsafe status retry for %s", tc.name)
				}
				return true, got, nil
			})
			w := worker{client: api}
			next := p.Status
			next.Phase = v1.PodRunning
			if err := w.report(t.Context(), p, next, true, false, "ContainersNotReady", ""); err != nil {
				t.Fatal(err)
			}
			if (writes == 2) != (tc.change == nil) {
				t.Fatalf("unexpected write count %d", writes)
			}
		})
	}
}

type splitRuntime struct {
	snapshotRuntime
	reads int
}

func (r *splitRuntime) ListContainers(context.Context, *cri.ListContainersRequest, ...grpc.CallOption) (*cri.ListContainersResponse, error) {
	r.reads++
	items := r.instances
	if r.reads == 1 {
		// The retiring sandbox disappears before ListPodSandbox.
		items = append(items, &cri.Container{Id: "gone", PodSandboxId: "old", Metadata: &cri.ContainerMetadata{Name: "app"}, Labels: map[string]string{contract.Cluster: "lab", contract.PodUID: "retiring"}})
	}
	return &cri.ListContainersResponse{Containers: items}, nil
}

func TestInventoryRetriesBothLists(t *testing.T) {
	rt := &splitRuntime{}
	labels := map[string]string{contract.Cluster: "lab", contract.PodUID: "stable"}
	rt.instances = []*cri.Container{{Id: "live", PodSandboxId: "box", Metadata: &cri.ContainerMetadata{Name: "app"}, Labels: labels}}
	rt.boxes = []*cri.PodSandbox{{Id: "box", Labels: labels}}
	w := worker{owner: "lab", backend: &contract.Provider{Runtime: rt}}
	items, boxes, err := w.inventory(t.Context())
	if err != nil || rt.reads != 2 || len(items) != 1 || len(boxes) != 1 || items["stable"]["app"].GetId() != "live" || rt.removed != "" {
		t.Fatalf("inconsistent inventory after %d reads: %v", rt.reads, err)
	}
	rt.boxes = nil
	_, _, err = w.inventory(t.Context())
	if !errors.Is(err, errMissingSandbox) || rt.reads != 4 {
		t.Fatal("persistent mismatch must fail closed after two reads")
	}
}

type blockingProbe struct {
	cri.RuntimeServiceClient
	started chan string
	release chan struct{}
}

func (r *blockingProbe) ExecSync(ctx context.Context, req *cri.ExecSyncRequest, _ ...grpc.CallOption) (*cri.ExecSyncResponse, error) {
	r.started <- req.ContainerId
	select {
	case <-r.release:
		return &cri.ExecSyncResponse{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestProbeIsolationAcrossAttempts(t *testing.T) {
	rt := &blockingProbe{started: make(chan string, 4), release: make(chan struct{})}
	pool := &probePool{capacity: make(chan struct{}, 1)}
	w := worker{lifetime: t.Context(), checks: pool, backend: &contract.Provider{Runtime: rt}}
	c := sample().Spec.Containers[0]
	c.ReadinessProbe = &v1.Probe{ProbeHandler: v1.ProbeHandler{Exec: &v1.ExecAction{Command: []string{"check"}}}, TimeoutSeconds: 30, PeriodSeconds: 30}
	var h health
	check := func(id string) bool { return w.probes(&h, c, id, time.Now().Add(-time.Minute)).ready }
	if check("old") || check("old") {
		t.Fatal("ready before first result")
	}
	select {
	case id := <-rt.started:
		if id != "old" {
			t.Fatal(id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("probe did not start")
	}
	if !w.probes(&health{}, v1.Container{}, "unrelated", time.Now()).ready {
		t.Fatal("unrelated workload blocked")
	}
	if check("new") {
		t.Fatal("old result applied to new attempt")
	}
	select {
	case id := <-rt.started:
		if id != "new" {
			t.Fatal(id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old probe retained the only slot")
	}
	close(rt.release)
	if err := pool.wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !check("new") || len(rt.started) != 0 {
		t.Fatal("lost or duplicated probe")
	}
}

func TestSharedProbeConcurrency(t *testing.T) {
	for _, limit := range []int{1, defaultProbeConcurrency, 64} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pool := &probePool{capacity: make(chan struct{}, limit)}
				rt := &blockingProbe{started: make(chan string, limit+1), release: make(chan struct{})}
				backend := &contract.Provider{Runtime: rt}
				nodes := []worker{
					{checks: pool, lifetime: t.Context(), backend: backend},
					{checks: pool, lifetime: t.Context(), backend: backend, id: 1},
				}
				probe := &v1.Probe{ProbeHandler: v1.ProbeHandler{Exec: &v1.ExecAction{Command: []string{"check"}}}}
				for i := range limit + 1 {
					nodes[i%len(nodes)].queueProbe(&sequence{}, v1.Container{}, strconv.Itoa(i), probe)
				}
				synctest.Wait()
				if got := len(rt.started); got != limit {
					t.Fatalf("started %d calls with a shared limit of %d", got, limit)
				}
				close(rt.release)
				if err := pool.wait(t.Context()); err != nil {
					t.Fatal(err)
				}
				if len(rt.started) != limit+1 {
					t.Fatal("queued probe did not run after a slot became free")
				}
			})
		})
	}
}

func TestDeleteJoinsStop(t *testing.T) {
	done := make(chan *failure, 1)
	canceled := false
	slot := &podSlot{members: map[string]*slot{"app": {stopping: "attempt", pending: done, cancel: func() { canceled = true }}}}
	later := meta.NewTime(time.Now().Add(time.Minute))
	if !slot.drainStarts(true, &later) || canceled {
		t.Fatal("graceful deletion interrupted preStop")
	}
	past := meta.NewTime(time.Now().Add(-time.Second))
	if !slot.drainStarts(true, &past) || !canceled {
		t.Fatal("expired grace did not cancel stop")
	}
	done <- nil
	if !slot.drainStarts(true, &past) || slot.drainStarts(true, &past) {
		t.Fatal("expected a fresh inventory after stop")
	}
}

type retiringProvider struct {
	hookProvider
	removed string
}

func (r *retiringProvider) RemoveContainer(_ context.Context, req *cri.RemoveContainerRequest) (*cri.RemoveContainerResponse, error) {
	r.removed = req.ContainerId
	return &cri.RemoveContainerResponse{}, nil
}

func TestRetirementSkipsOnlyTheExistingStop(t *testing.T) {
	for _, id := range []string{"first", "replacement"} {
		t.Run(id, func(t *testing.T) {
			r := &retiringProvider{}
			backend, err := contract.Local(r, r, r)
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			w := worker{backend: backend, owner: "lab", engine: "test"}
			p := sample()
			deadline := meta.NewTime(time.Now().Add(10 * time.Second))
			p.DeletionTimestamp = &deadline
			p.Spec.Containers[0].Lifecycle = &v1.Lifecycle{PreStop: &v1.LifecycleHandler{
				Exec: &v1.ExecAction{Command: []string{"stop"}},
			}}
			prior := &podSlot{members: map[string]*slot{"app": {stopping: "first"}}}
			items := members{"app": {
				Id: id, State: cri.ContainerState_CONTAINER_RUNNING, Metadata: &cri.ContainerMetadata{Name: "app"},
				Labels: map[string]string{contract.Cluster: "lab", contract.PodUID: string(p.UID), contract.Node: w.name()},
			}}
			if err := w.releasePod(t.Context(), items, "", 10, p, prior); err != nil {
				t.Fatal(err)
			}
			if (r.exec != nil) != (id == "replacement") || r.removed != id || len(r.stops) != 1 {
				t.Fatalf("unexpected retirement for %s", id)
			}
		})
	}
}
