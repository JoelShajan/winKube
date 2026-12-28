package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/JoelShajan/winKube/internal/network"
)

const helperKey = "io.winkube.relay"

type bridge struct {
	name, image, dns string
	configs          map[string][]byte
}

func (d *dockerRuntime) networkOwner() string {
	if d.sharedOwner != "" {
		return d.sharedOwner
	}
	return d.owner
}
func (d *dockerRuntime) netName() string   { return "winkube-" + d.networkOwner() }
func (d *dockerRuntime) imageName() string { return "winkube-netd-" + d.owner + ":local" }

// Allocate Pods from a disjoint /25 in the upper half of the bridge.
// Static service addresses remain in the lower /24 on new clusters.
func layout(cidr string) (subnet, gateway, pool, dns string, err error) {
	p, err := netip.ParsePrefix(cidr)
	if err != nil || !p.Addr().Is4() || p != p.Masked() {
		return "", "", "", "", errors.New("invalid service CIDR")
	}
	if cidr == "10.96.0.0/12" {
		// Existing labs already have this immutable ServiceCIDR in etcd.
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
	return parent.String(), gateway, pool, dns, nil
}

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
		return existing.ID, nil
	}
	if !errors.Is(err, errMissing) {
		return "", err
	}
	q := url.Values{"fromSrc": {"-"}, "repo": {strings.TrimSuffix(d.imageName(), ":local")}, "tag": {"local"}, "platform": {"linux/amd64"}, "changes": {"LABEL " + ownerKey + "=" + d.owner}}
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
	if existing.Config.Labels[ownerKey] != d.owner {
		return "", errors.New("invalid network image owner")
	}
	return existing.ID, nil
}

type networkInfo struct {
	Driver     string
	Attachable bool
	ID         string
	Labels     map[string]string
	IPAM       struct{ Config []struct{ Subnet string } }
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
func (d *dockerRuntime) OpenNetwork(ctx context.Context, cidr string) (string, error) {
	if err := d.clearFilterHelpers(ctx); err != nil {
		return "", err
	}
	subnet, gateway, pool, dns, err := layout(cidr)
	if err != nil {
		return "", err
	}
	m, err := d.inspectBridge(ctx)
	if d.sharedOwner != "" {
		if err != nil {
			return "", errors.New("approved lab network unavailable on this worker")
		}
		if !d.sameHost && (m.Driver != "overlay" || !m.Attachable) {
			return "", errors.New("remote Docker worker requires an operator-managed attachable overlay")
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
	} else if len(m.IPAM.Config) != 1 || m.IPAM.Config[0].Subnet != subnet {
		return "", errors.New("unexpected bridge range")
	}
	image, err := d.loadHelper(ctx)
	if err != nil {
		return "", err
	}
	d.bridge = &bridge{name: d.netName(), image: image, dns: dns, configs: map[string][]byte{}}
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

func (d *dockerRuntime) ensureHelper(ctx context.Context, ip string, cfg network.Config, h helper) error {
	shape := []string{}
	ports, bindings := map[string]any{}, map[string]any{}
	for _, p := range cfg.Listeners {
		key := fmt.Sprintf("%d/%s", p.Port, p.Protocol)
		shape = append(shape, fmt.Sprintf("%s:%d", key, p.NodePort))
		if p.NodePort > 0 {
			ports[key] = struct{}{}
			bindings[key] = []any{map[string]string{"HostIp": "127.0.0.1", "HostPort": strconv.Itoa(int(p.NodePort))}}
		}
	}
	b := d.bridge
	signature := strings.Join(shape, ",")
	if h.ID != "" && (h.State != "running" || h.Labels["io.winkube.ports"] != signature) {
		delete(b.configs, h.ID)
		if err := d.removeHelper(ctx, h); err != nil {
			return err
		}
		h = helper{}
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if h.ID != "" && bytes.Equal(b.configs[h.ID], data) {
		return nil
	}
	fresh := h.ID == ""
	if fresh {
		request := map[string]any{"Image": b.image, "Cmd": []string{"/netd"}, "User": "65534:65534", "ExposedPorts": ports,
			"Labels": map[string]string{ownerKey: d.owner, helperKey: ip, "io.winkube.ports": signature},
			"HostConfig": map[string]any{"NetworkMode": b.name, "PortBindings": bindings, "CapDrop": []string{"ALL"}, "SecurityOpt": []string{"no-new-privileges"}, "PidsLimit": 64, "Memory": 64 << 20,
				"Sysctls": map[string]string{"net.ipv4.ip_unprivileged_port_start": "0"}},
			"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{b.name: map[string]any{"IPAMConfig": map[string]string{"IPv4Address": ip}}}}}
		if err := d.call(ctx, "POST", "/containers/create?name="+b.name+"-relay-"+ip, request, &h); err != nil {
			return err
		}
	}
	archive, err := pack("routes.json", data, 0444)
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
	b.configs[h.ID] = data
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
				local := l
				local.Port = l.NodePort
				node = append(node, local)
				l.NodePort = 0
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

// ApplyNetwork reconciles the lab's helpers and Pod rules with a complete plan.
func (d *dockerRuntime) ApplyNetwork(ctx context.Context, plan network.Plan) error {
	if err := d.syncFilters(ctx, plan); err != nil {
		return err
	}
	helpers, err := d.helpers(ctx)
	if err != nil {
		return err
	}
	dns := d.bridge.dns
	public := frontends(dns, plan.Services)
	if err = d.ensureHelper(ctx, dns, network.Config{DNS: true, Records: plan.Records}, helpers[dns]); err != nil {
		return fmt.Errorf("DNS: %w", err)
	}
	seen := map[string]bool{}
	for _, h := range helpers {
		seen[h.ID] = true
	}
	for id := range d.bridge.configs {
		if !seen[id] {
			delete(d.bridge.configs, id)
		}
	}
	for ip, h := range helpers {
		if ip != dns && public[ip] == nil {
			if err := d.removeHelper(ctx, h); err != nil {
				return err
			}
			delete(d.bridge.configs, h.ID)
		}
	}
	var failures []error
	for ip, ports := range public {
		if err := d.ensureHelper(ctx, ip, network.Config{Listeners: ports}, helpers[ip]); err != nil {
			// Do not keep an old, potentially more permissive listener on failure.
			if previous := helpers[ip]; previous.ID != "" && len(plan.Policies) > 0 {
				failures = append(failures, d.removeHelper(ctx, previous))
			}
			failures = append(failures, fmt.Errorf("service %s: %w", ip, err))
		}
	}
	return errors.Join(failures...)
}

// CloseNetwork releases the network resources owned by this lab.
func (d *dockerRuntime) CloseNetwork(ctx context.Context) error {
	if err := d.clearFilterHelpers(ctx); err != nil {
		return err
	}
	rows, err := d.helpers(ctx)
	if err != nil {
		return err
	}
	for _, h := range rows {
		if err := d.removeHelper(ctx, h); err != nil {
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
