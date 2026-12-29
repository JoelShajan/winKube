package docker

import (
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
)

const claimKey = "io.winkube.claim"
const kindKey = "io.winkube.volume-kind"
const projectionMember = "io.winkube.projection-member"

var safeID = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,62}$")

type mountKey struct{ pod, container, source string }
type volumeInfo struct {
	Name, Driver    string
	Labels, Options map[string]string
}

func (d *dockerRuntime) volume(ctx context.Context, name string, labels map[string]string, create bool) error {
	var info volumeInfo
	var err error
	if create {
		err = d.call(ctx, "POST", "/volumes/create", map[string]any{"Name": name, "Labels": labels, "Driver": "local"}, &info)
	} else {
		err = d.call(ctx, "GET", "/volumes/"+url.PathEscape(name), nil, &info)
	}
	if err != nil {
		return err
	}
	if info.Name != name || info.Driver != "local" || len(info.Options) > 0 {
		return errors.New("invalid local volume")
	}
	for k, v := range labels {
		if info.Labels[k] != v {
			return errors.New("volume ownership mismatch")
		}
	}
	return nil
}

func (d *dockerRuntime) persistent(ctx context.Context, uid string, create bool) (string, error) {
	if !safeID.MatchString(uid) {
		return "", errors.New("invalid claim UID")
	}
	name := "winkube-pvc-" + d.owner + "-" + uid
	return name, d.volume(ctx, name, map[string]string{ownerKey: d.owner, claimKey: uid, kindKey: "persistent"}, create)
}

// Provision creates or verifies the volume for a claim UID in this lab.
func (d *dockerRuntime) Provision(ctx context.Context, uid string) error {
	_, err := d.persistent(ctx, uid, true)
	return err
}

// Reclaim removes a volume only after checking its claim and lab identity.
func (d *dockerRuntime) Reclaim(ctx context.Context, uid string) error {
	name, err := d.persistent(ctx, uid, false)
	if err == nil {
		err = d.call(ctx, "DELETE", "/volumes/"+url.PathEscape(name), nil, nil)
	}
	if errors.Is(err, errMissing) {
		return nil
	}
	return err
}

func ephemeralID(v contract.Volume) (string, string) {
	if !v.ReadOnly {
		return "empty", "empty-" + v.Name
	}
	// A failed start may reuse its attempt number with a different Secret.
	// Never overlay an earlier snapshot.
	return "projection", "files-" + rand.Text()
}

// Prepare resolves a Pod volume to a provider-owned mount source. A claim
// must already exist so that missing data cannot become an empty volume.
func (d *dockerRuntime) Prepare(ctx context.Context, uid, _ string, v contract.Volume) (string, error) {
	if !safeID.MatchString(uid) || !safeID.MatchString(v.Name) || !safeID.MatchString(v.Container) {
		return "", errors.New("invalid volume identity")
	}
	var name string
	var err error
	if v.ClaimUID != "" {
		name, err = d.persistent(ctx, v.ClaimUID, false)
	} else {
		kind, key := ephemeralID(v)
		name = d.volumePrefix(uid) + key
		labels := map[string]string{ownerKey: d.owner, podKey: uid, kindKey: kind}
		if v.ReadOnly {
			labels[projectionMember] = v.Container
		}
		err = d.volume(ctx, name, labels, true)
		if err == nil && v.ReadOnly {
			_, err = d.project(ctx, name, labels, v)
			if err != nil {
				d.discardProjections([]mountKey{{uid, v.Container, name}})
			}
		}
	}
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	d.mounts[mountKey{uid, v.Container, name}] = v.ReadOnly
	d.mu.Unlock()
	return name, nil
}

// Called under d.mu on creation and rediscovery. A Pod member can mount
// the same snapshot at several destinations.
func (d *dockerRuntime) trackProjection(id string, k mountKey) {
	if !strings.HasPrefix(k.source, d.volumePrefix(k.pod)+"files-") {
		return
	}
	if d.projections == nil {
		d.projections = make(map[string][]mountKey)
	}
	if !slices.Contains(d.projections[id], k) {
		d.projections[id] = append(d.projections[id], k)
	}
}

// DiscardPrepared releases private snapshots if startup stopped before the
// container took ownership. Shared scratch storage and claims survive retries.
func (d *dockerRuntime) DiscardPrepared(uid, member string, sources []string) {
	var keys []mountKey
	for _, name := range sources {
		keys = append(keys, mountKey{uid, member, name})
	}
	d.discardProjections(keys)
}

func (d *dockerRuntime) discardProjections(keys []mountKey) {
	if len(keys) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, k := range keys {
		if !safeID.MatchString(k.pod) || !safeID.MatchString(k.container) || !strings.HasPrefix(k.source, d.volumePrefix(k.pod)+"files-") {
			continue
		}
		d.mu.Lock()
		delete(d.mounts, k)
		d.mu.Unlock()
		labels := map[string]string{ownerKey: d.owner, podKey: k.pod, kindKey: "projection", projectionMember: k.container}
		if d.volume(ctx, k.source, labels, false) != nil {
			continue
		}
		// Docker refuses a non-forced delete while another container still
		// uses the volume. Sandbox reclamation retries any failed removal.
		_ = d.call(ctx, "DELETE", "/volumes/"+url.PathEscape(k.source), nil, nil)
	}
}

func (d *dockerRuntime) allowedMount(pod, container, source string, readonly bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	required, ok := d.mounts[mountKey{pod, container, source}]
	return ok && (!required || readonly)
}
