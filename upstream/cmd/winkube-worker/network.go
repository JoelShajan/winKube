package main

import (
	"context"
	"fmt"
	"maps"
	"net"
	"net/netip"
	dedup "slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	discoveryclient "k8s.io/client-go/kubernetes/typed/discovery/v1"
	policyclient "k8s.io/client-go/kubernetes/typed/networking/v1"
	"k8s.io/utils/ptr"
)

type networking struct {
	nodes         map[string]string
	isolatedHosts map[string]bool
	egress        atomic.Pointer[clusterRoutes]
	services      atomic.Pointer[v1.ServiceList]
	policies      policyclient.NetworkPolicyInterface
	revision      uint64
	discovery     discoveryclient.DiscoveryV1Interface
	dns           string
	apiPort       int
	cidr          netip.Prefix
	podRange      netip.Prefix
}

// Build the next plan only after reading both Services and EndpointSlices.
// A failed list must not look like the removal of every endpoint.
func (w *worker) syncNetwork(ctx context.Context, owned map[string]string, pods map[string]*v1.Pod, attachments map[string]network.Attachment, hosts map[string]*v1.Pod) error {
	if w.network == nil {
		return nil
	}
	svcs, err := w.client.Services("").List(ctx, meta.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Services: %w", err)
	}
	slices, err := w.network.discovery.EndpointSlices("").List(ctx, meta.ListOptions{})
	if err != nil {
		return fmt.Errorf("list EndpointSlices: %w", err)
	}
	if w.verified != nil {
		slices.Items = currentSlices(svcs.Items, slices.Items)
	}
	resolveLocalEndpoints(svcs.Items, slices.Items, owned, pods, attachments)
	var policies map[string]network.Policy
	if w.network.policies != nil && w.binding.Policy {
		rules, err := w.network.policies.List(ctx, meta.ListOptions{})
		if err != nil {
			return fmt.Errorf("list NetworkPolicies: %w", err)
		}
		if len(rules.Items) > 0 {
			spaces, err := w.client.Namespaces().List(ctx, meta.ListOptions{})
			if err != nil {
				return fmt.Errorf("list policy namespaces: %w", err)
			}
			inventory := policyInventory{pods: pods, addresses: owned, namespaces: map[string]labels.Set{}}
			for _, ns := range spaces.Items {
				inventory.namespaces[ns.Name] = ns.Labels
			}
			policies = inventory.compile(rules.Items)
		}
	}
	w.network.isolatedHosts = map[string]bool{}
	for uid, policy := range policies {
		if pod := pods[uid]; pod != nil && pod.Spec.HostNetwork && policy.Isolated() {
			w.network.isolatedHosts[uid] = true
			delete(hosts, uid)
		}
	}
	destinations, participants, nodes := w.serviceInventory(owned, attachments, hosts, slices.Items)
	plan := w.network.plan(svcs.Items, slices.Items, destinations, hosts)
	plan.Attachments = attachments
	w.network.revision++
	plan.Revision = w.network.revision
	plan.Addresses = owned
	plan.Policies = policies
	plan.FilterServices(participants)
	for _, svc := range svcs.Items {
		if svc.Spec.InternalTrafficPolicy != nil && *svc.Spec.InternalTrafficPolicy == v1.ServiceInternalTrafficPolicyLocal {
			plan.RestrictClusterIP(svc.Spec.ClusterIP, nodes)
		}
	}
	for uid, addr := range owned {
		if addr != "" {
			addAddress(plan.Records, strings.ReplaceAll(addr, ".", "-")+"."+pods[uid].Namespace+".pod."+network.Domain+".", addr)
		}
	}
	// Stage only listener creation. DNS and environment variables still
	// describe all Services. Egress grants follow the applied listeners.
	if stager, ok := w.binding.Plane.(network.ServiceStager); ok {
		stager.StageServices(plan.Services)
	}
	plan.NodeListeners = w.network.nodeListeners(plan, pods)
	if err := w.binding.Plane.ApplyNetwork(ctx, plan); err != nil {
		return err
	}
	// Only publish links for a successfully applied snapshot. Member starts
	// run concurrently with the next network reconciliation.
	w.network.publishRoutes(newClusterRoutes(plan, svcs.Items))
	w.network.services.Store(svcs)
	return nil
}

// Resolve each address from one inventory snapshot. Only the Service planner
// receives shared node addresses. Pod proxies continue to use private IPs.
func (w *worker) serviceInventory(owned map[string]string, attachments map[string]network.Attachment, hosts map[string]*v1.Pod, slices []discovery.EndpointSlice) (map[string]string, map[string]string, map[string]string) {
	// Only controller-managed endpoints on approved peers can extend the
	// forwarding table. Keep remote identities out of cleanup and local policy.
	destinations, participants := owned, owned
	nodes := make(map[string]string)
	for uid, addr := range owned {
		if a, ok := attachments[uid]; ok && addr != "" {
			nodes[addr] = a.Node
		}
	}
	if w.verified != nil {
		local := owned
		if len(hosts) > 0 {
			local = make(map[string]string, len(owned)+len(hosts))
			maps.Copy(local, owned)
			for uid, p := range hosts {
				local[uid] = w.network.nodes[p.Spec.NodeName]
			}
		}
		var peerNodes map[string]string
		destinations, participants, peerNodes = w.verified.endpoints(local, w.network.podRange, slices)
		maps.Copy(nodes, peerNodes)
		// Shared node IPs cannot prove ownership of a peer Pod.
		reserved := map[string]bool{}
		for _, ip := range w.network.nodes {
			reserved[ip] = true
		}
		for uid, ip := range participants {
			if reserved[ip] {
				delete(nodes, ip)
				delete(participants, uid)
				delete(destinations, uid)
			}
		}
	}
	// Shared addresses are eligible only for validated Service ports.
	// Never put them in the Pod address map used by proxies and filters.
	if len(hosts) > 0 {
		all := make(map[string]string, len(participants)+len(hosts))
		maps.Copy(all, participants)
		participants = all
		for uid, p := range hosts {
			ip := w.network.nodes[p.Spec.NodeName]
			participants[uid] = ip
			nodes[ip] = p.Spec.NodeName
		}
	}
	return destinations, participants, nodes
}

// Service and EndpointSlice lists can straddle deletion and name reuse.
// Check the owner before a slice can authorize a peer or supply DNS records.
// Manual slices and other controllers may associate by label alone.
func currentSlices(services []v1.Service, slices []discovery.EndpointSlice) []discovery.EndpointSlice {
	current := make(map[string]*v1.Service, len(services))
	for i := range services {
		svc := &services[i]
		if svc.DeletionTimestamp == nil {
			current[svc.Namespace+"/"+svc.Name] = svc
		}
	}
	return dedup.DeleteFunc(slices, func(s discovery.EndpointSlice) bool {
		svc := current[s.Namespace+"/"+s.Labels[discovery.LabelServiceName]]
		return svc == nil || !matchesOwner(&s, svc)
	})
}

func matchesOwner(slice *discovery.EndpointSlice, svc *v1.Service) bool {
	owner := meta.GetControllerOfNoCopy(slice)
	if owner == nil {
		return true
	}
	if owner.Kind != "Service" {
		return slice.Labels[discovery.LabelManagedBy] != "endpointslice-controller.k8s.io"
	}
	return owner.APIVersion == "v1" && owner.Name == svc.Name && owner.UID != "" && owner.UID == svc.UID
}

func addAddress(records map[string]network.Record, key, ip string) {
	r := records[key]
	for _, v := range r.Addresses {
		if v == ip {
			return
		}
	}
	r.Addresses = append(r.Addresses, ip)
	records[key] = r
}

func addLocation(records map[string]network.Record, key, host string, port int32) {
	r := records[key]
	target := network.Location{Target: host, Port: uint16(port)}
	for _, v := range r.SRV {
		if v == target {
			return
		}
	}
	r.SRV = append(r.SRV, target)
	records[key] = r
}

// Only route to live instances owned by this lab. User-supplied slices
// cannot redirect traffic to the host or to another cluster.
func (n *networking) plan(services []v1.Service, slices []discovery.EndpointSlice, owned map[string]string, hosts map[string]*v1.Pod) network.Plan {
	p := network.Plan{Records: map[string]network.Record{}, Services: map[string][]network.Listener{}}
	grouped := map[string][]*discovery.EndpointSlice{}
	for i := range slices {
		s := &slices[i]
		if s.AddressType != discovery.AddressTypeIPv4 || s.DeletionTimestamp != nil {
			continue
		}
		key := s.Namespace + "/" + s.Labels[discovery.LabelServiceName]
		grouped[key] = append(grouped[key], s)
	}
	for _, svc := range services {
		if svc.DeletionTimestamp != nil {
			continue
		}
		name := svc.Name + "." + svc.Namespace + ".svc." + network.Domain + "."
		if svc.Spec.Type == v1.ServiceTypeExternalName {
			p.Records[name] = network.Record{Alias: strings.TrimSuffix(strings.ToLower(svc.Spec.ExternalName), ".") + "."}
			continue
		}
		ip := svc.Spec.ClusterIP
		headless := ip == v1.ClusterIPNone
		if !headless {
			addr, err := netip.ParseAddr(ip)
			if err != nil || !n.cidr.Contains(addr) {
				continue
			}
			addAddress(p.Records, name, ip)
		}
		key := svc.Namespace + "/" + svc.Name
		var listeners []network.Listener
		for _, sp := range svc.Spec.Ports {
			if sp.Protocol != v1.ProtocolTCP && sp.Protocol != v1.ProtocolUDP {
				continue
			}
			l := network.Listener{Port: sp.Port, Protocol: strings.ToLower(string(sp.Protocol)), NodePort: sp.NodePort, ClientIP: svc.Spec.SessionAffinity == v1.ServiceAffinityClientIP}
			if key == "default/kubernetes" && sp.Port == 443 && sp.Protocol == v1.ProtocolTCP {
				l.APIPort = n.apiPort
			}
			listeners = append(listeners, l)
			if sp.Name != "" && !headless {
				addLocation(p.Records, "_"+sp.Name+"._"+l.Protocol+"."+name, name, sp.Port)
			}
		}
		for _, slice := range grouped[key] {
			if !matchesOwner(slice, &svc) {
				continue
			}
			for _, ep := range slice.Endpoints {
				if ptr.Deref(ep.Conditions.Terminating, false) || (!svc.Spec.PublishNotReadyAddresses && !ptr.Deref(ep.Conditions.Ready, true)) {
					continue
				}
				if ep.TargetRef == nil || ep.TargetRef.Kind != "Pod" || ep.TargetRef.Namespace != svc.Namespace {
					continue
				}
				for _, addr := range ep.Addresses {
					hostPod := hosts[string(ep.TargetRef.UID)]
					if addr == "" || (hostPod == nil && owned[string(ep.TargetRef.UID)] != addr) {
						continue
					}
					if hostPod != nil && !n.matchesNodeEndpoint(&svc, slice, &ep, hostPod, addr) {
						continue
					}
					host := strings.ReplaceAll(addr, ".", "-") + "." + name
					if ep.Hostname != nil {
						host = *ep.Hostname + "." + name
					}
					if headless {
						addAddress(p.Records, name, addr)
						addAddress(p.Records, host, addr)
					}
					for _, port := range slice.Ports {
						if port.Port == nil || *port.Port < 1 || *port.Port > 65535 {
							continue
						}
						proto := ptr.Deref(port.Protocol, v1.ProtocolTCP)
						for _, sp := range svc.Spec.Ports {
							if sp.Name != ptr.Deref(port.Name, "") || proto != sp.Protocol {
								continue
							}
							if hostPod != nil && !matchesTargetPort(hostPod, &sp, *port.Port) {
								continue
							}
							if headless {
								if sp.Name != "" {
									addLocation(p.Records, "_"+sp.Name+"._"+strings.ToLower(string(proto))+"."+name, host, *port.Port)
								}
								continue
							}
							for j := range listeners {
								l := &listeners[j]
								if l.Port == sp.Port && l.Protocol == strings.ToLower(string(proto)) && l.APIPort == 0 {
									l.Destinations = append(l.Destinations, net.JoinHostPort(addr, strconv.Itoa(int(*port.Port))))
								}
							}
						}
					}
				}
			}
		}
		if !headless && len(listeners) > 0 {
			for j := range listeners {
				sort.Strings(listeners[j].Destinations)
				listeners[j].Destinations = dedup.Compact(listeners[j].Destinations)
			}
			p.Services[ip] = listeners
		}
	}
	for _, r := range p.Records {
		sort.Strings(r.Addresses)
		sort.Slice(r.SRV, func(i, j int) bool {
			if r.SRV[i].Target == r.SRV[j].Target {
				return r.SRV[i].Port < r.SRV[j].Port
			}
			return r.SRV[i].Target < r.SRV[j].Target
		})
	}
	return p
}
