package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type podSlot struct {
	allocation   allocations
	resize       *v1.PodCondition
	box          sandboxRef
	members      map[string]*slot
	retiring     <-chan error
	finishing    *completion
	stoppedBox   string
	rejected     bool
	admitted     bool
	mountBlocked bool
}

type slot struct {
	resources                 resourceState
	refresh                   volumeRefresh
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
	// Match the default kubelet crash loop schedule, without the optional
	// reduced decay feature gate. Stop doubling when the maximum is reached.
	delay := 10 * time.Second
	for n := 0; n < s.failures && delay < 5*time.Minute; n++ {
		delay *= 2
	}
	s.retry = time.Now().Add(min(delay, 5*time.Minute))
	s.failures++
}

// An inventory read may race an in-flight sandbox creation. Wait for the
// next snapshot after a start completes before adopting a different ID.
// During graceful deletion, join an existing stop until the grace expires.
// Canceling its exec request does not stop the command inside the container.
func (s *podSlot) drainStarts(cancel bool, deletion *meta.Time) bool {
	pending := false
	for _, member := range s.members {
		member.health.reset()
		if !member.resources.drain() {
			pending = true
		}
		if !member.refresh.drain() {
			pending = true
		}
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
		if cancel && (member.stopping == "" || deletion == nil || !time.Now().Before(deletion.Time)) {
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
	if s.drainStarts(unready, nil) {
		return false, nil
	}
	if unready {
		if err := w.release(ctx, items, box.Id, 0); err != nil {
			return false, err
		}
		box = nil
	}
	s.members = map[string]*slot{}
	s.box.images = nil
	s.box.id = box.GetId()
	return !unready, nil
}

// A busy Pod can exhaust its status retries. Keep processing the remaining
// Pods and refreshing metrics from the validated runtime inventory.
func statusError(p *v1.Pod, err error) error {
	if apierrors.IsConflict(err) {
		log.Printf("deferring status for Pod %s after a conflict", p.UID)
		return nil
	}
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// StopPodSandbox releases the network. Keep the stopped containers and
// sandbox metadata available for logs until deletion. Run before starting
// replacements on any node because they can share the same address pool.
func (w *worker) stopCompleted(ctx context.Context, view *nodeView) error {
	var failures []error
	for uid, box := range view.boxes {
		p := view.pods[uid]
		if p == nil || p.DeletionTimestamp != nil || !finished(p) || box.State != cri.PodSandboxState_SANDBOX_READY {
			continue
		}
		s := w.slots[uid]
		if s == nil {
			s = &podSlot{box: sandboxRef{id: box.Id}, members: map[string]*slot{}}
			w.slots[uid] = s
		}
		if s.stoppedBox == box.Id || s.retiring != nil || s.drainStarts(false, nil) {
			continue
		}
		exited := true
		for _, c := range view.live[uid] {
			if c.State != cri.ContainerState_CONTAINER_EXITED {
				exited = false
				break
			}
		}
		if !exited {
			continue
		}
		if _, err := w.backend.Runtime.StopPodSandbox(ctx, &cri.StopPodSandboxRequest{PodSandboxId: box.Id}); err != nil {
			failures = append(failures, fmt.Errorf("stop completed sandbox for Pod %s: %w", uid, err))
			continue
		}
		s.stoppedBox = box.Id
	}
	return errors.Join(failures...)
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
		for uid, items := range live {
			if len(items) > 0 && pods[uid] != nil && w.slots[uid] == nil {
				w.slots[uid] = &podSlot{box: sandboxRef{id: boxes[uid].GetId()}, members: map[string]*slot{}, admitted: true}
			}
		}
		current, err := w.placementBudget(ctx, pods, *budget)
		if err != nil {
			return err
		}
		rejected = w.admission(pods, live, current)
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
					s.retiring = nil
				} else {
					delete(w.slots, uid)
				}
			default:
			}
			delete(boxes, uid)
			delete(pods, uid)
			continue
		}
		var deletion *meta.Time
		if p := pods[uid]; p != nil {
			deletion = p.DeletionTimestamp
		}
		if s.finishing.busy() || s.drainStarts(true, deletion) {
			// Refresh the provider inventory once the cancelled start ends.
			delete(boxes, uid)
			delete(pods, uid)
			continue
		}
		w.identity.forget(types.UID(uid))
		if pods[uid] == nil {
			delete(w.slots, uid)
			w.forgetLogs(uid)
		}
	}
	for uid, box := range boxes {
		if pods[uid] == nil {
			if err := w.release(ctx, live[uid], box.Id, 0); err != nil {
				return err
			}
		}
	}
	retained := make(map[string]bool, len(pods))
	for uid, p := range pods {
		i := live[uid]
		if p.DeletionTimestamp != nil {
			// Stop asynchronously. A slow SIGTERM handler must not block
			// another Pod's status, probes or image pull.
			done := make(chan error, 1)
			prior := w.slots[uid]
			if prior == nil {
				prior = &podSlot{}
				w.slots[uid] = prior
			}
			prior.retiring = done
			box := boxes[uid].GetId()
			go func() { done <- w.retire(p, i, box, prior) }()
			continue
		}
		if k := rejected[uid]; k != "" {
			if err := statusError(p, w.rejectPlacement(ctx, p, k)); err != nil {
				return err
			}
			continue
		}
		if w.slots[uid] == nil {
			w.slots[uid] = &podSlot{members: map[string]*slot{}, box: sandboxRef{id: boxes[uid].GetId()}}
		}
		s := w.slots[uid]
		if s.finishing == nil && !finished(p) && pastDeadline(p, time.Now()) {
			next := p.Status
			next.Phase = v1.PodFailed
			next.Reason = "DeadlineExceeded"
			next.Message = "Pod was active on the node longer than the specified deadline"
			w.event(p, v1.Container{}, 0, v1.EventTypeNormal, next.Reason, next.Message)
			s.complete(p, next, wasInitialized(p))
		}
		if s.finishing != nil && !finished(p) {
			if err := statusError(p, w.finishPod(ctx, p, s, i)); err != nil {
				return err
			}
			retained[uid] = true
			continue
		}
		if budget != nil && !finished(p) {
			s.admitted = true
			if s.allocation == nil {
				s.allocation = resourcesOf(p)
			}
		}
		features := w.features()
		if _, ok := w.backend.Extensions.(contract.ProjectionUpdater); !ok {
			features.LiveFiles = false
		}
		invalid := validate(p, features)
		if errors.Is(invalid, errSysctl) && !finished(p) && p.Status.Phase != v1.PodRunning && boxes[uid] == nil && len(i) == 0 && !s.drainStarts(true, nil) {
			rejected := failedPod(p, "SysctlForbidden", errSysctl.Error())
			if _, err := w.client.Pods(p.Namespace).UpdateStatus(ctx, rejected, meta.UpdateOptions{}); err != nil {
				if err := statusError(p, err); err != nil {
					return err
				}
			} else {
				w.event(p, v1.Container{}, 0, v1.EventTypeWarning, "SysctlForbidden", errSysctl.Error())
			}
			continue
		}
		if errors.Is(invalid, errSysctl) && finished(p) {
			continue
		}
		if invalid == nil {
			invalid = w.validateNodePorts(p)
		}
		if view.unsupportedPolicy[uid] || (w.network != nil && w.network.isolatedHosts[uid]) {
			invalid = capability(false, "NetworkPolicy")
		}
		if err := invalid; err != nil {
			if !s.rejected {
				w.event(p, v1.Container{}, 0, v1.EventTypeWarning, "UnsupportedSpec", "The worker does not support a requested Pod setting")
				s.rejected = true
			}
			delete(live, uid)
			if !s.drainStarts(true, nil) {
				w.identity.forget(p.UID)
				if boxes[uid] != nil {
					if err := w.release(ctx, i, boxes[uid].Id, 0); err != nil {
						return err
					}
					delete(w.slots, uid)
				}
			}
			if err := statusError(p, w.syncPod(ctx, p, s, nil, err)); err != nil {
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
			if block == nil && w.identity != nil && w.events != nil {
				slots := (*budget)[v1.ResourcePods]
				w.identity.track(p, w.events.recorder, slots.Value())
			}
			if err := statusError(p, w.syncPod(ctx, p, s, i, block)); err != nil {
				return err
			}
			if block != nil {
				continue
			}
		} else {
			if finished(p) && !s.drainStarts(true, nil) {
				w.identity.forget(p.UID)
			}
			// Restore routes for completed Pods after a worker restart.
			w.publishPodRoutes(p, &p.Status, i)
		}
		retained[uid] = true
	}
	w.mu.Lock()
	maps.DeleteFunc(w.routes, func(_ string, r route) bool { return !retained[r.uid] })
	w.mu.Unlock()
	return nil
}

func (w *worker) retire(p *v1.Pod, i members, box string, prior *podSlot) error {
	grace := max(int64(0), int64(time.Until(p.DeletionTimestamp.Time).Seconds()+0.99))
	ctx, cancel := context.WithDeadline(w.lifetime, cleanupDeadline(p.DeletionTimestamp.Time))
	defer cancel()
	for name, instance := range i {
		if instance.State == cri.ContainerState_CONTAINER_RUNNING {
			w.event(p, v1.Container{Name: name}, instance.Metadata.Attempt, v1.EventTypeNormal, "Killing", "Stopping container for Pod deletion")
		}
	}
	if err := w.releasePod(ctx, i, box, grace, p, prior); err != nil {
		return err
	}
	w.forgetLogs(string(p.UID))
	// A controller can hold deletion until it has accounted for the Pod.
	// Publish a terminal phase only after all runtime cleanup succeeded.
	// The API checks the original UID and resource version on this update.
	if len(p.Finalizers) > 0 && !finished(p) {
		terminal := failedPod(p, "Terminated", "Pod deleted before completion")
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
