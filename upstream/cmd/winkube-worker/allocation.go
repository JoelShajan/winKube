package main

import (
	"slices"

	v1 "k8s.io/api/core/v1"
	equality "k8s.io/apimachinery/pkg/api/equality"
	podresource "k8s.io/component-helpers/resource"
)

// allocations records the last admitted specification independently of the
// current API request. Starts during a deferred resize must use this copy.
type allocations map[string]v1.ResourceRequirements

func resourcesOf(p *v1.Pod) allocations {
	a := allocations{}
	for _, group := range [][]v1.Container{p.Spec.InitContainers, p.Spec.Containers} {
		for _, c := range group {
			a[c.Name] = c.Resources
		}
	}
	return a
}

func restoreAllocation(p *v1.Pod) allocations {
	a := resourcesOf(p)
	for _, group := range [][]v1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
		for _, s := range group {
			if s.Resources != nil {
				a[s.Name] = *s.Resources
			}
		}
	}
	return a
}

func (a allocations) pod(p *v1.Pod) *v1.Pod {
	if a == nil {
		return p
	}
	copy := *p
	replace := func(group []v1.Container) []v1.Container {
		members := slices.Clone(group)
		for n, c := range group {
			if res, ok := a[c.Name]; ok {
				members[n].Resources = res
			}
		}
		return members
	}
	copy.Spec.Containers = replace(p.Spec.Containers)
	copy.Spec.InitContainers = replace(p.Spec.InitContainers)
	return &copy
}

func requested(p *v1.Pod) v1.ResourceList {
	r := podresource.PodRequests(p, podresource.PodResourcesOptions{})
	r[v1.ResourcePods] = onePod
	return r
}

// Retain the larger request until the running attempt acknowledges a
// decrease. Concurrent grows must not both consume the same free capacity.
func (s *podSlot) reserved(p *v1.Pod) v1.ResourceList {
	if s.allocation == nil {
		s.allocation = restoreAllocation(p)
	}
	held := s.allocation.pod(p)
	// Include the last reported request for each member, even when one
	// sibling shrinks and another grows within the same Pod allocation.
	held.Status.Conditions = nil
	return requests(held)
}

func (s *podSlot) admitResize(p *v1.Pod, held, used, capacity v1.ResourceList) {
	desired := resourcesOf(p)
	s.resize = nil
	for name, member := range s.members {
		if rejected := member.resources.unsupported; rejected != nil && equality.Semantic.DeepEqual(*rejected, desired[name]) {
			s.resize = resizePending(v1.PodReasonInfeasible, "Runtime cannot apply this resource update")
			s.allocation[name] = *member.resources.applied
			return
		}
	}
	if equality.Semantic.DeepEqual(s.allocation, desired) {
		return
	}
	for _, member := range s.members {
		if member.resources.task != nil || member.pending != nil {
			s.resize = resizePending(v1.PodReasonDeferred, "Waiting for an earlier container operation")
			return
		}
	}
	want := requested(p)
	for _, name := range []v1.ResourceName{v1.ResourceCPU, v1.ResourceMemory} {
		q := want[name].DeepCopy()
		if q.Cmp(held[name]) <= 0 {
			continue
		}
		if q.Cmp(capacity[name]) > 0 {
			s.resize = resizePending(v1.PodReasonInfeasible, "Request exceeds node allocatable "+string(name))
			return
		}
		q.Sub(held[name])
		q.Add(used[name])
		if q.Cmp(capacity[name]) > 0 {
			s.resize = resizePending(v1.PodReasonDeferred, "Waiting for available "+string(name))
			return
		}
	}
	for _, name := range []v1.ResourceName{v1.ResourceCPU, v1.ResourceMemory} {
		q := want[name].DeepCopy()
		if q.Cmp(held[name]) > 0 {
			q.Sub(held[name])
			q.Add(used[name])
			used[name] = q
		}
	}
	s.allocation = desired
}

func resizePending(reason, message string) *v1.PodCondition {
	return &v1.PodCondition{Type: v1.PodResizePending, Status: v1.ConditionTrue, Reason: reason, Message: message}
}
