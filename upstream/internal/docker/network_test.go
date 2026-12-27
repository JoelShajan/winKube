package docker

import (
	"github.com/JoelShajan/winKube/internal/network"
	"testing"
)

func TestBridgeLayout(t *testing.T) {
	subnet, gateway, pool, dns, err := layout("10.146.64.0/24")
	if err != nil || subnet != "10.146.64.0/23" || gateway != "10.146.65.1" || dns != "10.146.65.2" || pool != "10.146.65.128/25" {
		t.Fatal(subnet, gateway, pool, dns, err)
	}
	if _, _, _, _, err := layout("10.96.0.0/12"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := layout("127.0.0.1/32"); err == nil {
		t.Fatal("unsafe network")
	}
}
func TestNodePortSeparation(t *testing.T) {
	routes := map[string][]network.Listener{"10.146.64.9": {{Port: 80, NodePort: 32001, Protocol: "tcp"}, {Port: 53, Protocol: "udp"}}}
	actual := frontends("10.146.65.2", routes)
	if actual["10.146.64.9"][0].NodePort != 0 || actual["10.146.65.3"][0].Port != 32001 || len(actual["10.146.65.3"]) != 1 {
		t.Fatal(actual)
	}
	if routes["10.146.64.9"][0].NodePort != 32001 {
		t.Fatal("provider mutated snapshot")
	}
}
