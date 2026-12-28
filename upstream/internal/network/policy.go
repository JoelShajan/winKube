package network

import (
	"net"
	"net/netip"
	"strconv"
)

// Direction groups the allow rules for one direction of Pod traffic.
// An isolated direction denies new connections unless a rule matches.
type Direction struct {
	Isolated bool
	Allow    []Rule
}

// Policy combines the effective ingress and egress rules for one Pod.
type Policy struct{ Ingress, Egress Direction }

// Rule selects a peer prefix with optional exclusions and a protocol.
// Port bounds apply to the destination container and include both endpoints.
type Rule struct {
	CIDR        string
	Except      []string
	Protocol    string
	First, Last int32
}

// Isolated reports whether either direction needs enforcement.
func (p Policy) Isolated() bool { return p.Ingress.Isolated || p.Egress.Isolated }

func contains(prefix string, ip netip.Addr) bool {
	p, err := netip.ParsePrefix(prefix)
	return err == nil && p.Contains(ip)
}

// Allows evaluates a connection against the resolved rules for its peer.
func (d Direction) Allows(address, protocol string, port int32) bool {
	if !d.Isolated {
		return true
	}
	ip, err := netip.ParseAddr(address)
	if err != nil || !ip.Is4() {
		return false
	}
rules:
	for _, rule := range d.Allow {
		if rule.Protocol != "" && rule.Protocol != protocol {
			continue
		}
		if rule.First != 0 && (port < rule.First || port > rule.Last) {
			continue
		}
		if rule.CIDR != "" && !contains(rule.CIDR, ip) {
			continue
		}
		for _, except := range rule.Except {
			if contains(except, ip) {
				continue rules
			}
		}
		return true
	}
	return false
}

// FilterServices restricts relay destinations in place. Decide access before
// the relay replaces the original client's source address.
func (p *Plan) FilterServices(owned map[string]string) {
	if len(p.Policies) == 0 {
		return
	}
	byIP := map[string]Policy{}
	for uid, ip := range owned {
		if ip != "" {
			byIP[ip] = p.Policies[uid]
		}
	}
	for _, listeners := range p.Services {
		for i := range listeners {
			l := &listeners[i]
			if l.APIPort != 0 {
				continue
			}
			l.BySource = map[string][]string{}
			for src := range byIP {
				l.BySource[src] = nil
			}
			for _, dest := range l.Destinations {
				ip, raw, err := net.SplitHostPort(dest)
				port, parseErr := strconv.ParseInt(raw, 10, 32)
				target, ok := byIP[ip]
				if !ok || err != nil || parseErr != nil {
					continue
				}
				if !target.Ingress.Isolated {
					l.External = append(l.External, dest)
				}
				for src, client := range byIP {
					if src == ip || (client.Egress.Allows(ip, l.Protocol, int32(port)) && target.Ingress.Allows(src, l.Protocol, int32(port))) {
						l.BySource[src] = append(l.BySource[src], dest)
					}
				}
			}
		}
	}
}
