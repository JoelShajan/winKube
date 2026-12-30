package docker

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
	relayconfig "github.com/JoelShajan/winKube/internal/relay"
)

func TestAdoptedNetwork(t *testing.T) {
	subnet, gateway, pool, _, err := layout("10.146.64.0/24", 110)
	if err != nil {
		t.Fatal(err)
	}
	m := networkInfo{Driver: "bridge"}
	m.IPAM.Config = []allocation{{subnet, gateway, pool}}
	if m.validate(subnet, gateway, pool, false) != nil {
		t.Fatal("lab bridge refused")
	}
	if m.validate(subnet, gateway, pool, true) == nil {
		t.Fatal("remote bridge accepted")
	}
	m.Driver = "overlay"
	if m.validate(subnet, gateway, pool, false) == nil {
		t.Fatal("non-attachable overlay accepted")
	}
	m.Attachable = true
	if m.validate(subnet, gateway, pool, true) != nil {
		t.Fatal("approved overlay refused")
	}
	for _, bad := range []allocation{{"10.146.64.0/22", gateway, pool}, {subnet, "10.146.65.2", pool}, {subnet, gateway, ""}, {subnet, gateway, "10.146.64.128/25"}} {
		m.IPAM.Config[0] = bad
		if m.validate(subnet, gateway, pool, true) == nil {
			t.Fatal("accepted mismatched IPAM", bad)
		}
	}
	m.IPAM.Config[0] = allocation{subnet, gateway, pool}
	m.Driver = "unexpected"
	if m.validate(subnet, gateway, pool, false) == nil {
		t.Fatal("unsupported network driver accepted")
	}
}

func engineReply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(body))}
}

func TestFilterFollowsNamespaceLifetime(t *testing.T) {
	holder := strings.Repeat("a", 64)
	helperID := strings.Repeat("b", 64)
	sandbox, started := "one", "first"
	starts := 0
	d := dockerRuntime{owner: "lab", bridge: &bridge{name: "private", image: "img"}}
	d.guards.desired = map[string]network.Policy{"uid": {Ingress: network.Direction{Isolated: true}}}
	d.guards.installed = map[string]installedFilter{}
	d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/v1.47/containers/")
		switch r.Method + " " + path {
		case "GET " + holder + "/json":
			return engineReply(200, fmt.Sprintf(`{"State":{"Running":true,"StartedAt":%q},"NetworkSettings":{"SandboxID":%q},"Config":{"Labels":{"io.winkube.cluster":"lab","io.winkube.sandbox":"uid"}},"HostConfig":{"NetworkMode":"private"}}`, started, sandbox)), nil
		case "POST create":
			starts++
			return engineReply(201, `{"ID":"`+helperID+`"}`), nil
		case "POST " + helperID + "/start", "DELETE " + helperID:
			return engineReply(204, ""), nil
		case "POST " + helperID + "/wait":
			return engineReply(200, `{"StatusCode":0}`), nil
		default:
			t.Fatal("unexpected Docker request", r.Method, path)
			return nil, nil
		}
	})}
	check := func(n int) {
		t.Helper()
		if err := d.ensureFilter(t.Context(), "uid", holder); err != nil || starts != n {
			t.Fatal("helper count", starts, err)
		}
	}
	check(1)
	check(1)
	sandbox = "two"
	check(2)
	started = "second"
	check(3)
	sandbox = ""
	check(4)
	check(5)
}

func TestRelayRefresh(t *testing.T) {
	calls := 0
	d := dockerRuntime{bridge: &bridge{configs: map[string]publishedConfig{}}}
	d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "PUT" {
			t.Fatal("unexpected operation", r.Method)
		}
		calls++
		reader := tar.NewReader(r.Body)
		if _, err := reader.Next(); err != nil {
			t.Fatal(err)
		}
		var wire relayconfig.Config
		if err := json.NewDecoder(reader).Decode(&wire); err != nil || wire.RelayDeadline <= time.Now().Add(2*time.Minute).Unix() {
			t.Fatal("invalid relay deadline", err)
		}
		return engineReply(200, ""), nil
	})}
	h := helper{ID: "relay", State: "running", Labels: map[string]string{"io.winkube.ports": protocolVersion + ":80/tcp:0"}}
	cfg := relayconfig.Config{Listeners: []network.Listener{{Protocol: "tcp", Port: 80}}}
	check := func(want int) {
		t.Helper()
		if err := d.ensureHelper(t.Context(), "vip", cfg, h); err != nil || calls != want {
			t.Fatal("unexpected refresh count", calls, err)
		}
	}
	check(1)
	check(1)
	old := d.bridge.configs[h.ID]
	old.sent = time.Now().Add(-relayRefresh)
	d.bridge.configs[h.ID] = old
	check(2)
}

func TestFailedPlanWithdrawsRelays(t *testing.T) {
	for _, fault := range []string{"inventory", "dns", "filter", "service"} {
		t.Run(fault, func(t *testing.T) {
			removed := 0
			d := dockerRuntime{owner: "lab", bridge: &bridge{dns: "10.0.0.2", configs: map[string]publishedConfig{"relay": {}, "dns": {dns: true}}}}
			d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				path := strings.TrimPrefix(r.URL.Path, "/v1.47/containers/")
				switch r.Method + " " + path {
				case "GET json":
					if fault == "inventory" {
						return engineReply(500, ""), nil
					}
					return engineReply(200, fmt.Sprintf(`[{"ID":"dns","State":"running","Labels":{"io.winkube.relay":"10.0.0.2","io.winkube.cluster":"lab","io.winkube.ports":"%s:"}},{"ID":"relay","State":"running","Labels":{"io.winkube.relay":"10.0.0.3","io.winkube.cluster":"lab","io.winkube.ports":"%s:80/tcp:0"}}]`, protocolVersion, protocolVersion)), nil
				case "PUT dns/archive":
					if fault == "dns" {
						return engineReply(500, ""), nil
					}
					return engineReply(200, ""), nil
				case "PUT relay/archive":
					return engineReply(500, ""), nil
				case "DELETE relay":
					removed++
					return engineReply(200, ""), nil
				default:
					t.Fatal("unexpected operation", r.Method, path)
					return nil, nil
				}
			})}
			plan := network.Plan{Policies: map[string]network.Policy{"protected": {Ingress: network.Direction{Isolated: true}}}, Services: map[string][]network.Listener{"10.0.0.3": {{Protocol: "tcp", Port: 80}}}}
			if fault == "filter" {
				plan.Attachments = map[string]network.Attachment{"protected": {Instance: "unrecognized", Sandbox: "protected"}}
			}
			if err := (&bridgeProvider{engine: &d}).ApplyNetwork(t.Context(), plan); err == nil || removed != 1 {
				t.Fatal("failed to withdraw relay", removed, err)
			}
			if _, ok := d.bridge.configs["relay"]; ok {
				t.Fatal("stale relay cache")
			}
		})
	}
}
