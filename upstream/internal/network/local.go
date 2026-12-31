package network

import "net"

// ForNodePort returns the policy-filtered routes for the NodePort frontend.
// Kubernetes internalTrafficPolicy applies only to ClusterIP traffic.
func (l Listener) ForNodePort() Listener {
	if l.nodePortView != nil {
		return *l.nodePortView
	}
	return l
}

// RestrictClusterIP intersects the existing policy grants with the verified
// node inventory. Unknown clients and nodes without an endpoint have no
// route. EndpointSlice hints alone cannot authorize a destination.
func (p *Plan) RestrictClusterIP(vip string, nodes map[string]string) {
	for i := range p.Services[vip] {
		l := &p.Services[vip][i]
		if l.APIPort != 0 {
			continue
		}
		if l.NodePort != 0 {
			saved := *l
			l.nodePortView = &saved
		}
		local := make(map[string][]string, len(nodes))
		// Reuse the destination list for clients on the same node when
		// no per-source policy applies.
		byNode := map[string][]string{}
		if l.BySource == nil {
			for _, dest := range l.Destinations {
				addr, _, err := net.SplitHostPort(dest)
				if node := nodes[addr]; err == nil && node != "" {
					byNode[node] = append(byNode[node], dest)
				}
			}
		}
		for src, node := range nodes {
			if src == "" || node == "" {
				continue
			}
			if l.BySource == nil {
				if len(byNode[node]) > 0 {
					local[src] = byNode[node]
				}
				continue
			}
			for _, dest := range l.BySource[src] {
				addr, _, err := net.SplitHostPort(dest)
				if err == nil && nodes[addr] == node {
					local[src] = append(local[src], dest)
				}
			}
		}
		l.BySource = local
		l.External = nil
	}
}
