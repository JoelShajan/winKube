// Package docker implements the worker's CRI subset over a local Docker
// engine. The adapter owns all Docker API calls and scopes workload objects
// to a lab using the identity derived from its certificate authority.
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
	"github.com/JoelShajan/winKube/internal/runtimepipe"
	"k8s.io/apimachinery/pkg/util/version"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/utils/keymutex"
)

const (
	ownerKey   = "io.winkube.cluster"
	podKey     = "io.winkube.pod"
	restartKey = "io.winkube.attempt"
)

// Options carries the local scheduling reservation and the extra addresses
// reserved for approved peers on the same network.
type Options struct {
	PIDLimit              int
	LocalSlots, PeerSlots int64
	fixedIPs              []string
	nodeSlots             int64
	LogMiB, LogFiles      int
}

type dockerRuntime struct {
	runtimeDefault atomic.Bool
	sysctls        atomic.Pointer[[]string]
	imageVolumes   atomic.Bool
	sharedOwner    string
	sameHost       bool
	guards         guardState
	options        Options
	bridge         *bridge
	cri.UnimplementedRuntimeServiceServer
	cri.UnimplementedImageServiceServer
	// A transient helper must not recreate a volume between ownership
	// verification and attachment. Removal waits for active readers.
	volumeGate sync.RWMutex
	holderMu   sync.Mutex
	published  map[string]projectedState
	subPaths   map[mountKey]map[string]string
	nodeMounts map[mountKey]map[string]nodeGrant
	mu         sync.Mutex
	// Inventory and removal require a complete snapshot. Automatic IP
	// allocation can run concurrently on independent sandbox keys.
	pauseGate    sync.RWMutex
	pauseKeys    keymutex.KeyMutex
	pauseMu      sync.Mutex
	pauses       map[string]string
	fixedHolders map[string]string // IP to verified namespace holder ID, protected by pauseMu
	mounts       map[mountKey]bool
	sandboxes    map[string]*cri.PodSandboxConfig
	// Only container IDs discovered through the ownership filter or
	// returned by a successful CreateContainer can be addressed.
	owned       map[string]string
	messages    map[string]string
	execs       map[execKey]*execSlot
	projections map[string][]mountKey
	dial        func(context.Context, string, string) (net.Conn, error)

	client *http.Client
	owner  string
}

// Session owns one engine connection shared by the CRI and bridge adapters.
// Stop the network before closing the CRI clients.
type Session struct {
	*contract.Provider
	Network network.Binding
}

// bridgeProvider exposes network operations without adding network methods
// to the runtime extension contract.
type bridgeProvider struct{ engine *dockerRuntime }

// New creates a lab-scoped provider for the selected Docker context.
// Only a local named pipe can serve ports on this Windows host. Never
// fall back to a network endpoint. The caller must close the provider.
func New(ctx context.Context, owner string, options Options) (*Session, error) {
	endpoint, err := Endpoint(ctx)
	if err != nil {
		return nil, err
	}
	return NewJoined(endpoint, owner, "", options, false)
}

// Endpoint resolves the selected local engine once. A joined worker saves
// this endpoint so a later change of context cannot redirect cleanup.
func Endpoint(ctx context.Context) (string, error) {
	endpoint := os.Getenv("DOCKER_HOST")
	if endpoint == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		out, err := exec.CommandContext(ctx, "docker.exe", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
		if err != nil {
			return "", fmt.Errorf("read Docker context: %w", err)
		}
		endpoint = strings.TrimSpace(string(out))
	}
	return endpoint, nil
}

// NewJoined separates workload ownership from network membership. Only
// the coordinating host can manage the shared DNS and Service frontends.
func NewJoined(endpoint, owner, shared string, options Options, sameHost bool) (*Session, error) {
	if options.LocalSlots <= 0 || options.PeerSlots < 0 || options.LocalSlots > maxPoolSlots || options.PeerSlots > maxPoolSlots-options.LocalSlots {
		return nil, errors.New("requested Pod slots exceed the available IPv4 pool")
	}
	pipe, err := runtimepipe.Path(endpoint)
	if err != nil {
		return nil, errors.New("select a local Docker named-pipe context")
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return runtimepipe.Dial(ctx, pipe)
		},
		ResponseHeaderTimeout: 2 * time.Minute,
	}
	if options.LogMiB < 1 || options.LogMiB > 256 || options.LogFiles < 1 {
		return nil, errors.New("log size out of range")
	}
	d := &dockerRuntime{pauseKeys: keymutex.NewHashed(runtime.GOMAXPROCS(0)), sharedOwner: shared, sameHost: sameHost, options: options, pauses: map[string]string{}, mounts: map[mountKey]bool{}, dial: transport.DialContext, owned: map[string]string{}, messages: map[string]string{}, sandboxes: map[string]*cri.PodSandboxConfig{}, client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, owner: owner}
	runtime, err := contract.Local(d, d, d)
	if err != nil {
		return nil, err
	}
	closeRuntime := runtime.Close
	runtime.Close = func() { closeRuntime(); transport.CloseIdleConnections() }
	plane := &bridgeProvider{engine: d}
	binding := network.Binding{Name: "docker", Plane: plane, Policy: shared == ""}
	if shared == "" {
		binding.Connections = plane
		binding.Cluster = plane
	}
	return &Session{Provider: runtime, Network: binding}, nil
}

var errMissing = errors.New("Docker object missing")

func (d *dockerRuntime) request(ctx context.Context, method, path string, body any) (io.ReadCloser, error) {
	return d.send(ctx, method, path, body, nil)
}
func (d *dockerRuntime) send(ctx context.Context, method, path string, body any, headers map[string]string) (io.ReadCloser, error) {
	return d.sendVersion(ctx, "v1.47", method, path, body, headers)
}

func (d *dockerRuntime) sendVersion(ctx context.Context, api, method, path string, body any, headers map[string]string) (io.ReadCloser, error) {
	var reader io.Reader
	if input, ok := body.(io.Reader); ok {
		reader = input
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker/"+api+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		// Docker returns 304 when the container has already stopped.
		if resp.StatusCode == http.StatusNotModified && method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/stop") {
			return http.NoBody, nil
		}
		if resp.StatusCode == 404 {
			return nil, errMissing
		}

		return nil, fmt.Errorf("Docker %s", resp.Status)
	}
	return resp.Body, nil
}

func (d *dockerRuntime) call(ctx context.Context, method, path string, body, result any) error {
	rc, err := d.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer rc.Close()
	if result == nil {
		_, err = io.Copy(io.Discard, rc)
		return err
	}
	return json.NewDecoder(rc).Decode(result)
}

// Check verifies that the configured daemon runs Linux containers.
func (d *dockerRuntime) Check(ctx context.Context) error {
	var info struct{ Os, ApiVersion, KernelVersion string }
	if err := d.call(ctx, "GET", "/version", nil, &info); err != nil {
		return err
	}
	names := contract.SafeSysctls(info.KernelVersion)
	d.sysctls.Store(&names)
	// Docker Engine API history, v1.48: POST /containers/create accepts image mounts.
	api, err := version.ParseGeneric(info.ApiVersion)
	d.imageVolumes.Store(err == nil && api.AtLeast(version.MustParseGeneric("1.48")))
	if info.Os != "linux" {
		return errors.New("switch Docker to Linux containers")
	}
	return nil
}

// Capabilities reports the operations implemented by this adapter.
func (d *dockerRuntime) Capabilities() contract.Features {
	f := Features()
	if names := d.sysctls.Load(); names != nil {
		f.Sysctls = append([]string(nil), (*names)...)
	}
	f.RuntimeDefaultSeccomp = d.runtimeDefault.Load()
	f.ImageVolume = d.imageVolumes.Load()
	if d.sharedOwner != "" {
		f.HostPath = false
		f.HostPort = false
		f.NodeNetwork = false
		f.PersistentVolumes = false
		f.MultiNode = false
		f.ResourceMetrics = false
	}
	return f
}

// CombinedFeatures describes the local Docker runtime and bridge pair
// without connecting to the engine or creating any network resources.
func CombinedFeatures() contract.Features {
	f := Features()
	f.ClusterEgress = true
	f.TCP, f.Services, f.DNS, f.NetworkPolicy = true, true, true, true
	return f
}

// Features describes the runtime, independent of daemon availability.
func Features() contract.Features {
	return contract.Features{Sysctls: contract.SafeSysctls(""), ManagedHosts: true, HostPath: true, HostPort: true, NodeNetwork: true, ResolverFiles: true, CustomDNS: true, HostAliases: true, PodDomain: true, IdentityFiles: true, ImageVolume: true, LiveFiles: true, SubPath: true, FileGroup: true, MemoryEmptyDir: true, TerminationFile: true, RuntimeDefaultSeccomp: true, InteractiveExec: true, ResourceMetrics: true, MultiNode: true, NodeCapacity: true, ContainerTTY: true, ContainerResize: true, MultiContainer: true, InitContainers: true, PersistentVolumes: true, PodNetwork: true, Exec: true, Files: true, Volume: true, Resources: true, RegistryAuth: true, SecurityContext: true}
}

// Version reports the adapter's CRI contract and Docker API version.
func (d *dockerRuntime) Version(context.Context, *cri.VersionRequest) (*cri.VersionResponse, error) {
	return &cri.VersionResponse{Version: "0.1.0", RuntimeName: "docker", RuntimeVersion: "1.47", RuntimeApiVersion: "v1"}, nil
}

// Status reports readiness after a successful Linux engine check.
func (d *dockerRuntime) Status(ctx context.Context, _ *cri.StatusRequest) (*cri.StatusResponse, error) {
	if err := d.Check(ctx); err != nil {
		return nil, err
	}
	return &cri.StatusResponse{Status: &cri.RuntimeStatus{Conditions: []*cri.RuntimeCondition{{Type: "RuntimeReady", Status: true}, {Type: "NetworkReady", Status: true}}}}, nil
}
func (d *dockerRuntime) authorize(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.owned[id] == "" {
		return errors.New("unknown container")
	}
	return nil
}
