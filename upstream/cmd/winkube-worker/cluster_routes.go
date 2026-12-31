package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Publish only addresses from a successful plan. A partial inventory must
// never turn a failed cluster lookup into an ordinary Windows dial.
type clusterRoutes struct {
	at       time.Time
	pods     map[netip.Addr]network.ClusterTarget
	services map[netip.AddrPort]types.UID
	changed  chan struct{}
}

func newClusterRoutes(plan network.Plan, services []v1.Service) *clusterRoutes {
	r := &clusterRoutes{at: time.Now(), pods: map[netip.Addr]network.ClusterTarget{}, services: map[netip.AddrPort]types.UID{}, changed: make(chan struct{})}
	owners := make(map[string]types.UID, len(services))
	for _, svc := range services {
		if svc.DeletionTimestamp == nil {
			ip := svc.Spec.ClusterIP
			if _, duplicate := owners[ip]; duplicate {
				owners[ip] = ""
			} else {
				owners[ip] = svc.UID
			}
		}
	}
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
			r.services[netip.AddrPortFrom(ip, uint16(l.Port))] = owners[raw]
		}
	}
	return r
}

// Publish immutable snapshots. Signal after the swap so a waiter cannot
// miss publication between reading the old pointer and starting its wait.
func (n *networking) publishRoutes(next *clusterRoutes) {
	if old := n.egress.Swap(next); old != nil {
		close(old.changed)
	}
}

// A replacement Service can reuse a ClusterIP and port. Compare its UID
// across publication and dial without exposing API objects to the provider.
type clusterRoute struct {
	network.ClusterTarget
	service types.UID
}

func (r *clusterRoutes) target(address netip.AddrPort) (clusterRoute, bool) {
	if r == nil || address.Port() == 0 || time.Since(r.at) > peerExpiry {
		return clusterRoute{}, false
	}
	if uid := r.services[address]; uid != "" {
		return clusterRoute{ClusterTarget: network.ClusterTarget{Address: address}, service: uid}, true
	}
	p := r.pods[address.Addr()]
	if p.PodUID == "" {
		return clusterRoute{}, false
	}
	p.Address = address
	return clusterRoute{ClusterTarget: p}, true
}

// A busy reconciliation can outlast the inventory freshness window. Only
// an existing Service may wait for a new grant. Never dial on the old one.
// Dropping the table also wakes all pending requests.
func (n *networking) resolveTarget(ctx context.Context, address netip.AddrPort) (clusterRoute, bool) {
	r := n.egress.Load()
	if t, ok := r.target(address); ok || r == nil || r.services[address] == "" {
		return t, ok
	}
	wait, cancel := context.WithTimeout(ctx, workerHeaderTimeout)
	defer cancel()
	select {
	case <-wait.Done():
		return clusterRoute{}, false
	case <-r.changed:
		next, ok := n.egress.Load().target(address)
		return next, ok && wait.Err() == nil && next.service == r.services[address]
	}
}

var errNoRoute = errors.New("no verified cluster route")

func (w *worker) dialCluster(ctx context.Context, address netip.AddrPort) (net.Conn, error) {
	if w.network == nil || w.binding.Cluster == nil {
		return nil, errNoRoute
	}
	t, ok := w.network.resolveTarget(ctx, address)
	if !ok {
		return nil, errNoRoute
	}
	conn, err := w.binding.Cluster.DialCluster(ctx, t.ClusterTarget)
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
