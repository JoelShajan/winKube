package main

import (
	"errors"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	scheduler "k8s.io/kube-scheduler/framework"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
)

// Only ports of application containers and restartable init containers
// remain reserved throughout the Pod lifetime.
func hostPorts(p *v1.Pod) []v1.ContainerPort {
	var ports []v1.ContainerPort
	podutil.VisitContainers(&p.Spec, podutil.InitContainers|podutil.Containers, func(c *v1.Container, kind podutil.ContainerType) bool {
		if kind == podutil.InitContainers && !podutil.IsRestartableInitContainer(c) {
			return true
		}
		for _, port := range c.Ports {
			if port.HostPort != 0 {
				ports = append(ports, port)
			}
		}
		return true
	})
	return ports
}

func (w *worker) validateNodePorts(p *v1.Pod) error {
	for _, port := range hostPorts(p) {
		switch port.HostIP {
		case "", "0.0.0.0", "127.0.0.1", w.address():
		default:
			return errors.New("hostIP must belong to the assigned node")
		}
	}
	return nil
}

// Direct bindings bypass the scheduler. Use its wildcard and protocol
// semantics here too. Record a Pod's reservations only if all of them fit.
func reservePorts(used scheduler.HostPortInfo, p *v1.Pod) bool {
	ports := hostPorts(p)
	pending := scheduler.HostPortInfo{}
	for _, port := range ports {
		proto := string(port.Protocol)
		if used.CheckConflict(port.HostIP, proto, port.HostPort) || pending.CheckConflict(port.HostIP, proto, port.HostPort) {
			return false
		}
		pending.Add(port.HostIP, proto, port.HostPort)
	}
	for _, port := range ports {
		used.Add(port.HostIP, string(port.Protocol), port.HostPort)
	}
	return true
}

// Project NodePorts onto each node and host ports only onto the assigned
// node. A loopback binding must not become reachable from other Pods.
func (n *networking) nodeListeners(plan network.Plan, pods map[string]*v1.Pod) map[string][]network.Listener {
	out := map[string][]network.Listener{}
	for name, ip := range n.nodes {
		for _, listeners := range plan.Services {
			for _, l := range listeners {
				if l.NodePort == 0 || l.APIPort != 0 {
					continue
				}
				l = l.ForNodePort()
				l.Bind = ip
				l.Port = l.NodePort
				out[name] = append(out[name], l)
			}
		}
	}
	for uid, ip := range plan.Addresses {
		p := pods[uid]
		if p == nil || ip == "" || p.Spec.HostNetwork || p.DeletionTimestamp != nil || plan.Policies[uid].Ingress.Isolated {
			continue
		}
		node := p.Spec.NodeName
		if n.nodes[node] == "" {
			continue
		}
		for _, port := range hostPorts(p) {
			if port.HostIP != "" && port.HostIP != "0.0.0.0" && port.HostIP != "127.0.0.1" && port.HostIP != n.nodes[node] {
				continue
			}
			out[node] = append(out[node], network.Listener{Bind: port.HostIP, Port: port.HostPort, Protocol: strings.ToLower(string(port.Protocol)), Destinations: []string{net.JoinHostPort(ip, strconv.Itoa(int(port.ContainerPort)))}})
		}
	}
	for _, list := range out {
		sort.Slice(list, func(i, j int) bool {
			a, b := list[i], list[j]
			if a.Port != b.Port {
				return a.Port < b.Port
			}
			if a.Protocol != b.Protocol {
				return a.Protocol < b.Protocol
			}
			return a.Bind < b.Bind
		})
	}
	return out
}
