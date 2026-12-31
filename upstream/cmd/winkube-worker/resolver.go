package main

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
	"github.com/JoelShajan/winKube/internal/projection"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func validateResolver(p *v1.Pod, f contract.Features) error {
	spec := &p.Spec
	if len(spec.HostAliases) > 0 && !f.HostAliases {
		return capability(false, "host aliases")
	}
	for _, alias := range spec.HostAliases {
		if _, err := netip.ParseAddr(alias.IP); err != nil {
			return errors.New("invalid host alias address")
		}
		for _, name := range alias.Hostnames {
			if !resolverToken(name) {
				return errors.New("invalid host alias")
			}
		}
	}
	if spec.DNSPolicy == v1.DNSNone && (spec.DNSConfig == nil || len(spec.DNSConfig.Nameservers) == 0) {
		return errors.New("dnsPolicy None requires nameservers")
	}
	if custom := spec.DNSConfig; custom != nil {
		if !f.CustomDNS {
			return capability(false, "custom DNS")
		}
		for _, ip := range custom.Nameservers {
			if _, err := netip.ParseAddr(ip); err != nil {
				return errors.New("invalid DNS server")
			}
		}
		for _, name := range custom.Searches {
			if !resolverToken(name) {
				return errors.New("invalid DNS search domain")
			}
		}
		for _, o := range custom.Options {
			if !resolverToken(o.Name) || strings.Contains(o.Name, ":") || o.Value != nil && !resolverToken(*o.Value) {
				return errors.New("invalid DNS option")
			}
		}
	}
	return nil
}

func resolverToken(s string) bool { return s != "" && !strings.ContainsAny(s, " \r\n\t\x00#;") }

func podDNS(p *v1.Pod, dns string) *cri.DNSConfig {
	cfg := &cri.DNSConfig{}
	policy := p.Spec.DNSPolicy
	if dns != "" && policy != v1.DNSNone && policy != v1.DNSDefault && (!p.Spec.HostNetwork || policy == v1.DNSClusterFirstWithHostNet) {
		cfg.Servers = []string{dns}
		cfg.Searches = []string{p.Namespace + ".svc." + network.Domain, "svc." + network.Domain, network.Domain}
		cfg.Options = []string{"ndots:5"}
	}
	if custom := p.Spec.DNSConfig; custom != nil {
		for _, ip := range custom.Nameservers {
			if !slices.Contains(cfg.Servers, ip) {
				cfg.Servers = append(cfg.Servers, ip)
			}
		}
		for _, name := range custom.Searches {
			if !slices.Contains(cfg.Searches, name) {
				cfg.Searches = append(cfg.Searches, name)
			}
		}
		for _, option := range custom.Options {
			raw := option.Name
			if option.Value != nil {
				raw += ":" + *option.Value
			}
			i := slices.IndexFunc(cfg.Options, func(s string) bool { k, _, _ := strings.Cut(s, ":"); return k == option.Name })
			if i < 0 {
				cfg.Options = append(cfg.Options, raw)
			} else {
				cfg.Options[i] = raw
			}
		}
	}
	if len(cfg.Servers)+len(cfg.Searches)+len(cfg.Options) == 0 {
		return nil
	}
	return cfg
}

func managedHosts(p *v1.Pod, c v1.Container, f contract.Features) bool {
	if slices.ContainsFunc(c.VolumeMounts, func(m v1.VolumeMount) bool { return m.MountPath == "/etc/hosts" }) {
		return false
	}
	return f.ManagedHosts || len(p.Spec.HostAliases) > 0
}

func networkVolumeName(p *v1.Pod, base string) string {
	name := base
	for index := range p.Spec.Volumes {
		if !slices.ContainsFunc(p.Spec.Volumes, func(v v1.Volume) bool { return v.Name == name }) {
			break
		}
		name = base + "-" + strconv.Itoa(index)
	}
	return name
}

// Providers with an embedded resolver need an explicit file for custom
// nameservers. Use the same private read-only subpaths as file projections.
func addNetworkFiles(p *v1.Pod, c *v1.Container, plan *plan, sb *cri.PodSandboxConfig, ip string, f contract.Features) error {
	writeDNS := f.ResolverFiles && (p.Spec.DNSConfig != nil || p.Spec.HostNetwork && p.Spec.DNSPolicy == v1.DNSClusterFirstWithHostNet) && len(sb.GetDnsConfig().GetServers()) != 0
	writeHosts := managedHosts(p, *c, f)
	if !writeHosts && !writeDNS {
		return nil
	}
	name := networkVolumeName(p, "winkube-network")
	c.VolumeMounts = slices.Clone(c.VolumeMounts)
	volume := contract.Volume{Name: name, Container: c.Name, ReadOnly: true, SubPaths: map[string]string{}, FSGroup: groupFor(p)}
	add := func(file, data string) error {
		target := "/etc/" + file
		if slices.ContainsFunc(c.VolumeMounts, func(m v1.VolumeMount) bool { return m.MountPath == target }) || c.TerminationMessagePath == target {
			return errors.New("network file conflicts with an existing mount")
		}
		volume.Files = append(volume.Files, contract.File{Path: file, Mode: 0644, Data: []byte(data)})
		volume.SubPaths[target] = file
		c.VolumeMounts = append(c.VolumeMounts, v1.VolumeMount{Name: name, MountPath: target, ReadOnly: true})
		return nil
	}
	// A host-network Pod inherits the node file. HostAliases require a
	// private copy so per-Pod additions cannot change another Pod's view.
	if writeHosts && p.Spec.HostNetwork && f.HostPath && len(p.Spec.HostAliases) == 0 {
		if c.TerminationMessagePath == "/etc/hosts" {
			return errors.New("node hosts file conflicts with termination file")
		}
		hostName := networkVolumeName(p, "winkube-hosts")
		plan.volumes[hostName] = contract.Volume{Name: hostName, Container: c.Name, ReadOnly: true,
			NodePath:    &projection.NodePath{Node: p.Spec.NodeName, Path: "/etc/hosts", Type: "File"},
			NodeTargets: map[string]bool{"/etc/hosts": true}}
		c.VolumeMounts = append(c.VolumeMounts, v1.VolumeMount{Name: hostName, MountPath: "/etc/hosts", ReadOnly: true})
		writeHosts = false
	}
	if writeHosts {
		if ip == "" {
			return errors.New("missing address for hosts file")
		}
		var out strings.Builder
		// Match the pinned kubelet's managedHostsFileContent format.
		if p.Spec.HostNetwork {
			out.WriteString("# Kubernetes-managed hosts file (host network).\n")
		} else {
			out.WriteString("# Kubernetes-managed hosts file.\n")
		}
		out.WriteString("127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\nfe00::0\tip6-localnet\nfe00::0\tip6-mcastprefix\nfe00::1\tip6-allnodes\nfe00::2\tip6-allrouters\n")
		if p.Spec.HostNetwork {
			fmt.Fprintf(&out, "%s\t%s\n", ip, p.Spec.NodeName)
		} else {
			fmt.Fprintf(&out, "%s\t", ip)
			if domain := sb.Annotations[contract.PodDomain]; domain != "" {
				fmt.Fprintf(&out, "%s.%s\t", sb.Hostname, domain)
			}
			fmt.Fprintln(&out, sb.Hostname)
		}
		if len(p.Spec.HostAliases) > 0 {
			out.WriteString("\n# Entries added by HostAliases.\n")
		}
		for _, alias := range p.Spec.HostAliases {
			fmt.Fprintf(&out, "%s\t%s\n", alias.IP, strings.Join(alias.Hostnames, "\t"))
		}
		if err := add("hosts", out.String()); err != nil {
			return err
		}
	}
	if cfg := sb.DnsConfig; writeDNS {
		var out strings.Builder
		for _, server := range cfg.Servers {
			fmt.Fprintln(&out, "nameserver", server)
		}
		if len(cfg.Searches) > 0 {
			fmt.Fprintln(&out, "search", strings.Join(cfg.Searches, " "))
		}
		if len(cfg.Options) > 0 {
			fmt.Fprintln(&out, "options", strings.Join(cfg.Options, " "))
		}
		if err := add("resolv.conf", out.String()); err != nil {
			return err
		}
	}
	if len(volume.Files) > 0 {
		plan.volumes[name] = volume
	}
	return nil
}
