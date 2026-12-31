package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type nodeView struct {
	unsupportedPolicy map[string]bool
	pods              map[string]*v1.Pod
	live              map[string]members
	boxes             map[string]*cri.PodSandbox
}

// Complete every node-scoped read before deciding that a sandbox is orphaned.
// A node credential never lists or updates Pods assigned to another node.
func (g *workerGroup) observe(ctx context.Context) ([]nodeView, map[string]*v1.Pod, error) {
	views := make([]nodeView, len(g.nodes))
	all := map[string]*v1.Pod{}
	owner := map[string]int{}
	for i, w := range g.nodes {
		name := w.name()
		list, err := w.client.Pods("").List(ctx, meta.ListOptions{FieldSelector: "spec.nodeName=" + name})
		if err != nil {
			return nil, nil, fmt.Errorf("list pods for %s: %w", name, err)
		}
		v := nodeView{pods: map[string]*v1.Pod{}, live: map[string]members{}, boxes: map[string]*cri.PodSandbox{}}
		for uid := range w.slots {
			owner[uid] = i
		}
		for j := range list.Items {
			p := &list.Items[j]
			uid := string(p.UID)
			if p.Spec.NodeName != name || uid == "" || all[uid] != nil {
				return nil, nil, errors.New("inconsistent Pod ownership")
			}
			v.pods[uid], all[uid], owner[uid] = p, p, i
		}
		views[i] = v
	}
	primary := g.nodes[0]
	live, boxes, err := primary.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	for uid, items := range live {
		if p := all[uid]; p != nil {
			for _, c := range items {
				name := c.Labels[contract.Node]
				if name == "" {
					name = nodeName
				} // single-node inventory from older versions
				if name != p.Spec.NodeName {
					return nil, nil, errors.New("container belongs to another node")
				}
			}
		}
	}
	for uid, box := range boxes {
		idx, ok := owner[uid]
		if !ok {
			if err := primary.release(ctx, live[uid], box.Id, 0); err != nil {
				return nil, nil, err
			}
			continue
		}
		views[idx].boxes[uid] = box
		views[idx].live[uid] = live[uid]
	}
	if g.claims == nil {
		g.claims = claimTable{}
	}
	// A deleted Pod can still have an asynchronous stop or a mounted
	// container. Keep its claim until both have disappeared.
	for uid := range g.claims {
		p := all[uid]
		_, known := owner[uid]
		if !known || (p != nil && finished(p) && !running(live[uid])) {
			delete(g.claims, uid)
		}
	}
	// Restore ownership after a worker restart before accepting new mounts.
	for uid, p := range all {
		if len(live[uid]) != 0 && (!finished(p) || running(live[uid])) && !g.claims.reserve(p) {
			return nil, nil, errors.New("conflicting live volume ownership")
		}
	}
	return views, all, nil
}

// Pick a stable representative for each shared sandbox. A map iteration
// order change must not invalidate a dial in progress. Never combine
// addresses or handles from conflicting sandbox observations.
func networkMember(items members) *cri.Container {
	var selected *cri.Container
	for _, c := range items {
		if c.State != cri.ContainerState_CONTAINER_RUNNING {
			continue
		}
		if selected != nil {
			if c.PodSandboxId != selected.PodSandboxId || c.Annotations[network.PodAddress] != selected.Annotations[network.PodAddress] {
				return nil
			}
			if c.Id >= selected.Id {
				continue
			}
		}
		selected = c
	}
	return selected
}

func (g *workerGroup) reconcile(ctx context.Context) error {
	views, pods, err := g.observe(ctx)
	if err != nil {
		if n := g.nodes[0].network; n != nil {
			n.publishRoutes(nil)
		}
		// A failed snapshot cannot authorize any previously cached stream.
		for _, w := range g.nodes {
			w.mu.Lock()
			w.routes = nil
			w.mu.Unlock()
		}
		return err
	}
	primary := g.nodes[0]
	if h := primary.history; h != nil && time.Now().After(h.sweep) {
		alive := map[string]bool{}
		for uid := range pods {
			alive[logKey(uid)] = true
		}
		if err := h.prune(func(key string) bool { return !alive[key[:32]] }); err != nil {
			log.Print("Pod log maintenance failed")
		}
		h.sweep = time.Now().Add(time.Minute)
	}
	// Publish policy before launching new Pods. Do not start a workload
	// on a partial policy snapshot.
	owned, attachments := map[string]string{}, map[string]network.Attachment{}
	hosts := map[string]*v1.Pod{}
	for _, view := range views {
		for uid, items := range view.live {
			p := pods[uid]
			// A shared node address cannot identify an individual Pod or authorize
			// a Pod proxy request to another listener in that namespace.
			if p == nil || finished(p) || p.DeletionTimestamp != nil || view.boxes[uid].GetState() != cri.PodSandboxState_SANDBOX_READY {
				continue
			}
			if i := networkMember(items); i != nil {
				if p.Spec.HostNetwork {
					if n := primary.network; n != nil && n.nodes[p.Spec.NodeName] != "" && n.nodes[p.Spec.NodeName] == i.Annotations[network.PodAddress] {
						hosts[uid] = p
					}
					continue
				}
				owned[uid] = i.Annotations[network.PodAddress]
				attachments[uid] = network.Attachment{Node: p.Spec.NodeName, Sandbox: i.PodSandboxId, Instance: i.Id}
			}
		}
	}
	var networkErr error
	if g.unmanaged != nil {
		// Plain CRI has no NetworkPolicy API. Never start or keep a
		// selected Pod as if a policy had been enforced.
		list, err := g.unmanaged.List(ctx, meta.ListOptions{})
		if err != nil {
			networkErr = fmt.Errorf("read network policies: %w", err)
		} else {
			for i := range views {
				views[i].unsupportedPolicy = map[string]bool{}
				for uid, p := range views[i].pods {
					for _, policy := range list.Items {
						if policy.Namespace == p.Namespace && matches(&policy.Spec.PodSelector, p.Labels) {
							views[i].unsupportedPolicy[uid] = true
							delete(hosts, uid)
							delete(owned, uid)
							delete(attachments, uid)
							break
						}
					}
				}
			}
		}
	}
	if networkErr == nil {
		networkErr = primary.syncNetwork(ctx, owned, pods, attachments, hosts)
	}
	if networkErr != nil && primary.network != nil {
		primary.network.publishRoutes(nil)
	}
	if primary.peer != nil && primary.sharedDNS != "" {
		primary.publishMembers(views[0], owned, networkErr)
	}
	var failures []error
	if networkErr != nil {
		failures = append(failures, networkErr)
	}
	// Withdraw routes to the old addresses before releasing them for reuse.
	if networkErr == nil {
		for i, w := range g.nodes {
			if err := w.stopCompleted(ctx, &views[i]); err != nil {
				failures = append(failures, err)
			}
		}
	}
	for i, w := range g.nodes {
		if err := w.reconcile(ctx, &views[i], g.claims, networkErr == nil); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) != 0 {
		return errors.Join(failures...)
	}
	if g.metrics != nil {
		g.metrics.Replace(g.metricsInventory(views))
	}
	return nil
}
