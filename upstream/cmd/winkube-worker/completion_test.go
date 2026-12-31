package main

import (
	"math"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/utils/ptr"
)

func TestDeadlineUsesPodStart(t *testing.T) {
	p := sample()
	now := time.Now()
	p.Spec.ActiveDeadlineSeconds = ptr.To(int64(5))
	if pastDeadline(p, now) {
		t.Fatal("expired before first admission")
	}
	start := meta.NewTime(now.Add(-5 * time.Second))
	p.Status.StartTime = &start
	if !pastDeadline(p, now) || pastDeadline(p, now.Add(-time.Nanosecond)) {
		t.Fatal("incorrect deadline boundary")
	}
	p.Spec.ActiveDeadlineSeconds = ptr.To(int64(math.MaxInt64))
	if pastDeadline(p, now) {
		t.Fatal("long deadline overflowed")
	}
	p.Spec.ActiveDeadlineSeconds = nil
	if pastDeadline(p, now) {
		t.Fatal("missing deadline expired")
	}
}

func TestDeadlineDrainsStartsBeforeReporting(t *testing.T) {
	p := sample()
	p.Status.Phase = v1.PodPending
	p.Status.ContainerStatuses = []v1.ContainerStatus{waitingStatus(p.Spec.Containers[0], "ContainerCreating", "")}
	next := p.Status
	next.Phase, next.Reason = v1.PodFailed, "DeadlineExceeded"
	api := &watchedStatus{onStore: func() {}}
	rt := &snapshotRuntime{}
	w := worker{client: api, engine: "example", backend: &contract.Provider{Runtime: rt}}
	pending := make(chan *failure, 1)
	canceled := false
	s := &podSlot{members: map[string]*slot{"app": {pending: pending, cancel: func() { canceled = true }}}}
	s.complete(p, next, true)
	// This attempt finishes starting after the first inventory read.
	pending <- nil
	if err := w.finishPod(t.Context(), p, s, nil); err != nil || !canceled || api.stored != nil {
		t.Fatal("reported against stale inventory", err)
	}
	live := members{"app": {Id: "attempt", Metadata: &cri.ContainerMetadata{Name: "app"}, State: cri.ContainerState_CONTAINER_EXITED}}
	rt.state = &cri.ContainerStatus{Id: "different", State: cri.ContainerState_CONTAINER_EXITED}
	if err := w.finishPod(t.Context(), p, s, live); err != nil || api.stored != nil {
		t.Fatal("accepted unrelated exit", err)
	}
	rt.state.Id = "attempt"
	if err := w.finishPod(t.Context(), p, s, live); err != nil || api.stored == nil {
		t.Fatal("failed to report confirmed exit", err)
	}
	got := api.stored.Status
	if got.Phase != v1.PodFailed || got.Reason != "DeadlineExceeded" || got.ContainerStatuses[0].State.Terminated == nil {
		t.Fatal("lost deadline or runtime exit", got)
	}
}

func TestSidecarShutdown(t *testing.T) {
	h := &hookProvider{}
	w := hookWorker(t, h)
	p := sample()
	live := members{}
	for _, name := range []string{"app", "first", "last"} {
		if name != "app" {
			p.Spec.InitContainers = append(p.Spec.InitContainers, v1.Container{Name: name, RestartPolicy: ptr.To(v1.ContainerRestartPolicyAlways)})
		}
		live[name] = &cri.Container{Id: name, Metadata: &cri.ContainerMetadata{Name: name}, State: cri.ContainerState_CONTAINER_RUNNING}
	}
	p.Spec.InitContainers[0].Lifecycle = &v1.Lifecycle{PreStop: &v1.LifecycleHandler{Exec: &v1.ExecAction{Command: []string{"stop"}}}}
	live["first"].Labels = map[string]string{contract.PodUID: string(p.UID), contract.Cluster: w.owner, contract.Node: w.name()}
	deadline := time.Now().Add(time.Minute)
	if err := w.stopMembers(t.Context(), p, live, nil, deadline); err != nil {
		t.Fatal(err)
	}
	if len(h.stops) != len(live) || h.exec.GetContainerId() != "first" {
		t.Fatal("missing sidecar preStop or stop")
	}
	for n, name := range []string{"app", "last", "first"} {
		if h.stops[n].ContainerId != name || h.stops[n].Timeout > h.stops[0].Timeout {
			t.Fatalf("unexpected shutdown %v", h.stops)
		}
	}
}

func TestDebugIsolation(t *testing.T) {
	p := sample()
	f := contract.Features{MultiContainer: true, SecurityContext: true}
	e := v1.EphemeralContainer{EphemeralContainerCommon: v1.EphemeralContainerCommon{Name: "inspect", Image: p.Spec.Containers[0].Image, Stdin: true, TTY: true}}
	if validateDebugger(p, e, f) == nil {
		t.Fatal("terminal capability not enforced")
	}
	f.ContainerTTY = true
	if err := validateDebugger(p, e, f); err != nil {
		t.Fatal(err)
	}
	cfg, err := containerConfig(p, v1.Container(e.EphemeralContainerCommon), 0, nil)
	if err != nil || !cfg.GetTty() || !cfg.GetStdin() {
		t.Fatal("missing terminal settings")
	}
	e.TargetContainerName = "app"
	if validateDebugger(p, e, f) == nil {
		t.Fatal("unsupported target ignored")
	}
	e.TargetContainerName = ""
	e.SecurityContext = &v1.SecurityContext{Privileged: ptr.To(true)}
	p.Spec.EphemeralContainers = []v1.EphemeralContainer{e}
	if validate(p, f) != nil || validateDebugger(p, e, f) == nil {
		t.Fatal("rejection must apply to debugger only")
	}
	if sandbox(p).Annotations[contract.SharedSandbox] != "true" {
		t.Fatal("missing shared sandbox")
	}
}

func TestSidecarProgressSurvivesRestart(t *testing.T) {
	p := sample()
	p.Spec.InitContainers = []v1.Container{{Name: "first", RestartPolicy: ptr.To(v1.ContainerRestartPolicyAlways)}, {Name: "second"}}
	p.Status.Conditions = []v1.PodCondition{{Type: v1.PodInitialized, Status: v1.ConditionTrue}}
	p.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "app", ContainerID: "old://app"}}
	pod := &podSlot{}
	if pod.initProgress(p, nil) != 0 {
		t.Fatal("skipped first startup")
	}
	if pod.initProgress(p, members{"second": {Id: "step"}}) != 1 {
		t.Fatal("lost later init step")
	}
	if pod.initProgress(p, members{"app": {Id: "running"}}) != len(p.Spec.InitContainers) {
		t.Fatal("lost running application")
	}
	pod.members = map[string]*slot{"second": {}}
	if pod.initProgress(p, nil) != 1 {
		t.Fatal("lost step during retry")
	}
}
