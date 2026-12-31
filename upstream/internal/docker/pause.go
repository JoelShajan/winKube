package docker

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"

	"github.com/JoelShajan/winKube/internal/contract"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const pauseKey = "io.winkube.sandbox"

func (d *dockerRuntime) pauseName(uid string) string { return "winkube-pause-" + d.owner + "-" + uid }

func (d *dockerRuntime) networkSettings(sandbox *cri.PodSandboxConfig, host map[string]any) {
	host["NetworkMode"] = d.bridge.name
	if dns := sandbox.DnsConfig; dns != nil {
		host["Dns"] = dns.Servers
		host["DnsSearch"] = dns.Searches
		host["DnsOptions"] = dns.Options
	}
}

// A fixed address is reserved only after Docker starts its holder. Keep
// these allocations exclusive. Docker assigns automatic IPs atomically.
// Acquire the keyed lock first so queued requests do not delay inventory.
func (d *dockerRuntime) ensurePause(ctx context.Context, uid string, cfg *cri.PodSandboxConfig, required bool) error {
	if d.pauseKeys == nil || len(d.options.fixedIPs) != 0 {
		d.pauseGate.Lock()
		defer d.pauseGate.Unlock()
	} else {
		d.pauseKeys.LockKey(uid)
		defer d.pauseKeys.UnlockKey(uid)
		d.pauseGate.RLock()
		defer d.pauseGate.RUnlock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.bridge == nil {
		return errors.New("Pod network not initialized")
	}
	if d.pauseID(uid) != "" {
		return nil
	}
	ip := d.freeAddress()
	if ip == "" && !required {
		return nil
	}
	ports, err := exposedPorts(cfg, imageInfo{})
	if err != nil {
		return err
	}
	host := map[string]any{"IpcMode": "shareable", "SecurityOpt": []string{"no-new-privileges"}, "CapDrop": []string{"ALL"}, "ReadonlyRootfs": true, "PidsLimit": 32}
	if values := cfg.GetLinux().GetSysctls(); len(values) > 0 {
		if err := contract.CheckSysctls(values, d.Capabilities().Sysctls, cfg.Annotations[contract.NodeNetwork] == "true"); err != nil {
			return err
		}
		host["Sysctls"] = values
	}
	d.networkSettings(cfg, host)
	bindings := map[string]any{}
	for _, mapping := range cfg.PortMappings {
		if mapping.HostPort == 0 {
			continue
		}
		if mapping.HostIp != "" && mapping.HostIp != "0.0.0.0" && mapping.HostIp != "127.0.0.1" {
			if mapping.HostIp != d.bridge.nodes[cfg.Labels[contract.Node]].ip {
				return errors.New("host IP does not match this node")
			}
			continue
		}
		protocol := "tcp"
		if mapping.Protocol == cri.Protocol_UDP {
			protocol = "udp"
		} else if mapping.Protocol != cri.Protocol_TCP {
			return errors.New("unsupported host protocol")
		}
		key := fmt.Sprintf("%d/%s", mapping.ContainerPort, protocol)
		ports[key] = struct{}{}
		entries, _ := bindings[key].([]any)
		bindings[key] = append(entries, map[string]string{"HostIp": cfg.Annotations[contract.NodeLoopback], "HostPort": strconv.Itoa(int(mapping.HostPort))})
	}
	if len(bindings) > 0 {
		host["PortBindings"] = bindings
	}
	body := map[string]any{"Image": d.bridge.image, "Cmd": []string{"/netd", "pause"}, "User": "65534:65534",
		"Labels": map[string]string{ownerKey: d.owner, pauseKey: uid, contract.Node: cfg.Labels[contract.Node]}, "Hostname": cfg.Hostname, "Domainname": cfg.Annotations[contract.PodDomain], "ExposedPorts": ports, "HostConfig": host}
	if cfg.Annotations[contract.NodeNetwork] == "true" {
		if _, ok := d.bridge.nodes[cfg.Labels[contract.Node]]; !ok {
			return errors.New("missing logical node")
		}
		// Only hold IPC for this Pod. Its network belongs to the node.
		ip = ""
		host["NetworkMode"] = "none"
		body["Labels"].(map[string]string)[contract.NodeNetwork] = "true"
	}
	if ip != "" {
		body["Labels"].(map[string]string)[fixedAddressKey] = ip
		body["NetworkingConfig"] = map[string]any{"EndpointsConfig": map[string]any{d.netName(): map[string]any{"IPAMConfig": map[string]string{"IPv4Address": ip}}}}
	}
	var created struct{ ID string }
	if err := d.call(ctx, "POST", "/containers/create?name="+url.QueryEscape(d.pauseName(uid)), body, &created); err != nil {
		return err
	}
	if len(created.ID) != 64 {
		return errors.New("missing sandbox ID")
	}
	if err := d.call(ctx, "POST", "/containers/"+created.ID+"/start", nil, nil); err != nil {
		_ = d.removeHelper(ctx, helper{ID: created.ID})
		return err
	}
	d.pauseMu.Lock()
	defer d.pauseMu.Unlock()
	if ip != "" {
		if d.fixedHolders == nil {
			d.fixedHolders = map[string]string{}
		}
		d.fixedHolders[ip] = created.ID
	}
	d.pauses[uid] = created.ID
	return nil
}

func (d *dockerRuntime) pauseID(uid string) string {
	d.pauseMu.Lock()
	defer d.pauseMu.Unlock()
	return d.pauses[uid]
}
func (d *dockerRuntime) removePause(ctx context.Context, uid string) error {
	d.pauseGate.Lock()
	defer d.pauseGate.Unlock()
	d.pauseMu.Lock()
	defer d.pauseMu.Unlock()
	if id := d.pauses[uid]; id != "" {
		if err := d.removeHelper(ctx, helper{ID: id}); err != nil {
			return err
		}
		for ip, holder := range d.fixedHolders {
			if holder == id {
				delete(d.fixedHolders, ip)
			}
		}
		delete(d.pauses, uid)
	}
	return nil
}
