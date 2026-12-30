package main

import (
	"net/netip"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A selectorless Service can use EndpointSlices with only an address.
// Resolve unambiguous local addresses in this snapshot before planning.
// Never infer remote membership or override an explicit target reference.
func resolveLocalEndpoints(services []v1.Service, slices []discovery.EndpointSlice, local map[string]string, pods map[string]*v1.Pod, attachments map[string]network.Attachment) {
	manual := map[string]bool{}
	for i := range services {
		svc := &services[i]
		if svc.Spec.Selector == nil && svc.DeletionTimestamp == nil && svc.Spec.Type != v1.ServiceTypeExternalName && !(svc.Namespace == v1.NamespaceDefault && svc.Name == "kubernetes") {
			manual[svc.Namespace+"/"+svc.Name] = true
		}
	}
	if len(manual) == 0 {
		return
	}
	byAddress := make(map[string]*v1.Pod, len(local))
	for uid, ip := range local {
		addr, err := netip.ParseAddr(ip)
		if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() {
			continue
		}
		p := pods[uid]
		target := attachments[uid]
		_, duplicate := byAddress[ip]
		if duplicate || p == nil || string(p.UID) != uid || p.DeletionTimestamp != nil || finished(p) || target.Instance == "" || target.Sandbox == "" || target.Node != p.Spec.NodeName {
			byAddress[ip] = nil
			continue
		}
		byAddress[ip] = p
	}
	for i := range slices {
		sl := &slices[i]
		if !manual[sl.Namespace+"/"+sl.Labels[discovery.LabelServiceName]] || sl.AddressType != discovery.AddressTypeIPv4 || sl.DeletionTimestamp != nil || meta.GetControllerOfNoCopy(sl) != nil || sl.Labels[discovery.LabelManagedBy] == "endpointslice-controller.k8s.io" {
			continue
		}
		for j := range sl.Endpoints {
			ep := &sl.Endpoints[j]
			if ep.TargetRef != nil || len(ep.Addresses) != 1 {
				continue
			}
			p := byAddress[ep.Addresses[0]]
			if p == nil || p.Namespace != sl.Namespace || (ep.NodeName != nil && *ep.NodeName != p.Spec.NodeName) {
				continue
			}
			ep.TargetRef = &v1.ObjectReference{Kind: "Pod", Namespace: p.Namespace, Name: p.Name, UID: p.UID}
		}
	}
}
