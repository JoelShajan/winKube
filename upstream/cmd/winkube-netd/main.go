// Command winkube-netd serves lab DNS, relays Service traffic or installs Pod policy.
// None of these modes requires credentials, an engine socket or host networking.
package main

import (
	"bytes"
	"encoding/json"
	"github.com/JoelShajan/winKube/internal/network"
	relayconfig "github.com/JoelShajan/winKube/internal/relay"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"
)

var current atomic.Pointer[relayconfig.Config]
var applyFilter func(network.Policy) error
var volumeTask func(string) error

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "project" || os.Args[1] == "directories") {
		if volumeTask == nil || volumeTask(os.Args[1]) != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "policy" {
		if applyFilter == nil {
			log.Fatal("unsupported network filter")
		}
		var p network.Policy
		if err := json.Unmarshal([]byte(os.Args[2]), &p); err != nil {
			log.Fatal(err)
		}
		if err := applyFilter(p); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "pause" {
		done := make(chan os.Signal, 1)
		signal.Notify(done, syscall.SIGTERM, os.Interrupt)
		<-done
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "dial" {
		c, err := net.DialTimeout("tcp4", os.Args[2], 3*time.Second)
		if err != nil {
			os.Exit(1)
		}
		defer c.Close()
		if _, err = os.Stdout.Write([]byte{1}); err != nil {
			return
		}
		go func() { _, _ = io.Copy(c, os.Stdin); _ = c.(*net.TCPConn).CloseWrite() }()
		_, _ = io.Copy(os.Stdout, c)
		return
	}
	var previous []byte
	for {
		data, err := os.ReadFile("/routes.json")
		if err == nil && !bytes.Equal(previous, data) {
			cfg := new(relayconfig.Config)
			if json.Unmarshal(data, cfg) == nil {
				current.Store(cfg)
				if previous == nil {
					if cfg.DNS {
						go dnsUDP()
						go dnsTCP()
					}
					for i, l := range cfg.Listeners {
						if l.Protocol == "udp" {
							go serveUDP(i, l.Port)
						} else {
							go serveTCP(i, l.Port)
						}
					}
				}
				previous = data
			}
		} else if err != nil && !os.IsNotExist(err) {
			log.Fatal(err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
