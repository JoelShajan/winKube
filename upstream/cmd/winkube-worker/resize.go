package main

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	equality "k8s.io/apimachinery/pkg/api/equality"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Resource operations belong to one runtime attempt. Only the reconciliation
// loop changes this state. An in-flight update holds its own immutable target.
type resourceState struct {
	launched    *v1.ResourceRequirements
	applied     *v1.ResourceRequirements
	id, restart string
	unsupported *v1.ResourceRequirements
	uncertain   bool
	task        *resizeTask
}

type resizeTask struct {
	id     string
	target v1.ResourceRequirements
	cancel context.CancelFunc
	done   <-chan error
}

func (r *resourceState) drain() bool {
	if r.task == nil {
		return true
	}
	r.task.cancel()
	select {
	case <-r.task.done:
		r.task = nil
		return true
	default:
		return false
	}
}

func resizeRestart(c v1.Container, actual v1.ResourceRequirements) bool {
	for _, policy := range c.ResizePolicy {
		key := policy.ResourceName
		if policy.RestartPolicy == v1.RestartContainer && (!actual.Requests[key].Equal(c.Resources.Requests[key]) || !actual.Limits[key].Equal(c.Resources.Limits[key])) {
			return true
		}
	}
	return false
}

func matchesLinux(got, want *cri.LinuxContainerResources) bool {
	return got != nil && got.CpuShares == want.CpuShares && max(got.CpuQuota, 0) == want.CpuQuota && (want.CpuQuota == 0 || got.CpuPeriod == want.CpuPeriod) && got.MemoryLimitInBytes == want.MemoryLimitInBytes
}

// CRI updates are synchronous. Read the settings back from the same running
// attempt before acknowledging the change in the Kubernetes API.
func updateResources(ctx context.Context, client cri.RuntimeServiceClient, id string, target v1.ResourceRequirements) error {
	want := linuxResources(target)
	before, err := client.ContainerStatus(ctx, &cri.ContainerStatusRequest{ContainerId: id})
	if err != nil {
		return err
	}
	current := before.GetStatus()
	if current.GetId() != id || current.GetState() != cri.ContainerState_CONTAINER_RUNNING {
		return status.Error(codes.FailedPrecondition, "container attempt changed")
	}
	if current.GetResources().GetLinux() == nil {
		return status.Error(codes.Unimplemented, "runtime omits live resource settings")
	}
	if matchesLinux(current.Resources.Linux, want) {
		return nil
	}
	_, err = client.UpdateContainerResources(ctx, &cri.UpdateContainerResourcesRequest{ContainerId: id, Linux: want})
	if err != nil {
		return err
	}
	response, err := client.ContainerStatus(ctx, &cri.ContainerStatusRequest{ContainerId: id})
	if err != nil {
		return err
	}
	state := response.GetStatus()
	if state.GetId() != id || state.GetState() != cri.ContainerState_CONTAINER_RUNNING || !matchesLinux(state.GetResources().GetLinux(), want) {
		return status.Error(codes.FailedPrecondition, "runtime has not confirmed the new settings")
	}
	return nil
}

func (w *worker) beginResize(r *resourceState, id string, target v1.ResourceRequirements) {
	// Use the same deadline as the worker reconciliation pass.
	ctx, cancel := context.WithTimeout(w.lifetime, 2*time.Minute)
	done := make(chan error, 1)
	r.task = &resizeTask{id: id, target: target, cancel: cancel, done: done}
	go func() { defer cancel(); done <- updateResources(ctx, w.backend.Runtime, id, target) }()
}

func resizing(err error) *v1.PodCondition {
	condition := &v1.PodCondition{Type: v1.PodResizeInProgress, Status: v1.ConditionTrue}
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			return resizePending(v1.PodReasonInfeasible, "Runtime cannot apply this resource update")
		}
		condition.Reason = v1.PodReasonError
		condition.Message = "Runtime could not confirm the requested resources"
	}
	return condition
}

func (w *worker) syncResources(p *v1.Pod, c v1.Container, s *slot, i *cri.Container, prev v1.ContainerStatus, next *v1.ContainerStatus) *v1.PodCondition {
	r := &s.resources
	next.AllocatedResources = c.Resources.Requests.DeepCopy()
	if next.State.Running == nil || i == nil || i.State != cri.ContainerState_CONTAINER_RUNNING || next.ContainerID != w.engine+"://"+i.Id {
		if next.State.Terminated != nil {
			next.Resources = prev.Resources
		}
		if r.restart != "" || r.task != nil {
			return resizing(nil)
		}
		return nil
	}
	if r.id != i.Id {
		r.id = i.Id
		r.restart = ""
		r.unsupported = nil
		r.uncertain = false
		r.applied = r.launched
		r.launched = nil
		if r.applied == nil && prev.ContainerID == next.ContainerID {
			r.applied = prev.Resources
			// A worker may exit between the runtime update and its status write.
			for _, cond := range p.Status.Conditions {
				if cond.Type == v1.PodResizeInProgress && cond.Status == v1.ConditionTrue {
					r.uncertain = true
				}
			}
		}
		if r.applied == nil {
			r.applied = c.Resources.DeepCopy()
		}
	}
	next.Resources = r.applied
	if task := r.task; task != nil {
		select {
		case err := <-task.done:
			r.task = nil
			if task.id == i.Id {
				if err != nil {
					// A transport error may arrive after the engine committed
					// the update. Recheck even if the next spec rolls it back.
					r.uncertain = status.Code(err) != codes.Unimplemented
					if !r.uncertain {
						r.unsupported = &task.target
						next.AllocatedResources = r.applied.Requests.DeepCopy()
					}
					return resizing(err)
				}
				r.uncertain = false
				r.applied = &task.target
				w.event(p, c, i.Metadata.Attempt, v1.EventTypeNormal, "ContainerResized", "Runtime confirmed the new container resources")
				next.Resources = r.applied
			}
		default:
			return resizing(nil)
		}
	}
	if r.unsupported != nil {
		if equality.Semantic.DeepEqual(*r.unsupported, c.Resources) {
			next.AllocatedResources = r.applied.Requests.DeepCopy()
			return resizePending(v1.PodReasonInfeasible, "Runtime cannot apply this resource update")
		}
	}
	if !r.uncertain && equality.Semantic.DeepEqual(*r.applied, c.Resources) {
		return nil
	}
	if s.pending != nil || s.stopping != "" {
		return resizing(nil)
	}
	if resizeRestart(c, *r.applied) {
		r.restart = i.Id
		next.Ready = false
		w.event(p, c, i.Metadata.Attempt, v1.EventTypeNormal, "Killing", "Restart required by container resize policy")
		w.beginStop(s, p, c, i, graceSeconds(p, nil))
		return resizing(nil)
	}
	// Memory requests are scheduling reservations. Equivalent CPU values can
	// also map to the same shares and quota after Linux minimums are applied.
	if !r.uncertain && matchesLinux(linuxResources(*r.applied), linuxResources(c.Resources)) {
		r.applied = c.Resources.DeepCopy()
		next.Resources = r.applied
		return nil
	}
	if !w.backend.Capabilities().ContainerResize {
		r.unsupported = c.Resources.DeepCopy()
		next.AllocatedResources = r.applied.Requests.DeepCopy()
		return resizePending(v1.PodReasonInfeasible, "Provider lacks live resource updates")
	}
	w.beginResize(r, i.Id, c.Resources)
	return resizing(nil)
}

func setResizeCondition(p *v1.Pod, next *v1.PodStatus, resize *v1.PodCondition) {
	if resize == nil || next.Phase == v1.PodFailed || next.Phase == v1.PodSucceeded {
		return
	}
	condition := *resize
	condition.ObservedGeneration = p.Generation
	condition.LastTransitionTime = meta.Now()
	for _, old := range p.Status.Conditions {
		if old.Type == condition.Type && old.Status == condition.Status {
			condition.LastTransitionTime = old.LastTransitionTime
		}
	}
	next.Conditions = append(next.Conditions, condition)
}
