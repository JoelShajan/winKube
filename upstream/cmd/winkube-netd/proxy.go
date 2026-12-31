package main

import (
	"hash/fnv"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
)

type listenerKey struct {
	address, protocol string
	port              int32
}

func keyOf(l network.Listener) listenerKey { return listenerKey{l.Bind, l.Protocol, l.Port} }

// Node listeners change while host-network Pods still share the namespace.
// Keep unchanged sockets and look up their current targets by address rather
// than by position. A reordered or removed port must never route elsewhere.
func syncListeners(sockets map[listenerKey]io.Closer, listeners []network.Listener) bool {
	desired := map[listenerKey]bool{}
	for _, l := range listeners {
		desired[keyOf(l)] = true
	}
	for key, s := range sockets {
		if !desired[key] {
			s.Close()
			delete(sockets, key)
		}
	}
	for key := range desired {
		if sockets[key] != nil {
			continue
		}
		peers := &pool{key: key}
		if key.protocol == "udp" {
			l, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(key.address), Port: int(key.port)})
			if err != nil {
				continue
			}
			sockets[key] = l
			go serveUDP(l, peers)
		} else {
			l, err := net.Listen("tcp4", net.JoinHostPort(key.address, strconv.Itoa(int(key.port))))
			if err != nil {
				continue
			}
			sockets[key] = l
			go serveTCP(l, peers)
		}
	}
	return len(sockets) == len(desired)
}

type pool struct {
	key  listenerKey
	next atomic.Uint64
}

// Select an endpoint from one snapshot. Apply source restrictions before
// opening the relay connection, which will have its own source address.
func (p *pool) choose(client string) string {
	cfg := current.Load()
	// The controller may have lost access to Docker during a policy change.
	// Never keep routing on an expired or unversioned snapshot.
	if cfg == nil || time.Now().Unix() >= cfg.RelayDeadline {
		return ""
	}
	var l network.Listener
	found := false
	for _, candidate := range cfg.Listeners {
		if keyOf(candidate) == p.key {
			l = candidate
			found = true
			break
		}
	}
	if !found {
		return ""
	}
	if l.APIPort != 0 {
		return net.JoinHostPort("host.docker.internal", strconv.Itoa(l.APIPort))
	}
	host, _, _ := net.SplitHostPort(client)
	destinations := l.Destinations
	if l.BySource != nil {
		var known bool
		destinations, known = l.BySource[host]
		if !known && l.NodePort != 0 {
			destinations = l.External
		}
	}
	if len(destinations) == 0 {
		return ""
	}
	i := p.next.Add(1) - 1
	if l.ClientIP {
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(host))
		i = uint64(hash.Sum32())
	}
	return destinations[i%uint64(len(destinations))]
}

func serveTCP(l net.Listener, peers *pool) {
	for {
		client, err := l.Accept()
		if err != nil {
			return
		}
		dest := peers.choose(client.RemoteAddr().String())
		if dest == "" {
			client.Close()
			continue
		}
		go relay(client, dest)
	}
}

func relay(client net.Conn, target string) {
	defer client.Close()
	remote, err := net.DialTimeout("tcp4", target, 3*time.Second)
	if err != nil {
		return
	}
	defer remote.Close()
	go func() {
		_, _ = io.Copy(remote, client)
		if tcp, ok := remote.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	_, _ = io.Copy(client, remote)
}

func serveUDP(l *net.UDPConn, peers *pool) {
	buf := make([]byte, 65535)
	limit := make(chan struct{}, 128)
	for {
		n, client, err := l.ReadFromUDP(buf)
		if err != nil {
			return
		}
		dest := peers.choose(client.String())
		if dest == "" {
			continue
		}
		select {
		case limit <- struct{}{}:
			go func(packet []byte) {
				defer func() { <-limit }()
				reply := exchange(dest, packet)
				if reply != nil {
					_, _ = l.WriteToUDP(reply, client)
				}
			}(append([]byte(nil), buf[:n]...))
		default:
		}
	}
}

func exchange(addr string, data []byte) []byte {
	c, err := net.DialTimeout("udp4", addr, time.Second)
	if err != nil {
		return nil
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err = c.Write(data); err != nil {
		return nil
	}
	buf := make([]byte, 65535)
	n, err := c.Read(buf)
	if err != nil {
		return nil
	}
	return buf[:n]
}
