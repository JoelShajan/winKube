package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"time"

	core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
)

func main() {
	api := flag.String("api", "", "local API endpoint")
	engine := flag.String("engine", "", "container runtime")
	check := flag.Bool("check", false, "check the local runtime")
	clean := flag.Bool("cleanup", false, "remove containers for a stopped cluster")
	flag.Parse()
	if err := run(*api, *engine, *check, *clean); err != nil {
		log.Fatal(err)
	}
}

func run(api, engine string, check, clean bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var owner string
	if !check {
		ca, err := os.ReadFile("pki/ca.crt")
		if err != nil {
			return err
		}
		owner = fmt.Sprintf("%x", sha256.Sum256(ca))[:24]
	}
	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var backend Runtime
	var err error
	switch engine {
	case "docker":
		backend, err = newDocker(initCtx, owner)
	default:
		return errors.New("unknown worker runtime")
	}
	if err != nil {
		return err
	}
	if err = backend.Check(initCtx); err != nil {
		return err
	}
	if check {
		return nil
	}
	w := worker{backend: backend, retries: make(map[string]time.Time)}
	if clean {
		return w.cleanup(initCtx)
	}
	w.client, err = core.NewForConfig(&rest.Config{Host: api, Timeout: 10 * time.Second,
		TLSClientConfig: rest.TLSClientConfig{CAFile: "pki/ca.crt", CertFile: "pki/worker/node.crt", KeyFile: "pki/worker/node.key"}})
	if err != nil {
		return err
	}
	server, err := w.server()
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	w.port = int32(listener.Addr().(*net.TCPAddr).Port)
	fail := make(chan error, 1)
	go func() { fail <- server.ServeTLS(listener, "pki/worker/server.crt", "pki/worker/server.key") }()
	defer server.Close()
	// The node lifecycle controller may write the initial taint between
	// creation and the first status update. Refetch before retrying.
	if err = retry.RetryOnConflict(retry.DefaultBackoff, func() error { return w.heartbeat(ctx) }); err != nil {
		return err
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := w.cleanup(stopCtx); err != nil {
			log.Printf("cleanup: %v", err)
		}
	}()
	log.Printf("Worker %s registered on loopback port %d", nodeName, w.port)
	go func() {
		t := time.NewTicker(7 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := w.heartbeat(ctx); err != nil {
					log.Print(err)
				}
			}
		}
	}()
	// A restarted node can have Ready Pods in etcd whose instances no
	// longer exist. Invalidate those IDs before acknowledging startup.
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		pass, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		return w.reconcile(pass)
	}); err != nil {
		return fmt.Errorf("initial reconciliation: %w", err)
	}
	if err = os.WriteFile("worker.ready", []byte(fmt.Sprint(os.Getpid())), 0600); err != nil {
		return err
	}
	defer os.Remove("worker.ready")
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-fail:
			return err
		case <-tick.C:
			pass, cancel := context.WithTimeout(ctx, 2*time.Minute)
			err := w.reconcile(pass)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("reconcile: %v", err)
			}
		}
	}
}
