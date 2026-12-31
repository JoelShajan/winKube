package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	kubecontainer "k8s.io/kubernetes/pkg/kubelet/container"
)

// Compare elapsed seconds to avoid overflowing a duration on long deadlines.
// A spec update changes the limit, never the start of the interval.
func pastDeadline(p *v1.Pod, now time.Time) bool {
	limit := p.Spec.ActiveDeadlineSeconds
	return limit != nil && !p.Status.StartTime.IsZero() && int64(now.Sub(p.Status.StartTime.Time)/time.Second) >= *limit
}

// stopMembers shares a single grace period across the Pod. An application
// preStop can still reach its sidecars. Stop those in reverse init order.
func (w *worker) stopMembers(ctx context.Context, p *v1.Pod, live members, prior *podSlot, deadline time.Time) error {
	specs := map[string]v1.Container{}
	var sidecars []v1.Container
	for _, c := range p.Spec.Containers {
		specs[c.Name] = c
	}
	for _, c := range p.Spec.InitContainers {
		if podutil.IsRestartableInitContainer(&c) {
			sidecars = append(sidecars, c)
		}
		specs[c.Name] = c
	}
	stop := func(name string, i *cri.Container) error {
		if i == nil || i.State != cri.ContainerState_CONTAINER_RUNNING {
			return nil
		}
		c := specs[name]
		// Never send a hook to an unverified attempt or repeat a probe stop.
		if i.GetMetadata().GetName() != name || i.Labels[contract.PodUID] != string(p.UID) || i.Labels[contract.Cluster] != w.owner || i.Labels[contract.Node] != w.name() {
			c.Lifecycle = nil
		}
		if prior != nil {
			if s := prior.members[name]; s != nil && s.stopping == i.Id {
				c.Lifecycle = nil
			}
		}
		return w.stopAttempt(ctx, p, c, i, deadline)
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(live))
	for name, i := range live {
		c := specs[name]
		if !podutil.IsRestartableInitContainer(&c) {
			wg.Go(func() { errs <- stop(name, i) })
		}
	}
	wg.Wait()
	close(errs)
	var failures []error
	for err := range errs {
		if err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	for n := len(sidecars) - 1; n >= 0; n-- {
		name := sidecars[n].Name
		if err := stop(name, live[name]); err != nil {
			return err
		}
	}
	return nil
}

// A completion prevents new attempts while starts drain and the runtime
// stops remaining members. Keep exited containers for logs until deletion.
type completion struct {
	status      v1.PodStatus
	initialized bool
	deadline    meta.Time
	stopping    <-chan error
}

func (s *podSlot) complete(p *v1.Pod, next v1.PodStatus, initialized bool) {
	s.finishing = &completion{status: *next.DeepCopy(), initialized: initialized,
		deadline: meta.NewTime(time.Now().Add(time.Duration(graceSeconds(p, nil)) * time.Second))}
}

// Poll from the reconciliation loop. A stop may have completed after the
// inventory read, so always take another snapshot before publishing exits.
func (f *completion) busy() bool {
	if f == nil || f.stopping == nil {
		return false
	}
	select {
	case err := <-f.stopping:
		f.stopping = nil
		if err != nil {
			log.Printf("stop remaining Pod containers: %v", err)
		}
	default:
	}
	return true
}

func (w *worker) finishPod(ctx context.Context, p *v1.Pod, s *podSlot, live members) error {
	f := s.finishing
	if f.busy() || s.drainStarts(true, &f.deadline) {
		return nil
	}
	for _, i := range live {
		switch i.State {
		case cri.ContainerState_CONTAINER_RUNNING:
			done := make(chan error, 1)
			f.stopping = done
			pod := p.DeepCopy()
			go func() {
				stop, cancel := context.WithDeadline(w.lifetime, cleanupDeadline(f.deadline.Time))
				defer cancel()
				done <- w.stopMembers(stop, pod, live, s, f.deadline.Time)
			}()
			return nil
		case cri.ContainerState_CONTAINER_CREATED:
			// A cancelled start can leave a created but unstarted attempt.
			return w.remove(ctx, i, 0)
		case cri.ContainerState_CONTAINER_EXITED:
		default:
			return nil
		}
	}
	next := &f.status
	for _, group := range [][]v1.ContainerStatus{next.InitContainerStatuses, next.ContainerStatuses, next.EphemeralContainerStatuses} {
		for n := range group {
			status := &group[n]
			i := live[status.Name]
			if i == nil {
				if status.State.Running != nil {
					status.State = v1.ContainerState{Terminated: &v1.ContainerStateTerminated{Reason: "ContainerLost", ExitCode: 137, ContainerID: status.ContainerID}}
					status.Ready, status.Started = false, new(bool)
				}
				continue
			}
			if status.State.Terminated != nil && status.ContainerID == w.engine+"://"+i.Id {
				continue
			}
			c := kubecontainer.GetContainerSpec(p, status.Name)
			if c == nil {
				continue
			}
			member := s.members[status.Name]
			if member == nil {
				member = &slot{}
			}
			status.Image = c.Image
			result, err := w.syncContainer(ctx, p, *c, member, i, *status, v1.RestartPolicyNever)
			if err != nil {
				return err
			}
			if result.State.Terminated == nil {
				return nil
			}
			*status = result
		}
	}
	w.publishPodRoutes(p, next, live)
	return w.report(ctx, p, *next, f.initialized, false, string(next.Phase), "")
}

// Use the same runtime cleanup allowance as graceful Pod deletion.
func cleanupDeadline(deadline time.Time) time.Time {
	if now := time.Now(); deadline.Before(now) {
		deadline = now
	}
	return deadline.Add(20 * time.Second)
}
