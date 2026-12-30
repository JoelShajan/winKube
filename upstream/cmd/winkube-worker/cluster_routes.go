package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
)

// Publish only addresses from a successful plan. A partial inventory must
// never turn a failed cluster lookup into an ordinary Windows dial.
type clusterRoutes struct {
	at       time.Time
	pods     map[netip.Addr]network.ClusterTarget
	services map[netip.AddrPort]bool
}

func newClusterRoutes(plan network.Plan) *clusterRoutes {
	r := &clusterRoutes{at: time.Now(), pods: map[netip.Addr]network.ClusterTarget{}, services: map[netip.AddrPort]bool{}}
	for uid, raw := range plan.Addresses {
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() {
			continue
		}
		a, ok := plan.Attachments[uid]
		// The helper can also originate trusted probes. Never use that
		// exception to admit an API proxy request to an isolated Pod.
		if _, dup := r.pods[addr]; dup || !ok || uid == "" || a.Sandbox == "" || a.Instance == "" || plan.Policies[uid].Ingress.Isolated {
			r.pods[addr] = network.ClusterTarget{}
			continue
		}
		r.pods[addr] = network.ClusterTarget{PodUID: uid, Attachment: a}
	}
	for raw, ports := range plan.Services {
		ip, err := netip.ParseAddr(raw)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
			continue
		}
		if _, overlap := r.pods[ip]; overlap {
			delete(r.pods, ip)
			continue
		}
		for _, l := range ports {
			if l.Protocol != "tcp" || l.APIPort != 0 || l.Port < 1 || l.Port > 65535 || len(l.Destinations) == 0 {
				continue
			}
			if l.BySource != nil && len(l.External) == 0 {
				continue
			}
			r.services[netip.AddrPortFrom(ip, uint16(l.Port))] = true
		}
	}
	return r
}

func (r *clusterRoutes) target(address netip.AddrPort) (network.ClusterTarget, bool) {
	if r == nil || address.Port() == 0 || time.Since(r.at) > peerExpiry {
		return network.ClusterTarget{}, false
	}
	if r.services[address] {
		return network.ClusterTarget{Address: address}, true
	}
	p := r.pods[address.Addr()]
	if p.PodUID == "" {
		return network.ClusterTarget{}, false
	}
	p.Address = address
	return p, true
}

var errNoRoute = errors.New("no verified cluster route")

func (w *worker) dialCluster(ctx context.Context, address netip.AddrPort) (net.Conn, error) {
	if w.network == nil || w.binding.Cluster == nil {
		return nil, errNoRoute
	}
	t, ok := w.network.egress.Load().target(address)
	if !ok {
		return nil, errNoRoute
	}
	conn, err := w.binding.Cluster.DialCluster(ctx, t)
	if err != nil {
		return nil, err
	}
	// Never hold the reconciliation lock across an external dial. Check
	// again before releasing the connection to the API server.
	if now, ok := w.network.egress.Load().target(address); !ok || now != t {
		conn.Close()
		return nil, errNoRoute
	}
	return conn, nil
}
