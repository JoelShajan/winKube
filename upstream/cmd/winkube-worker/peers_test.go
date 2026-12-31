package main

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestRemoteEndpointRequiresFreshMatchingInventory(t *testing.T) {
	const ip = "10.128.1.143"
	const name = "wk-east"
	const uid = "example-uid"
	ref := &v1.ObjectReference{Kind: "Pod", Namespace: "web", Name: "app", UID: uid}
	endpoint := discovery.Endpoint{NodeName: ptr.To(name), TargetRef: ref, Addresses: []string{ip}, Conditions: discovery.EndpointConditions{Ready: ptr.To(true)}}
	slice := discovery.EndpointSlice{ObjectMeta: meta.ObjectMeta{Namespace: "web", Labels: map[string]string{discovery.LabelManagedBy: "endpointslice-controller.k8s.io"}}, AddressType: discovery.AddressTypeIPv4, Endpoints: []discovery.Endpoint{endpoint}}
	live := snapshot{time.Now(), map[string]memberAddress{uid: {"web", "app", ip}}}
	inv := peerInventory{nodes: map[string]snapshot{name: live}}
	local := map[string]string{"local": "10.128.1.142"}
	check := func(want string) {
		t.Helper()
		result, _, _ := inv.endpoints(local, netip.MustParsePrefix("10.128.1.128/25"), []discovery.EndpointSlice{*slice.DeepCopy()})
		if result[uid] != want || result["local"] != local["local"] || len(local) != 1 {
			t.Fatal("wrong routing or local ownership", result, local)
		}
	}
	check(ip)
	ref.Namespace = "other"
	check("")
	ref.Namespace = "web"
	ref.Name = "changed"
	check("")
	ref.Name = "app"
	local["local"] = ip
	check("")
	local["local"] = "10.128.1.142"
	inv.nodes["wk-other"] = live
	check("")
	delete(inv.nodes, "wk-other")
	inv.nodes[name] = snapshot{time.Now().Add(-time.Minute), live.addresses}
	check("")
	inv.nodes[name] = live
	slice.Endpoints[0].Conditions.Ready = ptr.To(false)
	check("")
	slice.Endpoints[0].Conditions.Ready = ptr.To(true)
	slice.Labels[discovery.LabelManagedBy] = "other"
	check("")
}

func TestPublishMembersRequiresPolicyRead(t *testing.T) {
	w := worker{}
	pod := &v1.Pod{ObjectMeta: meta.ObjectMeta{Name: "app", Namespace: "web"}}
	view := nodeView{pods: map[string]*v1.Pod{"a": pod, "b": pod}, unsupportedPolicy: map[string]bool{"b": true}}
	owned := map[string]string{"a": "10.128.1.131", "b": "10.128.1.132"}
	w.publishMembers(view, owned, nil)
	if got := w.published.Load(); got == nil || len(got.addresses) != 1 || got.addresses["a"].IP != owned["a"] {
		t.Fatal("unexpected published inventory", got)
	}
	w.publishMembers(view, owned, errors.New("API unavailable"))
	if got := w.published.Load(); got != nil {
		t.Fatal("advertised stale inventory after a policy error")
	}
}

func TestUnrelatedPolicyPreservesPeerServiceTraffic(t *testing.T) {
	n, svc, slice, local := testPlan()
	const peerIP, clientIP = "10.128.3.144", "10.128.3.145"
	inv := peerInventory{nodes: map[string]snapshot{"wk-east": {time.Now(), map[string]memberAddress{
		"peer":   {"sales", "app", peerIP},
		"client": {"sales", "client", clientIP},
	}}}}
	slice.Labels[discovery.LabelManagedBy] = "endpointslice-controller.k8s.io"
	slice.Endpoints = append(slice.Endpoints, discovery.Endpoint{
		NodeName: ptr.To("wk-east"), TargetRef: &v1.ObjectReference{Kind: "Pod", Name: "app", Namespace: "sales", UID: "peer"},
		Addresses: []string{peerIP}, Conditions: discovery.EndpointConditions{Ready: ptr.To(true)},
	})
	unmanaged := slice.DeepCopy()
	unmanaged.Labels[discovery.LabelManagedBy] = "other"
	slices := []discovery.EndpointSlice{slice, *unmanaged}
	targets, participants, nodeIPs := inv.endpoints(local, netip.MustParsePrefix("10.128.3.128/25"), slices)
	if nodeIPs[clientIP] != "wk-east" || nodeIPs[peerIP] != "wk-east" || participants["client"] != clientIP || targets["client"] != "" || len(local) != 2 || len(slices[1].Endpoints[2].Addresses) != 0 {
		t.Fatal("failed to separate relay, endpoint and runtime ownership")
	}
	plan := n.plan([]v1.Service{svc}, slices, targets, nil)
	plan.Policies = map[string]network.Policy{"first": {Ingress: network.Direction{Isolated: true}}}
	plan.FilterServices(participants)
	got := plan.Services[svc.Spec.ClusterIP][0].BySource
	want := []string{local["second"] + ":4500", peerIP + ":4500"}
	for _, ip := range []string{clientIP, local["second"]} {
		if len(got[ip]) != len(want) || got[ip][0] != want[0] || got[ip][1] != want[1] {
			t.Fatalf("wrong relay destinations %q", got[ip])
		}
	}
}
