package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/docker"
	"github.com/JoelShajan/winKube/internal/network"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	discoveryclient "k8s.io/client-go/kubernetes/typed/discovery/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	size := flag.Int("log-mib", 4, "log retention per file in MiB")
	api := flag.String("api", "", "local API endpoint")
	engine := flag.String("engine", "", "container runtime")
	check := flag.Bool("check", false, "check the local runtime")
	clean := flag.Bool("cleanup", false, "remove containers for a stopped cluster")
	features := flag.Bool("capabilities", false, "describe the provider without starting a worker")
	var budget nodeBudget
	flag.UintVar(&budget.cpu, "node-cpu-millis", 0, "maximum allocatable millicores")
	flag.UintVar(&budget.memory, "node-memory-mib", 0, "maximum allocatable MiB")
	flag.UintVar(&budget.pods, "max-pods", 0, "maximum allocatable Pod slots")
	resources := flag.Bool("resources", false, "summarize assigned resource requests")
	asJSON := flag.Bool("json", false, "print the resource report as JSON")
	flag.Parse()
	if *resources {
		if err := showResources(*api, *asJSON, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *features {
		if *engine != "docker" {
			log.Fatal("unknown provider")
		}
		if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"provider": *engine, "cri": "v1", "features": docker.Features()}); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := run(*api, *engine, *check, *clean, *size, budget); err != nil {
		log.Fatal(err)
	}
}

func run(api, engine string, check, clean bool, logMiB int, budget nodeBudget) error {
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
	initCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var backend *contract.Provider
	var err error
	switch engine {
	case "docker":
		backend, err = docker.New(initCtx, owner, logMiB)
	default:
		return errors.New("unknown worker runtime")
	}
	if err != nil {
		return err
	}
	defer backend.Close()
	if check {
		probe := worker{backend: backend, budget: budget}
		_, _, err := probe.nodeResources(initCtx)
		return err
	}
	if err = checkRuntime(initCtx, backend); err != nil {
		return err
	}
	info, err := backend.Runtime.Version(initCtx, &cri.VersionRequest{Version: "v1"})
	if err != nil {
		return err
	}
	if info.RuntimeApiVersion != "v1" {
		return errors.New("provider must support CRI v1")
	}
	w := worker{budget: budget, owner: owner, lifetime: ctx, backend: backend, engine: info.RuntimeName, slots: map[string]*podSlot{}}
	w.history, err = openHistory("pod-logs", logMiB<<20)
	if err != nil {
		return err
	}
	defer w.history.close()
	if clean {
		return w.cleanup(initCtx)
	}
	clientConfig := nodeConfig(api)
	w.client, err = core.NewForConfig(clientConfig)
	if err != nil {
		return err
	}
	w.events = startEvents(ctx, w.client)
	defer w.events.close()
	if backend.Capabilities().PersistentVolumes {
		storage, ok := backend.Extensions.(contract.PersistentStorage)
		if !ok {
			return errors.New("missing provider storage operations")
		}
		controller, err := newProvisioner(clientConfig, storage)
		if err != nil {
			return err
		}
		go controller.run(ctx)
	}
	if provider, ok := backend.Extensions.(network.Provider); ok {
		cidr := "10.96.0.0/12"
		if data, readErr := os.ReadFile("pki/service-cidr"); readErr == nil {
			cidr = strings.TrimSpace(string(data))
		} else if !os.IsNotExist(readErr) {
			return readErr
		}
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return err
		}
		uri, err := url.Parse(api)
		if err != nil {
			return err
		}
		port, err := strconv.Atoi(uri.Port())
		if err != nil {
			return err
		}
		discovery, err := discoveryclient.NewForConfig(clientConfig)
		if err != nil {
			return err
		}
		dns, err := provider.OpenNetwork(initCtx, cidr)
		if err != nil {
			return fmt.Errorf("open network: %w", err)
		}
		w.network = &networking{provider: provider, discovery: discovery, dns: dns, apiPort: port, cidr: prefix}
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
	if err = retry.OnError(retry.DefaultBackoff, func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsForbidden(err) }, func() error { return w.heartbeat(ctx) }); err != nil {
		return err
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		stop()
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
			err := w.reconcile(pass)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("reconcile: %v", err)
			}
		}
	}
}

func nodeConfig(api string) *rest.Config {
	return &rest.Config{Host: api, Timeout: 10 * time.Second, QPS: 30, Burst: 60,
		TLSClientConfig: rest.TLSClientConfig{CAFile: "pki/ca.crt", CertFile: "pki/worker/node.crt", KeyFile: "pki/worker/node.key"}}
}
