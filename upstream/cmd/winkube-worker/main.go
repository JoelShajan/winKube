// Command winkube-worker reconciles Pods assigned to local Kubernetes Nodes.
// It translates Pod specs into CRI requests and serves authenticated kubelet
// endpoints on loopback. Each worker uses its own Node credentials.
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
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/docker"
	"github.com/JoelShajan/winKube/internal/external"
	"github.com/JoelShajan/winKube/internal/network"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	discoveryclient "k8s.io/client-go/kubernetes/typed/discovery/v1"
	policyclient "k8s.io/client-go/kubernetes/typed/networking/v1"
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
	count := flag.Int("nodes", 1, "number of local worker nodes")
	target := flag.String("node", "", "worker for resource report")
	var config external.Config
	flag.StringVar(&config.Endpoint, "cri-endpoint", "", "local CRI v1 runtime pipe")
	flag.StringVar(&config.ImageEndpoint, "cri-image-endpoint", "", "optional image service pipe")
	flag.StringVar(&config.Handler, "cri-handler", "", "optional runtime handler")
	flag.Parse()
	config.Capacity = contract.Capacity{CPUMillis: int64(budget.cpu), MemoryBytes: int64(budget.memory) << 20, MaxPods: int64(budget.pods)}
	if *count < 1 || *count >= 1<<24-1 {
		log.Fatal("worker count must be positive and fit the loopback address space")
	}
	if *resources {
		if err := showResources(*api, *count, *target, *asJSON, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *features && *engine != "cri" {
		if *engine != "docker" {
			log.Fatal("unknown provider")
		}
		if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"provider": *engine, "cri": "v1", "features": docker.Features()}); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := run(*api, *engine, *check, *clean, *size, budget, *count, config, *features); err != nil {
		log.Fatal(err)
	}
}

func run(api, engine string, check, clean bool, logMiB int, budget nodeBudget, count int, config external.Config, features bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var owner string
	if !check && !features {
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
	case "cri":
		backend, err = external.New(initCtx, config, owner, clean)
	case "docker":
		backend, err = docker.New(initCtx, owner, logMiB)
	default:
		return errors.New("unknown worker runtime")
	}
	if err != nil {
		return err
	}
	defer backend.Close()
	if !clean {
		if count > 1 && !backend.Capabilities().MultiNode {
			return errors.New("provider lacks multi-node support")
		}
		probe := worker{backend: backend, budget: budget}
		raw, err := probe.readCapacity(initCtx)
		if err != nil {
			return err
		}
		if err := checkNodeCount(raw, count); err != nil {
			return err
		}
		if check {
			return nil
		}
	}
	if clean && engine != "cri" {
		if err = checkRuntime(initCtx, backend); err != nil {
			return err
		}
	}
	info, err := backend.Runtime.Version(initCtx, &cri.VersionRequest{Version: "v1"})
	if err != nil {
		return err
	}
	if info.RuntimeApiVersion != "v1" {
		return errors.New("provider must support CRI v1")
	}
	if features {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"provider": engine, "cri": "v1", "runtime": info.RuntimeName, "features": backend.Capabilities(), "capacitySource": "profile"})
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

	clientConfig := w.id.config(api)
	w.client, err = core.NewForConfig(clientConfig)
	if err != nil {
		return err
	}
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
	policies, err := policyclient.NewForConfig(clientConfig)
	if err != nil {
		return err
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
		w.network = &networking{policies: policies.NetworkPolicies(""), provider: provider, discovery: discovery, dns: dns, apiPort: port, cidr: prefix}
	}
	group := &workerGroup{nodes: []*worker{&w}}
	if w.network == nil {
		group.unmanaged = policies.NetworkPolicies("")
	}
	defer func() {
		stop()
		stopCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := group.close(stopCtx); err != nil {
			log.Printf("cleanup: %v", err)
		}
	}()
	for index := 1; index < count; index++ {
		id := nodeID(index)
		client, err := core.NewForConfig(id.config(api))
		if err != nil {
			return err
		}
		group.nodes = append(group.nodes, &worker{id: id, client: client, budget: budget, owner: owner, lifetime: ctx, backend: backend,
			engine: info.RuntimeName, slots: map[string]*podSlot{}, network: w.network, history: w.history})
	}
	return group.serve(ctx)
}
