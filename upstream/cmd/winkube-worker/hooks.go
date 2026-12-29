package main

import (
	"context"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/go-logr/logr"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/klog/v2"
	kubecontainer "k8s.io/kubernetes/pkg/kubelet/container"
	"k8s.io/kubernetes/pkg/kubelet/lifecycle"
)

func validateHooks(c v1.Container, f contract.Features) error {
	if c.Lifecycle == nil {
		return nil
	}
	if c.Lifecycle.StopSignal != nil {
		return errors.New("custom stop signals are unsupported")
	}
	for _, h := range []*v1.LifecycleHandler{c.Lifecycle.PostStart, c.Lifecycle.PreStop} {
		if h == nil {
			continue
		}
		count := 0
		if h.Exec != nil {
			if !f.Exec || len(h.Exec.Command) == 0 || h.Exec.Command[0] == "" {
				return errors.New("exec hook requires a supported command")
			}
			count++
		}
		if h.HTTPGet != nil {
			if !f.TCP {
				return capability(false, "HTTP hooks")
			}
			if _, err := httpPort(h.HTTPGet, c); err != nil {
				return err
			}
			count++
		}
		if h.Sleep != nil {
			if h.Sleep.Seconds < 0 || h.Sleep.Seconds > math.MaxInt64/int64(time.Second) {
				return errors.New("invalid hook delay")
			}
			count++
		}
		if h.TCPSocket != nil || count != 1 {
			return errors.New("expected one exec, HTTP or sleep hook")
		}
	}
	return nil
}

// The upstream runner calls these adapters for a single, already owned
// container. No hook command or response body is passed to the host shell.
type hookCommand struct {
	client cri.RuntimeServiceClient
	target kubecontainer.ContainerID
}

func (h hookCommand) RunInContainer(ctx context.Context, id kubecontainer.ContainerID, command []string, _ time.Duration) ([]byte, error) {
	deadline, ok := ctx.Deadline()
	if id != h.target || id.ID == "" || !ok || ctx.Err() != nil {
		return nil, errors.New("invalid hook target or deadline")
	}
	seconds := max(int64(1), int64(math.Ceil(time.Until(deadline).Seconds())))
	out, err := h.client.ExecSync(ctx, &cri.ExecSyncRequest{ContainerId: id.ID, Cmd: command, Timeout: seconds})
	if err != nil || out == nil || out.ExitCode != 0 {
		return nil, errors.New("hook command failed")
	}
	return nil, nil
}

type hookHTTP func(*http.Request) (*http.Response, error)

func (do hookHTTP) Do(r *http.Request) (*http.Response, error) { return do(r) }

// Keep upstream dispatch and sleep cancellation. The provider owns routing.
// The runner's diagnostic string can contain arguments, so discard it.
func (w *worker) runHook(ctx context.Context, p *v1.Pod, c v1.Container, id string, h *v1.LifecycleHandler) error {
	if id == "" || h == nil || ctx.Err() != nil {
		return errors.New("unavailable hook target")
	}
	if err := validateHooks(c, w.backend.Capabilities()); err != nil {
		return err
	}
	target := kubecontainer.ContainerID{Type: w.engine, ID: id}
	handler := h.DeepCopy()
	var do hookHTTP
	if handler.HTTPGet != nil {
		port, err := httpPort(handler.HTTPGet, c)
		if err != nil {
			return err
		}
		// A fixed authority keeps the upstream runner out of host discovery.
		// Dial ignores that authority and resolves only the runtime instance.
		handler.HTTPGet.Host = "localhost"
		do = func(req *http.Request) (*http.Response, error) {
			resp, err := w.request(ctx, id, port, req)
			if err != nil {
				return nil, errors.New("hook transport failed")
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 400 {
				resp.Body.Close()
				return nil, errors.New("hook returned unsuccessful status")
			}
			return resp, nil
		}
	}
	runner := lifecycle.NewHandlerRunner(do, hookCommand{w.backend.Runtime, target}, nil, nil)
	_, err := runner.Run(klog.NewContext(ctx, logr.Discard()), target, p, &c, handler)
	return err
}

// Stop and preStop share the caller's deadline. A failed or timed-out hook
// must not prevent the runtime from receiving its stop request.
func (w *worker) stopAttempt(ctx context.Context, p *v1.Pod, c v1.Container, i *cri.Container, deadline time.Time) error {
	if c.Lifecycle != nil && c.Lifecycle.PreStop != nil && time.Until(deadline) > 0 {
		hookCtx, cancel := context.WithDeadline(ctx, deadline)
		err := w.runHook(hookCtx, p, c, i.Id, c.Lifecycle.PreStop)
		cancel()
		if err != nil {
			w.event(p, c, i.GetMetadata().GetAttempt(), v1.EventTypeWarning, "FailedPreStopHook", "PreStop hook failed or exceeded the grace period")
		}
	}
	remaining := max(int64(0), int64(math.Ceil(time.Until(deadline).Seconds())))
	_, err := w.backend.Runtime.StopContainer(ctx, &cri.StopContainerRequest{ContainerId: i.Id, Timeout: remaining})
	return err
}

func graceSeconds(p *v1.Pod, probe *v1.Probe) int64 {
	seconds := int64(30)
	if p.Spec.TerminationGracePeriodSeconds != nil {
		seconds = *p.Spec.TerminationGracePeriodSeconds
	}
	if probe != nil && probe.TerminationGracePeriodSeconds != nil {
		seconds = *probe.TerminationGracePeriodSeconds
	}
	return max(0, min(seconds, math.MaxInt64/int64(time.Second)-30))
}

// A long preStop hook must not block the worker's reconciliation of other Pods.
// The slot's existing cancellation and drain paths cover this operation too.
func (w *worker) beginStop(s *slot, p *v1.Pod, c v1.Container, i *cri.Container, grace int64) {
	s.health.reset()
	deadline := time.Now().Add(time.Duration(grace) * time.Second)
	ctx, cancel := context.WithDeadline(w.lifetime, deadline.Add(10*time.Second))
	done := make(chan *failure, 1)
	s.pending, s.cancel = done, cancel
	s.stopping = i.Id
	pod := p.DeepCopy()
	go func() {
		defer cancel()
		if w.stopAttempt(ctx, pod, c, i, deadline) != nil {
			done <- &failure{reason: "StopContainerError", message: "runtime could not stop the container"}
			return
		}
		done <- nil
	}()
}
