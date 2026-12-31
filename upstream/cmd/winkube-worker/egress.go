package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"

	"github.com/JoelShajan/winKube/internal/enrollment"
)

// The cluster egress selector also carries kubelet and metrics traffic.
// Keep those exact listener addresses separate from workload destinations.
type clusterGateway struct {
	port    uint16
	peers   []enrollment.Peer
	native  map[string]string
	primary *worker
}

func (g *workerGroup) startEgress(ctx context.Context, metricsPort int, fail chan<- error) error {
	h := g.egress
	h.primary = g.nodes[0]
	h.native = map[string]string{}
	for _, w := range g.nodes {
		port := strconv.Itoa(int(w.port))
		target := net.JoinHostPort(w.id.address(), port)
		if w.hasNodeNetwork() {
			h.native[net.JoinHostPort(w.name(), port)] = target
		} else {
			h.native[target] = target
		}
	}
	for _, p := range h.peers {
		h.native[p.Endpoint()] = p.Endpoint()
	}
	if metricsPort != 0 {
		// The aggregated metrics Service uses ExternalName localhost.
		// Resolve it here, without consulting the host resolver.
		port := strconv.Itoa(metricsPort)
		h.native[net.JoinHostPort("localhost", port)] = net.JoinHostPort("127.0.0.1", port)
	}
	root, err := os.ReadFile("pki/egress/ca.crt")
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(root) {
		return errors.New("invalid egress trust root")
	}
	pair, err := tls.LoadX509KeyPair("pki/egress/server.crt", "pki/egress/server.key")
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(h.port))))
	if err != nil {
		return err
	}
	// Use the worker's existing header and idle deadlines. CONNECT uses
	// HTTP/1.1 as implemented in the pinned apiserver egress selector.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	server := &http.Server{Handler: h, Protocols: protocols,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: workerHeaderTimeout, IdleTimeout: workerIdleTimeout,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13,
			ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert,
			VerifyConnection: func(s tls.ConnectionState) error {
				if len(s.VerifiedChains) == 0 || s.PeerCertificates[0].Subject.CommonName != "winkube-egress-client" {
					return errors.New("egress client identity required")
				}
				return nil
			}},
	}
	g.servers = append(g.servers, server)
	go func() { fail <- server.ServeTLS(listener, "", "") }()
	return nil
}

func (h *clusterGateway) dial(ctx context.Context, address string) (net.Conn, error) {
	if addr, ok := h.native[address]; ok {
		return (&net.Dialer{Timeout: workerHeaderTimeout}).DialContext(ctx, "tcp4", addr)
	}
	dest, err := netip.ParseAddrPort(address)
	if err != nil || !dest.Addr().Is4() || !dest.Addr().IsGlobalUnicast() || dest.Port() == 0 || dest.String() != address {
		return nil, errNoRoute
	}
	return h.primary.dialCluster(ctx, dest)
}

// ServeHTTP handles the upstream HTTPConnect handshake. The tunnel carries
// the original bytes, including TLS between the API server and its target.
func (h *clusterGateway) ServeHTTP(out http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodConnect || req.ProtoMajor != 1 || req.RequestURI != req.URL.Host || req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
		http.Error(out, "expected CONNECT authority", http.StatusBadRequest)
		return
	}
	conn, err := h.dial(req.Context(), req.URL.Host)
	if err != nil {
		http.Error(out, "cluster destination unavailable", http.StatusBadGateway)
		return
	}
	defer conn.Close()
	client, rw, err := http.NewResponseController(out).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	// Hijacked connections are no longer managed by http.Server.Close.
	stop := context.AfterFunc(req.Context(), func() { client.Close(); conn.Close() })
	defer stop()
	if _, err = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || rw.Flush() != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(conn, rw.Reader)
		conn.Close()
	}()
	_, _ = io.Copy(client, conn)
	client.Close()
	<-done
}
