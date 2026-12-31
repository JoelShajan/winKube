package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// RunPodSandbox reserves the Pod UID. For shared namespaces, a separate
// holder survives member restarts until the sandbox stops.
func (d *dockerRuntime) RunPodSandbox(ctx context.Context, r *cri.RunPodSandboxRequest) (*cri.RunPodSandboxResponse, error) {
	uid := r.GetConfig().GetMetadata().GetUid()
	if !safeID.MatchString(uid) {
		return nil, errors.New("invalid Pod UID")
	}
	if r.Config.GetLinux().GetSecurityContext().GetSelinuxOptions() != nil {
		return nil, errors.New("Docker adapter cannot enforce SELinux labels")
	}
	shared := r.Config.Annotations[contract.SharedSandbox] == "true"
	if shared || len(d.options.fixedIPs) > 0 {
		if err := d.ensurePause(ctx, uid, r.Config, shared); err != nil {
			return nil, err
		}
	}
	d.mu.Lock()
	d.sandboxes[uid] = r.Config
	d.mu.Unlock()
	return &cri.RunPodSandboxResponse{PodSandboxId: uid}, nil
}

// PodSandboxStatus resolves the address reserved by the namespace holder.
// The holder must still belong to this Pod on the selected lab bridge.
func (d *dockerRuntime) PodSandboxStatus(ctx context.Context, r *cri.PodSandboxStatusRequest) (*cri.PodSandboxStatusResponse, error) {
	uid := r.GetPodSandboxId()
	d.mu.Lock()
	cfg := d.sandboxes[uid]
	d.mu.Unlock()
	id := d.pauseID(uid)
	if uid == "" || cfg.GetMetadata().GetUid() != uid || len(id) != 64 {
		return nil, errors.New("missing sandbox holder")
	}
	var holder struct {
		ID              string
		Config          struct{ Labels map[string]string }
		State           struct{ Running bool }
		NetworkSettings struct {
			Networks map[string]struct{ IPAddress string }
		}
	}
	if err := d.call(ctx, "GET", "/containers/"+id+"/json", nil, &holder); err != nil {
		return nil, err
	}
	labels := holder.Config.Labels
	ip := holder.NetworkSettings.Networks[d.netName()].IPAddress
	node := labels[contract.Node]
	if labels[contract.NodeNetwork] == "true" && d.bridge != nil {
		ip = d.bridge.nodes[node].ip
	}
	if holder.ID != id || !holder.State.Running || labels[ownerKey] != d.owner || labels[pauseKey] != uid ||
		node == "" || (cfg.Labels != nil && cfg.Labels[contract.Node] != node) || ip == "" || d.pauseID(uid) != id {
		return nil, errors.New("sandbox holder changed")
	}
	// After worker recovery the in-memory configuration may only contain
	// the UID. Rebuild ownership from the verified holder on this bridge.
	return &cri.PodSandboxStatusResponse{Status: &cri.PodSandboxStatus{
		Id: uid, Metadata: cfg.Metadata, State: cri.PodSandboxState_SANDBOX_READY,
		Labels:  map[string]string{contract.Cluster: d.owner, contract.PodUID: uid, contract.Node: node},
		Network: &cri.PodSandboxNetworkStatus{Ip: ip},
	}}, nil
}

// ListPodSandbox includes sandboxes recovered from Pod volume labels.
// This lets the worker reclaim storage after a process restart.
func (d *dockerRuntime) ListPodSandbox(ctx context.Context, _ *cri.ListPodSandboxRequest) (*cri.ListPodSandboxResponse, error) {
	var data struct {
		Volumes []struct {
			Name   string
			Labels map[string]string
		}
	}
	if err := d.call(ctx, "GET", "/volumes?filters="+d.filter(), nil, &data); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, v := range data.Volumes {
		uid := v.Labels[podKey]
		if v.Labels[ownerKey] == d.owner && uid != "" && d.sandboxes[uid] == nil {
			d.sandboxes[uid] = &cri.PodSandboxConfig{Metadata: &cri.PodSandboxMetadata{Uid: uid}}
		}
	}
	out := &cri.ListPodSandboxResponse{}
	for uid, s := range d.sandboxes {
		out.Items = append(out.Items, &cri.PodSandbox{Id: uid, Metadata: s.Metadata, Labels: map[string]string{contract.PodUID: uid, contract.Cluster: d.owner}})
	}
	return out, nil
}

// StopPodSandbox releases the shared namespace after stopping its members.
// Leave exited attempts and volumes intact until the worker removes them.
func (d *dockerRuntime) StopPodSandbox(ctx context.Context, r *cri.StopPodSandboxRequest) (*cri.StopPodSandboxResponse, error) {
	if err := d.stopMembers(ctx, r.PodSandboxId); err != nil {
		return nil, err
	}
	d.guards.Lock()
	defer d.guards.Unlock()
	delete(d.guards.installed, d.pauseID(r.PodSandboxId))
	if err := d.removePause(ctx, r.PodSandboxId); err != nil {
		return nil, err
	}
	return &cri.StopPodSandboxResponse{}, nil
}

func (d *dockerRuntime) stopMembers(ctx context.Context, pod string) error {
	d.mu.Lock()
	var ids []string
	for id, uid := range d.owned {
		if uid == pod {
			ids = append(ids, id)
		}
	}
	d.mu.Unlock()
	var failures []error
	for _, id := range ids {
		if _, err := d.StopContainer(ctx, &cri.StopContainerRequest{ContainerId: id}); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// RemovePodSandbox releases namespace and scratch resources. Persistent
// storage follows the claim's separate reclamation policy.
func (d *dockerRuntime) RemovePodSandbox(ctx context.Context, r *cri.RemovePodSandboxRequest) (*cri.RemovePodSandboxResponse, error) {
	d.volumeGate.Lock()
	defer d.volumeGate.Unlock()
	if err := d.clearStaging(ctx, r.PodSandboxId); err != nil {
		return nil, err
	}
	d.guards.Lock()
	defer d.guards.Unlock()
	delete(d.guards.installed, d.pauseID(r.PodSandboxId))
	if err := d.removePause(ctx, r.PodSandboxId); err != nil {
		return nil, err
	}
	var data struct{ Volumes []volumeInfo }
	if err := d.call(ctx, "GET", "/volumes?filters="+d.filter(), nil, &data); err != nil {
		return nil, err
	}
	for _, v := range data.Volumes {
		if v.Labels[ownerKey] != d.owner || v.Labels[podKey] != r.PodSandboxId || !strings.HasPrefix(v.Name, d.volumePrefix(r.PodSandboxId)) {
			continue
		}
		if err := d.call(ctx, "DELETE", "/volumes/"+url.PathEscape(v.Name), nil, nil); err != nil && !errors.Is(err, errMissing) {
			return nil, err
		}
	}
	d.mu.Lock()
	delete(d.sandboxes, r.PodSandboxId)
	for key := range d.nodeMounts {
		if key.pod == r.PodSandboxId {
			delete(d.nodeMounts, key)
		}
	}
	for k := range d.mounts {
		if k.pod == r.PodSandboxId {
			delete(d.mounts, k)
			delete(d.subPaths, k)
			delete(d.published, k.source)
		}
	}
	d.mu.Unlock()
	return &cri.RemovePodSandboxResponse{}, nil
}
func (d *dockerRuntime) volumePrefix(uid string) string {
	return "winkube-" + d.owner + "-" + uid + "-"
}
func volumeMount(src, dest string, ro bool) map[string]any {
	return map[string]any{"Type": "volume", "Source": src, "Target": dest, "ReadOnly": ro, "VolumeOptions": map[string]any{"NoCopy": true}}
}
func (d *dockerRuntime) stageMessage(ctx context.Context, name string, labels map[string]string, v contract.Volume) (string, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range v.Files {
		if f.Path == "." || path.Base(f.Path) != f.Path || f.Path == ".." {
			return "", errors.New("invalid projected filename")
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.Path, Mode: f.Mode, Size: int64(len(f.Data))}); err != nil {
			return "", err
		}
		if _, err := tw.Write(f.Data); err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	err := d.stageVolume(ctx, name, labels, false, func(id string) error {
		rc, err := d.send(ctx, "PUT", "/containers/"+id+"/archive?path=/wk-data", &buf, map[string]string{"Content-Type": "application/x-tar"})
		if err != nil {
			return err
		}
		return rc.Close()
	})
	return name, err
}

// Stage files through a stopped container with no network or capabilities.
// No workload controls the image or the archive directory.
func (d *dockerRuntime) stageVolume(ctx context.Context, name string, labels map[string]string, readonly bool, transfer func(string) error) error {
	var staging struct{ ID string }
	mount := volumeMount(name, "/wk-data", readonly)
	mount["VolumeOptions"].(map[string]any)["Labels"] = d.messageLabels(labels[podKey])
	request := map[string]any{"Image": d.bridge.image, "Labels": labels, "Entrypoint": []string{"/unused"}, "HostConfig": map[string]any{"NetworkMode": "none", "CapDrop": []string{"ALL"}, "SecurityOpt": []string{"no-new-privileges"}, "Mounts": []any{mount}}}
	if err := d.call(ctx, "POST", "/containers/create", request, &staging); err != nil {
		return err
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = d.call(clean, "DELETE", "/containers/"+staging.ID+"?v=1", nil, nil)
	}()
	return transfer(staging.ID)
}

// A worker can exit after creating the archive container. Only remove
// staging and memory holders for this Pod after all starts have ended.
func (d *dockerRuntime) clearStaging(ctx context.Context, uid string) error {
	var rows []helper
	if err := d.call(ctx, "GET", "/containers/json?all=1&filters="+d.filter(), nil, &rows); err != nil {
		return err
	}
	for _, r := range rows {
		if r.Labels[ownerKey] == d.owner && r.Labels[podKey] == uid && (r.Labels[kindKey] == "projection" || r.Labels[kindKey] == "memory-holder") && r.Labels[restartKey] == "" && len(r.ID) == 64 {
			if err := d.removeHelper(ctx, r); err != nil {
				return err
			}
		}
	}
	return nil
}
