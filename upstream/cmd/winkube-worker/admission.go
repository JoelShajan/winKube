package main

import (
	"context"
	"k8s.io/utils/ptr"
	"sort"

	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	scheduler "k8s.io/kube-scheduler/framework"
)

// Binding a Pod directly to the node bypasses the scheduler. Check the
// resulting requests before any image, mount or sandbox operation. Existing
// workloads retain their reservations across capacity changes.
func (w *worker) admission(pods map[string]*v1.Pod, live map[string]members, allocatable v1.ResourceList) map[string]v1.ResourceName {
	used := emptyResources()
	ports := scheduler.HostPortInfo{}
	var incoming, existing []*v1.Pod
	reservations := map[string]v1.ResourceList{}
	for uid, p := range pods {
		if finished(p) {
			continue
		}
		s := w.slots[uid]
		if p.DeletionTimestamp != nil || len(live[uid]) > 0 || (s != nil && s.admitted) {
			reservePorts(ports, p)
			if s != nil && p.DeletionTimestamp == nil {
				held := s.reserved(p)
				reservations[uid] = held
				addResources(used, held)
				existing = append(existing, p)
			} else {
				addResources(used, requests(p))
			}
			continue
		}
		incoming = append(incoming, p)
	}
	// The highest priority resize gets the first chance to reserve available capacity.
	sort.Slice(existing, func(i, j int) bool {
		a, b := existing[i], existing[j]
		if left, right := ptr.Deref(a.Spec.Priority, 0), ptr.Deref(b.Spec.Priority, 0); left != right {
			return left > right
		}
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return a.UID < b.UID
	})
	for _, p := range existing {
		uid := string(p.UID)
		w.slots[uid].admitResize(p, reservations[uid], used, allocatable)
	}
	// Make the result independent of the order of a Kubernetes list or Go map.
	sort.Slice(incoming, func(i, j int) bool {
		a, b := incoming[i], incoming[j]
		if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.UID < b.UID
		}
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	})
	rejected := map[string]v1.ResourceName{}
	for _, p := range incoming {
		next := used.DeepCopy()
		ask := requests(p)
		addResources(next, ask)
		uid := string(p.UID)
		for _, k := range resourceNames(ask) {
			q := next[k]
			if q.Cmp(allocatable[k]) > 0 {
				rejected[uid] = k
				break
			}
		}
		if rejected[uid] == "" && !reservePorts(ports, p) {
			rejected[uid] = "hostPort"
		}
		if rejected[uid] == "" {
			used = next
		}
	}
	return rejected
}

// The last API snapshot can predate a shutdown. Retain observed exit
// details, but do not infer an exit code for a missing container.
func failedPod(p *v1.Pod, reason, message string) *v1.Pod {
	terminal := p.DeepCopy()
	s := &terminal.Status
	s.Phase, s.ObservedGeneration = v1.PodFailed, p.Generation
	s.Reason, s.Message = reason, message
	s.PodIP, s.PodIPs = "", nil
	s.HostIP, s.HostIPs = "", nil
	for i := range s.Conditions {
		c := &s.Conditions[i]
		switch c.Type {
		case v1.PodReady, v1.ContainersReady, v1.PodReadyToStartContainers:
			if c.Status != v1.ConditionFalse {
				c.LastTransitionTime = meta.Now()
			}
			c.Status, c.Reason, c.Message = v1.ConditionFalse, "PodFailed", ""
			c.ObservedGeneration = p.Generation
		}
	}
	for _, group := range [][]v1.ContainerStatus{s.InitContainerStatuses, s.ContainerStatuses, s.EphemeralContainerStatuses} {
		for i := range group {
			c := &group[i]
			c.Ready, c.Started = false, new(bool)
			if c.State.Terminated == nil {
				c.ContainerID = ""
				c.State = v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: reason, Message: message}}
			}
		}
	}
	return terminal
}

// Fail an overcommitted binding so the owning controller can create a replacement.
// The worker cannot move a bound Pod to another node.
func (w *worker) rejectPlacement(ctx context.Context, p *v1.Pod, k v1.ResourceName) error {
	reason := "OutOf" + string(k)
	message := "Insufficient " + string(k) + " on the assigned node"
	terminal := failedPod(p, reason, message)
	if _, err := w.client.Pods(p.Namespace).UpdateStatus(ctx, terminal, meta.UpdateOptions{}); err != nil {
		return err
	}
	w.event(p, v1.Container{}, 0, v1.EventTypeWarning, "FailedAdmission", message)
	return nil
}
