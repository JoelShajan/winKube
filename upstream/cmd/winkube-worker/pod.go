package main

import (
	"context"
	"reflect"
	"slices"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	nodestatus "k8s.io/kubernetes/pkg/kubelet/status"
)

func waitingStatus(c v1.Container, reason, message string) v1.ContainerStatus {
	return v1.ContainerStatus{Name: c.Name, Image: c.Image, Started: new(bool), State: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: reason, Message: message}}}
}

func outcome(statuses []v1.ContainerStatus) (v1.PodPhase, bool) {
	ready, done, failed := true, true, false
	for _, s := range statuses {
		ready = ready && s.Ready
		// Match kubelet getPhase. A first start is pending even when a
		// sibling runs. A restart has a recorded termination instead.
		switch {
		case s.State.Running != nil:
			done = false
		case s.State.Terminated != nil:
			failed = failed || s.State.Terminated.ExitCode != 0
		case s.State.Waiting != nil && s.LastTerminationState.Terminated != nil:
			done, ready = false, false
		default:
			return v1.PodPending, false
		}
	}
	switch {
	case done && failed:
		return v1.PodFailed, false
	case done:
		return v1.PodSucceeded, false
	default:
		return v1.PodRunning, ready
	}
}

func hasSidecar(p *v1.Pod) bool {
	return slices.ContainsFunc(p.Spec.InitContainers, func(c v1.Container) bool { return podutil.IsRestartableInitContainer(&c) })
}

func wasInitialized(p *v1.Pod) bool {
	_, cond := podutil.GetPodCondition(&p.Status, v1.PodInitialized)
	return cond != nil && cond.Status == v1.ConditionTrue
}

// A sidecar gates the next init step on startup, not readiness. Once the
// next step starts, a sidecar restart cannot undo that progress.
// Only the current sandbox provides evidence of progress. The API can
// still report Initialized and container IDs from a replaced sandbox.
func (pod *podSlot) initProgress(p *v1.Pod, live members) int {
	for _, c := range p.Spec.Containers {
		if live[c.Name] != nil || pod.members[c.Name] != nil {
			return len(p.Spec.InitContainers)
		}
	}
	for n := len(p.Spec.InitContainers) - 1; n >= 0; n-- {
		c := p.Spec.InitContainers[n]
		if live[c.Name] != nil || pod.members[c.Name] != nil {
			return n
		}
	}
	return 0
}

// Publish the states of all members in one Pod update.
func (w *worker) syncPod(ctx context.Context, p *v1.Pod, pod *podSlot, live members, block error) error {
	previous := map[string]v1.ContainerStatus{}
	for _, group := range [][]v1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses, p.Status.EphemeralContainerStatuses} {
		for _, s := range group {
			previous[s.Name] = s
		}
	}
	resize := pod.resize
	admitted := p
	if resize != nil {
		admitted = pod.allocation.pod(p)
	}
	sync := func(c v1.Container, policy v1.RestartPolicy) (v1.ContainerStatus, error) {
		if pod.members[c.Name] == nil {
			pod.members[c.Name] = &slot{box: &pod.box}
		}
		i, prev := live[c.Name], previous[c.Name]
		if i != nil && i.State == cri.ContainerState_CONTAINER_EXITED && prev.ContainerID == w.engine+"://"+i.Id && prev.State.Terminated != nil && prev.Image == c.Image {
			return prev, nil
		}
		member := pod.members[c.Name]
		if task := member.resources.task; task != nil && (i.GetId() != task.id || i.GetState() != cri.ContainerState_CONTAINER_RUNNING || prev.Image != "" && prev.Image != c.Image) {
			if !member.resources.drain() {
				resize = resizing(nil)
				return prev, nil
			}
		}
		if admitted != p {
			if resources, ok := pod.allocation[c.Name]; ok {
				c.Resources = resources
			}
		}
		result, err := w.syncContainer(ctx, admitted, c, member, i, prev, policy)
		if err == nil {
			if condition := w.syncResources(p, c, member, i, prev, &result); condition != nil && (resize == nil || resize.Type != v1.PodResizePending && condition.Reason != "") {
				resize = condition
			}
		}
		return result, err
	}
	next := p.Status
	next.Conditions = nil
	next.InitContainerStatuses = nil
	next.ContainerStatuses = nil
	next.EphemeralContainerStatuses = nil
	next.PodIP = ""
	next.PodIPs = nil
	needsAddress := slices.ContainsFunc(p.Spec.Containers, needsPodIP) || slices.ContainsFunc(p.Spec.InitContainers, needsPodIP)
	for _, i := range live {
		if ip := i.Annotations[network.PodAddress]; ip != "" && (i.State == cri.ContainerState_CONTAINER_RUNNING || needsAddress && i.State == cri.ContainerState_CONTAINER_EXITED) {
			next.PodIP = ip
			next.PodIPs = []v1.PodIP{{IP: ip}}
			break
		}
	}
	reason, message := "PodInitializing", ""
	if block != nil {
		reason, message = "UnsupportedSpec", block.Error()
		if block == errClaimInUse {
			reason = "FailedMount"
		}
	}
	initialized := block == nil
	next.Phase = v1.PodPending
	initPolicy := p.Spec.RestartPolicy
	if initPolicy == v1.RestartPolicyAlways {
		initPolicy = v1.RestartPolicyOnFailure
	}
	progress := pod.initProgress(p, live)
	sidecarsReady := true
	for n, c := range p.Spec.InitContainers {
		s := waitingStatus(c, reason, message)
		if initialized {
			var err error
			policy := initPolicy
			sidecar := podutil.IsRestartableInitContainer(&c)
			if sidecar {
				policy = v1.RestartPolicyAlways
			}
			s, err = sync(c, policy)
			if err != nil {
				return err
			}
			if sidecar {
				initialized = n < progress || enabled(s.Started)
				sidecarsReady = sidecarsReady && s.Ready
			} else {
				t := s.State.Terminated
				initialized = t != nil && t.ExitCode == 0
				s.Ready = initialized
				if t != nil && t.ExitCode != 0 {
					next.Phase = v1.PodFailed
				}
			}
		}
		next.InitContainerStatuses = append(next.InitContainerStatuses, s)
	}
	for _, c := range p.Spec.Containers {
		s := waitingStatus(c, reason, message)
		if initialized {
			var err error
			s, err = sync(c, p.Spec.RestartPolicy)
			if err != nil {
				return err
			}
		}
		next.ContainerStatuses = append(next.ContainerStatuses, s)
	}
	ready := false
	if initialized {
		next.Phase, ready = outcome(next.ContainerStatuses)
		ready = ready && sidecarsReady
		reason = "ContainersNotReady"
		if ready {
			reason = "ContainersReady"
		}
		if next.Phase == v1.PodSucceeded || next.Phase == v1.PodFailed {
			reason = string(next.Phase)
		}
	}
	terminal := next.Phase == v1.PodSucceeded || next.Phase == v1.PodFailed
	for _, e := range p.Spec.EphemeralContainers {
		c := v1.Container(e.EphemeralContainerCommon)
		s := previous[c.Name]
		if s.Name == "" {
			s = waitingStatus(c, reason, message)
		}
		if block == nil && !terminal && s.State.Terminated == nil {
			if err := validateDebugger(p, e, w.features()); err != nil {
				s = waitingStatus(c, "UnsupportedSpec", err.Error())
				if old := previous[c.Name].State.Waiting; old == nil || old.Reason != "UnsupportedSpec" {
					w.event(p, c, 0, v1.EventTypeWarning, "UnsupportedSpec", "Unsupported ephemeral container setting")
				}
			} else if len(live) > 0 {
				var err error
				s, err = sync(c, v1.RestartPolicyNever)
				if err != nil {
					return err
				}
			}
		}
		next.EphemeralContainerStatuses = append(next.EphemeralContainerStatuses, s)
	}
	if terminal && (len(p.Spec.EphemeralContainers) > 0 || hasSidecar(p)) {
		pod.complete(p, next, initialized)
		return w.finishPod(ctx, p, pod, live)
	}
	// A watch can expose this status before UpdateStatus returns. Make the
	// matching routes available before a client can observe the new attempt.
	if block == nil {
		w.publishPodRoutes(p, &next, live)
	}
	setResizeCondition(p, &next, resize)
	return w.report(ctx, p, next, initialized, ready, reason, message)
}

func (w *worker) report(ctx context.Context, p *v1.Pod, next v1.PodStatus, initialized, ready bool, reason, message string) error {
	current := p
	refresh := false
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if refresh {
			fresh, err := w.client.Pods(p.Namespace).Get(ctx, p.Name, meta.GetOptions{})
			if err != nil {
				return err
			}
			// Reuse the observation only for the same assignment and attempts.
			// A new spec or a replacement needs a complete reconciliation.
			if fresh.UID != p.UID || fresh.Generation != p.Generation || fresh.Spec.NodeName != w.name() ||
				fresh.DeletionTimestamp != nil || finished(fresh) ||
				!reflect.DeepEqual(fresh.Status.ContainerStatuses, p.Status.ContainerStatuses) ||
				!reflect.DeepEqual(fresh.Status.EphemeralContainerStatuses, p.Status.EphemeralContainerStatuses) ||
				!reflect.DeepEqual(fresh.Status.InitContainerStatuses, p.Status.InitContainerStatuses) {
				return nil
			}
			current = fresh
		}
		status := current.Status
		status.Reason, status.Message = next.Reason, next.Message
		status.EphemeralContainerStatuses = next.EphemeralContainerStatuses
		status.Phase, status.PodIP, status.PodIPs = next.Phase, next.PodIP, next.PodIPs
		status.InitContainerStatuses, status.ContainerStatuses = next.InitContainerStatuses, next.ContainerStatuses
		w.setConditions(current, &status, initialized, ready, reason, message)
		for _, c := range next.Conditions {
			if (c.Type == v1.PodResizePending || c.Type == v1.PodResizeInProgress) && next.Phase != v1.PodFailed && next.Phase != v1.PodSucceeded {
				status.Conditions = append(status.Conditions, c)
			}
		}
		if !reflect.DeepEqual(current.Status, status) {
			update := *current
			update.Status = status
			if _, err := w.client.Pods(p.Namespace).UpdateStatus(ctx, &update, meta.UpdateOptions{}); err != nil {
				refresh = true
				return err
			}
		}
		p.Status = status
		return nil
	})
}

func (w *worker) setConditions(p *v1.Pod, next *v1.PodStatus, initialized, ready bool, reason, message string) {
	now := meta.Now()
	conditions := []v1.PodCondition{}
	for _, old := range p.Status.Conditions {
		if old.Type != v1.PodReady && old.Type != v1.ContainersReady && old.Type != v1.PodInitialized && old.Type != v1.PodResizePending && old.Type != v1.PodResizeInProgress {
			conditions = append(conditions, old)
		}
	}
	// Custom readiness conditions belong to their controllers. They gate
	// PodReady independently of container probes and initialization.
	gatesReady := true
	for _, gate := range p.Spec.ReadinessGates {
		if !slices.ContainsFunc(conditions, func(c v1.PodCondition) bool {
			return c.Type == gate.ConditionType && c.Status == v1.ConditionTrue
		}) {
			gatesReady = false
			break
		}
	}
	for _, kind := range []v1.PodConditionType{v1.PodInitialized, v1.ContainersReady, v1.PodReady} {
		v := v1.PodCondition{Type: kind, Status: v1.ConditionFalse, LastTransitionTime: now, Reason: reason, Message: message, ObservedGeneration: p.Generation}
		if !initialized && reason == "PodInitializing" {
			if kind == v1.PodInitialized {
				v.Reason = "ContainersNotInitialized"
				v.Message = nodestatus.GeneratePodInitializedCondition(p, &p.Status, next.InitContainerStatuses, next.Phase).Message
			} else {
				v.Reason = "ContainersNotReady"
			}
		}
		if !ready && v.Reason == "ContainersNotReady" {
			v.Message = nodestatus.GenerateContainersReadyCondition(p, &p.Status, slices.Concat(next.InitContainerStatuses, next.ContainerStatuses), next.Phase).Message
		}
		if ready {
			v.Status = v1.ConditionTrue
		}
		if kind == v1.PodReady && ready && !gatesReady {
			v.Status = v1.ConditionFalse
			v.Reason = "ReadinessGatesNotReady"
			v.Message = "Waiting for Pod readiness gates"
		}
		if kind == v1.PodInitialized && initialized {
			v.Status = v1.ConditionTrue
			v.Reason = "Initialized"
			v.Message = ""
		}
		for _, old := range p.Status.Conditions {
			if old.Type == kind && old.Status == v.Status {
				v.LastTransitionTime = old.LastTransitionTime
			}
		}
		conditions = append(conditions, v)
	}

	next.Conditions = conditions
	next.ObservedGeneration = p.Generation
	next.HostIP = w.address()
	next.HostIPs = []v1.HostIP{{IP: next.HostIP}}
	if next.StartTime == nil {
		next.StartTime = &now
	}
}
