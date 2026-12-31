package docker

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"

	"github.com/JoelShajan/winKube/internal/network"
	relayconfig "github.com/JoelShajan/winKube/internal/relay"
)

const nodeKey = "io.winkube.network-node"

type nodeNamespace struct{ id, ip string }

func (d *dockerRuntime) nodeNamespaces(ctx context.Context) (map[string]nodeNamespace, error) {
	var rows []struct {
		ID, ImageID, State string
		Names              []string
		Labels             map[string]string
		NetworkSettings    struct {
			Networks map[string]struct{ IPAddress string }
		}
	}
	if err := d.call(ctx, "GET", "/containers/json?all=1&filters="+d.filter(), nil, &rows); err != nil {
		return nil, err
	}
	nodes := map[string]nodeNamespace{}
	for _, row := range rows {
		name := row.Labels[nodeKey]
		if name == "" || row.Labels[ownerKey] != d.owner || row.Labels[podKey] != "" {
			continue
		}
		if !safeID.MatchString(name) || len(row.ID) != 64 || len(row.Names) == 0 || row.Names[0] != "/"+d.netName()+"-"+name || nodes[name].id != "" {
			return nil, errors.New("invalid node namespace identity")
		}
		if d.bridge != nil && row.ImageID != d.bridge.image {
			return nil, errors.New("node helper image mismatch")
		}
		ip := row.NetworkSettings.Networks[d.netName()].IPAddress
		if row.State != "running" {
			ip = ""
		}
		nodes[name] = nodeNamespace{id: row.ID, ip: ip}
	}
	return nodes, nil
}

// OpenNodes adopts one private, unprivileged namespace per local node.
// Docker assigns an address from this lab's pool. Never request host mode.
func (b *bridgeProvider) OpenNodes(ctx context.Context, names []string) (map[string]string, error) {
	d := b.engine
	if d.bridge == nil || d.sharedOwner != "" {
		return nil, errors.New("missing local bridge")
	}
	nodes, err := d.nodeNamespaces(ctx)
	if err != nil {
		return nil, err
	}
	requested := map[string]nodeNamespace{}
	for _, name := range names {
		if !safeID.MatchString(name) {
			return nil, errors.New("invalid network node")
		}
		requested[name] = nodes[name]
	}
	if err := eachRelay(requested, func(name string, node nodeNamespace) error {
		if node.id == "" {
			host := relayHost(d.bridge.name, nil)
			body := map[string]any{"Image": d.bridge.image, "Cmd": []string{"/netd"}, "Hostname": name, "User": "65534:65534", "Labels": map[string]string{ownerKey: d.owner, nodeKey: name}, "HostConfig": host}
			var created helper
			if err := d.call(ctx, "POST", "/containers/create?name="+url.QueryEscape(d.netName()+"-"+name), body, &created); err != nil {
				return err
			}
			if len(created.ID) != 64 {
				return errors.New("missing node helper ID")
			}
			node.id = created.ID
		}
		if node.ip == "" {
			return d.call(ctx, "POST", "/containers/"+node.id+"/start", nil, nil)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	nodes, err = d.nodeNamespaces(ctx)
	if err != nil {
		return nil, err
	}
	addresses := map[string]string{}
	for _, name := range names {
		ip, err := netip.ParseAddr(nodes[name].ip)
		if err != nil || !ip.Is4() || !d.bridge.pool.Contains(ip) {
			return nil, fmt.Errorf("invalid node address for %s", name)
		}
		addresses[name] = ip.String()
	}
	d.bridge.nodes = nodes
	return addresses, nil
}

func (d *dockerRuntime) updateNodes(ctx context.Context, listeners map[string][]network.Listener) error {
	if d.bridge == nil || len(d.bridge.nodes) == 0 {
		return nil
	}
	return eachRelay(d.bridge.nodes, func(name string, node nodeNamespace) error {
		cfg := relayconfig.Config{Node: true, Listeners: listeners[name]}
		if err := d.ensureHelper(ctx, node.ip, cfg, helper{ID: node.id, State: "running"}); err != nil {
			return fmt.Errorf("publish node %s: %w", name, err)
		}
		return nil
	})
}

func (d *dockerRuntime) removeNodes(ctx context.Context) error {
	nodes, err := d.nodeNamespaces(ctx)
	if err != nil {
		return err
	}
	return eachRelay(nodes, func(_ string, node nodeNamespace) error { return d.removeHelper(ctx, helper{ID: node.id}) })
}
