package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"

	"golang.org/x/net/http2"
)

// A Tunnel multiplexes independent TCP connections over the private stdio
// channel of one network helper. HTTP/2 is confined to this channel. No
// port is published and the helper accepts no connections from the bridge.
type Tunnel struct {
	lifetime  context.Context
	transport *http2.Transport
	cancel    context.CancelFunc
}

// NewTunnel starts the helper lazily. A broken channel can be replaced on
// the next request. Never replay application data after a stream fails.
func NewTunnel(run func(context.Context, net.Conn)) *Tunnel {
	ctx, cancel := context.WithCancel(context.Background())
	t := &http2.Transport{AllowHTTP: true, DisableCompression: true, StrictMaxConcurrentStreams: true}
	t.DialTLSContext = func(_ context.Context, _, _ string, _ *tls.Config) (net.Conn, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		client, helper := net.Pipe()
		go func() {
			defer helper.Close()
			stop := context.AfterFunc(ctx, func() { helper.Close() })
			defer stop()
			run(ctx, helper)
		}()
		return client, nil
	}
	return &Tunnel{lifetime: ctx, transport: t, cancel: cancel}
}

// Close releases all streams when the worker loses ownership of the helper.
func (t *Tunnel) Close() { t.cancel(); t.transport.CloseIdleConnections() }

type stream struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *stream) Close() error { c.cancel(); return c.Conn.Close() }

// Dial returns after the helper has connected to the validated destination.
// The existing bridge setup deadline does not bound subsequent transfers.
func (t *Tunnel) Dial(parent context.Context, addr netip.AddrPort) (net.Conn, error) {
	if t.lifetime.Err() != nil {
		return nil, net.ErrClosed
	}
	ctx, cancel := context.WithCancel(parent)
	// Closing the transport does not wake a request body blocked in Read.
	// Give each stream both a caller lifetime and a helper lifetime.
	detach := context.AfterFunc(t.lifetime, cancel)
	client, server := net.Pipe()
	stop := context.AfterFunc(ctx, func() { server.Close() })
	cleanup := func() { detach(); stop(); cancel(); server.Close() }
	req, err := http.NewRequestWithContext(ctx, http.MethodConnect, "http://bridge", io.NopCloser(server))
	if err != nil {
		cleanup()
		client.Close()
		return nil, err
	}
	req.Host = addr.String()
	timer := time.AfterFunc(4*time.Second, cancel)
	resp, err := t.transport.RoundTrip(req)
	timer.Stop()
	if err != nil || resp.StatusCode != http.StatusOK || ctx.Err() != nil {
		cleanup()
		client.Close()
		if resp != nil {
			resp.Body.Close()
		}
		return nil, errors.New("bridge connection unavailable")
	}
	go func() {
		defer resp.Body.Close()
		defer cleanup()
		_, _ = io.Copy(server, resp.Body)
	}()
	return &stream{client, cancel}, nil
}

// ServeTunnel links the helper's private stdin and stdout to one HTTP/2
// session. EOF ends the session and cancels open target connections.
func ServeTunnel(in io.Reader, out io.Writer) {
	conn, stdio := net.Pipe()
	defer stdio.Close()
	go func() { defer stdio.Close(); _, _ = io.Copy(stdio, in) }()
	go func() { defer stdio.Close(); _, _ = io.Copy(out, stdio) }()
	server := http2.Server{}
	server.ServeConn(conn, &http2.ServeConnOpts{Handler: http.HandlerFunc(connectTCP)})
}

func connectTCP(w http.ResponseWriter, r *http.Request) {
	addr, err := netip.ParseAddrPort(r.Host)
	if r.Method != http.MethodConnect || err != nil || !addr.Addr().Is4() || !addr.Addr().IsGlobalUnicast() || addr.Port() == 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	d := net.Dialer{Timeout: 3 * time.Second}
	dst, err := d.DialContext(r.Context(), "tcp4", addr.String())
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer dst.Close()
	stop := context.AfterFunc(r.Context(), func() { dst.Close() })
	defer stop()
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	if controller.Flush() != nil {
		return
	}
	go func() {
		_, _ = io.Copy(dst, r.Body)
		if tcp, ok := dst.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	_, _ = io.Copy(flushed{w, controller}, dst)
}

// Flush each response fragment. An application may wait for a short reply
// before sending the next part of a handshake on this same stream.
type flushed struct {
	out        io.Writer
	controller *http.ResponseController
}

func (f flushed) Write(p []byte) (int, error) {
	n, err := f.out.Write(p)
	if err == nil {
		err = f.controller.Flush()
	}
	return n, err
}
