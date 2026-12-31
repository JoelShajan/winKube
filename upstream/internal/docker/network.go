package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/bits"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
	relayconfig "github.com/JoelShajan/winKube/internal/relay"
)

const helperKey = "io.winkube.relay"
const protocolKey = "io.winkube.relay-protocol"
const writerKey = "io.winkube.volume-writer"
const protocolVersion = "http2"

// The existing 10.128.0.0/9 profile space must also contain the Service
// block. At most one half can be the Pod pool, excluding broadcast.
const maxPoolSlots = (1 << (32 - 9 - 1)) - 1

type bridge struct {
	tunnel           bridgeTunnel
	nodes            map[string]nodeNamespace
	name, image, dns string
	pool             netip.Prefix
	active           map[string]bool
	// Service jobs can read and update the cache concurrently. Only the
	// reconciliation owner traverses it, outside the parallel phase.
	configMu sync.Mutex
	configs  map[string]publishedConfig
}

// Renew in the background of regular reconciliation. Allow a full two-minute
// worker pass and margin before the helper closes admission to new traffic.
const (
	relayLifetime = 150 * time.Second
	relayRefresh  = 15 * time.Second
)

type publishedConfig struct {
	data []byte
	sent time.Time
	dns  bool
	node bool
}

func (d *dockerRuntime) networkOwner() string {
	if d.sharedOwner != "" {
		return d.sharedOwner
	}
	return d.owner
}
func (d *dockerRuntime) netName() string   { return "winkube-" + d.networkOwner() }
func (d *dockerRuntime) imageName() string { return "winkube-netd-" + d.owner + ":local" }

// Keep the original Service and helper addresses. If the original /25
// cannot hold all reservations, use a sibling block disjoint from their
// entire /23. Leave the broadcast address unavailable to the scheduler.
func layout(cidr string, slots int64) (subnet, gateway, pool, dns string, err error) {
	p, err := netip.ParsePrefix(cidr)
	if err != nil || !p.Addr().Is4() || p != p.Masked() || slots <= 0 {
		return "", "", "", "", errors.New("invalid service CIDR")
	}
	hostBits := bits.Len64(uint64(slots))
	if cidr == "10.96.0.0/12" {
		// Existing labs already have this immutable ServiceCIDR in etcd.
		if hostBits > 32-25 {
			return "", "", "", "", errors.New("legacy Service range cannot grow its Pod pool. Create a new cluster or reduce --max-pods")
		}
		return cidr, "10.111.255.1", "10.111.255.128/25", "10.111.255.2", nil
	}
	if !netip.MustParsePrefix("10.128.0.0/9").Contains(p.Addr()) || p.Bits() != 24 || p.Addr().As4()[2]%2 != 0 {
		return "", "", "", "", errors.New("unsupported service range")
	}
	parent := netip.PrefixFrom(p.Addr(), 23)
	a := p.Addr().As4()
	a[2]++
	a[3] = 1
	gateway = netip.AddrFrom4(a).String()
	a[3] = 2
	dns = netip.AddrFrom4(a).String()
	a[3] = 128
	pool = netip.PrefixFrom(netip.AddrFrom4(a), 25).String()
	if hostBits > 32-25 {
		// Toggle the bit that selects the sibling. This also works when
		// the immutable Service range is in the upper half of the bridge.
		split := max(hostBits, 32-parent.Bits())
		if 32-split-1 < 9 {
			return "", "", "", "", errors.New("requested Pod slots exceed the cluster IPv4 range")
		}
		parent = netip.PrefixFrom(p.Addr(), 32-split-1).Masked()
		sibling := netip.PrefixFrom(p.Addr(), 32-split).Masked().Addr().As4()
		binary.BigEndian.PutUint32(sibling[:], binary.BigEndian.Uint32(sibling[:])^(1<<split))
		pool = netip.PrefixFrom(netip.AddrFrom4(sibling), 32-hostBits).String()
	}
	return parent.String(), gateway, pool, dns, nil
}

// automaticCapacity returns the largest Docker IPAM pool that leaves the
// adjacent profile outside this bridge. Two disjoint Service addresses
// must differ at or before the last bit of the chosen bridge prefix.
func automaticCapacity(cidr string, adjacent netip.Addr) (int64, error) {
	subnet, _, pool, _, err := layout(cidr, 1)
	if err != nil {
		return 0, err
	}
	base := netip.MustParsePrefix(subnet)
	if adjacent.IsValid() && (!adjacent.Is4() || base.Contains(adjacent)) {
		return 0, fmt.Errorf("network %s conflicts with Service address %s", subnet, adjacent)
	}
	if cidr == "10.96.0.0/12" {
		return usableAddresses(netip.MustParsePrefix(pool)), nil
	}
	if !adjacent.IsValid() {
		return maxPoolSlots, nil
	}
	left, right := base.Addr().As4(), adjacent.As4()
	diff := binary.BigEndian.Uint32(left[:]) ^ binary.BigEndian.Uint32(right[:])
	prefix := bits.LeadingZeros32(diff) + 1
	if prefix == base.Bits() {
		// Only the original pool beside the helpers fits.
		return usableAddresses(netip.MustParsePrefix(pool)), nil
	}
	// The Service range and Pod pool must occupy opposite halves.
	return min(maxPoolSlots, int64(1)<<(32-prefix-1)-1), nil
}

func usableAddresses(pool netip.Prefix) int64 {
	return int64(1)<<(32-pool.Bits()) - 1
}

// PodRange returns the verified IPAM range after OpenNetwork succeeds.
func (b *bridgeProvider) PodRange() netip.Prefix { return b.engine.bridge.pool }

func pack(name string, body []byte, mode int64) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body))}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(body); err != nil {
		return nil, err
	}
	return &buf, tw.Close()
}

// Import the shipped static Linux binary. The network helper image does
// not use a registry, an external base image or a host bind mount.
func (d *dockerRuntime) loadHelper(ctx context.Context) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "winkube-netd"))
	if err != nil {
		return "", err
	}
	payload, err := pack("netd", b, 0555)
	if err != nil {
		return "", err
	}
	var existing struct {
		ID     string
		Config struct{ Labels map[string]string }
	}
	err = d.call(ctx, "GET", "/images/"+d.imageName()+"/json", nil, &existing)
	if err == nil {
		if existing.Config.Labels[ownerKey] != d.owner {
			return "", errors.New("network image name is already in use")
		}
		if existing.Config.Labels[protocolKey] != protocolVersion || existing.Config.Labels[writerKey] != "atomic" {
			return "", errors.New("incompatible network helper image. Run winkube down before restarting this lab")
		}
		return existing.ID, nil
	}
	if !errors.Is(err, errMissing) {
		return "", err
	}
	q := url.Values{"fromSrc": {"-"}, "repo": {strings.TrimSuffix(d.imageName(), ":local")}, "tag": {"local"}, "platform": {"linux/amd64"}, "changes": {"LABEL " + ownerKey + "=" + d.owner + " " + protocolKey + "=" + protocolVersion + " " + writerKey + "=atomic"}}
	rc, err := d.send(ctx, "POST", "/images/create?"+q.Encode(), payload, map[string]string{"Content-Type": "application/x-tar"})
	if err != nil {
		return "", err
	}
	defer rc.Close()
	dec := json.NewDecoder(rc)
	for {
		var event struct{ Error string }
		if err := dec.Decode(&event); err == io.EOF {
			break
		} else if err != nil {
			return "", err
		}
		if event.Error != "" {
			return "", fmt.Errorf("import network helper: %s", event.Error)
		}
	}
	if err := d.call(ctx, "GET", "/images/"+d.imageName()+"/json", nil, &existing); err != nil {
		return "", err
	}
	if existing.Config.Labels[ownerKey] != d.owner || existing.Config.Labels[protocolKey] != protocolVersion || existing.Config.Labels[writerKey] != "atomic" {
		return "", errors.New("invalid network helper identity")
	}
	return existing.ID, nil
}

type allocation struct{ Subnet, Gateway, IPRange string }

type networkInfo struct {
	Driver     string
	Attachable bool
	ID         string
	Labels     map[string]string
	IPAM       struct{ Config []allocation }
}

// Reusing an operator-created overlay requires the same reserved address
// ranges as a fresh bridge. Otherwise Pod addresses can overlap Services.
func (m networkInfo) validate(subnet, gateway, pool string, remote bool) error {
	switch m.Driver {
	case "bridge":
		if remote {
			return errors.New("remote Docker worker requires an operator-managed attachable overlay")
		}
	case "overlay":
		if !m.Attachable {
			return errors.New("Docker overlay must be attachable")
		}
	default:
		return errors.New("unsupported Docker network driver")
	}
	if len(m.IPAM.Config) != 1 || m.IPAM.Config[0] != (allocation{subnet, gateway, pool}) {
		return errors.New("Docker network subnet, gateway or Pod address pool does not match the lab")
	}
	return nil
}

func (d *dockerRuntime) inspectBridge(ctx context.Context) (networkInfo, error) {
	var info networkInfo
	err := d.call(ctx, "GET", "/networks/"+d.netName(), nil, &info)
	if err == nil && info.Labels[ownerKey] != d.networkOwner() {
		return info, errors.New("unexpected bridge owner")
	}
	return info, err
}

// OpenNetwork prepares the lab bridge and returns the DNS resolver address.
func (b *bridgeProvider) OpenNetwork(ctx context.Context, cidr string) (string, error) {
	d := b.engine
	if err := d.clearFilterHelpers(ctx); err != nil {
		return "", err
	}
	slots := d.options.LocalSlots + d.options.PeerSlots + d.options.nodeSlots - int64(len(d.options.fixedIPs))
	subnet, gateway, pool, dns, err := layout(cidr, slots)
	if err != nil {
		return "", err
	}
	m, err := d.inspectBridge(ctx)
	if d.sharedOwner != "" {
		if err != nil {
			return "", errors.New("approved lab network unavailable on this worker")
		}
		// A joined process sees only its own reservation. Validate the
		// coordinator's full layout rather than trusting arbitrary IPAM.
		if len(m.IPAM.Config) != 1 {
			return "", errors.New("expected one Pod allocation pool")
		}
		assigned, parseErr := netip.ParsePrefix(m.IPAM.Config[0].IPRange)
		if parseErr != nil || !assigned.Addr().Is4() || assigned != assigned.Masked() {
			return "", errors.New("invalid shared Pod range")
		}
		usable := usableAddresses(assigned)
		if usable < slots {
			return "", errors.New("shared network has insufficient Pod addresses")
		}
		subnet, gateway, pool, dns, err = layout(cidr, usable)
		if err != nil {
			return "", err
		}
	}
	if errors.Is(err, errMissing) {
		request := map[string]any{"Name": d.netName(), "Driver": "bridge", "Labels": map[string]string{ownerKey: d.owner},
			"IPAM": map[string]any{"Driver": "default", "Config": []any{map[string]string{"Subnet": subnet, "Gateway": gateway, "IPRange": pool}}}}
		if err := d.call(ctx, "POST", "/networks/create", request, nil); err != nil {
			return "", fmt.Errorf("create private bridge %s (check subnet conflicts): %w", subnet, err)
		}
	} else if err != nil {
		return "", err
	} else if err := m.validate(subnet, gateway, pool, d.sharedOwner != "" && !d.sameHost); err != nil {
		return "", err
	}
	image, err := d.loadHelper(ctx)
	if err != nil {
		return "", err
	}
	d.bridge = &bridge{name: d.netName(), image: image, dns: dns, pool: netip.MustParsePrefix(pool), configs: map[string]publishedConfig{}}
	return dns, nil
}

type helper struct {
	ID, State string
	Labels    map[string]string
}

func (d *dockerRuntime) helpers(ctx context.Context) (map[string]helper, error) {
	var rows []helper
	if err := d.call(ctx, "GET", "/containers/json?all=1&filters="+d.filter(), nil, &rows); err != nil {
		return nil, err
	}
	result := map[string]helper{}
	for _, row := range rows {
		if ip := row.Labels[helperKey]; row.Labels[ownerKey] == d.owner && ip != "" && row.Labels[podKey] == "" {
			result[ip] = row
		}
	}
	return result, nil
}
func (d *dockerRuntime) removeHelper(ctx context.Context, h helper) error {
	err := d.call(ctx, "DELETE", "/containers/"+h.ID+"?force=1&v=1", nil, nil)
	if errors.Is(err, errMissing) {
		return nil
	}
	return err
}

// All local relays use the same engine limits and run without capabilities.
func relayHost(name string, bindings map[string]any) map[string]any {
	return map[string]any{"NetworkMode": name, "PortBindings": bindings, "CapDrop": []string{"ALL"}, "SecurityOpt": []string{"no-new-privileges"}, "PidsLimit": 64, "Memory": 64 << 20, "Sysctls": map[string]string{"net.ipv4.ip_unprivileged_port_start": "0"}}
}

func (d *dockerRuntime) ensureHelper(ctx context.Context, ip string, cfg relayconfig.Config, h helper) error {
	shape := []string{}
	ports, bindings := map[string]any{}, map[string]any{}
	for _, p := range cfg.Listeners {
		key := fmt.Sprintf("%d/%s", p.Port, p.Protocol)
		shape = append(shape, fmt.Sprintf("%s:%d", key, p.NodePort))
		if !cfg.Node && p.NodePort > 0 {
			ports[key] = struct{}{}
			bindings[key] = []any{map[string]string{"HostIp": "127.0.0.1", "HostPort": strconv.Itoa(int(p.NodePort))}}
		}
	}
	b := d.bridge
	signature := protocolVersion + ":" + strings.Join(shape, ",")
	if !cfg.Node && h.ID != "" && (h.State != "running" || h.Labels["io.winkube.ports"] != signature) {
		b.configMu.Lock()
		delete(b.configs, h.ID)
		b.configMu.Unlock()
		if err := d.removeHelper(ctx, h); err != nil {
			return err
		}
		h = helper{}
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	now := time.Now()
	b.configMu.Lock()
	prev, ok := b.configs[h.ID]
	b.configMu.Unlock()
	if ok && bytes.Equal(prev.data, data) && (len(cfg.Listeners) == 0 || now.Sub(prev.sent) < relayRefresh) {
		return nil
	}
	wire := data
	if !cfg.DNS || len(cfg.Listeners) > 0 {
		cfg.RelayDeadline = now.Add(relayLifetime).Unix()
		wire, err = json.Marshal(cfg)
		if err != nil {
			return err
		}
	}
	fresh := h.ID == ""
	if fresh {
		request := map[string]any{"Image": b.image, "Cmd": []string{"/netd"}, "User": "65534:65534", "ExposedPorts": ports,
			"Labels":           map[string]string{ownerKey: d.owner, helperKey: ip, "io.winkube.ports": signature},
			"HostConfig":       relayHost(b.name, bindings),
			"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{b.name: map[string]any{"IPAMConfig": map[string]string{"IPv4Address": ip}}}}}
		if err := d.call(ctx, "POST", "/containers/create?name="+b.name+"-relay-"+ip, request, &h); err != nil {
			return err
		}
	}
	archive, err := pack("routes.json", wire, 0444)
	if err != nil {
		return err
	}
	body, err := d.send(ctx, "PUT", "/containers/"+h.ID+"/archive?path=/", archive, map[string]string{"Content-Type": "application/x-tar"})
	if err != nil {
		return err
	}
	body.Close()
	if fresh {
		if err = d.call(ctx, "POST", "/containers/"+h.ID+"/start", nil, nil); err != nil {
			_ = d.removeHelper(ctx, h)
			return err
		}
	}
	b.configMu.Lock()
	b.configs[h.ID] = publishedConfig{data: data, sent: now, dns: cfg.DNS, node: cfg.Node}
	b.configMu.Unlock()
	return nil
}

// Keep the virtual addresses private. Only the separate NodePort frontend
// gets a loopback host binding. Publishing a VIP on Docker can make it
// routable from other bridge networks.
func frontends(dns string, services map[string][]network.Listener) map[string][]network.Listener {
	out := map[string][]network.Listener{}
	var node []network.Listener
	for ip, ports := range services {
		for _, l := range ports {
			if l.NodePort != 0 {
				local := l.ForNodePort()
				local.Port = l.NodePort
				node = append(node, local)
				l.NodePort = 0
			}
			if l.BySource != nil && l.Protocol == "tcp" {
				// Only the trusted helper originates cluster egress. Use the
				// same eligible backends as other clients outside the Pod set.
				l.BySource = maps.Clone(l.BySource)
				l.BySource[dns] = l.External
			}
			out[ip] = append(out[ip], l)
		}
	}
	if len(node) > 0 {
		sort.Slice(node, func(i, j int) bool {
			if node[i].Port == node[j].Port {
				return node[i].Protocol < node[j].Protocol
			}
			return node[i].Port < node[j].Port
		})
		out[netip.MustParseAddr(dns).Next().String()] = node
	}
	return out
}

// StageServices adds one parallel wave of new relay addresses per pass.
// Always reconcile existing listeners and deletions. After worker recovery,
// adopt the full inventory before staging so live relays survive the restart.
// The worker serializes planning and application for a bridge.
func (b *bridgeProvider) StageServices(services map[string][]network.Listener) {
	active := b.engine.bridge.active
	if active == nil {
		return
	}
	var pending []string
	for ip := range services {
		if !active[ip] {
			pending = append(pending, ip)
		}
	}
	limit := runtime.GOMAXPROCS(0)
	if len(pending) <= limit {
		return
	}
	// Give addresses with ready backends priority over empty Services.
	ready := func(ip string) bool {
		for _, l := range services[ip] {
			if l.APIPort != 0 || len(l.Destinations) > 0 {
				return true
			}
		}
		return false
	}
	sort.Slice(pending, func(i, j int) bool {
		a, b := pending[i], pending[j]
		if ready(a) != ready(b) {
			return ready(a)
		}
		return a < b
	})
	for _, ip := range pending[limit:] {
		delete(services, ip)
	}
}

// ApplyNetwork reconciles the lab's helpers and Pod rules with a complete plan.
func (b *bridgeProvider) ApplyNetwork(ctx context.Context, plan network.Plan) (err error) {
	d := b.engine
	// A partial update can leave the old relay grant in front of a stricter
	// Pod filter. Withdraw all known relays on failure, including when
	// discovery or DNS failed before their individual update was attempted.
	helpers, err := d.helpers(ctx)
	defer func() {
		if err != nil {
			err = errors.Join(err, d.withdrawRelays(helpers))
		}
	}()
	if filterErr := d.syncFilters(ctx, plan); filterErr != nil {
		return errors.Join(err, filterErr)
	}
	if err != nil {
		return err
	}
	dns := d.bridge.dns
	public := frontends(dns, plan.Services)
	resolver := relayconfig.Config{DNS: true, Records: plan.Records}
	for _, ports := range plan.Services {
		for _, l := range ports {
			if l.APIPort != 0 {
				l.Port = int32(l.APIPort)
				l.NodePort = 0
				resolver.Listeners = append(resolver.Listeners, l)
			}
		}
	}
	if err = d.ensureHelper(ctx, dns, resolver, helpers[dns]); err != nil {
		return fmt.Errorf("DNS: %w", err)
	}
	seen := map[string]bool{}
	for _, node := range d.bridge.nodes {
		seen[node.id] = true
	}
	for _, h := range helpers {
		seen[h.ID] = true
	}
	for id := range d.bridge.configs {
		if !seen[id] {
			delete(d.bridge.configs, id)
		}
	}
	obsolete := map[string]helper{}
	for ip, h := range helpers {
		if ip != dns && public[ip] == nil {
			obsolete[ip] = h
		}
	}
	if err := d.removeRelays(ctx, obsolete); err != nil {
		return err
	}
	if err := d.applyRelays(ctx, public, helpers); err != nil {
		return err
	}
	if err := d.updateNodes(ctx, plan.NodeListeners); err != nil {
		return err
	}
	d.bridge.active = make(map[string]bool, len(plan.Services))
	for ip := range plan.Services {
		d.bridge.active[ip] = true
	}
	return nil
}

// Each virtual IP owns a distinct helper. Bound engine calls by the Go
// scheduler budget and join every update before publishing or withdrawing
// a plan. The DNS and policy stages must finish before any relay starts.
func (d *dockerRuntime) applyRelays(ctx context.Context, public map[string][]network.Listener, helpers map[string]helper) error {
	return eachRelay(public, func(ip string, ports []network.Listener) error {
		if err := d.ensureHelper(ctx, ip, relayconfig.Config{Listeners: ports}, helpers[ip]); err != nil {
			return fmt.Errorf("service %s: %w", ip, err)
		}
		return nil
	})
}

func (d *dockerRuntime) removeRelays(ctx context.Context, rows map[string]helper) error {
	return eachRelay(rows, func(_ string, h helper) error {
		if err := d.removeHelper(ctx, h); err != nil {
			return err
		}
		if d.bridge != nil {
			d.bridge.configMu.Lock()
			delete(d.bridge.configs, h.ID)
			d.bridge.configMu.Unlock()
		}
		return nil
	})
}

// Finish the entire phase before a later phase can inspect the cache,
// withdraw grants or remove the bridge. Never hold a lock over engine I/O.
func eachRelay[T any](rows map[string]T, apply func(string, T) error) error {
	if len(rows) == 0 {
		return nil
	}
	slots := make(chan struct{}, min(len(rows), runtime.GOMAXPROCS(0)))
	failures := make(chan error, len(rows))
	var updates sync.WaitGroup
	for key, value := range rows {
		slots <- struct{}{}
		updates.Go(func() {
			defer func() { <-slots }()
			if err := apply(key, value); err != nil {
				failures <- err
			}
		})
	}
	updates.Wait()
	close(failures)
	var errs []error
	for err := range failures {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// withdrawRelays uses a fresh cleanup deadline even if the caller timed out.
// A cached ID identifies a helper created or verified by this same adapter.
// A relay that cannot be reached stops accepting new clients at its deadline.
func (d *dockerRuntime) withdrawRelays(helpers map[string]helper) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ids := make(map[string]helper)
	for ip, h := range helpers {
		if ip != d.bridge.dns {
			ids[h.ID] = h
		}
	}
	for id, cfg := range d.bridge.configs {
		if !cfg.dns && !cfg.node {
			ids[id] = helper{ID: id}
		}
	}
	if err := errors.Join(d.removeRelays(ctx, ids), d.updateNodes(ctx, nil)); err != nil {
		return fmt.Errorf("withdraw service relay: %w", err)
	}
	return nil
}

// CloseNetwork releases the network resources owned by this lab.
func (b *bridgeProvider) CloseNetwork(ctx context.Context) error {
	d := b.engine
	if d.bridge != nil {
		d.bridge.tunnel.close()
	}
	if err := d.clearFilterHelpers(ctx); err != nil {
		return err
	}
	rows, err := d.helpers(ctx)
	if err != nil {
		return err
	}
	if err := d.removeRelays(ctx, rows); err != nil {
		return err
	}
	if d.sharedOwner == "" {
		if err := d.removeNodes(ctx); err != nil {
			return err
		}
	}
	if m, err := d.inspectBridge(ctx); err == nil {
		if d.sharedOwner == "" && m.Driver == "bridge" {
			if err = d.call(ctx, "DELETE", "/networks/"+m.ID, nil, nil); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, errMissing) {
		return err
	}
	var image struct {
		Config struct{ Labels map[string]string }
	}
	err = d.call(ctx, "GET", "/images/"+d.imageName()+"/json", nil, &image)
	if errors.Is(err, errMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if image.Config.Labels[ownerKey] != d.owner {
		return errors.New("unexpected network image owner")
	}
	return d.call(ctx, "DELETE", "/images/"+d.imageName(), nil, nil)
}
