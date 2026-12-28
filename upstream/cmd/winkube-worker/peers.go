package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/JoelShajan/winKube/internal/enrollment"
	discovery "k8s.io/api/discovery/v1"
	"k8s.io/utils/ptr"
)

const peerExpiry = 4 * time.Second

// A Service endpoint must agree with a live, authenticated worker inventory.
// Keep these read-only identities separate from the local runtime inventory.
type memberAddress struct{ Namespace, Name, IP string }
type snapshot struct {
	at        time.Time
	addresses map[string]memberAddress
}
type peerInventory struct {
	mu    sync.RWMutex
	nodes map[string]snapshot
}

func watchPeers(ctx context.Context, peers []enrollment.Peer) (*peerInventory, error) {
	roots := x509.NewCertPool()
	pem, err := os.ReadFile("pki/node-servers.crt")
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("missing worker trust bundle")
	}
	key, err := tls.LoadX509KeyPair("pki/worker/proxy.crt", "pki/worker/proxy.key")
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{key}, MinVersion: tls.VersionTLS13}, IdleConnTimeout: 10 * time.Second}
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	p := &peerInventory{nodes: map[string]snapshot{}}
	for _, peer := range peers {
		go func() {
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for ctx.Err() == nil {
				data := readPeer(ctx, client, peer)
				p.mu.Lock()
				if data != nil {
					p.nodes[peer.Name] = snapshot{time.Now(), data}
				} else {
					delete(p.nodes, peer.Name)
				}
				p.mu.Unlock()
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		}()
	}
	context.AfterFunc(ctx, transport.CloseIdleConnections)
	return p, nil
}

func readPeer(ctx context.Context, c *http.Client, p enrollment.Peer) map[string]memberAddress {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+p.Endpoint()+"/winkube/addresses", nil)
	if err != nil {
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	var members map[string]memberAddress
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, &members) != nil {
		return nil
	}
	return members
}

func (p *peerInventory) endpoints(local map[string]string, service netip.Prefix, slices []discovery.EndpointSlice) map[string]string {
	out := maps.Clone(local)
	if !service.Addr().Is4() || service.Bits() != 24 {
		return out
	}
	base := service.Addr().As4()
	base[2]++
	base[3] = 128
	pool := netip.PrefixFrom(netip.AddrFrom4(base), 25)
	p.mu.RLock()
	defer p.mu.RUnlock()
	ids, ips := map[string]int{}, map[string]int{}
	for id, ip := range local {
		ids[id]++
		ips[ip]++
	}
	for _, s := range p.nodes {
		if time.Since(s.at) > peerExpiry {
			continue
		}
		for id, member := range s.addresses {
			ids[id]++
			ips[member.IP]++
		}
	}
	// Leave local membership to the local inventory. Strip each remote
	// address first so approval on one slice cannot authorize another slice.
	for _, slice := range slices {
		validSlice := slice.Labels[discovery.LabelManagedBy] == "endpointslice-controller.k8s.io" && slice.DeletionTimestamp == nil && slice.AddressType == discovery.AddressTypeIPv4
		for i, ep := range slice.Endpoints {
			ref := ep.TargetRef
			if ref == nil || local[string(ref.UID)] != "" {
				continue
			}
			slice.Endpoints[i].Addresses = nil
			if !validSlice || ref.Kind != "Pod" || ref.Namespace != slice.Namespace || ref.UID == "" || ep.NodeName == nil || len(ep.Addresses) != 1 || !ptr.Deref(ep.Conditions.Ready, false) || ptr.Deref(ep.Conditions.Terminating, false) {
				continue
			}
			uid := string(ref.UID)
			node := p.nodes[*ep.NodeName]
			member, ok := node.addresses[uid]
			if !ok || time.Since(node.at) > peerExpiry || member.Name != ref.Name || member.Namespace != ref.Namespace || member.IP != ep.Addresses[0] || ids[uid] != 1 || ips[member.IP] != 1 {
				continue
			}
			ip, err := netip.ParseAddr(member.IP)
			if err == nil && pool.Contains(ip) {
				slice.Endpoints[i].Addresses = ep.Addresses
				out[uid] = ip.String()
			}
		}
	}
	return out
}
