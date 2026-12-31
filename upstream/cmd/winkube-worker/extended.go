package main

import (
	"context"
	"k8s.io/apimachinery/pkg/api/resource"
	"slices"

	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	helper "k8s.io/kubernetes/pkg/apis/core/v1/helper"
)

// Only names outside the Kubernetes resource namespace represent operator
// supplied counters. They confer no device, mount or host permissions.
func extended(name v1.ResourceName) bool {
	return helper.IsExtendedResourceName(name)
}

func wholeUnits(q resource.Quantity) bool {
	return q.Sign() >= 0 && q.CmpInt64(q.Value()) == 0
}

// Preserve administrator-advertised scalar capacity through heartbeats.
// A lower allocatable value can reserve part of a resource on the node.
func extendedCapacity(n *v1.Node, capacity, available v1.ResourceList) {
	for name, total := range n.Status.Capacity {
		if !extended(name) || !wholeUnits(total) {
			continue
		}
		capacity[name] = total.DeepCopy()
		if available == nil {
			continue
		}
		if a, ok := n.Status.Allocatable[name]; ok && a.Cmp(total) < 0 {
			if !wholeUnits(a) {
				continue
			}
			total = a
		}
		available[name] = total.DeepCopy()
	}
}

// A scheduler can bind between the Node status patch and the next heartbeat.
// Read current advertised resources before admitting an extended request.
func (w *worker) placementBudget(ctx context.Context, pods map[string]*v1.Pod, budget v1.ResourceList) (v1.ResourceList, error) {
	for uid, p := range pods {
		if s := w.slots[uid]; s != nil && s.admitted {
			continue
		}
		if finished(p) || p.DeletionTimestamp != nil {
			continue
		}
		for name := range requests(p) {
			if !extended(name) {
				continue
			}
			n, err := w.client.Nodes().Get(ctx, w.name(), meta.GetOptions{})
			if err != nil {
				return nil, err
			}
			current := budget.DeepCopy()
			for k := range current {
				if extended(k) {
					delete(current, k)
				}
			}
			extendedCapacity(n, v1.ResourceList{}, current)
			return current, nil
		}
	}
	return budget, nil
}

func resourceNames(lists ...v1.ResourceList) []v1.ResourceName {
	var extra []v1.ResourceName
	for _, list := range lists {
		for k := range list {
			if extended(k) {
				extra = append(extra, k)
			}
		}
	}
	if len(extra) == 0 {
		return placementResources
	}
	slices.Sort(extra)
	return slices.Concat(placementResources, slices.Compact(extra))
}
