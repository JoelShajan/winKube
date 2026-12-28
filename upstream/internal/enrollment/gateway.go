package enrollment

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"time"
)

// Serve forwards authenticated worker connections to one loopback API.
// The inner Kubernetes TLS session remains end-to-end. The outer TLS session
// restricts the listener to an enrolled client at the approved IP address.
func Serve(ctx context.Context, api string) ([]Peer, error) {
	records, err := load()
	if err != nil || len(records) == 0 {
		return nil, err
	}
	endpoint, err := netip.ParseAddrPort(api)
	if err != nil || !endpoint.Addr().IsLoopback() {
		return nil, errors.New("worker gateway requires a loopback API")
	}
	key, err := tls.LoadX509KeyPair("pki/api.crt", "pki/api.key")
	if err != nil {
		return nil, err
	}
	trusted := map[string][]byte{}
	roots := x509.NewCertPool()
	var peers []Peer
	for _, b := range records {
		leaf, _ := pem.Decode(b.Client)
		if b.Gateway != records[0].Gateway || leaf == nil || !roots.AppendCertsFromPEM(b.Authority) || trusted[b.Address] != nil {
			return nil, errors.New("inconsistent worker approvals")
		}
		trusted[b.Address] = leaf.Bytes
		peers = append(peers, b.Peer)
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{key}, MinVersion: tls.VersionTLS13, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert}
	listener, err := net.Listen("tcp4", records[0].Gateway)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() { listener.Close() })
	// Bound concurrent pending TLS handshakes independently of live streams.
	pending := make(chan struct{}, 32)
	go func() {
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			ip := raw.RemoteAddr().(*net.TCPAddr).IP.String()
			expected := trusted[ip]
			if expected == nil {
				raw.Close()
				continue
			}
			select {
			case pending <- struct{}{}:
				go forward(ctx, raw, cfg, expected, api, pending)
			default:
				raw.Close()
			}
		}
	}()
	return peers, nil
}

func forward(ctx context.Context, raw net.Conn, cfg *tls.Config, expected []byte, api string, pending chan struct{}) {
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	outer := tls.Server(raw, cfg)
	handshake, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	err := outer.HandshakeContext(handshake)
	<-pending
	if err != nil {
		return
	}
	state := outer.ConnectionState()
	if len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, expected) {
		return
	}
	dest, err := (&net.Dialer{}).DialContext(handshake, "tcp4", api)
	if err != nil {
		return
	}
	defer dest.Close()
	// Retire established tunnels at certificate expiry as well as at shutdown.
	if err = raw.SetDeadline(state.PeerCertificates[0].NotAfter); err != nil {
		return
	}
	go func() { _, _ = io.Copy(dest, outer); dest.Close() }()
	_, _ = io.Copy(outer, dest)
}

// Dialer pins the API to the approved host and lab CA. The API certificate
// names the loopback endpoint at the other end of the fixed gateway.
func (p Peer) Dialer() (func(context.Context, string, string) (net.Conn, error), error) {
	key, err := tls.LoadX509KeyPair("pki/worker/node.crt", "pki/worker/node.key")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile("pki/ca.crt")
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(data) {
		return nil, errors.New("invalid API trust root")
	}
	dial := tls.Dialer{NetDialer: &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(p.Address)}, Timeout: 8 * time.Second}, Config: &tls.Config{Certificates: []tls.Certificate{key}, RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}}
	return func(ctx context.Context, _, addr string) (net.Conn, error) {
		if addr != p.Gateway {
			return nil, errors.New("unexpected API endpoint")
		}
		return dial.DialContext(ctx, "tcp4", addr)
	}, nil
}

// Endpoint uses the same port on the worker IP as the control-side gateway.
// The two addresses are distinct and approved together.
func (p Peer) Endpoint() string {
	address := netip.MustParseAddrPort(p.Gateway)
	return net.JoinHostPort(p.Address, strconv.Itoa(int(address.Port())))
}
