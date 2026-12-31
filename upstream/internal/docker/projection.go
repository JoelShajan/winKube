package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/projection"
)

const projectionName = "io.winkube.projection-name"
const privateProjection = "io.winkube.identity"

// Use an engine-owned memory filesystem for a whole credential generation.
// No workload chooses a driver option or sees a writable mount.
func projectionOptions(private bool) map[string]string {
	if !private {
		return nil
	}
	return map[string]string{"type": "tmpfs", "device": "tmpfs", "o": "nosuid,nodev"}
}

type projectedState struct {
	name    string
	digest  [sha256.Size]byte
	private bool
}

// RefreshVolume can only change a private projection mounted by the
// observed attempt. Verify labels again after inventory reconstruction.
func (d *dockerRuntime) RefreshVolume(ctx context.Context, sandbox, instance string, v contract.Volume) error {
	if !v.ReadOnly || v.ClaimUID != "" || !safeID.MatchString(v.Name) || !safeID.MatchString(v.Container) {
		return errors.New("invalid projection identity")
	}
	d.volumeGate.RLock()
	defer d.volumeGate.RUnlock()
	d.mu.Lock()
	uid := d.owned[instance]
	keys := slices.Clone(d.projections[instance])
	d.mu.Unlock()
	if uid == "" || uid != sandbox {
		return errors.New("stale projection owner")
	}
	for _, k := range keys {
		if k.pod != uid || k.container != v.Container {
			continue
		}
		d.mu.Lock()
		state, known := d.published[k.source]
		d.mu.Unlock()
		if known && state.name != v.Name {
			continue
		}
		labels := projectionLabels(uid, d.owner, v)
		payload, err := filePayload(v)
		if err != nil {
			return err
		}
		if known && state.private != v.Sensitive {
			return errors.New("projection storage class changed")
		}
		if known && state.digest == sha256.Sum256(payload) {
			return nil
		}
		if err := d.localVolume(ctx, k.source, labels, projectionOptions(v.Sensitive), false); err != nil {
			if known {
				return err
			}
			continue
		}
		return d.publish(ctx, k.source, labels, v, payload)
	}
	return errors.New("projection is not mounted by this attempt")
}

func projectionLabels(uid, owner string, v contract.Volume) map[string]string {
	labels := map[string]string{ownerKey: owner, podKey: uid, kindKey: "projection", projectionMember: v.Container, projectionName: v.Name}
	if v.Sensitive {
		labels[privateProjection] = "true"
	}
	return labels
}

func filePayload(v contract.Volume) ([]byte, error) {
	if err := projection.Validate(v.Files); err != nil {
		return nil, err
	}
	files := slices.Clone(v.Files)
	for i := range files {
		if !contract.ValidLinuxID(files[i].User) {
			return nil, errors.New("invalid file owner")
		}
		if v.FSGroup != nil {
			// Match Kubernetes volume_linux.go's read-only group permission mask.
			files[i].Mode |= 0440
		}
	}
	return json.Marshal(files)
}

func (d *dockerRuntime) publish(ctx context.Context, name string, labels map[string]string, v contract.Volume, payload []byte) error {
	if err := d.writeVolumes(ctx, labels[podKey], "project", true, []volumeWrite{{name, labels, v, payload}}); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.published == nil {
		d.published = map[string]projectedState{}
	}
	d.published[name] = projectedState{v.Name, sha256.Sum256(payload), v.Sensitive}
	return nil
}

type volumeWrite struct {
	name    string
	labels  map[string]string
	spec    contract.Volume
	payload json.RawMessage
}

// PrepareFiles stages one member's volumes in one disconnected helper.
// Publish the mount handles only after every file has been written.
func (d *dockerRuntime) PrepareFiles(ctx context.Context, uid string, volumes []contract.Volume) (map[string]string, error) {
	if !safeID.MatchString(uid) || len(volumes) == 0 {
		return nil, errors.New("missing projection identity")
	}
	var allocated []mountKey
	defer func() {
		if len(allocated) > 0 {
			d.discardProjections(allocated)
		}
	}()
	d.volumeGate.RLock()
	defer d.volumeGate.RUnlock()
	d.mu.Lock()
	known := d.sandboxes[uid] != nil
	d.mu.Unlock()
	if !known {
		return nil, errors.New("missing projection sandbox")
	}
	sources := map[string]string{}
	var writes []volumeWrite
	for _, v := range volumes {
		if !safeID.MatchString(v.Name) || !safeID.MatchString(v.Container) || v.Container != volumes[0].Container || !v.ReadOnly || v.NodePath != nil || v.ClaimUID != "" || v.MemoryBytes != 0 || sources[v.Name] != "" {
			return nil, errors.New("invalid file projection")
		}
		for _, rel := range v.SubPaths {
			if !projection.ValidPath(rel) {
				return nil, errors.New("invalid projection subpath")
			}
		}
		payload, err := filePayload(v)
		if err != nil {
			return nil, err
		}
		_, key := ephemeralID(v)
		name := d.volumePrefix(uid) + key
		labels := projectionLabels(uid, d.owner, v)
		if err := d.localVolume(ctx, name, labels, projectionOptions(v.Sensitive), true); err != nil {
			return nil, err
		}
		allocated = append(allocated, mountKey{uid, v.Container, name})
		if v.Sensitive {
			if err := d.holdMemory(ctx, uid, name); err != nil {
				return nil, err
			}
		}
		sources[v.Name] = name
		writes = append(writes, volumeWrite{name, labels, v, payload})
	}
	if err := d.writeVolumes(ctx, uid, "project", false, writes); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.published == nil {
		d.published = map[string]projectedState{}
	}
	if d.subPaths == nil {
		d.subPaths = map[mountKey]map[string]string{}
	}
	for i, write := range writes {
		d.mounts[allocated[i]] = true
		d.subPaths[allocated[i]] = maps.Clone(write.spec.SubPaths)
		d.published[write.name] = projectedState{write.spec.Name, sha256.Sum256(write.payload), write.spec.Sensitive}
	}
	allocated = nil
	return sources, nil
}

// Only verified mounts cross this boundary. The indexes, not workload paths,
// determine helper destinations. File contents travel through stdin.
func (d *dockerRuntime) writeVolumes(ctx context.Context, uid, action string, refresh bool, writes []volumeWrite) error {
	if d.bridge == nil || len(writes) == 0 {
		return errors.New("invalid volume writer configuration")
	}
	user := "0:0"
	group := writes[0].spec.FSGroup
	if group != nil {
		if !contract.ValidLinuxID(group) {
			return errors.New("invalid volume group")
		}
		user = fmt.Sprintf("0:%d", *group)
	}
	host := map[string]any{"NetworkMode": "none", "CapDrop": []string{"ALL"}, "SecurityOpt": []string{"no-new-privileges"}, "ReadonlyRootfs": true}
	var mounts []any
	var data []json.RawMessage
	for i, write := range writes {
		gid := write.spec.FSGroup
		if (group == nil) != (gid == nil) || group != nil && *group != *gid {
			return errors.New("inconsistent volume group")
		}
		mount := volumeMount(write.name, "/wk-data/"+strconv.Itoa(i), false)
		mount["VolumeOptions"].(map[string]any)["Labels"] = write.labels
		mounts = append(mounts, mount)
		data = append(data, write.payload)
		for _, file := range write.spec.Files {
			if file.User != nil {
				// AtomicWriter compares the previous generation, including
				// owner-only files already assigned to a non-root workload.
				host["CapAdd"] = []string{"CHOWN"}
				if refresh {
					host["CapAdd"] = []string{"CHOWN", "DAC_OVERRIDE"}
				}
				break
			}
		}
	}
	host["Mounts"] = mounts
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	helperLabels := map[string]string{ownerKey: d.owner, podKey: uid, kindKey: "projection"}
	body := map[string]any{"Image": d.bridge.image, "Labels": helperLabels, "User": user, "Cmd": []string{"/netd", "pause"}, "HostConfig": host}
	var h helper
	if err := d.call(ctx, "POST", "/containers/create", body, &h); err != nil {
		return err
	}
	if len(h.ID) != 64 {
		return errors.New("invalid volume writer identity")
	}
	defer func() {
		end, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = d.removeHelper(end, h)
	}()
	if err := d.call(ctx, "POST", "/containers/"+h.ID+"/start", nil, nil); err != nil {
		return err
	}
	code, err := d.stream(ctx, h.ID, []string{"/netd", action}, contract.Session{In: bytes.NewReader(payload)})
	if err != nil || code != 0 {
		return errors.New("could not publish volume contents")
	}
	return nil
}

// A tmpfs volume must stay mounted between init and application attempts.
// This holder has no network and sees only its assigned volume.
func (d *dockerRuntime) holdMemory(ctx context.Context, uid, name string) error {
	d.holderMu.Lock()
	defer d.holderMu.Unlock()
	if d.bridge == nil {
		return errors.New("missing volume helper")
	}
	holder := name + "-holder"
	var got struct {
		Config struct{ Labels map[string]string }
		State  struct{ Running bool }
		Mounts []struct{ Name string }
	}
	err := d.call(ctx, "GET", "/containers/"+url.PathEscape(holder)+"/json", nil, &got)
	if err == nil {
		labels := got.Config.Labels
		if labels[ownerKey] != d.owner || labels[podKey] != uid || labels[kindKey] != "memory-holder" || len(got.Mounts) != 1 || got.Mounts[0].Name != name || !got.State.Running {
			return errors.New("memory volume holder unavailable")
		}
		return nil
	}
	if !errors.Is(err, errMissing) {
		return err
	}
	labels := map[string]string{ownerKey: d.owner, podKey: uid, kindKey: "memory-holder"}
	host := map[string]any{"NetworkMode": "none", "CapDrop": []string{"ALL"}, "SecurityOpt": []string{"no-new-privileges"}, "ReadonlyRootfs": true, "Mounts": []any{volumeMount(name, "/wk-data", true)}}
	body := map[string]any{"Image": d.bridge.image, "Labels": labels, "User": "65534:65534", "Cmd": []string{"/netd", "pause"}, "HostConfig": host}
	var h helper
	if err := d.call(ctx, "POST", "/containers/create?name="+url.QueryEscape(holder), body, &h); err != nil {
		return err
	}
	if len(h.ID) != 64 {
		return errors.New("invalid memory holder identity")
	}
	if err := d.call(ctx, "POST", "/containers/"+h.ID+"/start", nil, nil); err != nil {
		_ = d.removeHelper(ctx, h)
		return err
	}
	return nil
}

// After Docker starts the workload its mount keeps the tmpfs alive. A
// failed holder removal is retried during projection retirement.
func (d *dockerRuntime) releaseStagingHolders(ctx context.Context, id string) {
	d.mu.Lock()
	var staged []mountKey
	for _, k := range d.projections[id] {
		if d.published[k.source].private {
			staged = append(staged, k)
		}
	}
	d.mu.Unlock()
	for _, k := range staged {
		_ = d.releasePrivateHolder(ctx, k)
	}
}

// Remove only the holder that references this exact attempt's private
// projection. A replacement with the same name is never a deletion target.
func (d *dockerRuntime) releasePrivateHolder(ctx context.Context, k mountKey) error {
	d.holderMu.Lock()
	defer d.holderMu.Unlock()
	var got struct {
		ID     string
		Config struct{ Labels map[string]string }
		Mounts []struct{ Name string }
	}
	err := d.call(ctx, "GET", "/containers/"+url.PathEscape(k.source+"-holder")+"/json", nil, &got)
	if errors.Is(err, errMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	labels := got.Config.Labels
	if len(got.ID) != 64 || labels[ownerKey] != d.owner || labels[podKey] != k.pod || labels[kindKey] != "memory-holder" || len(got.Mounts) != 1 || got.Mounts[0].Name != k.source {
		return errors.New("unexpected credential holder")
	}
	return d.removeHelper(ctx, helper{ID: got.ID})
}
