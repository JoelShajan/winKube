package main

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func TestSharedNodeEndpoint(t *testing.T) {
	n, svc, slice, _ := testPlan()
	svc.UID = "current"
	svc.Spec.Selector = map[string]string{"app": "store"}
	svc.Spec.Ports[0].TargetPort = intstr.FromInt32(*slice.Ports[0].Port)
	p := sample()
	p.Namespace = svc.Namespace
	p.Labels = svc.Spec.Selector
	p.Spec.HostNetwork = true
	n.nodes = map[string]string{p.Spec.NodeName: "10.128.3.130"}
	slice.Labels[discovery.LabelManagedBy] = "endpointslice-controller.k8s.io"
	slice.OwnerReferences = []meta.OwnerReference{{APIVersion: "v1", Kind: "Service", UID: svc.UID, Name: svc.Name, Controller: ptr.To(true)}}
	slice.Endpoints = []discovery.Endpoint{{Addresses: []string{n.nodes[p.Spec.NodeName]}, NodeName: &p.Spec.NodeName, TargetRef: &v1.ObjectReference{
		Kind: "Pod", Name: p.Name, Namespace: p.Namespace, UID: p.UID,
	}}}
	run := func(s *discovery.EndpointSlice, pod *v1.Pod) int {
		h := map[string]*v1.Pod{string(p.UID): pod}
		result := n.plan([]v1.Service{svc}, []discovery.EndpointSlice{*s}, nil, h)
		return len(result.Services[svc.Spec.ClusterIP][0].Destinations)
	}
	worker := worker{network: n}
	private := map[string]string{}
	destinations, participants, locations := worker.serviceInventory(private, nil, map[string]*v1.Pod{string(p.UID): p}, nil)
	if len(private) != 0 || len(destinations) != 0 || participants[string(p.UID)] != n.nodes[p.Spec.NodeName] || locations[n.nodes[p.Spec.NodeName]] != p.Spec.NodeName {
		t.Fatal("shared address mixed with private Pod ownership")
	}
	if run(&slice, p) != 1 || run(&slice, nil) != 0 {
		t.Fatal("live host membership not required")
	}
	for name, edit := range map[string]func(*discovery.EndpointSlice){
		"manual":    func(s *discovery.EndpointSlice) { s.OwnerReferences = nil },
		"manager":   func(s *discovery.EndpointSlice) { delete(s.Labels, discovery.LabelManagedBy) },
		"stale":     func(s *discovery.EndpointSlice) { s.OwnerReferences[0].UID = "removed" },
		"pod":       func(s *discovery.EndpointSlice) { s.Endpoints[0].TargetRef.Name = "another" },
		"node":      func(s *discovery.EndpointSlice) { s.Endpoints[0].NodeName = ptr.To("other") },
		"address":   func(s *discovery.EndpointSlice) { s.Endpoints[0].Addresses[0] = "10.128.3.131" },
		"port":      func(s *discovery.EndpointSlice) { s.Ports[0].Port = ptr.To(svc.Spec.Ports[0].Port) },
		"not-ready": func(s *discovery.EndpointSlice) { s.Endpoints[0].Conditions.Ready = ptr.To(false) },
	} {
		changed := slice.DeepCopy()
		edit(changed)
		if run(changed, p) != 0 {
			t.Error("accepted", name)
		}
	}
	other := p.DeepCopy()
	other.Labels = nil
	if run(&slice, other) != 0 {
		t.Fatal("selector mismatch")
	}
}
