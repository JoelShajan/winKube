package main

import (
	"hash/fnv"
	"io"
	"log"
	"net"
	"strconv"
	"sync/atomic"
	"time"
)

type pool struct {
	index int
	next  atomic.Uint64
}

// Select an endpoint from one snapshot. Apply source restrictions before
// opening the relay connection, which will have its own source address.
func (p *pool) choose(client string) string {
	cfg := current.Load()
	// The controller may have lost access to Docker during a policy change.
	// Never keep routing on an expired or unversioned snapshot.
	if cfg == nil || time.Now().Unix() >= cfg.RelayDeadline || p.index >= len(cfg.Listeners) {
		return ""
	}
	l := cfg.Listeners[p.index]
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

func serveTCP(index int, port int32) {
	l, err := net.Listen("tcp4", ":"+strconv.Itoa(int(port)))
	if err != nil {
		log.Fatal(err)
	}
	peers := pool{index: index}
	for {
		client, err := l.Accept()
		if err != nil {
			log.Fatal(err)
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

func serveUDP(index int, port int32) {
	l, err := net.ListenUDP("udp4", &net.UDPAddr{Port: int(port)})
	if err != nil {
		log.Fatal(err)
	}
	peers := pool{index: index}
	buf := make([]byte, 65535)
	limit := make(chan struct{}, 128)
	for {
		n, client, err := l.ReadFromUDP(buf)
		if err != nil {
			log.Fatal(err)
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
