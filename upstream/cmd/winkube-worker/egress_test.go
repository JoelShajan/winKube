package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestStableNetworkMember(t *testing.T) {
	member := func(id string) *cri.Container {
		return &cri.Container{Id: id, PodSandboxId: "sandbox", Annotations: map[string]string{network.PodAddress: "10.0.1.1"}, State: cri.ContainerState_CONTAINER_RUNNING}
	}
	left, right := member("a"), member("b")
	for _, items := range []members{{"main": left, "side": right}, {"side": right, "main": left}} {
		if networkMember(items) != left {
			t.Fatal("unstable attachment")
		}
	}
	items := members{"main": left, "side": right}
	right.PodSandboxId = "different"
	if networkMember(items) != nil {
		t.Fatal("mixed sandbox accepted")
	}
	right.PodSandboxId = left.PodSandboxId
	right.Annotations[network.PodAddress] = "10.0.1.2"
	if networkMember(items) != nil {
		t.Fatal("conflicting address accepted")
	}
	right.State = cri.ContainerState_CONTAINER_EXITED
	if networkMember(items) != left {
		t.Fatal("stopped sibling changed attachment")
	}
}

func routePlan() network.Plan {
	return network.Plan{
		Addresses:   map[string]string{"uid": "10.0.1.1"},
		Attachments: map[string]network.Attachment{"uid": {Node: "node", Sandbox: "box", Instance: "attempt"}},
		Services: map[string][]network.Listener{
			"10.0.0.1": {{Protocol: "tcp", Port: 443, APIPort: 16443}},
			"10.0.0.2": {{Protocol: "tcp", Port: 80, Destinations: []string{"10.0.1.1:8080"}}, {Protocol: "udp", Port: 53, Destinations: []string{"10.0.1.1:5353"}}},
		},
	}
}

func testRoutes(plan network.Plan) *clusterRoutes {
	return newClusterRoutes(plan, []v1.Service{{ObjectMeta: meta.ObjectMeta{UID: "service"}, Spec: v1.ServiceSpec{ClusterIP: "10.0.0.2"}}})
}

func TestClusterRoutes(t *testing.T) {
	p := routePlan()
	route := testRoutes(p)
	addr := netip.MustParseAddrPort("10.0.1.1:8080")
	if v, ok := route.target(addr); !ok || v.PodUID != "uid" || v.Attachment != p.Attachments["uid"] || v.Address != addr {
		t.Fatal("Pod attachment lost")
	}
	svc := netip.MustParseAddrPort("10.0.0.2:80")
	if v, ok := route.target(svc); !ok || v.PodUID != "" || v.Address != svc {
		t.Fatal("Service destination lost")
	}
	for _, raw := range []string{"10.0.0.2:53", "10.0.0.2:8080", "10.0.1.2:8080", "10.0.0.1:443", "10.0.1.1:0"} {
		if _, ok := route.target(netip.MustParseAddrPort(raw)); ok {
			t.Fatal("unexpected route", raw)
		}
	}
	// Use an unambiguously expired snapshot, independent of Windows clock granularity.
	route.at = time.Time{}
	if _, ok := route.target(addr); ok {
		t.Fatal("expired snapshot used")
	}
	for _, change := range []func(network.Plan){
		func(p network.Plan) { delete(p.Attachments, "uid") },
		func(p network.Plan) { p.Addresses["other"] = p.Addresses["uid"] },
		func(p network.Plan) { p.Services["10.0.1.1"] = p.Services["10.0.0.2"] },
		func(p network.Plan) { p.Policies["uid"] = network.Policy{Ingress: network.Direction{Isolated: true}} },
	} {
		p := routePlan()
		p.Policies = map[string]network.Policy{}
		change(p)
		if _, ok := testRoutes(p).target(addr); ok {
			t.Fatal("unverified attachment accepted")
		}
	}
	p.Services["10.0.0.2"][0].BySource = map[string][]string{}
	if _, ok := testRoutes(p).target(svc); ok {
		t.Fatal("isolated Service accepted")
	}
}

type clusterDialFunc func(context.Context, network.ClusterTarget) (net.Conn, error)

func (f clusterDialFunc) DialCluster(ctx context.Context, t network.ClusterTarget) (net.Conn, error) {
	return f(ctx, t)
}

func TestEgressRetiresDuringDial(t *testing.T) {
	w := &worker{network: &networking{}}
	w.network.publishRoutes(testRoutes(routePlan()))
	server, other := net.Pipe()
	defer other.Close()
	w.binding.Cluster = clusterDialFunc(func(_ context.Context, dest network.ClusterTarget) (net.Conn, error) {
		next := routePlan()
		next.Attachments["uid"] = network.Attachment{Sandbox: "box", Instance: "replacement"}
		w.network.publishRoutes(testRoutes(next))
		return server, nil
	})
	if _, err := w.dialCluster(t.Context(), netip.MustParseAddrPort("10.0.1.1:80")); err != errNoRoute {
		t.Fatal("stale Pod connection released")
	}
	other.SetDeadline(time.Now().Add(workerHeaderTimeout))
	if _, err := other.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal("connection leaked", err)
	}
}

func TestExpiredServiceWaitsForPublication(t *testing.T) {
	for _, scenario := range []string{"renew", "withdraw", "replaced", "removed", "cancel", "timeout"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := &networking{}
				r := testRoutes(routePlan())
				r.at = time.Time{}
				n.publishRoutes(r)
				addr := netip.MustParseAddrPort("10.0.0.2:80")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				// Unknown ports and expired direct Pod routes fail immediately.
				for _, raw := range []string{"10.0.0.2:81", "10.0.1.1:80"} {
					if _, ok := n.resolveTarget(ctx, netip.MustParseAddrPort(raw)); ok {
						t.Fatal("unverified route used")
					}
				}
				done := make(chan bool, 1)
				go func() { _, ok := n.resolveTarget(ctx, addr); done <- ok }()
				synctest.Wait()
				if len(done) > 0 {
					t.Fatal("expired Service did not wait for publication")
				}
				next := testRoutes(routePlan())
				switch scenario {
				case "renew":
					n.publishRoutes(next)
				case "withdraw":
					n.publishRoutes(nil)
				case "replaced":
					next.services[addr] = "another"
					n.publishRoutes(next)
				case "removed":
					delete(next.services, addr)
					n.publishRoutes(next)
				case "cancel":
					cancel()
				case "timeout":
					time.Sleep(workerHeaderTimeout)
				}
				synctest.Wait()
				select {
				case ok := <-done:
					if ok != (scenario == "renew") {
						t.Fatal("wrong grant after refresh", ok)
					}
				default:
					t.Fatal("waiter remained blocked")
				}
			})
		})
	}
}

func TestServiceReplacedDuringDial(t *testing.T) {
	w := &worker{network: &networking{}}
	w.network.publishRoutes(testRoutes(routePlan()))
	left, right := net.Pipe()
	defer right.Close()
	addr := netip.MustParseAddrPort("10.0.0.2:80")
	w.binding.Cluster = clusterDialFunc(func(context.Context, network.ClusterTarget) (net.Conn, error) {
		next := testRoutes(routePlan())
		next.services[addr] = "replacement"
		w.network.publishRoutes(next)
		return left, nil
	})
	if _, err := w.dialCluster(t.Context(), addr); err != errNoRoute {
		t.Fatal("replacement Service authorized", err)
	}
	right.SetReadDeadline(time.Now().Add(workerHeaderTimeout))
	if _, err := right.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal("stale Service connection leaked")
	}
}

func TestClusterGatewaySelection(t *testing.T) {
	gateway := &clusterGateway{primary: &worker{}}
	for _, addr := range []string{"localhost:443", "127.0.0.1:443", "10.0.1.1:80", "example.invalid:80", "[::1]:443", "169.254.0.1:80", "10.0.0.2:0"} {
		if _, err := gateway.dial(t.Context(), addr); err != errNoRoute {
			t.Fatal("unexpected network fallback", addr, err)
		}
	}
	resp := httptest.NewRecorder()
	gateway.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "https://localhost/", nil))
	if resp.Code != http.StatusBadRequest {
		t.Fatal("ordinary HTTP accepted")
	}
}

// Use the same CONNECT framing as the upstream egress selector. Cancellation
// must close both sides even when the tunnel has an idle reader.
func TestClusterTunnel(t *testing.T) {
	w := &worker{network: &networking{}}
	w.network.publishRoutes(testRoutes(routePlan()))
	inside, outside := net.Pipe()
	defer outside.Close()
	w.binding.Cluster = clusterDialFunc(func(_ context.Context, t network.ClusterTarget) (net.Conn, error) { return inside, nil })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := httptest.NewUnstartedServer(&clusterGateway{primary: w})
	s.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	s.Start()
	defer s.Close()
	client, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	limit := time.Now().Add(workerHeaderTimeout)
	client.SetDeadline(limit)
	outside.SetDeadline(limit)
	fmt.Fprint(client, "CONNECT 10.0.0.2:80 HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\nrequest")
	reader := bufio.NewReader(client)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatal("CONNECT failed", err)
	}
	defer resp.Body.Close()
	check := func(r io.Reader, want string) {
		t.Helper()
		b := make([]byte, len(want))
		if _, err := io.ReadFull(r, b); err != nil || string(b) != want {
			t.Fatal("lost tunnel data", err)
		}
	}
	check(outside, "request")
	if _, err = io.WriteString(outside, "response"); err != nil {
		t.Fatal(err)
	}
	check(reader, "response")
	cancel()
	if _, err = reader.ReadByte(); err != io.EOF {
		t.Fatal("reader remained open", err)
	}
	if _, err = outside.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal("upstream remained open", err)
	}
}
