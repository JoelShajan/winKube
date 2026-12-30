package relay

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

// Use a private in-memory server. Distinct target names must share one
// helper session without sharing stream state or cancellation.
func TestTunnelMultiplex(t *testing.T) {
	var sessions atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Host == "192.0.2.1:81" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
		c := http.NewResponseController(w)
		io.WriteString(w, r.Host)
		if c.Flush() != nil {
			return
		}
		_, _ = io.Copy(flushed{w, c}, r.Body)
	})
	tunnel := NewTunnel(func(ctx context.Context, conn net.Conn) {
		sessions.Add(1)
		s := &http2.Server{}
		s.ServeConn(conn, &http2.ServeConnOpts{Context: ctx, Handler: handler})
	})
	defer tunnel.Close()
	dial := func(addr string) net.Conn {
		t.Helper()
		c, err := tunnel.Dial(t.Context(), netip.MustParseAddrPort(addr))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(4 * time.Second))
		buf := make([]byte, len(addr))
		if _, err = io.ReadFull(c, buf); err != nil || string(buf) != addr {
			t.Fatal("incorrect destination", err)
		}
		return c
	}
	a := dial("192.0.2.1:80")
	b := dial("192.0.2.2:443")
	a.Close()
	if conn, err := tunnel.Dial(t.Context(), netip.MustParseAddrPort("192.0.2.1:81")); err == nil {
		conn.Close()
		t.Fatal("failed dial reported success")
	}
	const msg = "request after sibling closed"
	if _, err := io.WriteString(b, msg); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(b, buf); err != nil || string(buf) != msg {
		t.Fatal("wrong stream data", err)
	}
	if count := sessions.Load(); count != 1 {
		t.Fatalf("expected one helper, got %d", count)
	}
	tunnel.Close()
	if _, err := b.Read(buf); err == nil {
		t.Fatal("live stream after closing helper")
	} else if e, ok := err.(net.Error); ok && e.Timeout() {
		t.Fatal("shutdown did not interrupt stream")
	}
}

func TestTunnelRejectsNonPodAddresses(t *testing.T) {
	tunnel := NewTunnel(func(_ context.Context, c net.Conn) { ServeTunnel(c, c) })
	defer tunnel.Close()
	for _, raw := range []string{"127.0.0.1:443", "0.0.0.0:80", "[::1]:443", "192.0.2.1:0"} {
		if conn, err := tunnel.Dial(t.Context(), netip.MustParseAddrPort(raw)); err == nil {
			conn.Close()
			t.Fatal("unexpected local connection")
		}
	}
}
