package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
	"google.golang.org/grpc"
	grpchealth "google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type hookProvider struct {
	testProvider
	address string
	target  string
	port    int32
	exec    *cri.ExecSyncRequest
	fail    bool
	stops   []*cri.StopContainerRequest
}

func (h *hookProvider) Capabilities() contract.Features {
	return contract.Features{Exec: true, TCP: true}
}
func (h *hookProvider) Dial(ctx context.Context, id string, port int32) (net.Conn, error) {
	if id != h.target || port != h.port {
		return nil, errors.New("wrong target")
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", h.address)
}
func (h *hookProvider) ExecSync(_ context.Context, r *cri.ExecSyncRequest) (*cri.ExecSyncResponse, error) {
	h.exec = r
	out := &cri.ExecSyncResponse{Stdout: []byte("private-output"), Stderr: []byte("private-error")}
	if h.fail {
		out.ExitCode = 2
	}
	return out, nil
}
func (h *hookProvider) StopContainer(_ context.Context, r *cri.StopContainerRequest) (*cri.StopContainerResponse, error) {
	h.stops = append(h.stops, r)
	return &cri.StopContainerResponse{}, nil
}
func hookWorker(t *testing.T, h *hookProvider) *worker {
	t.Helper()
	provider, err := contract.Local(h, h, h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	return &worker{binding: network.Binding{Connections: h}, backend: provider, owner: "lab", engine: "example", lifetime: t.Context()}
}

func TestHookValidation(t *testing.T) {
	f := contract.Features{Exec: true, TCP: true}
	p := sample()
	c := &p.Spec.Containers[0]
	run := &v1.ExecAction{Command: []string{"true"}}
	for _, h := range []*v1.LifecycleHandler{
		{}, {Exec: &v1.ExecAction{}}, {Exec: run, Sleep: &v1.SleepAction{}},
		{TCPSocket: &v1.TCPSocketAction{Port: intstr.FromInt(81)}},
		{Sleep: &v1.SleepAction{Seconds: -1}}, {Sleep: &v1.SleepAction{Seconds: 1 << 61}},
		{HTTPGet: &v1.HTTPGetAction{Host: "127.0.0.1", Port: intstr.FromInt(80)}},
		{HTTPGet: &v1.HTTPGetAction{Path: "https://example.invalid", Port: intstr.FromInt(80)}},
		{HTTPGet: &v1.HTTPGetAction{Path: "//example.invalid", Port: intstr.FromInt(80)}},
		{HTTPGet: &v1.HTTPGetAction{Port: intstr.FromString("missing")}},
	} {
		c.Lifecycle = &v1.Lifecycle{PreStop: h}
		if validate(p, f) == nil {
			t.Error("invalid preStop accepted", h)
		}
		c.Lifecycle = &v1.Lifecycle{PostStart: h}
		if validate(p, f) == nil {
			t.Error("invalid postStart accepted", h)
		}
	}
	c.Lifecycle = &v1.Lifecycle{PreStop: &v1.LifecycleHandler{Exec: run}}
	if validate(p, contract.Features{}) == nil {
		t.Fatal("missing exec capability")
	}
	c.Lifecycle = &v1.Lifecycle{PreStop: &v1.LifecycleHandler{HTTPGet: &v1.HTTPGetAction{Port: intstr.FromInt(8888)}}}
	if validate(p, contract.Features{}) == nil || validate(p, f) != nil {
		t.Fatal("TCP capability gate")
	}
	if sb := sandbox(p); len(sb.PortMappings) != 1 || sb.PortMappings[0].ContainerPort != 8888 {
		t.Fatal("hook-only port omitted")
	}
}

func TestHookExecAndGrace(t *testing.T) {
	h := &hookProvider{fail: true}
	h.local = true
	w := hookWorker(t, h)
	p := sample()
	c := p.Spec.Containers[0]
	action := &v1.LifecycleHandler{Exec: &v1.ExecAction{Command: []string{"tool", "private-argument"}}}
	c.Lifecycle = &v1.Lifecycle{PostStart: action, PreStop: action}
	recorder := record.NewFakeRecorder(12)
	w.events = &eventReporter{recorder: recorder}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	failure := w.start(ctx, &sandboxRef{}, p, c, 0)
	if failure == nil || failure.postStartID != "test-container" || h.exec.ContainerId != "test-container" || h.exec.Cmd[1] != "private-argument" || h.exec.Timeout <= 0 || len(h.stops) != 1 {
		t.Fatal("failed start was not stopped")
	}
	w.startFailed(p, c, 0, failure)
	i := &cri.Container{Id: "current", Metadata: &cri.ContainerMetadata{}}
	if err := w.stopAttempt(ctx, p, c, i, time.Now().Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if h.exec.ContainerId != "current" || h.exec.Timeout > 4 || len(h.stops) != 2 || h.stops[1].Timeout > 4 {
		t.Fatal("incorrect preStop target or grace")
	}
	events := ""
	for len(recorder.Events) > 0 {
		events += <-recorder.Events
	}
	if strings.Contains(events, "private-") || !strings.Contains(events, "FailedPostStartHook") || !strings.Contains(events, "FailedPreStopHook") {
		t.Fatal("unsafe or missing event")
	}
	h.exec = nil
	if err := w.stopAttempt(ctx, p, c, i, time.Now()); err != nil || h.exec != nil || h.stops[2].Timeout != 0 {
		t.Fatal("zero grace must skip hooks")
	}
	c.Lifecycle = &v1.Lifecycle{PreStop: &v1.LifecycleHandler{Sleep: &v1.SleepAction{Seconds: 5}}}
	start := time.Now()
	if err := w.stopAttempt(ctx, p, c, i, start.Add(50*time.Millisecond)); err != nil || h.stops[3].Timeout != 0 || time.Since(start) > 2*time.Second {
		t.Fatal("hook exceeded grace budget")
	}
}

func TestHTTPSHooksAndProbes(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" && r.Header.Get("X-Health") == "yes" {
			_, _ = io.WriteString(out, "ok")
			return
		}
		http.Error(out, "private-body", 503)
	}))
	defer server.Close()
	h := &hookProvider{address: server.Listener.Addr().String(), target: "owned", port: 8123}
	w := hookWorker(t, h)
	p := sample()
	c := p.Spec.Containers[0]
	c.Ports = []v1.ContainerPort{{Name: "health", ContainerPort: h.port}}
	a := &v1.HTTPGetAction{Path: "/ok", Scheme: v1.URISchemeHTTPS, Port: intstr.FromString("health"), HTTPHeaders: []v1.HTTPHeader{{Name: "X-Health", Value: "yes"}}}
	probe := &v1.Probe{ProbeHandler: v1.ProbeHandler{HTTPGet: a}}
	c.Lifecycle = &v1.Lifecycle{PostStart: &v1.LifecycleHandler{HTTPGet: a}}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if !w.probe(ctx, c, "owned", probe) || w.runHook(ctx, p, c, "owned", c.Lifecycle.PostStart) != nil || a.Host != "" {
		t.Fatal("HTTPS failed or action mutated")
	}
	a.Path = "/unavailable"
	if w.probe(ctx, c, "owned", probe) || w.runHook(ctx, p, c, "owned", c.Lifecycle.PostStart) == nil {
		t.Fatal("accepted HTTP failure")
	}
}

func TestNoRedirectOrDowngrade(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(out, r, "/other", http.StatusFound)
	}))
	defer server.Close()
	w := hookWorker(t, &hookProvider{address: server.Listener.Addr().String(), target: "owned", port: 8080})
	p := sample()
	c := p.Spec.Containers[0]
	a := &v1.HTTPGetAction{Path: "/first", Port: intstr.FromInt(8080)}
	c.Lifecycle = &v1.Lifecycle{PreStop: &v1.LifecycleHandler{HTTPGet: a}}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if err := w.runHook(ctx, p, c, "owned", c.Lifecycle.PreStop); err != nil || calls.Load() != 1 {
		t.Fatal("unexpected redirect behavior", err, calls.Load())
	}
	a.Scheme = v1.URISchemeHTTPS
	if err := w.runHook(ctx, p, c, "owned", c.Lifecycle.PreStop); err == nil || calls.Load() != 1 {
		t.Fatal("downgraded to plaintext", err, calls.Load())
	}
	if w.runHook(ctx, p, c, "foreign", c.Lifecycle.PreStop) == nil {
		t.Fatal("wrong instance accepted")
	}
}

func TestFailedStartCannotReportSuccess(t *testing.T) {
	p := sample()
	c := p.Spec.Containers[0]
	r := &snapshotRuntime{state: &cri.ContainerStatus{Id: "original", State: cri.ContainerState_CONTAINER_EXITED}}
	w := worker{engine: "example", backend: &contract.Provider{Runtime: r}}
	i := &cri.Container{Id: "original", State: cri.ContainerState_CONTAINER_EXITED, Metadata: &cri.ContainerMetadata{Name: c.Name}}
	s := &slot{failedPostStart: i.Id}
	got, err := w.syncContainer(t.Context(), p, c, s, i, v1.ContainerStatus{}, v1.RestartPolicyNever)
	if err != nil || got.State.Terminated == nil || got.State.Terminated.ExitCode == 0 || got.State.Terminated.Reason != "FailedPostStartHook" {
		t.Fatal("failed PostStart incorrectly completed", got, err)
	}
	i.Id = "replacement"
	r.state.Id = i.Id
	got, err = w.syncContainer(t.Context(), p, c, s, i, v1.ContainerStatus{}, v1.RestartPolicyNever)
	if err != nil || got.State.Terminated == nil || got.State.Terminated.ExitCode != 0 {
		t.Fatal("hook failure carried to replacement", got, err)
	}
}

func TestGRPCHealthThroughProvider(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	defer server.Stop()
	svc := grpchealth.NewServer()
	healthpb.RegisterHealthServer(server, svc)
	go server.Serve(l)
	w := hookWorker(t, &hookProvider{address: l.Addr().String(), target: "owned", port: 5000})
	name := "service"
	p := &v1.Probe{ProbeHandler: v1.ProbeHandler{GRPC: &v1.GRPCAction{Port: 5000, Service: &name}}, TimeoutSeconds: 2}
	for _, status := range []healthpb.HealthCheckResponse_ServingStatus{healthpb.HealthCheckResponse_SERVING, healthpb.HealthCheckResponse_NOT_SERVING} {
		svc.SetServingStatus(name, status)
		if w.probe(t.Context(), v1.Container{}, "owned", p) != (status == healthpb.HealthCheckResponse_SERVING) {
			t.Fatal("wrong verdict", status)
		}
	}
	name = "missing"
	if w.probe(t.Context(), v1.Container{}, "owned", p) {
		t.Fatal("unknown service passed")
	}
}
