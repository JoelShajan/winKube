package main

import (
	"context"
	"sort"

	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Binding a Pod directly to the node bypasses the scheduler. Check the
// resulting requests before any image, mount or sandbox operation. Existing
// workloads retain their reservations across capacity changes.
func (w *worker) admission(pods map[string]*v1.Pod, live map[string]members, allocatable v1.ResourceList) map[string]v1.ResourceName {
	used := emptyResources()
	var incoming []*v1.Pod
	for uid, p := range pods {
		if finished(p) {
			continue
		}
		s := w.slots[uid]
		if p.DeletionTimestamp != nil || len(live[uid]) > 0 || (s != nil && s.admitted) {
			addResources(used, requests(p))
			continue
		}
		incoming = append(incoming, p)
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
		addResources(next, requests(p))
		uid := string(p.UID)
		for _, k := range placementResources {
			q := next[k]
			if q.Cmp(allocatable[k]) > 0 {
				rejected[uid] = k
				break
			}
		}
		if rejected[uid] == "" {
			used = next
		}
	}
	return rejected
}

// Fail an overcommitted binding so the owning controller can create a replacement.
// The worker cannot move a bound Pod to another node.
func (w *worker) rejectPlacement(ctx context.Context, p *v1.Pod, k v1.ResourceName) error {
	reason := "OutOf" + string(k)
	message := "Insufficient " + string(k) + " on the assigned node"
	p.Status.Phase = v1.PodFailed
	p.Status.ObservedGeneration = p.Generation
	p.Status.Reason = reason
	p.Status.Message = message
	if _, err := w.client.Pods(p.Namespace).UpdateStatus(ctx, p, meta.UpdateOptions{}); err != nil {
		return err
	}
	w.event(p, v1.Container{}, 0, v1.EventTypeWarning, "FailedAdmission", message)
	return nil
}
