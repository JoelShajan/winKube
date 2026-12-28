package network

import "testing"

func TestIPBlocksAndUnions(t *testing.T) {
	d := Direction{Isolated: true, Allow: []Rule{
		{CIDR: "10.0.0.0/8", Except: []string{"10.1.0.0/16"}, Protocol: "tcp", First: 8000, Last: 8010},
		{CIDR: "10.1.0.7/32", Protocol: "udp", First: 53, Last: 53},
	}}
	for _, test := range []struct {
		ip, protocol string
		port         int32
		allowed      bool
	}{
		{"10.0.0.1", "tcp", 8000, true}, {"10.0.0.1", "tcp", 8010, true}, {"10.0.0.1", "tcp", 8011, false},
		{"10.0.0.1", "udp", 8001, false}, {"10.1.0.7", "tcp", 8000, false}, {"10.1.0.7", "udp", 53, true},
		{"10.1.0.8", "udp", 53, false}, {"::1", "tcp", 8000, false}, {"invalid", "tcp", 8000, false},
	} {
		if d.Allows(test.ip, test.protocol, test.port) != test.allowed {
			t.Fatal(test)
		}
	}
}

func TestServiceAuthorizationUsesSourceAndTargetPort(t *testing.T) {
	const a = "10.0.0.1"
	const b = "10.0.0.2"
	const c = "10.0.0.3"
	addresses := map[string]string{"a": a, "b": b, "c": c}
	selected := Direction{Isolated: true, Allow: []Rule{{CIDR: a + "/32", Protocol: "tcp", First: 8080, Last: 8080}}}
	toB := Direction{Isolated: true, Allow: []Rule{{CIDR: b + "/32", Protocol: "tcp", First: 8080, Last: 8080}}}
	plan := Plan{Policies: map[string]Policy{"a": {Egress: toB}, "b": {Ingress: selected}},
		Services: map[string][]Listener{"10.0.1.2": {{Protocol: "tcp", Port: 80, Destinations: []string{b + ":8080", c + ":8080", "192.0.2.1:8080"}}}}}
	plan.FilterServices(addresses)
	l := plan.Services["10.0.1.2"][0]
	if len(l.BySource[a]) != 1 || l.BySource[a][0] != b+":8080" {
		t.Fatal("egress ignored", l)
	}
	if len(l.BySource[c]) != 1 || l.BySource[c][0] != c+":8080" {
		t.Fatal("ingress ignored", l)
	}
	if len(l.External) != 1 || l.External[0] != c+":8080" {
		t.Fatal("unexpected external route", l)
	}
}
