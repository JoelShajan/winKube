package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/JoelShajan/winKube/internal/metrics"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	policyclient "k8s.io/client-go/kubernetes/typed/networking/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
)

// The original worker keeps its existing certificate, node name and IP.
type nodeID int

func (id nodeID) name() string {
	if id == 0 {
		return nodeName
	}
	return fmt.Sprintf("%s-%d", nodeName, id+1)
}
func (id nodeID) address() string {
	n := int(id) + 1
	return net.IPv4(127, byte(n>>16), byte(n>>8), byte(n)).String()
}
func (id nodeID) keys() string {
	if id == 0 {
		return "pki/worker"
	}
	return fmt.Sprintf("pki/worker-%d", id+1)
}
func (id nodeID) config(api string, settings workerSettings) *rest.Config {
	return &rest.Config{Host: api, Timeout: 10 * time.Second, QPS: float32(settings.apiQPS), Burst: settings.apiBurst,
		TLSClientConfig: rest.TLSClientConfig{CAFile: "pki/ca.crt", CertFile: id.keys() + "/node.crt", KeyFile: id.keys() + "/node.key"}}
}

type workerGroup struct {
	egress     *clusterGateway
	unmanaged  policyclient.NetworkPolicyInterface
	metrics    *metrics.Collector
	nodes      []*worker
	servers    []*http.Server
	heartbeats chan struct{}
	claims     claimTable
}

// Read capacity once per group so every local node publishes a share of the
// same pool, even when the engine changes its allocation during a heartbeat.
func (g *workerGroup) heartbeat(ctx context.Context) error {
	check, cancel := context.WithTimeout(ctx, 4*time.Second)
	raw, readErr := g.nodes[0].readCapacity(check)
	cancel()
	var failures []error
	for _, w := range g.nodes {
		capacity, allocatable, err := w.budget.apply(share(raw, w.id, len(g.nodes)))
		if readErr != nil {
			err = readErr
		}
		// The node controller may add a taint between registration and the
		// first status update. Refetch before retrying.
		_, statErr := os.Stat(w.name() + ".stopped")
		maintenance := !os.IsNotExist(statErr)
		if statErr != nil && maintenance {
			failures = append(failures, statErr)
		}
		update := retry.OnError(retry.DefaultBackoff, func(e error) bool { return apierrors.IsConflict(e) || apierrors.IsForbidden(e) }, func() error {
			return w.publish(ctx, capacity, allocatable, err, maintenance)
		})
		if update != nil {
			failures = append(failures, fmt.Errorf("%s: %w", w.name(), update))
		}
	}
	return errors.Join(failures...)
}

const defaultProbeConcurrency = 16

func (g *workerGroup) serve(ctx context.Context, probeConcurrency int) error {
	// Each listener can send one final error, including metrics and egress.
	listeners := len(g.nodes) + 1
	if g.egress != nil {
		listeners++
	}
	fail := make(chan error, listeners)
	checks := &probePool{capacity: make(chan struct{}, probeConcurrency)}
	for _, w := range g.nodes {
		w.checks = checks
		server, err := w.server()
		if err != nil {
			return err
		}
		endpoint := w.id.address() + ":0"
		if w.peer != nil {
			endpoint = w.peer.Endpoint()
		}
		listener, err := net.Listen("tcp4", endpoint)
		if err != nil {
			return err
		}
		w.events = startEvents(ctx, w.client, w.name())
		w.port = int32(listener.Addr().(*net.TCPAddr).Port)
		g.servers = append(g.servers, server)
		keys := w.id.keys()
		if w.hasNodeNetwork() {
			keys = fmt.Sprintf("pki/stream-%d", w.id+1)
		}
		go func() { fail <- server.ServeTLS(listener, keys+"/server.crt", keys+"/server.key") }()
	}
	if err := g.heartbeat(ctx); err != nil {
		return err
	}
	for _, w := range g.nodes {
		go w.lease.Run(ctx)
	}
	port, err := g.startMetrics(ctx, fail)
	if err != nil {
		return err
	}
	if g.egress != nil {
		if err := g.startEgress(ctx, port, fail); err != nil {
			return err
		}
	}
	g.heartbeats = make(chan struct{})
	go func() {
		defer close(g.heartbeats)
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := g.heartbeat(ctx); err != nil && ctx.Err() == nil {
					log.Print(err)
				}
			}
		}
	}()
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		pass, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		return g.reconcile(pass)
	}); err != nil {
		return fmt.Errorf("initial reconciliation: %w", err)
	}
	if err := os.WriteFile("worker.ready.tmp", []byte(fmt.Sprintf("%d %d", os.Getpid(), port)), 0600); err != nil {
		return err
	}
	if err := os.Rename("worker.ready.tmp", "worker.ready"); err != nil {
		return err
	}
	defer os.Remove("worker.ready")
	log.Printf("Registered %d local worker nodes", len(g.nodes))
	tick := time.NewTicker(600 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-fail:
			return err
		case <-tick.C:
			pass, cancel := context.WithTimeout(ctx, 2*time.Minute)
			err := g.reconcile(pass)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("reconcile: %v", err)
			}
		}
	}
}

func (g *workerGroup) close(ctx context.Context) error {
	for _, server := range g.servers {
		_ = server.Close()
	}
	if g.heartbeats != nil {
		select {
		case <-g.heartbeats:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if checks := g.nodes[0].checks; checks != nil {
		if err := checks.wait(ctx); err != nil {
			return err
		}
	}
	for _, w := range g.nodes {
		if err := w.waitForStarts(ctx); err != nil {
			return err
		}
		if w.events != nil {
			w.events.close()
		}
	}
	return g.nodes[0].cleanup(ctx)
}
