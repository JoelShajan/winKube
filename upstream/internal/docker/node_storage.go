package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/projection"
)

const nodeStorage = "node-storage"

type nodeGrant struct {
	relative string
	readOnly bool
}

func (d *dockerRuntime) nodeGrant(key mountKey, dest string, readOnly bool) (string, error) {
	d.mu.Lock()
	grant, ok := d.nodeMounts[key][dest]
	d.mu.Unlock()
	if !ok || !projection.ValidPath(grant.relative) || grant.readOnly && !readOnly {
		return "", errors.New("unapproved node path mount")
	}
	return grant.relative, nil
}

func (d *dockerRuntime) nodeVolume(node string) string { return "winkube-node-" + d.owner + "-" + node }
func (d *dockerRuntime) nodeLabels(node string) map[string]string {
	return map[string]string{ownerKey: d.owner, kindKey: nodeStorage, contract.Node: node}
}

// Each logical node owns one local volume. Only the requested subpath
// reaches the workload. The physical engine never receives a bind path.
func (d *dockerRuntime) prepareNodePath(ctx context.Context, uid string, v contract.Volume) (string, error) {
	p := *v.NodePath
	if !p.Valid() || !safeID.MatchString(p.Node) || d.bridge == nil || d.sharedOwner != "" || len(v.NodeTargets) == 0 || len(v.SubPaths) != 0 || v.ClaimUID != "" || v.MemoryBytes != 0 || v.Sensitive || len(v.Files) != 0 {
		return "", errors.New("invalid node volume")
	}
	node, ok := d.bridge.nodes[p.Node]
	if !ok {
		return "", errors.New("unknown storage node")
	}
	p.Address = node.ip
	rel := strings.TrimPrefix(p.Path, "/")
	d.volumeGate.RLock()
	defer d.volumeGate.RUnlock()
	d.mu.Lock()
	sandbox := d.sandboxes[uid]
	d.mu.Unlock()
	if sandbox.GetLabels()[contract.Node] != p.Node {
		return "", errors.New("node does not own sandbox")
	}
	name := d.nodeVolume(p.Node)
	labels := d.nodeLabels(p.Node)
	if err := d.volume(ctx, name, labels, true); err != nil {
		return "", err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	if err := d.writeVolumes(ctx, uid, "node-path", false, []volumeWrite{{name, labels, contract.Volume{}, raw}}); err != nil {
		return "", err
	}
	key := mountKey{uid, v.Container, name}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.nodeMounts == nil {
		d.nodeMounts = map[mountKey]map[string]nodeGrant{}
	}
	if d.nodeMounts[key] == nil {
		d.nodeMounts[key] = map[string]nodeGrant{}
	}
	for dest, readOnly := range v.NodeTargets {
		grant := nodeGrant{rel, readOnly || v.ReadOnly}
		if prev, exists := d.nodeMounts[key][dest]; exists && prev != grant {
			return "", errors.New("node mount changed")
		}
		d.nodeMounts[key][dest] = grant
	}
	return name, nil
}

// ReleaseNodeStorage runs after all Pod sandboxes stop. Validate labels and
// the driver before deleting any node volume, including after crash recovery.
func (d *dockerRuntime) ReleaseNodeStorage(ctx context.Context) error {
	if d.sharedOwner != "" {
		return nil
	}
	d.volumeGate.Lock()
	defer d.volumeGate.Unlock()
	var inventory struct{ Volumes []volumeInfo }
	if err := d.call(ctx, "GET", "/volumes?filters="+d.filter(), nil, &inventory); err != nil {
		return err
	}
	var failures []error
	for _, v := range inventory.Volumes {
		node := v.Labels[contract.Node]
		if v.Labels[kindKey] != nodeStorage || v.Labels[ownerKey] != d.owner || !safeID.MatchString(node) || v.Name != d.nodeVolume(node) {
			continue
		}
		if err := d.volume(ctx, v.Name, d.nodeLabels(node), false); err != nil {
			if !errors.Is(err, errMissing) {
				failures = append(failures, err)
			}
			continue
		}
		if err := d.call(ctx, "DELETE", "/volumes/"+url.PathEscape(v.Name), nil, nil); err != nil && !errors.Is(err, errMissing) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
