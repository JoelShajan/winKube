package docker

import (
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestCompactBridge(t *testing.T) {
	for _, tc := range []struct{ cidr, other string }{
		{"10.132.208.0/24", "10.132.214.0"},
		{"10.132.214.0/24", "10.132.208.0"},
		{"10.132.208.0/24", "10.132.210.0"},
	} {
		neighbor := netip.MustParseAddr(tc.other)
		auto, err := automaticCapacity(tc.cidr, neighbor)
		if err != nil {
			t.Fatal(err)
		}
		subnet, gw, pool, resolver, err := layout(tc.cidr, auto)
		if err != nil {
			t.Fatal(err)
		}
		bridge := netip.MustParsePrefix(subnet)
		service := netip.MustParsePrefix(tc.cidr)
		dynamic := netip.MustParsePrefix(pool)
		if bridge.Contains(neighbor) {
			t.Fatal("overlap")
		}
		dns := netip.MustParseAddr(resolver)
		seen := map[netip.Addr]bool{netip.MustParseAddr(gw): true, dns: true, dns.Next(): true}
		extra := availableBesideHelpers(tc.cidr, auto)
		for _, value := range extra {
			ip := netip.MustParseAddr(value)
			if seen[ip] || !bridge.Contains(ip) || service.Contains(ip) || dynamic.Contains(ip) || ip == bridge.Addr() || !bridge.Contains(ip.Next()) {
				t.Fatal("invalid fixed address", ip)
			}
			seen[ip] = true
		}
		for ip := bridge.Addr().Next(); bridge.Contains(ip.Next()); ip = ip.Next() {
			if !seen[ip] && !service.Contains(ip) && !dynamic.Contains(ip) {
				t.Fatal("unusable address", ip)
			}
		}
		o := Options{LocalSlots: auto + int64(len(extra)) - 1}
		if err := o.ReserveAddresses(tc.cidr, neighbor, "peer", 1); err != nil || len(o.fixedIPs) != len(extra) {
			t.Fatal(o, err)
		}
		o.LocalSlots++
		if err := o.ReserveAddresses(tc.cidr, neighbor, "peer", 1); err == nil {
			t.Fatal("overcommit")
		}
		o = Options{LocalSlots: 5 * 110}
		if auto >= 511 {
			if err := o.ReserveAddresses(tc.cidr, neighbor, "peer", 5); err != nil || int64(len(o.fixedIPs)) != o.LocalSlots+5-auto {
				t.Fatal(o, err)
			}
		}
	}
}

func TestFixedAddressReservationRecovery(t *testing.T) {
	const ip = "10.132.209.4"
	holder := strings.Repeat("a", 64)
	d := &dockerRuntime{owner: "lab", options: Options{fixedIPs: []string{ip}}, sandboxes: map[string]*cri.PodSandboxConfig{}}
	actual := ip
	d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1.47/containers/json":
			return engineReply(http.StatusOK, fmt.Sprintf(`[{"ID":%q,"State":"running","Names":["/winkube-pause-lab-uid"],"Labels":{"io.winkube.cluster":"lab","io.winkube.sandbox":"uid","io.winkube.sandbox-address":%q},"NetworkSettings":{"Networks":{"winkube-lab":{"IPAddress":%q}}}}]`, holder, ip, actual)), nil
		case "DELETE /v1.47/containers/" + holder:
			return engineReply(http.StatusNoContent, ""), nil
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
			return nil, nil
		}
	})}
	if _, err := d.ListContainers(t.Context(), &cri.ListContainersRequest{}); err != nil || d.freeAddress() != "" {
		t.Fatal("lost assignment", err)
	}
	actual = "10.132.209.5"
	if _, err := d.ListContainers(t.Context(), &cri.ListContainersRequest{}); err == nil || d.freeAddress() != "" {
		t.Fatal("accepted address mismatch")
	}
	if err := d.removePause(t.Context(), "uid"); err != nil || d.freeAddress() != ip {
		t.Fatal("reservation not reused", err)
	}
}
