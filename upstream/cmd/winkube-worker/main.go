// Command winkube-worker reconciles Pods assigned to local Kubernetes Nodes.
// It translates Pod specs into CRI requests and serves authenticated kubelet
// endpoints on loopback or the enrolled worker address. Each worker uses its own Node credentials.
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
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/docker"
	"github.com/JoelShajan/winKube/internal/enrollment"
	"github.com/JoelShajan/winKube/internal/external"
	"github.com/JoelShajan/winKube/internal/network"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	discoveryclient "k8s.io/client-go/kubernetes/typed/discovery/v1"
	policyclient "k8s.io/client-go/kubernetes/typed/networking/v1"
	"k8s.io/client-go/rest"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	settings := defaultSettings()
	settings.flags(flag.CommandLine)
	api := flag.String("api", "", "local API endpoint")
	engine := flag.String("engine", "", "container runtime")
	check := flag.Bool("check", false, "check the local runtime")
	clean := flag.Bool("cleanup", false, "remove containers for a stopped cluster")
	features := flag.Bool("capabilities", false, "describe the provider without starting a worker")
	var budget nodeBudget
	flag.UintVar(&budget.cpu, "node-cpu-millis", 0, "maximum allocatable millicores")
	flag.UintVar(&budget.memory, "node-memory-mib", 0, "maximum allocatable MiB")
	flag.UintVar(&budget.pods, "max-pods", 0, "maximum allocatable Pod slots")
	flag.UintVar(&budget.podsPerCore, "pods-per-core", 0, "optional Pod slots per allocated CPU core")
	resources := flag.Bool("resources", false, "summarize assigned resource requests")
	asJSON := flag.Bool("json", false, "print the resource report as JSON")
	target := flag.String("node", "", "worker for resource report")
	var config external.Config
	flag.StringVar(&config.Endpoint, "cri-endpoint", "", "local CRI v1 runtime pipe")
	flag.StringVar(&config.ImageEndpoint, "cri-image-endpoint", "", "optional image service pipe")
	flag.StringVar(&config.Handler, "cri-handler", "", "optional runtime handler")
	peerName := flag.String("peer-name", "", "enrolled worker name")
	verb := flag.String("enroll", "", "offline enrollment operation")
	address := flag.String("peer-address", "", "IPv4 worker address")
	gateway := flag.String("gateway", "", "approved API gateway endpoint")
	in := flag.String("file", "", "public enrollment file")
	digest := flag.String("sha256", "", "expected SHA-256 of public enrollment file")
	out := flag.String("out", "", "output enrollment file")
	flag.Parse()
	if err := settings.validate(); err != nil {
		log.Fatal(err)
	}
	if *verb != "" {
		var err error
		switch *verb {
		case "request":
			err = enrollment.Request(*peerName, *address, *out)
		case "approve":
			err = enrollment.Approve(enrollment.Peer{Name: *peerName, Address: *address, Gateway: *gateway, MaxPods: budget.pods}, *in, *digest, *out)
		case "revoke":
			err = enrollment.Revoke(*peerName)
		case "join":
			err = enrollment.Install(*peerName, *in, *digest)
		default:
			err = errors.New("unknown enrollment operation")
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	config.Capacity = contract.Capacity{CPUMillis: int64(budget.cpu), MemoryBytes: int64(budget.memory) << 20, MaxPods: int64(budget.pods)}
	if *resources {
		if err := showResources(*api, settings, *target, *asJSON, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *features && *engine != "cri" {
		if _, err := selectNetwork(*engine, settings.networkName); err != nil {
			log.Fatal(err)
		}
		if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"provider": *engine, "cri": "v1", "network": "docker", "features": docker.CombinedFeatures()}); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := run(*api, *engine, *check, *clean, settings, budget, config, *features, *peerName); err != nil {
		log.Fatal(err)
	}
}

// Preserve the original runtime and volume labels across API CA rotation.
func localCA() ([]byte, error) {
	ca, err := os.ReadFile("pki/runtime-owner.pem")
	if errors.Is(err, os.ErrNotExist) {
		ca, err = os.ReadFile("pki/ca.crt")
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(ca)) == "" {
		return nil, errors.New("empty runtime owner certificate")
	}
	return ca, nil
}

func serviceCIDR() (string, error) {
	data, err := os.ReadFile("pki/service-cidr")
	if os.IsNotExist(err) {
		return "10.96.0.0/12", nil
	}
	return strings.TrimSpace(string(data)), err
}

func run(api, engine string, check, clean bool, settings workerSettings, budget nodeBudget, config external.Config, features bool, peerName string) (result error) {
	count := settings.count
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var owner string
	if !check && !features {
		ca, err := localCA()
		if err != nil {
			return err
		}
		owner = fmt.Sprintf("%x", sha256.Sum256(ca))[:24]
	}
	var clientConfig *rest.Config
	var peer *enrollment.Peer
	var peers []enrollment.Peer
	var session enrollment.Runtime
	networkOwner := owner
	if peerName != "" {
		identity, err := enrollment.Identity(peerName)
		if err != nil {
			return err
		}
		if count != 1 || features || check {
			return errors.New("use one independent worker per host")
		}
		peer = &identity
		api = "https://" + peer.Gateway
		// A re-enrolled name must never reuse a previous owner's runtime objects.
		owner, err = enrollment.RuntimeOwner(peer.Name)
		if err != nil {
			return err
		}
		if clean {
			// Recovery can run offline after revocation. It never registers a
			// Node or starts a workload. Ignore any caller-supplied endpoint.
			session, err = enrollment.Pending(peer.Name, owner)
			if err != nil {
				return err
			}
			engine = session.Engine
			config = external.Config{Endpoint: session.Endpoint}
		} else {
			go enrollment.WatchStop(ctx, stop)
			clientConfig = nodeID(0).config(api, settings)
			clientConfig.ServerName = "127.0.0.1"
			clientConfig.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
			clientConfig.Dial, err = peer.Dialer()
			if err != nil {
				return err
			}
			// Authenticate before provider operations, including deferred cleanup.
			auth, err := core.NewForConfig(clientConfig)
			if err != nil {
				return err
			}
			if _, err = auth.Nodes().Get(ctx, peer.Name, meta.GetOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return errors.New("worker authentication failed: check enrollment and gateway availability")
			}
			session = enrollment.Runtime{Name: peer.Name, Owner: owner, Engine: engine, Endpoint: config.Endpoint}
		}
	}
	// Joined cleanup restores the original engine before validation. Reject
	// incompatible pairs before opening a gateway or contacting the engine.
	name, err := selectNetwork(engine, settings.networkName)
	if err != nil {
		return err
	}
	if peer == nil && !clean && !check && !features {
		peers, err = enrollment.Peers()
		if err != nil {
			return err
		}
	}
	initCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var backend *contract.Provider
	var binding network.Binding
	switch engine {
	case "cri":
		backend, err = external.New(initCtx, config, owner, clean)
		binding = network.Binding{Name: name}
	case "docker":
		if check && peer == nil {
			// Preflight must account for approved workers without starting the gateway.
			peers, err = enrollment.Peers()
			if err != nil {
				return err
			}
		}
		local, remote, slotErr := slotReservations(count, budget.pods, peer, peers)
		if slotErr != nil {
			return slotErr
		}
		opts := docker.Options{LocalSlots: local, PeerSlots: remote, LogMiB: settings.logMiB, LogFiles: settings.logFiles, PIDLimit: settings.dockerPIDs}
		if peer == nil && !clean && !features {
			cidr, err := serviceCIDR()
			if err != nil {
				return err
			}
			if err := reserveDockerSlots(cidr, settings, &opts); err != nil {
				return err
			}
		}
		var adapters *docker.Session
		if peer == nil {
			adapters, err = docker.New(initCtx, owner, opts)
		} else {
			if !clean {
				session.Endpoint, err = docker.Endpoint(initCtx)
				if err != nil {
					return err
				}
			}
			adapters, err = docker.NewJoined(session.Endpoint, owner, networkOwner, opts, netip.MustParseAddr(peer.Address).IsLoopback())
		}
		if err == nil {
			backend, binding = adapters.Provider, adapters.Network
		}
	default:
		return errors.New("unknown worker runtime")
	}
	if err != nil {
		return err
	}
	defer backend.Close()
	if binding.Name != name {
		return errors.New("network provider mismatch")
	}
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
		if _, _, err := budget.apply(share(raw, nodeID(count-1), count)); err != nil {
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
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"provider": engine, "cri": "v1", "runtime": info.RuntimeName, "network": binding.Name, "features": effectiveFeatures(backend.Capabilities(), binding), "capacitySource": "profile"})
	}
	w := worker{binding: binding, peer: peer, budget: budget, owner: owner, lifetime: ctx, backend: backend, engine: info.RuntimeName, slots: map[string]*podSlot{}}
	w.history, err = openHistory("pod-logs", settings.logMiB<<20)
	if err != nil {
		return err
	}
	defer w.history.close()
	if clean {
		err := w.cleanup(initCtx)
		if peer != nil {
			return session.Finish(err)
		}
		return err
	}

	if clientConfig == nil {
		clientConfig = w.id.config(api, settings)
	}
	if err = w.connectNode(ctx, clientConfig); err != nil {
		return err
	}
	policies, err := policyclient.NewForConfig(clientConfig)
	if err != nil {
		return err
	}
	if peer != nil {
		if err := session.Begin(); err != nil {
			return err
		}
	}
	if provider := binding.Plane; provider != nil {
		cidr, err := serviceCIDR()
		if err != nil {
			return err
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
		if peer != nil {
			w.sharedDNS = dns
		} else {
			w.network = &networking{policies: policies.NetworkPolicies(""), discovery: discovery, dns: dns, apiPort: port, cidr: prefix}
		}
	}
	if provider, ok := binding.Plane.(network.NodeProvider); ok && w.network != nil {
		names := make([]string, count)
		for index := range names {
			names[index] = nodeID(index).name()
		}
		w.network.nodes, err = provider.OpenNodes(initCtx, names)
		if err != nil {
			return fmt.Errorf("open node networks: %w", err)
		}
	}
	// Preparing a bridge and node namespaces needs no API permissions.
	// Do not expose the gateway or start controllers until the supervisor
	// has verified readiness and installed the worker's access grants.
	if peer == nil {
		if settings.waitForAPI {
			if err := awaitSupervisor(os.Stdin); err != nil {
				return err
			}
		}
		endpoint, err := url.Parse(api)
		if err != nil {
			return err
		}
		active, err := enrollment.Serve(ctx, endpoint.Host)
		if err != nil {
			return err
		}
		if !slices.Equal(active, peers) {
			return errors.New("worker approvals changed during startup")
		}
		if backend.Capabilities().PersistentVolumes {
			storage, ok := backend.Extensions.(contract.PersistentStorage)
			if !ok {
				return errors.New("missing provider storage operations")
			}
			controller, err := newProvisioner(clientConfig, storage, count)
			if err != nil {
				return err
			}
			go controller.run(ctx)
		}
	}
	if len(peers) > 0 && w.network != nil {
		addresses, ok := binding.Plane.(network.AddressProvider)
		if !ok {
			return errors.New("network provider cannot verify peer Pod addresses")
		}
		w.network.podRange = addresses.PodRange()
		if !w.network.podRange.Addr().Is4() || w.network.podRange.Overlaps(w.network.cidr) {
			return errors.New("invalid peer Pod range")
		}
		w.verified, err = watchPeers(ctx, peers)
		if err != nil {
			return err
		}
	}
	group := &workerGroup{nodes: []*worker{&w}}
	if settings.egressPort != 0 {
		if peer != nil {
			return errors.New("joined workers cannot serve API egress")
		}
		group.egress = &clusterGateway{port: uint16(settings.egressPort), peers: peers}
	}
	defer func() {
		stop()
		stopCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		err := group.close(stopCtx)
		if peer != nil {
			err = session.Finish(err)
		}
		result = errors.Join(result, err)
	}()
	if w.network == nil || !binding.Policy {
		group.unmanaged = policies.NetworkPolicies("")
	}
	for index := 1; index < count; index++ {
		id := nodeID(index)
		local := &worker{binding: binding, id: id, budget: budget, owner: owner, lifetime: ctx, backend: backend, engine: info.RuntimeName, slots: map[string]*podSlot{}, network: w.network, history: w.history}
		if err = local.connectNode(ctx, id.config(api, settings)); err != nil {
			return err
		}
		group.nodes = append(group.nodes, local)
	}
	return group.serve(ctx, settings.probeConcurrency)
}
