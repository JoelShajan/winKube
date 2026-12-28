package main

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func policyPods() policyInventory {
	result := policyInventory{pods: map[string]*v1.Pod{}, addresses: map[string]string{"a": "10.0.0.1", "b": "10.0.0.2", "c": "10.0.0.3"}, namespaces: map[string]labels.Set{"local": {"team": "a"}, "remote": {"team": "b"}}}
	for name := range result.addresses {
		p := sample()
		p.Namespace = "local"
		p.Labels = map[string]string{"app": name}
		p.Spec.Containers[0].Ports = []v1.ContainerPort{{Name: "web", Protocol: v1.ProtocolTCP, ContainerPort: 8888}}
		result.pods[name] = p
	}
	result.pods["c"].Namespace = "remote"
	result.pods["c"].Spec.Containers[0].Ports[0].ContainerPort = 9000
	return result
}

func TestExpectedNetworkIsolation(t *testing.T) {
	inventory := policyPods()
	policy := netv1.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Namespace: "local"}, Spec: netv1.NetworkPolicySpec{
		PodSelector: meta.LabelSelector{MatchLabels: map[string]string{"app": "a"}},
	}}
	deny := inventory.compile([]netv1.NetworkPolicy{policy})
	if len(deny) != 1 || !deny["a"].Ingress.Isolated || deny["a"].Egress.Isolated {
		t.Fatal("default policy types", deny)
	}
	allow := policy.DeepCopy()
	peer := &meta.LabelSelector{MatchExpressions: []meta.LabelSelectorRequirement{{Key: "app", Operator: meta.LabelSelectorOpIn, Values: []string{"b", "c"}}}}
	ports := []netv1.NetworkPolicyPort{{Port: ptr.To(intstr.FromString("web"))}}
	allow.Spec.Ingress = []netv1.NetworkPolicyIngressRule{{From: []netv1.NetworkPolicyPeer{{PodSelector: peer}}, Ports: ports}}
	inbound := inventory.compile([]netv1.NetworkPolicy{*allow, policy})["a"].Ingress
	if !inbound.Allows("10.0.0.2", "tcp", 8888) || inbound.Allows("10.0.0.3", "tcp", 8888) || inbound.Allows("10.0.0.2", "udp", 8888) {
		t.Fatal("same namespace ingress", inbound)
	}
	allow.Spec.Ingress[0].From[0].NamespaceSelector = &meta.LabelSelector{MatchLabels: map[string]string{"team": "b"}}
	inbound = inventory.compile([]netv1.NetworkPolicy{*allow})["a"].Ingress
	if inbound.Allows("10.0.0.2", "tcp", 8888) || !inbound.Allows("10.0.0.3", "tcp", 8888) {
		t.Fatal("combined selectors", inbound)
	}
	inventory.pods["c"].Labels["app"] = "other"
	if inventory.compile([]netv1.NetworkPolicy{*allow})["a"].Ingress.Allows("10.0.0.3", "tcp", 8888) {
		t.Fatal("label removal ignored")
	}
	policy.Spec.PolicyTypes = []netv1.PolicyType{netv1.PolicyTypeEgress}
	policy.Spec.Egress = []netv1.NetworkPolicyEgressRule{{Ports: ports}}
	out := inventory.compile([]netv1.NetworkPolicy{policy})["a"]
	if out.Ingress.Isolated || !out.Egress.Allows("10.0.0.3", "tcp", 9000) || out.Egress.Allows("10.0.0.3", "tcp", 8888) || out.Egress.Allows("192.0.2.1", "tcp", 9000) {
		t.Fatal("destination named port", out)
	}
	policy.Spec.Egress = []netv1.NetworkPolicyEgressRule{{}}
	if !inventory.compile([]netv1.NetworkPolicy{policy})["a"].Egress.Allows("192.0.2.1", "udp", 53) {
		t.Fatal("empty rule must allow all")
	}
}
