package docker

import (
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"regexp"

	"github.com/JoelShajan/winKube/internal/contract"
)

const claimKey = "io.winkube.claim"
const kindKey = "io.winkube.volume-kind"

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
		err = d.volume(ctx, name, labels, true)
		if err == nil && v.ReadOnly {
			_, err = d.project(ctx, name, labels, v)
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

func (d *dockerRuntime) allowedMount(pod, container, source string, readonly bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	required, ok := d.mounts[mountKey{pod, container, source}]
	return ok && (!required || readonly)
}
