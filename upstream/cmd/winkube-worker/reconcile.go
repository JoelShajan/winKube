package main

import (
	"context"
	"fmt"
	"log"
	"reflect"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type slot struct {
	pending  <-chan *failure
	retiring <-chan error
	cancel   context.CancelFunc
	retry    time.Time
	failures int
	failure  *failure
	health   health
	last     *v1.ContainerStateTerminated
}

func (s *slot) backoff(reason, message string) {
	s.failure = &failure{reason, message}
	s.retry = time.Now().Add(time.Duration(min(300, 2<<min(s.failures, 8))) * time.Second)
	s.failures++
}

func (w *worker) reconcile(ctx context.Context) error {
	list, err := w.client.Pods("").List(ctx, meta.ListOptions{FieldSelector: "spec.nodeName=" + nodeName})
	if err != nil {
		return err
	}
	live, boxes, err := w.inventory(ctx)
	if err != nil {
		return err
	}
	pods := map[string]*v1.Pod{}
	for i := range list.Items {
		p := &list.Items[i]
		if p.Spec.NodeName == nodeName {
			pods[string(p.UID)] = p
		}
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
		if s.pending != nil {
			s.cancel()
			select {
			case <-s.pending:
				delete(w.slots, uid)
			default:
			}
			// Refresh the provider inventory once the cancelled start ends.
			delete(boxes, uid)
			delete(pods, uid)
			continue
		}
		delete(w.slots, uid)
	}
	for uid, box := range boxes {
		if pods[uid] == nil {
			if err := w.release(ctx, live[uid], box, 0); err != nil {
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
			w.slots[uid] = &slot{retiring: done}
			box := boxes[uid]
			go func() { done <- w.retire(p, i, box) }()
			continue
		}
		if w.slots[uid] == nil {
			w.slots[uid] = &slot{}
		}
		s := w.slots[uid]
		if i != nil && len(p.Spec.Containers) == 1 {
			routes[p.Namespace+"/"+p.Name] = route{container: p.Spec.Containers[0].Name, id: i.Id, uid: uid}
		}
		if p.Status.Phase == v1.PodSucceeded || p.Status.Phase == v1.PodFailed {
			continue
		}
		if err := w.syncPod(ctx, p, s, i); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	w.mu.Lock()
	w.routes = routes
	w.mu.Unlock()
	owned := map[string]string{}
	for uid, i := range live {
		if p := pods[uid]; p != nil && p.DeletionTimestamp == nil && i.State == cri.ContainerState_CONTAINER_RUNNING {
			owned[uid] = i.Annotations[network.PodAddress]
		}
	}
	return w.syncNetwork(ctx, owned, pods)
}

func (w *worker) retire(p *v1.Pod, i *cri.Container, box string) error {
	grace := max(int64(0), int64(time.Until(p.DeletionTimestamp.Time).Seconds()+0.99))
	ctx, cancel := context.WithTimeout(w.lifetime, time.Duration(grace)*time.Second+20*time.Second)
	defer cancel()
	if err := w.release(ctx, i, box, grace); err != nil {
		return err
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

func (w *worker) syncPod(ctx context.Context, p *v1.Pod, s *slot, i *cri.Container) error {
	c := p.Spec.Containers[0]
	var prev v1.ContainerStatus
	if len(p.Status.ContainerStatuses) > 0 {
		prev = p.Status.ContainerStatuses[0]
	}
	count := prev.RestartCount
	if s.last == nil {
		s.last = prev.LastTerminationState.Terminated
	}
	if i != nil && i.State == cri.ContainerState_CONTAINER_RUNNING && i.Annotations[network.PodAddress] != p.Status.PodIP {
		p.Status.PodIP = i.Annotations[network.PodAddress]
		p.Status.PodIPs = nil
		if p.Status.PodIP != "" {
			p.Status.PodIPs = []v1.PodIP{{IP: p.Status.PodIP}}
		}
		// Ensure a changed address is sent even when readiness did not change.
		p.Status.HostIP = ""
	}
	status := v1.ContainerStatus{Name: c.Name, Image: c.Image, RestartCount: count}
	waiting := func(reason, message string) error {
		status.State = v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: reason, Message: message}}
		status.LastTerminationState.Terminated = s.last
		return w.report(ctx, p, status, v1.PodPending, reason, message)
	}
	if s.pending != nil {
		select {
		case failure := <-s.pending:
			s.pending = nil
			if failure != nil {
				s.backoff(failure.reason, failure.message)
				return waiting(failure.reason, failure.message)
			}
			s.failure = nil
			if i == nil || i.State == cri.ContainerState_CONTAINER_CREATED {
				return nil
			}
		default:
			return nil
		}
	}
	if err := validate(p, w.backend.Capabilities()); err != nil {
		if i != nil {
			if err := w.remove(ctx, i, 0); err != nil {
				return err
			}
		}
		return waiting("UnsupportedSpec", err.Error())
	}
	if i != nil {
		status.ContainerID = w.engine + "://" + i.Id
		status.ImageID = i.ImageRef
		status.RestartCount = int32(i.Metadata.Attempt)
		if prev.Image != "" && prev.Image != c.Image {
			if err := w.remove(ctx, i, 0); err != nil {
				return err
			}
			s.health = health{}
			return nil
		}
		if i.State == cri.ContainerState_CONTAINER_RUNNING {
			started := time.Unix(0, i.CreatedAt)
			status.State.Running = &v1.ContainerStateRunning{StartedAt: meta.NewTime(started)}
			verdict := w.probes(ctx, &s.health, c, i.Id, started)
			status.Ready = verdict.ready
			status.Started = &verdict.started
			status.LastTerminationState.Terminated = s.last
			if time.Since(started) > 10*time.Minute {
				s.failures = 0
			}
			if verdict.kill {
				grace := int64(30)
				if p.Spec.TerminationGracePeriodSeconds != nil {
					grace = *p.Spec.TerminationGracePeriodSeconds
				}
				_, err := w.backend.Runtime.StopContainer(ctx, &cri.StopContainerRequest{ContainerId: i.Id, Timeout: grace})
				if err != nil {
					return err
				}
			}
			return w.report(ctx, p, status, v1.PodRunning, verdict.reason, "")
		}
		if i.State == cri.ContainerState_CONTAINER_CREATED {
			if err := w.remove(ctx, i, 0); err != nil {
				return err
			}
			return nil
		}
		info, err := w.backend.Runtime.ContainerStatus(ctx, &cri.ContainerStatusRequest{ContainerId: i.Id})
		if err != nil {
			return err
		}
		state := info.Status
		terminated := &v1.ContainerStateTerminated{ContainerID: status.ContainerID, ExitCode: state.ExitCode, Reason: state.Reason,
			StartedAt: meta.NewTime(time.Unix(0, state.StartedAt)), FinishedAt: meta.NewTime(time.Unix(0, state.FinishedAt))}
		if !restart(p.Spec.RestartPolicy, state.ExitCode) {
			phase := v1.PodSucceeded
			if state.ExitCode != 0 {
				phase = v1.PodFailed
			}
			status.State.Terminated = terminated
			status.LastTerminationState.Terminated = s.last
			return w.report(ctx, p, status, phase, state.Reason, "")
		}
		if s.last == nil || s.last.ContainerID != status.ContainerID {
			s.last = terminated
			s.backoff("CrashLoopBackOff", fmt.Sprintf("container exited with code %d", state.ExitCode))
		}
		if time.Now().Before(s.retry) {
			return waiting(s.failure.reason, s.failure.message)
		}
		if err := w.remove(ctx, i, 0); err != nil {
			return err
		}
		status.RestartCount++
		status.ContainerID = ""
	} else if prev.ContainerID != "" {
		if p.Spec.RestartPolicy == v1.RestartPolicyNever {
			status.State.Terminated = &v1.ContainerStateTerminated{Reason: "ContainerLost", ExitCode: 137}
			return w.report(ctx, p, status, v1.PodFailed, "ContainerLost", "")
		}
		status.RestartCount++
	}
	if time.Now().Before(s.retry) {
		return waiting(s.failure.reason, s.failure.message)
	}
	if err := waiting("ContainerCreating", ""); err != nil {
		return err
	}
	w.launch(s, p.DeepCopy(), uint32(status.RestartCount))
	return nil
}

func (w *worker) report(ctx context.Context, p *v1.Pod, status v1.ContainerStatus, phase v1.PodPhase, reason, message string) error {
	now := meta.Now()
	conditions := []v1.PodCondition{}
	for _, old := range p.Status.Conditions {
		if old.Type != v1.PodReady && old.Type != v1.ContainersReady && old.Type != v1.PodInitialized {
			conditions = append(conditions, old)
		}
	}
	for _, kind := range []v1.PodConditionType{v1.PodInitialized, v1.ContainersReady, v1.PodReady} {
		v := v1.PodCondition{Type: kind, Status: v1.ConditionFalse, LastTransitionTime: now, Reason: reason, Message: message}
		if status.Ready {
			v.Status = v1.ConditionTrue
		}
		if kind == v1.PodInitialized {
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
	statuses := []v1.ContainerStatus{status}
	if reflect.DeepEqual(p.Status.Conditions, conditions) && reflect.DeepEqual(p.Status.ContainerStatuses, statuses) && p.Status.Phase == phase && p.Status.HostIP != "" {
		return nil
	}
	p.Status.Conditions = conditions
	p.Status.ContainerStatuses = statuses
	p.Status.Phase = phase
	p.Status.HostIP = "127.0.0.1"
	if p.Status.StartTime == nil {
		p.Status.StartTime = &now
	}
	_, err := w.client.Pods(p.Namespace).UpdateStatus(ctx, p, meta.UpdateOptions{})
	return err
}
