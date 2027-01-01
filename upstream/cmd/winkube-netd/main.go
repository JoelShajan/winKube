// Command winkube-netd serves lab DNS, relays Service traffic or installs Pod policy.
// The external Linux gateway accepts a dedicated TLS identity on stdin.
package main

import (
	"bytes"
	"encoding/json"
	"github.com/JoelShajan/winKube/internal/network"
	relayconfig "github.com/JoelShajan/winKube/internal/relay"
	"io"
	"log"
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
	if len(os.Args) == 2 && os.Args[1] == "gateway" {
		if err := serveGateway(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) == 2 && (os.Args[1] == "project" || os.Args[1] == "directories" || os.Args[1] == "node-path") {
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
	if len(os.Args) == 2 && os.Args[1] == "tunnel" {
		relayconfig.ServeTunnel(os.Stdin, os.Stdout)
		return
	}
	var previous []byte
	dnsStarted := false
	sockets := map[listenerKey]io.Closer{}
	for {
		data, err := os.ReadFile("/routes.json")
		if err == nil && !bytes.Equal(previous, data) {
			cfg := new(relayconfig.Config)
			if json.Unmarshal(data, cfg) == nil {
				current.Store(cfg)
				if !dnsStarted && cfg.DNS {
					dnsStarted = true
					go dnsUDP()
					go dnsTCP()
				}
				// A local process can temporarily hold a host port. Retry on
				// the normal polling cycle without interrupting other sockets.
				if syncListeners(sockets, cfg.Listeners) {
					previous = data
				} else {
					previous = nil
				}
			}
		} else if err != nil && !os.IsNotExist(err) {
			log.Fatal(err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
