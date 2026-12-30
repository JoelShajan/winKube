package docker

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/JoelShajan/winKube/internal/network"
)

func TestPolicyScopeAndFailure(t *testing.T) {
	id := strings.Repeat("a", 64)
	stops := 0
	d := dockerRuntime{owner: "lab", owned: map[string]string{id: "uid"}, bridge: &bridge{name: "private", dns: "10.0.0.2"},
		client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			body := ""
			switch {
			case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/json"):
				body = `{"State":{"Running":true},"Config":{"Labels":{"io.winkube.cluster":"lab","io.winkube.pod":"uid"}},"HostConfig":{"NetworkMode":"host"}}`
			case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/stop"):
				stops++
			default:
				t.Fatal("unexpected operation", r.Method, r.URL)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
	plan := network.Plan{Attachments: map[string]network.Attachment{"uid": {Instance: id, Sandbox: "uid"}}, Policies: map[string]network.Policy{"uid": {Ingress: network.Direction{Isolated: true}}}}
	if err := d.syncFilters(t.Context(), plan); err == nil || stops != 1 || len(d.guards.installed) != 0 {
		t.Fatal("failed enforcement did not stop the affected sandbox", err)
	}
	plan.Attachments["uid"] = network.Attachment{Instance: strings.Repeat("f", 64), Sandbox: "uid"}
	if err := d.syncFilters(t.Context(), plan); err == nil || stops != 1 {
		t.Fatal("foreign target accepted")
	}
}

func TestRelayRules(t *testing.T) {
	addresses := map[string]string{"client": "10.0.0.4", "web": "10.0.0.5"}
	plan := network.Plan{Addresses: addresses, Policies: map[string]network.Policy{
		"web":    {Ingress: network.Direction{Isolated: true, Allow: []network.Rule{allow("10.0.0.4", "tcp", 8080)}}},
		"client": {Egress: network.Direction{Isolated: true, Allow: []network.Rule{allow("10.0.0.5", "tcp", 8080)}}},
	}, Services: map[string][]network.Listener{"10.0.1.1": {{Port: 80, Protocol: "tcp", Destinations: []string{"10.0.0.5:8080"}}}}}
	plan.FilterServices(addresses)
	rules := effectivePolicies(plan, "10.0.0.2")
	if !rules["web"].Ingress.Allows("10.0.1.1", "tcp", 8080) || rules["web"].Ingress.Allows("10.0.1.1", "tcp", 80) {
		t.Fatal("wrong backend port")
	}
	if !rules["client"].Egress.Allows("10.0.1.1", "tcp", 80) || rules["client"].Egress.Allows("10.0.1.1", "tcp", 8080) {
		t.Fatal("wrong frontend port")
	}
}
