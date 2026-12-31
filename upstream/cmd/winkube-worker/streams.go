package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	pf "k8s.io/cri-streaming/pkg/streaming/portforward"
	remote "k8s.io/cri-streaming/pkg/streaming/remotecommand"
	utilexec "k8s.io/utils/exec"
)

const (
	workerHeaderTimeout = 10 * time.Second
	workerIdleTimeout   = 90 * time.Second
)

// Require the API proxy identity on every worker connection. The API server
// has already authorized the initiating user for the requested subresource.
func (w *worker) server() (*http.Server, error) {
	ca, err := os.ReadFile("pki/worker/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid worker CA")
	}
	cfg := &tls.Config{
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS12,
		VerifyConnection: func(c tls.ConnectionState) error {
			if c.PeerCertificates[0].Subject.CommonName != "winkube-api-proxy" {
				return errors.New("only the API proxy may connect")
			}
			return nil
		},
	}
	mux := http.NewServeMux()
	if w.peer != nil {
		mux.HandleFunc("GET /winkube/addresses", func(out http.ResponseWriter, _ *http.Request) {
			out.Header().Set("Content-Type", "application/json")
			published := w.published.Load()
			if published == nil || time.Since(published.at) > peerExpiry {
				http.Error(out, "worker snapshot unavailable", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(out).Encode(published.addresses)
		})
	}
	mux.HandleFunc("GET /containerLogs/{namespace}/{pod}/{container}", w.logs)
	mux.HandleFunc("/portForward/{namespace}/{pod}", w.forward)
	mux.HandleFunc("/exec/{namespace}/{pod}/{container}", w.exec)
	return &http.Server{Handler: mux, TLSConfig: cfg, ReadHeaderTimeout: workerHeaderTimeout, IdleTimeout: workerIdleTimeout}, nil
}

// Replace one Pod's routes together. These are hints only. A failed status
// write cannot grant access because authorizeRoute checks the stored Pod and
// the runtime attempt. Never hold this lock across an API or runtime call.
func (w *worker) publishPodRoutes(p *v1.Pod, status *v1.PodStatus, live members) {
	prefix := p.Namespace + "/" + p.Name + "/"
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.routes == nil {
		w.routes = make(map[string]route)
	}
	delete(w.routes, prefix)
	for _, group := range [][]v1.ContainerStatus{status.EphemeralContainerStatuses, status.InitContainerStatuses, status.ContainerStatuses} {
		for _, c := range group {
			r := route{container: c.Name, uid: string(p.UID)}
			if t := c.LastTerminationState.Terminated; t != nil {
				r.previous = t.ContainerID
			}
			if item := live[c.Name]; item != nil {
				r.id = item.Id
				if item.State == cri.ContainerState_CONTAINER_RUNNING {
					w.routes[prefix] = r
				}
			}
			if r.id != "" || r.previous != "" {
				w.routes[prefix+c.Name] = r
			} else {
				delete(w.routes, prefix+c.Name)
			}
		}
	}
}

func (w *worker) lookup(req *http.Request) (route, bool) {
	previous, _ := strconv.ParseBool(req.URL.Query().Get("previous"))
	return w.authorizeRoute(req.Context(), req, false, previous)
}

// A route is a hint from the last reconciliation. A Pod name can be reused,
// and an attempt can change during an upgrade to a streaming connection.
// Do not hold the route lock during either external call.
func (w *worker) authorizeRoute(parent context.Context, req *http.Request, running, previous bool) (route, bool) {
	ns, name := req.PathValue("namespace"), req.PathValue("pod")
	key := ns + "/" + name + "/" + req.PathValue("container")
	w.mu.RLock()
	r, ok := w.routes[key]
	w.mu.RUnlock()
	if !ok || r.uid == "" || r.container == "" {
		return route{}, false
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	p, err := w.client.Pods(ns).Get(ctx, name, meta.GetOptions{})
	if err != nil || p.Namespace != ns || p.Name != name || string(p.UID) != r.uid || p.Spec.NodeName != w.name() || p.DeletionTimestamp != nil {
		return route{}, false
	}
	for _, group := range [][]v1.ContainerStatus{p.Status.EphemeralContainerStatuses, p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
		for _, current := range group {
			if current.Name != r.container {
				continue
			}
			if previous {
				last := current.LastTerminationState.Terminated
				if last == nil || last.ContainerID != r.previous || r.previous == "" {
					return route{}, false
				}
				if r.previous != w.engine+"://"+r.id || w.history.available(r) {
					return w.confirmPrevious(key, r)
				}
			} else if current.ContainerID != w.engine+"://"+r.id || (running && current.State.Running == nil) {
				return route{}, false
			}
			if r.id == "" {
				return route{}, false
			}
			result, err := w.backend.Runtime.ContainerStatus(ctx, &cri.ContainerStatusRequest{ContainerId: r.id})
			state := result.GetStatus()
			if err == nil && state.GetId() == r.id && (state.GetState() == cri.ContainerState_CONTAINER_RUNNING || (!running && state.GetState() == cri.ContainerState_CONTAINER_EXITED)) {
				if current, ok := w.confirmRoute(key, r); ok {
					return current, true
				}
			}
			// Removal or route publication may have won the race with
			// ContainerStatus. Never substitute another live attempt.
			if previous && w.history.available(r) {
				return w.confirmPrevious(key, r)
			}
			return route{}, false
		}
	}
	return route{}, false
}

// A restart can change the current ID during the API or runtime lookup.
// Only an archive for the same Pod, member and previous attempt may survive
// that transition. Clear id so this authorization cannot reach a live stream.
func (w *worker) confirmPrevious(key string, expected route) (route, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	r, ok := w.routes[key]
	expected.id, r.id = "", ""
	return r, ok && r == expected && r.previous != ""
}

func (w *worker) confirmRoute(key string, expected route) (route, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	r, ok := w.routes[key]
	return r, ok && r == expected
}

func (w *worker) forward(out http.ResponseWriter, req *http.Request) {
	r, ok := w.authorizeRoute(req.Context(), req, true, false)
	if !ok {
		http.NotFound(out, req)
		return
	}
	if !w.features().TCP {
		http.Error(out, "provider lacks TCP forwarding", 501)
		return
	}
	opts, err := pf.NewV4Options(req)
	if err != nil {
		http.Error(out, "bad port-forward request", 400)
		return
	}
	pf.ServePortForward(out, req, forwarder{w, req, r}, req.PathValue("pod"), r.uid, opts, 5*time.Minute, 30*time.Second, pf.SupportedProtocols)
}

type forwarder struct {
	worker   *worker
	request  *http.Request
	instance route
}

// PortForward connects an authorized stream to a single Pod port.
// Reject a request if the Pod name now refers to a different UID.
func (f forwarder) PortForward(ctx context.Context, _ string, uid string, port int32, stream io.ReadWriteCloser) error {
	if uid != f.instance.uid || port < 1 || port > 65535 {
		return errors.New("invalid Pod UID or TCP port")
	}
	if current, ok := f.worker.authorizeRoute(ctx, f.request, true, false); !ok || current != f.instance {
		return errors.New("port forward target changed")
	}
	conn, err := f.worker.dialPod(ctx, f.instance.id, port)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer stream.Close()
	go func() {
		_, _ = io.Copy(conn, stream)
		if tcp, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = tcp.CloseWrite()
		}
	}()
	_, err = io.Copy(stream, conn)
	return err
}

func (w *worker) exec(out http.ResponseWriter, req *http.Request) {
	r, ok := w.authorizeRoute(req.Context(), req, true, false)
	if !ok || r.id == "" || r.container != req.PathValue("container") {
		http.NotFound(out, req)
		return
	}
	if !w.backend.Capabilities().Exec {
		http.Error(out, "provider lacks exec support", 501)
		return
	}
	opts, err := remote.NewOptions(req)
	if err != nil {
		http.Error(out, "invalid exec settings", 400)
		return
	}
	if !w.backend.Capabilities().InteractiveExec && (opts.Stdin || opts.TTY) {
		http.Error(out, "provider supports non-interactive exec only", 501)
		return
	}
	remote.ServeExec(out, req, executor{w, req, r}, req.PathValue("pod"), r.uid, r.container, req.URL.Query()["command"], opts, 5*time.Minute, 30*time.Second, remote.SupportedStreamingProtocols)
}

type executor struct {
	worker  *worker
	request *http.Request
	r       route
}

// ExecInContainer binds the requested streams to the resolved Pod member
// and reports its exit code to the Kubernetes streaming client.
func (e executor) ExecInContainer(ctx context.Context, _ string, uid, container string, cmd []string, in io.Reader, out, stderr io.WriteCloser, tty bool, sizes <-chan remote.TerminalSize, _ time.Duration) error {
	if uid != e.r.uid || container != e.r.container {
		return errors.New("invalid exec target")
	}
	if current, ok := e.worker.authorizeRoute(ctx, e.request, true, false); !ok || current != e.r {
		return errors.New("exec target changed")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	session := contract.Session{In: in, Out: out, Err: stderr, TTY: tty}
	if tty && sizes != nil {
		resize := make(chan contract.Size, 1)
		session.Resize = resize
		go func() {
			defer close(resize)
			for {
				select {
				case <-ctx.Done():
					return
				case size, ok := <-sizes:
					if !ok {
						return
					}
					select {
					case resize <- contract.Size{Width: size.Width, Height: size.Height}:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}
	code, err := e.worker.backend.StreamExec(ctx, e.r.id, cmd, session)
	if err != nil {
		return err
	}
	if code != 0 {
		return utilexec.CodeExitError{Err: errors.New("process exited"), Code: code}
	}
	return nil
}
