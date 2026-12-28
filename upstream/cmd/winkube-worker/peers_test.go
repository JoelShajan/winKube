package main

import (
	"net/netip"
	"testing"
	"time"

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
		result := inv.endpoints(local, netip.MustParsePrefix("10.128.0.0/24"), []discovery.EndpointSlice{*slice.DeepCopy()})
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
