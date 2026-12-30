package docker

import (
	"net/http"
	"net/netip"
	"testing"

	"github.com/JoelShajan/winKube/internal/network"
)

func TestClusterEgressRequiresBridge(t *testing.T) {
	if Features().ClusterEgress || !CombinedFeatures().ClusterEgress {
		t.Fatal("egress must come from the bridge")
	}
}

func TestClusterDialRequiresCurrentAttachment(t *testing.T) {
	d := &dockerRuntime{bridge: &bridge{name: "red"}, owned: map[string]string{"attempt": "active"}}
	b := &bridgeProvider{engine: d}
	inspections := 0
	d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Path != "/v1.47/containers/attempt/json" {
			t.Fatal("unexpected request", r.URL.Path)
		}
		inspections++
		return engineReply(200, `{"State":{"Running":true},"NetworkSettings":{"Networks":{"red":{"IPAddress":"10.0.1.3"}}}}`), nil
	})}
	target := network.ClusterTarget{Address: netip.MustParseAddrPort("10.0.1.2:80"), PodUID: "old", Attachment: network.Attachment{Instance: "attempt", Sandbox: "old"}}
	if _, err := b.DialCluster(t.Context(), target); err == nil || inspections != 0 {
		t.Fatal("accepted a retired Pod")
	}
	target.PodUID = "active"
	if _, err := b.DialCluster(t.Context(), target); err == nil || inspections != 0 {
		t.Fatal("accepted a retired sandbox")
	}
	target.Attachment.Sandbox = "active"
	if _, err := b.DialCluster(t.Context(), target); err == nil || inspections != 1 {
		t.Fatal("accepted a changed Pod address")
	}
}

func TestClusterServiceRespectsIngressIsolation(t *testing.T) {
	const vip, dns = "10.0.0.1", "10.0.1.2"
	ports := []network.Listener{{Protocol: "tcp", Port: 443, Destinations: []string{"10.0.1.3:443", "10.0.1.4:443"}, External: []string{"10.0.1.4:443"}, BySource: map[string][]string{}}}
	got := frontends(dns, map[string][]network.Listener{vip: ports})[vip][0].BySource[dns]
	if len(got) != 1 || got[0] != "10.0.1.4:443" || len(ports[0].BySource) != 0 {
		t.Fatal("wrong relay admission or mutated plan")
	}
}
