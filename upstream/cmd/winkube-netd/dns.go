package main

import (
	"encoding/binary"
	"io"
	"log"
	"net"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
	dns "golang.org/x/net/dns/dnsmessage"
)

func answer(data []byte, records map[string]network.Record, upstream func([]byte) []byte) []byte {
	var q dns.Message
	if q.Unpack(data) != nil || len(q.Questions) != 1 || q.Response {
		return nil
	}
	query := q.Questions[0]
	name := strings.ToLower(query.Name.String())
	reply := dns.Message{Header: dns.Header{ID: q.ID, Response: true, Authoritative: true, RecursionAvailable: true, RecursionDesired: q.RecursionDesired}, Questions: q.Questions}
	record, ok := records[name]
	switch {
	case !ok:
		if !strings.HasSuffix(name, "."+network.Domain+".") && name != network.Domain+"." {
			if res := upstream(data); res != nil {
				return res
			}
			reply.RCode = dns.RCodeServerFailure
		} else {
			reply.RCode = dns.RCodeNameError
		}
	case record.Alias != "":
		if target, err := dns.NewName(record.Alias); err == nil {
			reply.Answers = append(reply.Answers, dns.Resource{Header: dns.ResourceHeader{Name: query.Name, Class: dns.ClassINET, TTL: 5}, Body: &dns.CNAMEResource{CNAME: target}})
			if query.Type == dns.TypeA {
				for _, addr := range records[record.Alias].Addresses {
					if ip := net.ParseIP(addr).To4(); ip != nil {
						reply.Answers = append(reply.Answers, dns.Resource{Header: dns.ResourceHeader{Name: target, Class: dns.ClassINET, TTL: 5}, Body: &dns.AResource{A: [4]byte(ip)}})
					}
				}
			}
		}
	case query.Type == dns.TypeSRV:
		for _, s := range record.SRV {
			target, err := dns.NewName(s.Target)
			if err != nil {
				continue
			}
			reply.Answers = append(reply.Answers, dns.Resource{Header: dns.ResourceHeader{Name: query.Name, Class: dns.ClassINET, TTL: 5}, Body: &dns.SRVResource{Priority: 10, Weight: 100, Port: s.Port, Target: target}})
		}
	case query.Type == dns.TypeA:
		for _, addr := range record.Addresses {
			ip := net.ParseIP(addr).To4()
			if ip == nil {
				continue
			}
			reply.Answers = append(reply.Answers, dns.Resource{Header: dns.ResourceHeader{Name: query.Name, Class: dns.ClassINET, TTL: 5}, Body: &dns.AResource{A: [4]byte(ip)}})
		}
	}
	out, _ := reply.Pack()
	return out
}

// Use one record snapshot per request. Send upstream lookups to the
// embedded resolver on the helper’s Docker network.
func resolve(b []byte) []byte {
	return answer(b, current.Load().Records, func(packet []byte) []byte { return exchange("127.0.0.11:53", packet) })
}

func dnsUDP() {
	l, err := net.ListenUDP("udp4", &net.UDPAddr{Port: 53})
	if err != nil {
		log.Fatal(err)
	}
	buf := make([]byte, 4096)
	limit := make(chan struct{}, 128)
	for {
		n, addr, err := l.ReadFromUDP(buf)
		if err != nil {
			log.Fatal(err)
		}
		select {
		case limit <- struct{}{}:
			go func(b []byte) {
				defer func() { <-limit }()
				if reply := resolve(b); reply != nil {
					_, _ = l.WriteToUDP(reply, addr)
				}
			}(append([]byte(nil), buf[:n]...))
		default:
		}
	}
}

func dnsTCP() {
	l, err := net.Listen("tcp4", ":53")
	if err != nil {
		log.Fatal(err)
	}
	for {
		c, err := l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go func() {
			defer c.Close()
			for {
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				var length [2]byte
				if _, err := io.ReadFull(c, length[:]); err != nil {
					return
				}
				b := make([]byte, binary.BigEndian.Uint16(length[:]))
				if _, err := io.ReadFull(c, b); err != nil {
					return
				}
				reply := resolve(b)
				if len(reply) == 0 || len(reply) > 65535 {
					return
				}
				binary.BigEndian.PutUint16(length[:], uint16(len(reply)))
				if _, err := c.Write(append(length[:], reply...)); err != nil {
					return
				}
			}
		}()
	}
}
