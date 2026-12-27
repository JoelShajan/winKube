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

// A single-container sandbox uses the Pod UID as its logical ID. Docker
// creates the network namespace with the container. Volumes live until
// sandbox removal so a container restart does not reset emptyDir.
func (d *dockerRuntime) RunPodSandbox(_ context.Context, r *cri.RunPodSandboxRequest) (*cri.RunPodSandboxResponse, error) {
	uid := r.GetConfig().GetMetadata().GetUid()
	if uid == "" || strings.ContainsAny(uid, "/\\") {
		return nil, errors.New("invalid Pod UID")
	}
	d.mu.Lock()
	d.sandboxes[uid] = r.Config
	d.mu.Unlock()
	return &cri.RunPodSandboxResponse{PodSandboxId: uid}, nil
}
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
func (d *dockerRuntime) StopPodSandbox(ctx context.Context, r *cri.StopPodSandboxRequest) (*cri.StopPodSandboxResponse, error) {
	d.mu.Lock()
	var ids []string
	for id, uid := range d.owned {
		if uid == r.PodSandboxId {
			ids = append(ids, id)
		}
	}
	d.mu.Unlock()
	for _, id := range ids {
		if _, err := d.StopContainer(ctx, &cri.StopContainerRequest{ContainerId: id}); err != nil {
			return nil, err
		}
	}
	return &cri.StopPodSandboxResponse{}, nil
}
func (d *dockerRuntime) RemovePodSandbox(ctx context.Context, r *cri.RemovePodSandboxRequest) (*cri.RemovePodSandboxResponse, error) {
	var data struct {
		Volumes []struct {
			Name   string
			Labels map[string]string
		}
	}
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
	d.mu.Unlock()
	return &cri.RemovePodSandboxResponse{}, nil
}
func (d *dockerRuntime) volumePrefix(uid string) string {
	return "winkube-" + d.owner + "-" + uid + "-"
}
func volumeMount(src, dest string, ro bool) map[string]any {
	return map[string]any{"Type": "volume", "Source": src, "Target": dest, "ReadOnly": ro, "VolumeOptions": map[string]any{"NoCopy": true}}
}
func (d *dockerRuntime) Prepare(ctx context.Context, uid, image string, v contract.Volume) (string, error) {
	name := d.volumePrefix(uid) + v.Name
	var volume struct{ Labels map[string]string }
	labels := map[string]string{ownerKey: d.owner, podKey: uid}
	if err := d.call(ctx, "POST", "/volumes/create", map[string]any{"Name": name, "Labels": labels}, &volume); err != nil {
		return "", err
	}
	if volume.Labels[ownerKey] != d.owner || volume.Labels[podKey] != uid {
		return "", errors.New("volume owner mismatch")
	}
	if !v.ReadOnly {
		return name, nil
	}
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
	// Use a stopped, never-started container for the archive API. No helper
	// image or host filesystem bind is needed for read-only projections.
	var staging struct{ ID string }
	request := map[string]any{"Image": image, "Labels": labels, "Entrypoint": []string{"/unused"}, "HostConfig": map[string]any{"Mounts": []any{volumeMount(name, "/wk-data", false)}}}
	if err := d.call(ctx, "POST", "/containers/create", request, &staging); err != nil {
		return "", err
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = d.call(clean, "DELETE", "/containers/"+staging.ID+"?v=1", nil, nil)
	}()
	rc, err := d.send(ctx, "PUT", "/containers/"+staging.ID+"/archive?path=/wk-data", &buf, map[string]string{"Content-Type": "application/x-tar"})
	if err != nil {
		return "", err
	}
	rc.Close()
	return name, nil
}
