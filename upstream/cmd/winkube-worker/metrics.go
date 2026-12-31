package main

import (
	"context"
	"maps"
	"net"

	"github.com/JoelShajan/winKube/internal/metrics"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
)

func (g *workerGroup) startMetrics(ctx context.Context, fail chan<- error) (int, error) {
	backend := g.nodes[0].backend
	if g.nodes[0].peer != nil || !backend.Capabilities().ResourceMetrics {
		return 0, nil
	}
	g.metrics = metrics.New(backend.Runtime)
	server, err := g.metrics.Server()
	if err != nil {
		return 0, err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	g.servers = append(g.servers, server)
	go func() { fail <- server.ServeTLS(listener, "pki/metrics/server.crt", "pki/metrics/server.key") }()
	go g.metrics.Run(ctx)
	return listener.Addr().(*net.TCPAddr).Port, nil
}

// Keep statistics collection off the reconciliation path. Publish only
// validated instance IDs from the current node inventory.
func (g *workerGroup) metricsInventory(views []nodeView) metrics.Inventory {
	var inventory metrics.Inventory
	for i, w := range g.nodes {
		n := w.metadata.Load()
		if n == nil || w.allocatable.Load() == nil {
			continue
		}
		inventory.Nodes = append(inventory.Nodes, *n)
		for uid, p := range views[i].pods {
			if p.DeletionTimestamp != nil || finished(p) {
				continue
			}
			pod := metrics.Pod{Metadata: meta.ObjectMeta{Namespace: p.Namespace, Name: p.Name, UID: p.UID, Labels: maps.Clone(p.Labels)}, Node: w.name()}
			running := false
			podutil.VisitContainers(&p.Spec, podutil.AllFeatureEnabledContainers(), func(item *v1.Container, kind podutil.ContainerType) bool {
				member := metrics.Container{Name: item.Name}
				c := views[i].live[uid][item.Name]
				if c != nil && c.State == cri.ContainerState_CONTAINER_RUNNING {
					member.ID = c.Id
					running = true
				} else if kind != podutil.Containers {
					// Completed init and debug containers need no sample.
					return true
				}
				pod.Containers = append(pod.Containers, member)
				return true
			})
			// Keep missing members in partially running Pods so the collector
			// withholds the node total instead of dropping the remaining load.
			if running {
				inventory.Pods = append(inventory.Pods, pod)
			}
		}
	}
	return inventory
}
