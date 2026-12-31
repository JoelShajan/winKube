package main

import (
	"context"
	"fmt"
	"time"

	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Reconcile one member independently. The caller commits a single Pod status.
func (w *worker) syncContainer(ctx context.Context, p *v1.Pod, c v1.Container, s *slot, i *cri.Container, prev v1.ContainerStatus, policy v1.RestartPolicy) (v1.ContainerStatus, error) {
	initialReason := "ContainerCreating"
	if len(p.Spec.InitContainers) > 0 {
		initialReason = "PodInitializing"
	}
	if prev.Name == "" {
		prev = waitingStatus(c, initialReason, "")
	}
	if s.last == nil {
		s.last = prev.LastTerminationState.Terminated
	}
	// As in kubelet's prober manager, a non-running member has an
	// explicit false startup verdict, including while init is pending.
	status := v1.ContainerStatus{Name: c.Name, Image: c.Image, RestartCount: prev.RestartCount, Started: new(bool)}
	waiting := func(reason, message string) (v1.ContainerStatus, error) {
		status.State.Waiting = &v1.ContainerStateWaiting{Reason: reason, Message: message}
		status.LastTerminationState.Terminated = s.last
		return status, nil
	}
	if s.pending != nil {
		select {
		case failure := <-s.pending:
			s.pending = nil
			stopping := s.stopping != ""
			if failure != nil {
				if failure.postStartID != "" {
					s.failedPostStart = failure.postStartID
				}
				w.startFailed(p, c, uint32(status.RestartCount), failure)
				s.backoff(failure.reason, failure.message)
				return waiting(failure.reason, failure.message)
			}
			s.failure = nil
			if stopping {
				return prev, nil
			}
			if i == nil || i.State == cri.ContainerState_CONTAINER_CREATED {
				return prev, nil
			}
		default:
			return prev, nil
		}
	}
	if (i == nil || i.State != cri.ContainerState_CONTAINER_RUNNING || i.Id != s.refresh.instance || prev.Image != c.Image) && !s.refresh.drain() {
		return prev, nil
	}
	if i != nil {
		status.ContainerID = w.engine + "://" + i.Id
		status.ImageID = i.ImageRef
		status.RestartCount = int32(i.Metadata.Attempt)
		if i.State == cri.ContainerState_CONTAINER_RUNNING && (s.stopping == i.Id || s.failedPostStart == i.Id) {
			// A stale inventory or failed stop never authorizes readiness.
			if _, err := w.backend.Runtime.StopContainer(ctx, &cri.StopContainerRequest{ContainerId: i.Id}); err != nil {
				return prev, err
			}
			return prev, nil
		}
		s.stopping = ""
		if prev.Image != "" && prev.Image != c.Image {
			if i.State == cri.ContainerState_CONTAINER_RUNNING && c.Lifecycle != nil && c.Lifecycle.PreStop != nil {
				w.beginStop(s, p, c, i, graceSeconds(p, nil))
				prev.Ready = false
				return prev, nil
			}
			w.event(p, c, i.Metadata.Attempt, v1.EventTypeNormal, "Killing", "Container image changed")
			if err := w.remove(ctx, i, 0); err != nil {
				return prev, err
			}
			s.health.reset()
			return prev, nil
		}
		if i.State == cri.ContainerState_CONTAINER_RUNNING {
			w.refreshFiles(p, c, i, &s.refresh)
			started := time.Unix(0, i.CreatedAt)
			status.State.Running = &v1.ContainerStateRunning{StartedAt: meta.NewTime(started)}
			verdict := w.probes(&s.health, c, i.Id, started)
			status.Ready = verdict.ready
			status.Started = &verdict.started
			status.LastTerminationState.Terminated = s.last
			if time.Since(started) > 10*time.Minute {
				s.failures = 0
			}
			unhealthy := s.health.liveness.failed || s.health.startup.failed || s.health.readiness.failed
			if unhealthy && !s.unhealthy {
				w.event(p, c, i.Metadata.Attempt, v1.EventTypeWarning, "Unhealthy", verdict.reason+" check failed")
			}
			s.unhealthy = unhealthy
			if verdict.kill {
				w.event(p, c, i.Metadata.Attempt, v1.EventTypeNormal, "Killing", "Restart required by failed probe")
				pr := c.LivenessProbe
				if !verdict.started {
					pr = c.StartupProbe
				}
				status.Ready = false
				w.beginStop(s, p, c, i, graceSeconds(p, pr))
			}
			return status, nil
		}
		s.health.reset()
		if i.State == cri.ContainerState_CONTAINER_CREATED {
			if err := w.remove(ctx, i, 0); err != nil {
				return prev, err
			}
			return prev, nil
		}
		// Missing or contradictory status must never turn the protobuf zero
		// value for exit code into a successful init container or Job.
		if i.State != cri.ContainerState_CONTAINER_EXITED {
			return waiting("ContainerStatusUnknown", "Waiting for a known runtime state")
		}
		info, err := w.backend.Runtime.ContainerStatus(ctx, &cri.ContainerStatusRequest{ContainerId: i.Id})
		if err != nil {
			return waiting("ContainerStatusUnknown", "Container status unavailable")
		}
		state := info.GetStatus()
		if state.GetId() != i.Id || state.GetState() != cri.ContainerState_CONTAINER_EXITED {
			return waiting("ContainerStatusUnknown", "Waiting for confirmed container exit")
		}
		terminated := &v1.ContainerStateTerminated{ContainerID: status.ContainerID, ExitCode: state.ExitCode, Reason: state.Reason,
			StartedAt: meta.NewTime(time.Unix(0, state.StartedAt)), FinishedAt: meta.NewTime(time.Unix(0, state.FinishedAt))}
		if s.last != nil && s.last.ContainerID == status.ContainerID {
			terminated.Message = s.last.Message
		} else {
			terminated.Message = w.terminationMessage(ctx, p, c, state)
		}
		if s.failedPostStart == i.Id {
			terminated.Reason = "FailedPostStartHook"
			if terminated.ExitCode == 0 {
				terminated.ExitCode = 1
			}
		}
		restartForResize := s.resources.restart == i.Id
		if !restartForResize && !restart(policy, terminated.ExitCode) {
			status.State.Terminated = terminated
			status.LastTerminationState.Terminated = s.last
			return status, nil
		}
		if restartForResize {
			s.last = terminated
			if !w.archived(s, p, c, i) {
				return waiting("ContainerCreating", "Restarting after resize")
			}
		} else if s.last == nil || s.last.ContainerID != status.ContainerID || s.failure == nil {
			s.last = terminated
			w.event(p, c, i.Metadata.Attempt, v1.EventTypeWarning, "BackOff", fmt.Sprintf("Container exited with code %d. Delaying restart", terminated.ExitCode))
			s.backoff("CrashLoopBackOff", fmt.Sprintf("container exited with code %d", terminated.ExitCode))
		}
		if !restartForResize && (!w.archived(s, p, c, i) || (s.failure != nil && time.Now().Before(s.retry))) {
			return waiting(s.failure.reason, s.failure.message)
		}
		if err := w.remove(ctx, i, 0); err != nil {
			return prev, err
		}
		status.RestartCount++
		status.ContainerID = ""
	} else if prev.ContainerID != "" {
		if policy == v1.RestartPolicyNever {
			status.State.Terminated = &v1.ContainerStateTerminated{Reason: "ContainerLost", ExitCode: 137}
			return status, nil
		}
		status.RestartCount++
	}
	if time.Now().Before(s.retry) {
		return waiting(s.failure.reason, s.failure.message)
	}
	s.stopping = ""
	s.failedPostStart = ""
	s.health.reset()
	s.unhealthy = false
	s.archivedID = ""
	w.launch(s, p.DeepCopy(), c, uint32(status.RestartCount))
	return waiting(initialReason, "")
}
