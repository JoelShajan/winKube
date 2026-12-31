package main

import (
	"net/netip"
	"sort"
	"strings"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	"k8s.io/utils/ptr"
)

type policyInventory struct {
	pods       map[string]*v1.Pod
	addresses  map[string]string
	namespaces map[string]labels.Set
}

func matches(sel *meta.LabelSelector, set labels.Set) bool {
	selector, err := meta.LabelSelectorAsSelector(sel)
	return err == nil && selector.Matches(set)
}

func (i policyInventory) peerMatches(subject, peer *v1.Pod, rule netv1.NetworkPolicyPeer) bool {
	if rule.NamespaceSelector == nil {
		if peer.Namespace != subject.Namespace {
			return false
		}
	} else if ns, ok := i.namespaces[peer.Namespace]; !ok || !matches(rule.NamespaceSelector, ns) {
		return false
	}
	return rule.PodSelector == nil || matches(rule.PodSelector, peer.Labels)
}

// A named port always belongs to the destination. For egress, resolve
// it separately for each selected peer, even if no selector was supplied.
func addPorts(out *network.Direction, base network.Rule, ports []netv1.NetworkPolicyPort, destination *v1.Pod) {
	if len(ports) == 0 {
		out.Allow = append(out.Allow, base)
		return
	}
	for _, p := range ports {
		rule := base
		proto := ptr.Deref(p.Protocol, v1.ProtocolTCP)
		if proto != v1.ProtocolTCP && proto != v1.ProtocolUDP {
			continue
		}
		rule.Protocol = strings.ToLower(string(proto))
		switch {
		case p.Port == nil:
			out.Allow = append(out.Allow, rule)
		case p.Port.Type == intstr.Int:
			rule.First = p.Port.IntVal
			rule.Last = ptr.Deref(p.EndPort, rule.First)
			if rule.First > 0 && rule.Last >= rule.First && rule.Last <= 65535 {
				out.Allow = append(out.Allow, rule)
			}
		case destination != nil:
			podutil.VisitContainers(&destination.Spec, podutil.InitContainers|podutil.Containers, func(c *v1.Container, kind podutil.ContainerType) bool {
				if kind == podutil.InitContainers && !podutil.IsRestartableInitContainer(c) {
					return true
				}
				for _, port := range c.Ports {
					if port.Name == p.Port.StrVal && port.Protocol == proto {
						rule.First, rule.Last = port.ContainerPort, port.ContainerPort
						out.Allow = append(out.Allow, rule)
					}
				}
				return true
			})
		}
	}
}

func (i policyInventory) rules(subject *v1.Pod, ingress bool, peers []netv1.NetworkPolicyPeer, ports []netv1.NetworkPolicyPort, out *network.Direction) {
	var dest *v1.Pod
	if ingress {
		dest = subject
	}
	if len(peers) == 0 {
		addPorts(out, network.Rule{}, ports, dest)
		if ingress {
			return
		}
		var named []netv1.NetworkPolicyPort
		for _, p := range ports {
			if p.Port != nil && p.Port.Type == intstr.String {
				named = append(named, p)
			}
		}
		if len(named) == 0 {
			return
		}
		ports = named
		peers = []netv1.NetworkPolicyPeer{{NamespaceSelector: &meta.LabelSelector{}}}
	}
	for _, peer := range peers {
		if block := peer.IPBlock; block != nil {
			prefix, err := netip.ParsePrefix(block.CIDR)
			if err == nil && prefix.Addr().Is4() {
				addPorts(out, network.Rule{CIDR: prefix.Masked().String(), Except: block.Except}, ports, dest)
			}
			continue
		}
		for uid, p := range i.pods {
			addr, err := netip.ParseAddr(i.addresses[uid])
			if err != nil || !addr.Is4() || !i.peerMatches(subject, p, peer) {
				continue
			}
			if !ingress {
				dest = p
			}
			addPorts(out, network.Rule{CIDR: addr.String() + "/32"}, ports, dest)
		}
	}
}

// Combine the allow rules from all policies that select a Pod. Selection alone
// isolates the affected direction, even if no rule grants access.
func (i policyInventory) compile(policies []netv1.NetworkPolicy) map[string]network.Policy {
	results := map[string]network.Policy{}
	for _, policy := range policies {
		if policy.DeletionTimestamp != nil {
			continue
		}
		for uid, p := range i.pods {
			if policy.Namespace != p.Namespace || !matches(&policy.Spec.PodSelector, p.Labels) {
				continue
			}
			effective := results[uid]
			kinds := policy.Spec.PolicyTypes
			if len(kinds) == 0 {
				kinds = []netv1.PolicyType{netv1.PolicyTypeIngress}
				if len(policy.Spec.Egress) > 0 {
					kinds = append(kinds, netv1.PolicyTypeEgress)
				}
			}
			for _, kind := range kinds {
				switch kind {
				case netv1.PolicyTypeIngress:
					effective.Ingress.Isolated = true
					for _, r := range policy.Spec.Ingress {
						i.rules(p, true, r.From, r.Ports, &effective.Ingress)
					}
				case netv1.PolicyTypeEgress:
					effective.Egress.Isolated = true
					for _, r := range policy.Spec.Egress {
						i.rules(p, false, r.To, r.Ports, &effective.Egress)
					}
				}
			}
			results[uid] = effective
		}
	}
	for _, p := range results {
		for _, rules := range [][]network.Rule{p.Ingress.Allow, p.Egress.Allow} {
			sort.SliceStable(rules, func(a, b int) bool { return rules[a].CIDR < rules[b].CIDR })
		}
	}
	return results
}
