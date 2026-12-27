package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	pf "k8s.io/cri-streaming/pkg/streaming/portforward"
	remote "k8s.io/cri-streaming/pkg/streaming/remotecommand"
	utilexec "k8s.io/utils/exec"
)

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
	mux.HandleFunc("GET /containerLogs/{namespace}/{pod}/{container}", w.logs)
	mux.HandleFunc("/portForward/{namespace}/{pod}", w.forward)
	mux.HandleFunc("/exec/{namespace}/{pod}/{container}", w.exec)
	return &http.Server{Handler: mux, TLSConfig: cfg, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}, nil
}

func (w *worker) lookup(req *http.Request) (route, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	r, ok := w.routes[req.PathValue("namespace")+"/"+req.PathValue("pod")+"/"+req.PathValue("container")]
	return r, ok
}

func (w *worker) logs(out http.ResponseWriter, req *http.Request) {
	r, ok := w.lookup(req)
	if !ok || r.container != req.PathValue("container") {
		http.NotFound(out, req)
		return
	}
	q := req.URL.Query()
	if q.Get("previous") == "true" {
		http.Error(out, "previous log unavailable", 400)
		return
	}
	opt := contract.LogOptions{Follow: q.Get("follow") == "true", Timestamps: q.Get("timestamps") == "true", Tail: "all"}
	if t := q.Get("tailLines"); t != "" {
		opt.Tail = t
	}
	if s := q.Get("sinceSeconds"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			http.Error(out, "invalid sinceSeconds", 400)
			return
		}
		opt.Since = time.Now().Unix() - n
	}
	if s := q.Get("sinceTime"); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			http.Error(out, "invalid sinceTime", 400)
			return
		}
		opt.Since = t.Unix()
	}
	out.Header().Set("Content-Type", "text/plain")
	if err := w.backend.Logs(req.Context(), r.id, opt, out); err != nil && req.Context().Err() == nil {
		http.Error(out, "container log unavailable", 502)
	}
}

func (w *worker) forward(out http.ResponseWriter, req *http.Request) {
	r, ok := w.lookup(req)
	if !ok {
		http.NotFound(out, req)
		return
	}
	if !w.backend.Capabilities().TCP {
		http.Error(out, "provider lacks TCP forwarding", 501)
		return
	}
	opts, err := pf.NewV4Options(req)
	if err != nil {
		http.Error(out, "bad port-forward request", 400)
		return
	}
	pf.ServePortForward(out, req, forwarder{w.backend, r}, req.PathValue("pod"), r.uid, opts, 5*time.Minute, 30*time.Second, pf.SupportedProtocols)
}

type forwarder struct {
	backend  contract.Extensions
	instance route
}

func (f forwarder) PortForward(ctx context.Context, _ string, uid string, port int32, stream io.ReadWriteCloser) error {
	if uid != f.instance.uid || port < 1 || port > 65535 {
		return errors.New("invalid Pod UID or TCP port")
	}
	conn, err := f.backend.Dial(ctx, f.instance.id, port)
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
	r, ok := w.lookup(req)
	if !ok || r.container != req.PathValue("container") {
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
	remote.ServeExec(out, req, executor{w.backend, r}, req.PathValue("pod"), r.uid, r.container, req.URL.Query()["command"], opts, 5*time.Minute, 30*time.Second, remote.SupportedStreamingProtocols)
}

type executor struct {
	backend contract.Extensions
	r       route
}

func (e executor) ExecInContainer(ctx context.Context, _ string, uid, container string, cmd []string, in io.Reader, out, stderr io.WriteCloser, tty bool, sizes <-chan remote.TerminalSize, _ time.Duration) error {
	if uid != e.r.uid || container != e.r.container {
		return errors.New("invalid exec target")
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
	code, err := e.backend.StreamExec(ctx, e.r.id, cmd, session)
	if err != nil {
		return err
	}
	if code != 0 {
		return utilexec.CodeExitError{Err: errors.New("process exited"), Code: code}
	}
	return nil
}
