package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
)

// gatewayConfig arrives on the authenticated SSH channel. Only the relay
// server's key crosses this channel, never the API server's client key.
type gatewayConfig struct {
	Forward              uint16
	API                  netip.AddrPort
	Egress               uint16
	Networks             []netip.Prefix
	Certificate, Key, CA string
}

func (g gatewayConfig) allows(ep netip.AddrPort) bool {
	if ep.Port() == 0 || !ep.Addr().Is4() || !ep.Addr().IsPrivate() {
		return false
	}
	for _, p := range g.Networks {
		if p.Contains(ep.Addr()) {
			return true
		}
	}
	return false
}

// Preserve the half-close used by streaming requests and connection upgrades.
func splice(client net.Conn, reader io.Reader, server net.Conn) {
	defer client.Close()
	defer server.Close()
	go func() {
		_, _ = io.Copy(server, reader)
		if tcp, ok := server.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	_, _ = io.Copy(client, server)
}

func (g gatewayConfig) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ep, err := netip.ParseAddrPort(r.Host)
	if r.Method != http.MethodConnect || err != nil || !g.allows(ep) {
		http.Error(w, "outside cluster", http.StatusForbidden)
		return
	}
	var dial net.Dialer
	remote, err := dial.DialContext(r.Context(), "tcp4", ep.String())
	if err != nil {
		http.Error(w, "unavailable", http.StatusBadGateway)
		return
	}
	conn, b, err := http.NewResponseController(w).Hijack()
	if err != nil {
		remote.Close()
		return
	}
	if _, err = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		remote.Close()
		conn.Close()
		return
	}
	splice(conn, b.Reader, remote)
}

// serveGateway binds only the private API address and loopback egress port.
// Closing the SSH channel terminates both listeners and all forwarded connections.
func serveGateway() error {
	r := bufio.NewReader(os.Stdin)
	line, err := r.ReadBytes('\n')
	if err != nil {
		return err
	}
	var g gatewayConfig
	if err = json.Unmarshal(line, &g); err != nil {
		return errors.New("invalid gateway configuration")
	}
	if !g.API.Addr().IsPrivate() || !g.API.Addr().Is4() || g.Forward == 0 || g.API.Port() == 0 || g.Egress == 0 {
		return errors.New("invalid gateway address")
	}
	cert, err := tls.X509KeyPair([]byte(g.Certificate), []byte(g.Key))
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(g.CA)) {
		return errors.New("missing gateway trust root")
	}
	api, err := net.Listen("tcp4", g.API.String())
	if err != nil {
		return err
	}
	defer api.Close()
	out, err := tls.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(g.Egress))), &tls.Config{
		Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots, MinVersion: tls.VersionTLS13,
	})
	if err != nil {
		return err
	}
	defer out.Close()
	result := make(chan error)
	go func() {
		_, err := r.ReadByte()
		if err == io.EOF {
			err = nil
		}
		result <- err
	}()
	go func() { result <- http.Serve(out, g) }()
	go func() {
		for {
			c, err := api.Accept()
			if err != nil {
				result <- err
				return
			}
			go func() {
				s, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(g.Forward))))
				if err != nil {
					c.Close()
					return
				}
				splice(c, c, s)
			}()
		}
	}()
	if _, err = fmt.Fprintln(os.Stdout, "ready"); err != nil {
		return err
	}
	return <-result
}
