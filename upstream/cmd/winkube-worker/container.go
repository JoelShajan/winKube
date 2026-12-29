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
	status := v1.ContainerStatus{Name: c.Name, Image: c.Image, RestartCount: prev.RestartCount}
	waiting := func(reason, message string) (v1.ContainerStatus, error) {
		status.State.Waiting = &v1.ContainerStateWaiting{Reason: reason, Message: message}
		status.LastTerminationState.Terminated = s.last
		return status, nil
	}
	if s.pending != nil {
		select {
		case failure := <-s.pending:
			s.pending = nil
			if failure != nil {
				w.startFailed(p, c, uint32(status.RestartCount), failure)
				s.backoff(failure.reason, failure.message)
				return waiting(failure.reason, failure.message)
			}
			s.failure = nil
			if i == nil || i.State == cri.ContainerState_CONTAINER_CREATED {
				return prev, nil
			}
		default:
			return prev, nil
		}
	}
	if i != nil {
		status.ContainerID = w.engine + "://" + i.Id
		status.ImageID = i.ImageRef
		status.RestartCount = int32(i.Metadata.Attempt)
		if prev.Image != "" && prev.Image != c.Image {
			w.event(p, c, i.Metadata.Attempt, v1.EventTypeNormal, "Killing", "Container image changed")
			if err := w.remove(ctx, i, 0); err != nil {
				return prev, err
			}
			s.health = health{}
			return prev, nil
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
			unhealthy := s.health.liveness.failed || s.health.startup.failed || s.health.readiness.failed
			if unhealthy && !s.unhealthy {
				w.event(p, c, i.Metadata.Attempt, v1.EventTypeWarning, "Unhealthy", verdict.reason+" check failed")
			}
			s.unhealthy = unhealthy
			if verdict.kill {
				w.event(p, c, i.Metadata.Attempt, v1.EventTypeNormal, "Killing", "Restart required by failed probe")
				grace := int64(30)
				if p.Spec.TerminationGracePeriodSeconds != nil {
					grace = *p.Spec.TerminationGracePeriodSeconds
				}
				_, err := w.backend.Runtime.StopContainer(ctx, &cri.StopContainerRequest{ContainerId: i.Id, Timeout: grace})
				if err != nil {
					return prev, err
				}
			}
			return status, nil
		}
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
		if !restart(policy, state.ExitCode) {
			status.State.Terminated = terminated
			status.LastTerminationState.Terminated = s.last
			return status, nil
		}
		if s.last == nil || s.last.ContainerID != status.ContainerID || s.failure == nil {
			s.last = terminated
			w.event(p, c, i.Metadata.Attempt, v1.EventTypeWarning, "BackOff", fmt.Sprintf("Container exited with code %d. Delaying restart", state.ExitCode))
			s.backoff("CrashLoopBackOff", fmt.Sprintf("container exited with code %d", state.ExitCode))
		}
		if !w.archived(s, p, c, i) || (s.failure != nil && time.Now().Before(s.retry)) {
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
	s.health = health{}
	s.unhealthy = false
	s.archivedID = ""
	w.launch(s, p.DeepCopy(), c, uint32(status.RestartCount))
	return waiting(initialReason, "")
}
