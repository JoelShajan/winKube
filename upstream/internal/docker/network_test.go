package docker

import (
	"net/netip"
	"testing"

	"github.com/JoelShajan/winKube/internal/network"
)

func TestPoolGrowthKeepsServiceAndHelperAddresses(t *testing.T) {
	for _, cidr := range []string{"10.128.0.0/24", "10.146.66.0/24", "10.255.254.0/24"} {
		service := netip.MustParsePrefix(cidr)
		_, originalGateway, _, originalDNS, err := layout(cidr, 110)
		if err != nil {
			t.Fatal(err)
		}
		for _, slots := range []int64{1, 110, 127, 128, 220, 255, 256, 330, 511, 512, 990, 11000, maxPoolSlots} {
			subnet, gateway, pool, dns, err := layout(cidr, slots)
			if err != nil {
				t.Fatal(slots, err)
			}
			bridge := netip.MustParsePrefix(subnet)
			pods := netip.MustParsePrefix(pool)
			if !bridge.Contains(service.Addr()) || !bridge.Contains(pods.Addr()) || bridge.Bits() >= pods.Bits() || pods.Overlaps(service) ||
				gateway != originalGateway || dns != originalDNS || (int64(1)<<(32-pods.Bits()))-1 < slots {
				t.Fatalf("invalid layout %s %s %s for %d", service, bridge, pods, slots)
			}
			for _, ip := range []netip.Addr{netip.MustParseAddr(gateway), netip.MustParseAddr(dns), netip.MustParseAddr(dns).Next()} {
				if pods.Contains(ip) || !bridge.Contains(ip) {
					t.Fatalf("helper %s conflicts with %s", ip, pods)
				}
			}
		}
	}
	for _, slots := range []int64{-1, 0, maxPoolSlots + 1} {
		if _, _, _, _, err := layout("10.128.0.0/24", slots); err == nil {
			t.Fatalf("invalid reservation %d", slots)
		}
	}
	if _, _, _, _, err := layout("10.96.0.0/12", 220); err == nil {
		t.Fatal("overcommitted legacy pool")
	}
}

func TestAdjacentProfileCapacity(t *testing.T) {
	for _, tc := range []struct {
		other string
		want  int64
	}{
		{"10.132.210.0", 127},
		{"10.132.214.0", 511},
		{"10.132.216.0", 1023},
		{"10.255.254.0", maxPoolSlots >> 1},
	} {
		left := netip.MustParseAddr("10.132.208.0")
		right := netip.MustParseAddr(tc.other)
		for _, pair := range [][2]netip.Addr{{left, right}, {right, left}} {
			cidr := netip.PrefixFrom(pair[0], 24).String()
			got, err := automaticCapacity(cidr, pair[1])
			if err != nil || got != tc.want {
				t.Fatal(tc, got, err)
			}
			subnet, _, _, _, err := layout(cidr, got)
			if err != nil || netip.MustParsePrefix(subnet).Contains(pair[1]) {
				t.Fatal("overlap", subnet, err)
			}
			larger, _, _, _, err := layout(cidr, got+1)
			if err == nil && !netip.MustParsePrefix(larger).Contains(pair[1]) {
				t.Fatal("unused space", larger)
			}
		}
	}
	if _, err := automaticCapacity("10.132.208.0/24", netip.MustParseAddr("10.132.208.0")); err == nil {
		t.Fatal("duplicate slot accepted")
	}
}

func TestBridgeLayout(t *testing.T) {
	subnet, gateway, pool, dns, err := layout("10.146.64.0/24", 110)
	if err != nil || subnet != "10.146.64.0/23" || gateway != "10.146.65.1" || dns != "10.146.65.2" || pool != "10.146.65.128/25" {
		t.Fatal(subnet, gateway, pool, dns, err)
	}
	if _, _, _, _, err := layout("10.96.0.0/12", 110); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := layout("127.0.0.1/32", 110); err == nil {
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
