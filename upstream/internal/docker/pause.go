package docker

import (
	"context"
	"errors"
	"net/url"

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

// Serialize first creation across concurrent container starts. Discovery
// uses the same lock so it cannot adopt a partially initialized sandbox.
func (d *dockerRuntime) ensurePause(ctx context.Context, uid string, cfg *cri.PodSandboxConfig, required bool) error {
	d.pauseMu.Lock()
	defer d.pauseMu.Unlock()
	if d.bridge == nil {
		return errors.New("Pod network not initialized")
	}
	if d.pauses[uid] != "" {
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
	d.networkSettings(cfg, host)
	body := map[string]any{"Image": d.bridge.image, "Cmd": []string{"/netd", "pause"}, "User": "65534:65534",
		"Labels": map[string]string{ownerKey: d.owner, pauseKey: uid, contract.Node: cfg.Labels[contract.Node]}, "Hostname": cfg.Hostname, "Domainname": cfg.Annotations[contract.PodDomain], "ExposedPorts": ports, "HostConfig": host}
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
