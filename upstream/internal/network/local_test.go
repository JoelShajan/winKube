package network

import (
	"slices"
	"testing"
)

func TestClusterIPLocalIntersectsPolicy(t *testing.T) {
	const vip = "10.0.1.2"
	const a, b, c = "10.0.2.1", "10.0.2.2", "10.0.2.3"
	all := []string{b + ":8080", c + ":8080"}
	for _, filtered := range []bool{false, true} {
		listener := Listener{Protocol: "tcp", Port: 80, NodePort: 32001, Destinations: all}
		if filtered {
			listener.BySource = map[string][]string{a: {all[1]}, b: all, c: all}
			listener.External = all
		}
		plan := Plan{Services: map[string][]Listener{vip: {listener}}}
		plan.RestrictClusterIP(vip, map[string]string{a: "east", b: "east", c: "west", "10.0.2.4": "empty"})
		l := plan.Services[vip][0]
		if l.BySource == nil || len(l.External) > 0 || len(l.BySource["10.0.2.4"]) != 0 || !slices.Equal(l.BySource[b], all[:1]) || !slices.Equal(l.BySource[c], all[1:]) {
			t.Fatal("wrong local route", l)
		}
		if filtered && len(l.BySource[a]) != 0 || !filtered && !slices.Equal(l.BySource[a], all[:1]) {
			t.Fatal("policy intersection", l.BySource)
		}
		node := l.ForNodePort()
		if !slices.Equal(node.BySource[a], listener.BySource[a]) || !slices.Equal(node.External, listener.External) || !slices.Equal(node.Destinations, all) {
			t.Fatal("ClusterIP selection changed NodePort", node)
		}
	}
}

func TestLocalWithoutVerifiedSources(t *testing.T) {
	const vip = "10.0.1.2"
	p := Plan{Services: map[string][]Listener{vip: {{Protocol: "udp", Port: 53, Destinations: []string{"10.0.2.3:53"}}}}}
	p.RestrictClusterIP(vip, nil)
	l := p.Services[vip][0]
	if l.BySource == nil || len(l.BySource) != 0 || len(l.External) != 0 {
		t.Fatal("missing inventory permitted traffic")
	}
}
