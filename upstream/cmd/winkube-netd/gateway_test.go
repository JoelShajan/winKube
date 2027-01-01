package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestGatewayClusterScope(t *testing.T) {
	cfg := gatewayConfig{Networks: []netip.Prefix{
		netip.MustParsePrefix("10.152.8.0/24"),
		netip.MustParsePrefix("10.152.9.2/32"),
		netip.MustParsePrefix("10.244.0.0/16"),
	}}
	for addr, ok := range map[string]bool{
		"10.152.9.2:10250": true, "10.152.8.10:53": true, "10.244.1.5:80": true,
		"10.152.9.3:10250": false, "10.152.8.1:0": false,
		"127.0.0.1:19440": false, "[::1]:443": false,
	} {
		if cfg.allows(netip.MustParseAddrPort(addr)) != ok {
			t.Errorf("unexpected permission for %s", addr)
		}
	}
	for _, req := range []struct{ method, host string }{{"GET", "10.152.8.10:53"}, {"CONNECT", "example.org:443"}, {"CONNECT", "127.0.0.1:80"}} {
		w := httptest.NewRecorder()
		cfg.ServeHTTP(w, &http.Request{Method: req.method, Host: req.host})
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s: got %d", req.method, req.host, w.Code)
		}
	}
}
