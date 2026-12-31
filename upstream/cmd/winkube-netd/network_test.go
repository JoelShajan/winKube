package main

import (
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
	relayconfig "github.com/JoelShajan/winKube/internal/relay"
	dns "golang.org/x/net/dns/dnsmessage"
)

func TestDNS(t *testing.T) {
	const svc = "web.default.svc.cluster.local."
	records := map[string]network.Record{
		svc:                                {Addresses: []string{"10.128.2.13"}},
		"alias.default.svc.cluster.local.": {Alias: svc},
		"_http._tcp." + svc:                {SRV: []network.Location{{Target: svc, Port: 8080}}},
	}
	forwarded := 0
	ask := func(name string, kind dns.Type) dns.Message {
		q := dns.Message{Header: dns.Header{ID: 14, RecursionDesired: true}, Questions: []dns.Question{{Name: dns.MustNewName(name), Type: kind, Class: dns.ClassINET}}}
		data, err := q.Pack()
		if err != nil {
			t.Fatal(err)
		}
		reply := answer(data, records, func([]byte) []byte { forwarded++; return nil })
		var result dns.Message
		if err := result.Unpack(reply); err != nil || result.ID != 14 || !result.Response {
			t.Fatal(err, result)
		}
		return result
	}
	if got := ask("WEB.default.svc.cluster.local.", dns.TypeA).Answers[0].Body.(*dns.AResource).A; got != [4]byte{10, 128, 2, 13} {
		t.Fatal(got)
	}
	if r := ask(svc, dns.TypeAAAA); len(r.Answers) != 0 || r.RCode != dns.RCodeSuccess {
		t.Fatal(r)
	}
	if r := ask("_http._tcp."+svc, dns.TypeSRV).Answers[0].Body.(*dns.SRVResource); r.Port != 8080 || r.Target.String() != svc {
		t.Fatal(r)
	}
	if r := ask("alias.default.svc.cluster.local.", dns.TypeA); len(r.Answers) != 2 {
		t.Fatal(r)
	}
	if r := ask("deleted.default.svc.cluster.local.", dns.TypeA); r.RCode != dns.RCodeNameError || forwarded != 0 {
		t.Fatal(r)
	}
	ask("public.example.", dns.TypeA)
	if forwarded != 1 {
		t.Fatal("non-cluster query not forwarded")
	}
	if answer([]byte{1, 2}, records, nil) != nil {
		t.Fatal("malformed DNS request accepted")
	}
}

func TestRelayExpiry(t *testing.T) {
	p := pool{}
	for _, deadline := range []int64{0, time.Now().Add(-time.Second).Unix()} {
		current.Store(&relayconfig.Config{RelayDeadline: deadline, Listeners: []network.Listener{{Destinations: []string{"old"}}}})
		if p.choose("client") != "" {
			t.Fatal("accepted expired relay grant")
		}
	}
	current.Store(&relayconfig.Config{RelayDeadline: time.Now().Add(time.Minute).Unix(), Listeners: []network.Listener{{Destinations: []string{"new"}}}})
	if p.choose("client") != "new" {
		t.Fatal("did not resume after valid update")
	}
}

func TestListenerReorderAndWithdrawal(t *testing.T) {
	a := network.Listener{Bind: "127.0.0.1", Port: 8080, Protocol: "tcp", Destinations: []string{"local"}}
	b := network.Listener{Bind: "10.0.0.2", Port: 8080, Protocol: "tcp", Destinations: []string{"node"}}
	p := pool{key: keyOf(a)}
	for _, list := range [][]network.Listener{{a, b}, {b, a}, {b}} {
		current.Store(&relayconfig.Config{RelayDeadline: time.Now().Add(time.Minute).Unix(), Listeners: list})
		want := "local"
		if len(list) == 1 {
			want = ""
		}
		if got := p.choose("127.0.0.1:1234"); got != want {
			t.Fatalf("socket routed to %q, want %q", got, want)
		}
	}
}

func TestSelection(t *testing.T) {
	current.Store(&relayconfig.Config{RelayDeadline: time.Now().Add(time.Minute).Unix(), Listeners: []network.Listener{{Destinations: []string{"a", "b"}}}})
	p := pool{}
	if p.choose("a") != "a" || p.choose("a") != "b" || p.choose("b") != "a" {
		t.Fatal("not round robin")
	}
	current.Store(&relayconfig.Config{RelayDeadline: time.Now().Add(time.Minute).Unix(), Listeners: []network.Listener{{ClientIP: true, Destinations: []string{"a", "b"}}}})
	if p.choose("10.0.0.1:10") != p.choose("10.0.0.1:11") {
		t.Fatal("affinity lost")
	}
	current.Store(&relayconfig.Config{RelayDeadline: time.Now().Add(time.Minute).Unix(), Listeners: []network.Listener{{}}})
	if p.choose("a") != "" {
		t.Fatal("stale backend")
	}
}

func TestSourceRestrictions(t *testing.T) {
	current.Store(&relayconfig.Config{RelayDeadline: time.Now().Add(time.Minute).Unix(), Listeners: []network.Listener{{Destinations: []string{"backend"}, BySource: map[string][]string{
		"10.0.0.1": {"allowed"}, "10.0.0.2": nil,
	}, External: []string{"external"}}}})
	p := pool{}
	if p.choose("10.0.0.1:5678") != "allowed" || p.choose("10.0.0.2:5678") != "" || p.choose("192.0.2.1:1234") != "" {
		t.Fatal("unexpected relay access")
	}
	current.Load().Listeners[0].NodePort = 31400
	if p.choose("10.0.0.2:5678") != "" || p.choose("192.0.2.1:1234") != "external" {
		t.Fatal("NodePort fallback used for denied Pod")
	}
}
