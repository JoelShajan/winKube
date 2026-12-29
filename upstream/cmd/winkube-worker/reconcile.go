package main

import (
	"context"
	"log"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type podSlot struct {
	box          sandboxRef
	members      map[string]*slot
	retiring     <-chan error
	rejected     bool
	admitted     bool
	mountBlocked bool
}

type slot struct {
	box                       *sandboxRef
	pending                   <-chan *failure
	stopping, failedPostStart string
	archive                   <-chan error
	archivedID                string
	unhealthy                 bool
	cancel                    context.CancelFunc
	retry                     time.Time
	failures                  int
	failure                   *failure
	health                    health
	last                      *v1.ContainerStateTerminated
}

func (s *slot) backoff(reason, message string) {
	s.failure = &failure{reason: reason, message: message}
	s.retry = time.Now().Add(time.Duration(min(300, 2<<min(s.failures, 8))) * time.Second)
	s.failures++
}

// Cancel in-flight starts without blocking other Pods. A true result asks the
// caller to defer removal until the next inventory includes any new member.
func (s *podSlot) cancelStarts() bool {
	return s.drainStarts(true)
}

// An inventory read may race an in-flight sandbox creation. Wait for the
// next snapshot after a start completes before adopting a different ID.
func (s *podSlot) drainStarts(cancel bool) bool {
	pending := false
	for _, member := range s.members {
		if member.archive != nil {
			select {
			case <-member.archive:
				member.archive = nil
			default:
				pending = true
			}
		}
		if member.pending == nil {
			continue
		}
		pending = true
		if cancel {
			member.cancel()
		}
		select {
		case <-member.pending:
			member.pending = nil
		default:
		}
	}
	return pending
}

// Refresh cached attempt state only from a complete runtime inventory. An
// unready sandbox may be replaced after all member operations have stopped.
func (w *worker) refreshSandbox(ctx context.Context, s *podSlot, box *cri.PodSandbox, items members) (bool, error) {
	if !s.box.mu.TryLock() {
		return false, nil
	}
	defer s.box.mu.Unlock()
	unready := box != nil && box.State == cri.PodSandboxState_SANDBOX_NOTREADY
	if !unready && s.box.id == box.GetId() {
		return true, nil
	}
	if s.drainStarts(unready) {
		return false, nil
	}
	if unready {
		if err := w.release(ctx, items, box.Id, 0); err != nil {
			return false, err
		}
		box = nil
	}
	s.members = map[string]*slot{}
	s.box.id = box.GetId()
	return !unready, nil
}

func (w *worker) reconcile(ctx context.Context, view *nodeView, claims claimTable, networkReady bool) error {
	pods, live, boxes := view.pods, view.live, view.boxes
	budget := w.allocatable.Load()
	// A failed network update suspends new starts. Continue processing
	// deletion and retirement so a user can remove affected workloads.
	if !networkReady {
		budget = nil
	}
	var rejected map[string]v1.ResourceName
	if budget != nil {
		rejected = w.admission(pods, live, *budget)
	}
	for uid, s := range w.slots {
		if pods[uid] != nil && pods[uid].DeletionTimestamp == nil {
			continue
		}
		if s.retiring != nil {
			select {
			case err := <-s.retiring:
				if err != nil {
					log.Printf("remove %s: %v", uid, err)
				}
				delete(w.slots, uid)
			default:
			}
			delete(boxes, uid)
			delete(pods, uid)
			continue
		}
		if s.cancelStarts() {
			// Refresh the provider inventory once the cancelled start ends.
			delete(boxes, uid)
			delete(pods, uid)
			continue
		}
		delete(w.slots, uid)
		w.forgetLogs(uid)
	}
	for uid, box := range boxes {
		if pods[uid] == nil {
			if err := w.release(ctx, live[uid], box.Id, 0); err != nil {
				return err
			}
		}
	}
	routes := map[string]route{}
	for uid, p := range pods {
		i := live[uid]
		if p.DeletionTimestamp != nil {
			// Stop asynchronously. A slow SIGTERM handler must not block
			// another Pod's status, probes or image pull.
			done := make(chan error, 1)
			w.slots[uid] = &podSlot{retiring: done}
			box := boxes[uid].GetId()
			go func() { done <- w.retire(p, i, box) }()
			continue
		}
		if k := rejected[uid]; k != "" {
			if err := w.rejectPlacement(ctx, p, k); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			continue
		}
		if w.slots[uid] == nil {
			w.slots[uid] = &podSlot{members: map[string]*slot{}, box: sandboxRef{id: boxes[uid].GetId()}}
		}
		s := w.slots[uid]
		if budget != nil && !finished(p) {
			s.admitted = true
		}
		invalid := validate(p, w.backend.Capabilities())
		if view.unsupportedPolicy[uid] {
			invalid = capability(false, "NetworkPolicy")
		}
		if err := invalid; err != nil {
			if !s.rejected {
				w.event(p, v1.Container{}, 0, v1.EventTypeWarning, "UnsupportedSpec", "The worker does not support a requested Pod setting")
				s.rejected = true
			}
			delete(live, uid)
			if !s.cancelStarts() && boxes[uid] != nil {
				if err := w.release(ctx, i, boxes[uid].Id, 0); err != nil {
					return err
				}
				delete(w.slots, uid)
			}
			if err := w.syncPod(ctx, p, s, nil, err); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			continue
		}
		s.rejected = false
		if budget != nil && !finished(p) {
			ok, err := w.refreshSandbox(ctx, s, boxes[uid], i)
			if err != nil {
				return err
			}
			if !ok {
				delete(live, uid)
				continue
			}
			var block error
			if !claims.reserve(p) {
				block = errClaimInUse
				if !s.mountBlocked {
					w.event(p, v1.Container{}, 0, v1.EventTypeWarning, "FailedMount", block.Error())
				}
			}
			s.mountBlocked = block != nil
			if err := w.syncPod(ctx, p, s, i, block); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		key := p.Namespace + "/" + p.Name + "/"
		for _, group := range [][]v1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
			for _, c := range group {
				r := route{container: c.Name, uid: uid}
				if t := c.LastTerminationState.Terminated; t != nil {
					r.previous = t.ContainerID
				}
				if item := i[c.Name]; item != nil {
					r.id = item.Id
					if item.State == cri.ContainerState_CONTAINER_RUNNING {
						routes[key] = r
					}
				}
				if r.id != "" || r.previous != "" {
					routes[key+c.Name] = r
				}
			}
		}
	}
	w.mu.Lock()
	w.routes = routes
	w.mu.Unlock()
	return nil
}

func (w *worker) retire(p *v1.Pod, i members, box string) error {
	grace := max(int64(0), int64(time.Until(p.DeletionTimestamp.Time).Seconds()+0.99))
	ctx, cancel := context.WithTimeout(w.lifetime, time.Duration(grace)*time.Second+20*time.Second)
	defer cancel()
	for name, instance := range i {
		if instance.State == cri.ContainerState_CONTAINER_RUNNING {
			w.event(p, v1.Container{Name: name}, instance.Metadata.Attempt, v1.EventTypeNormal, "Killing", "Stopping container for Pod deletion")
		}
	}
	if err := w.releasePod(ctx, i, box, grace, p); err != nil {
		return err
	}
	w.forgetLogs(string(p.UID))
	// A controller can hold deletion until it has accounted for the Pod.
	// Publish a terminal phase only after all runtime cleanup succeeded.
	// The API checks the original UID and resource version on this update.
	if len(p.Finalizers) > 0 && !finished(p) {
		terminal := p.DeepCopy()
		terminal.Status.Phase = v1.PodFailed
		terminal.Status.Reason = "Terminated"
		terminal.Status.Message = "Pod deleted before completion"
		terminal.Status.ObservedGeneration = p.Generation
		for n := range terminal.Status.Conditions {
			c := &terminal.Status.Conditions[n]
			if c.Type == v1.PodReady || c.Type == v1.ContainersReady {
				if c.Status != v1.ConditionFalse {
					c.LastTransitionTime = meta.Now()
				}
				c.Status, c.Reason, c.Message = v1.ConditionFalse, "PodFailed", ""
			}
		}
		for _, group := range [][]v1.ContainerStatus{terminal.Status.InitContainerStatuses, terminal.Status.ContainerStatuses} {
			for n := range group {
				c := &group[n]
				c.Ready = false
				if c.State.Running != nil {
					c.State = v1.ContainerState{Terminated: &v1.ContainerStateTerminated{
						Reason: "ContainerStatusUnknown", ExitCode: 137, ContainerID: c.ContainerID,
						StartedAt: c.State.Running.StartedAt, FinishedAt: meta.Now(),
					}}
				}
			}
		}
		if _, err := w.client.Pods(p.Namespace).UpdateStatus(ctx, terminal, meta.UpdateOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
	}
	zero := int64(0)
	err := w.client.Pods(p.Namespace).Delete(ctx, p.Name, meta.DeleteOptions{GracePeriodSeconds: &zero, Preconditions: &meta.Preconditions{UID: &p.UID}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func restart(policy v1.RestartPolicy, code int32) bool {
	return policy == v1.RestartPolicyAlways || (policy == v1.RestartPolicyOnFailure && code != 0)
}
