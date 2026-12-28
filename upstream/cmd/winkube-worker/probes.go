package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type health struct {
	id                           string
	startup, liveness, readiness sequence
}
type sequence struct {
	next           time.Time
	good, bad      int32
	passed, failed bool
}
type verdict struct {
	started, ready, kill bool
	reason               string
}

func probePort(p *v1.Probe, c v1.Container) (int32, error) {
	var port intstr.IntOrString
	if p.HTTPGet != nil {
		if p.HTTPGet.Host != "" || p.HTTPGet.Scheme == v1.URISchemeHTTPS {
			return 0, errors.New("only local HTTP probes are supported")
		}
		port = p.HTTPGet.Port
	} else if p.TCPSocket != nil {
		if p.TCPSocket.Host != "" {
			return 0, errors.New("custom TCP host unsupported")
		}
		port = p.TCPSocket.Port
	} else {
		return 0, errors.New("missing network probe")
	}
	if port.Type == intstr.String {
		for _, item := range c.Ports {
			if item.Name == port.StrVal {
				return item.ContainerPort, nil
			}
		}
		return 0, fmt.Errorf("unknown port %q", port.StrVal)
	}
	if port.IntVal < 1 || port.IntVal > 65535 {
		return 0, errors.New("invalid probe port")
	}
	return port.IntVal, nil
}

func (w *worker) probe(ctx context.Context, c v1.Container, id string, p *v1.Probe) bool {
	timeout := int64(max(p.TimeoutSeconds, 1))
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	if p.Exec != nil {
		result, err := w.backend.Runtime.ExecSync(ctx, &cri.ExecSyncRequest{ContainerId: id, Cmd: p.Exec.Command, Timeout: timeout})
		return err == nil && result.ExitCode == 0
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
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return w.backend.Dial(ctx, id, port) }}
	target := "http://localhost:" + strconv.Itoa(int(port)) + "/" + strings.TrimPrefix(p.HTTPGet.Path, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false
	}
	for _, h := range p.HTTPGet.HTTPHeaders {
		if strings.EqualFold(h.Name, "host") {
			req.Host = h.Value
		} else {
			req.Header.Add(h.Name, h.Value)
		}
	}
	response, err := tr.RoundTrip(req)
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

func (w *worker) probes(ctx context.Context, h *health, c v1.Container, id string, started time.Time) verdict {
	if h.id != id {
		*h = health{id: id}
	}
	now := time.Now()
	check := func(s *sequence, p *v1.Probe) {
		if p == nil {
			s.passed = true
			return
		}
		if now.Before(s.next) || now.Before(started.Add(time.Duration(p.InitialDelaySeconds)*time.Second)) {
			return
		}
		s.next = now.Add(time.Duration(max(p.PeriodSeconds, 1)) * time.Second)
		s.observe(w.probe(ctx, c, id, p), p)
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
