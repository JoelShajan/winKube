package main

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	probeutil "k8s.io/kubernetes/pkg/probe"
	httpprobe "k8s.io/kubernetes/pkg/probe/http"
)

type health struct {
	id                           string
	startup, liveness, readiness sequence
}
type sequence struct {
	pending        <-chan probeResult
	cancel         context.CancelFunc
	next           time.Time
	good, bad      int32
	passed, failed bool
}

// All logical nodes share the provider. Limit active calls across the group.
// Only the reconciliation loop modifies health or consumes probe results.
type probePool struct {
	capacity chan struct{}
	wg       sync.WaitGroup
}

type probeResult struct {
	start time.Time
	ok    bool
}

func (pool *probePool) wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		pool.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *health) reset() {
	for _, s := range []*sequence{&h.startup, &h.liveness, &h.readiness} {
		if s.cancel != nil {
			s.cancel()
		}
	}
	*h = health{}
}

// Give each attempt and probe type a private result channel. A late result
// cannot change the health of a replacement, even after cancellation.
func (w *worker) queueProbe(s *sequence, c v1.Container, id string, probe *v1.Probe) {
	ctx, cancel := context.WithCancel(w.lifetime)
	done := make(chan probeResult, 1)
	s.pending, s.cancel = done, cancel
	pool := w.checks
	pool.wg.Go(func() {
		defer cancel()
		select {
		case pool.capacity <- struct{}{}:
			defer func() { <-pool.capacity }()
		case <-ctx.Done():
			return
		}
		if ctx.Err() == nil {
			start := time.Now()
			done <- probeResult{start, w.probe(ctx, c, id, probe)}
		}
	})
}

type verdict struct {
	started, ready, kill bool
	reason               string
}

func httpPort(action *v1.HTTPGetAction, c v1.Container) (int32, error) {
	if action.Protocol != nil && *action.Protocol != v1.HTTPProtocolHTTP1 {
		return 0, errors.New("only HTTP/1.1 is supported")
	}
	if action.Host != "" || (action.Scheme != "" && action.Scheme != v1.URISchemeHTTP && action.Scheme != v1.URISchemeHTTPS) {
		return 0, errors.New("only Pod-local HTTP and HTTPS are supported")
	}
	u, err := url.Parse(action.Path)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || strings.HasPrefix(action.Path, "//") {
		return 0, errors.New("expected a Pod-local request path")
	}
	return tcpPort(action.Port, c)
}

func tcpPort(port intstr.IntOrString, c v1.Container) (int32, error) {
	n, err := probeutil.ResolveContainerPort(port, &c)
	if err != nil {
		return 0, errors.New("invalid or unknown container port")
	}
	if port.Type == intstr.String {
		for _, p := range c.Ports {
			if p.Name == port.StrVal && p.Protocol != "" && p.Protocol != v1.ProtocolTCP {
				return 0, errors.New("expected a TCP port")
			}
		}
	}
	return int32(n), nil
}

func probePort(p *v1.Probe, c v1.Container) (int32, error) {
	switch {
	case p.HTTPGet != nil:
		return httpPort(p.HTTPGet, c)
	case p.TCPSocket != nil:
		if p.TCPSocket.Host != "" {
			return 0, errors.New("custom TCP host unsupported")
		}
		return tcpPort(p.TCPSocket.Port, c)
	case p.GRPC != nil:
		return tcpPort(intstr.FromInt32(p.GRPC.Port), c)
	default:
		return 0, errors.New("missing network probe")
	}
}

// Dial only the owned instance. Never consult host DNS, proxy settings or a
// redirect target. Kubernetes HTTPS health checks allow self-signed servers.
func (w *worker) request(ctx context.Context, id string, port int32, req *http.Request) (*http.Response, error) {
	tr := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12},
		DialContext:       func(context.Context, string, string) (net.Conn, error) { return w.backend.Dial(ctx, id, port) },
	}
	return tr.RoundTrip(req.WithContext(ctx))
}

func (w *worker) probe(ctx context.Context, c v1.Container, id string, p *v1.Probe) bool {
	timeout := int64(max(p.TimeoutSeconds, 1))
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	if p.Exec != nil {
		result, err := w.backend.Runtime.ExecSync(ctx, &cri.ExecSyncRequest{ContainerId: id, Cmd: p.Exec.Command, Timeout: timeout})
		return err == nil && result != nil && result.ExitCode == 0
	}
	port, err := probePort(p, c)
	if err != nil {
		return false
	}
	if p.TCPSocket != nil {
		conn, err := w.backend.Dial(ctx, id, port)
		if err != nil {
			return false
		}
		conn.Close()
		return true
	}
	if p.GRPC != nil {
		// Use the standard health RPC with the provider's dialer. The upstream
		// gRPC prober connects through the host network instead.
		client, err := grpc.NewClient("passthrough:///pod", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy(),
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return w.backend.Dial(ctx, id, port) }))
		if err != nil {
			return false
		}
		defer client.Close()
		service := ""
		if p.GRPC.Service != nil {
			service = *p.GRPC.Service
		}
		result, err := healthpb.NewHealthClient(client).Check(ctx, &healthpb.HealthCheckRequest{Service: service}, grpc.MaxCallRecvMsgSize(65536))
		return err == nil && result.GetStatus() == healthpb.HealthCheckResponse_SERVING
	}
	req, err := httpprobe.NewRequestForHTTPGetAction(p.HTTPGet, &c, "localhost", "probe")
	if err != nil {
		return false
	}
	response, err := w.request(ctx, id, port, req)
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode >= 200 && response.StatusCode < 400
}

// Count consecutive outcomes. A single change in result resets the opposite
// counter, but the published verdict changes only at the configured threshold.
func (s *sequence) observe(ok bool, p *v1.Probe) {
	if ok {
		s.good++
		s.bad = 0
	} else {
		s.good = 0
		s.bad++
	}
	if s.good >= max(p.SuccessThreshold, 1) {
		s.passed = true
		s.failed = false
	}
	if s.bad >= max(p.FailureThreshold, 1) {
		s.failed = true
		s.passed = false
	}
}

func (w *worker) probes(h *health, c v1.Container, id string, started time.Time) verdict {
	if h.id != id {
		h.reset()
		h.id = id
	}
	now := time.Now()
	check := func(s *sequence, p *v1.Probe) {
		if p == nil {
			s.passed = true
			return
		}
		if s.pending != nil {
			select {
			case result := <-s.pending:
				s.pending, s.cancel = nil, nil
				s.observe(result.ok, p)
				s.next = result.start.Add(time.Duration(max(p.PeriodSeconds, 1)) * time.Second)
				if s == &h.startup && s.passed || s != &h.readiness && s.failed {
					return
				}
			default:
				return
			}
		}
		if now.Before(s.next) || now.Before(started.Add(time.Duration(p.InitialDelaySeconds)*time.Second)) {
			return
		}
		w.queueProbe(s, c, id, p)
	}
	if !h.startup.passed {
		check(&h.startup, c.StartupProbe)
	}
	if !h.startup.passed {
		return verdict{kill: h.startup.failed, reason: "StartupProbe"}
	}
	check(&h.liveness, c.LivenessProbe)
	if h.liveness.failed {
		return verdict{started: true, kill: true, reason: "LivenessProbeFailed"}
	}
	check(&h.readiness, c.ReadinessProbe)
	if !h.readiness.passed {
		return verdict{started: true, reason: "ReadinessProbe"}
	}
	return verdict{started: true, ready: true, reason: "ContainerReady"}
}
