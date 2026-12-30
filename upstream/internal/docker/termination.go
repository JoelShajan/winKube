package docker

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
)

const messageVolume = "io.winkube.message-volume"

func (d *dockerRuntime) messageLabels(uid string) map[string]string {
	return map[string]string{ownerKey: d.owner, podKey: uid, kindKey: "termination"}
}

// Each attempt gets a fresh volume. Only its single pre-created file is
// mounted in the workload, even for a non-root or read-only container.
func (d *dockerRuntime) messageMount(ctx context.Context, uid, dest string) (string, map[string]any, error) {
	if !contract.ValidTerminationPath(dest) || !safeID.MatchString(uid) || d.bridge == nil {
		return "", nil, errors.New("invalid termination file")
	}
	name := d.volumePrefix(uid) + "term-" + rand.Text()
	if err := d.volume(ctx, name, d.messageLabels(uid), true); err != nil {
		return "", nil, err
	}
	label := map[string]string{ownerKey: d.owner, podKey: uid, kindKey: "projection"}
	_, err := d.stageMessage(ctx, name, label, contract.Volume{Files: []contract.File{{Path: "message", Mode: 0666}}})
	if err != nil {
		// The creator owns rollback after releasing its volume read lock.
		return name, nil, err
	}
	mount := volumeMount(name, dest, false)
	mount["VolumeOptions"].(map[string]any)["Subpath"] = "message"
	mount["VolumeOptions"].(map[string]any)["Labels"] = d.messageLabels(uid)
	return name, mount, nil
}

func (d *dockerRuntime) ownedMessage(ctx context.Context, uid, name string) bool {
	return uid != "" && strings.HasPrefix(name, d.volumePrefix(uid)+"term-") && d.volume(ctx, name, d.messageLabels(uid), false) == nil
}

// Failed removal is retried during ordinary sandbox reclamation.
func (d *dockerRuntime) discardMessage(uid, name string) {
	if name == "" {
		return
	}
	d.volumeGate.Lock()
	defer d.volumeGate.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if d.ownedMessage(ctx, uid, name) {
		_ = d.call(ctx, "DELETE", "/volumes/"+url.PathEscape(name), nil, nil)
	}
}

// ReadTerminationMessage reads only the attempt’s provider-owned file.
func (d *dockerRuntime) ReadTerminationMessage(ctx context.Context, id string) string {
	d.volumeGate.RLock()
	defer d.volumeGate.RUnlock()
	d.mu.Lock()
	uid, name := d.owned[id], d.messages[id]
	d.mu.Unlock()
	if name == "" || d.bridge == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if !d.ownedMessage(ctx, uid, name) {
		return ""
	}
	var message string
	labels := map[string]string{ownerKey: d.owner, podKey: uid, kindKey: "projection"}
	err := d.stageVolume(ctx, name, labels, true, func(staging string) error {
		rc, err := d.request(ctx, "GET", "/containers/"+staging+"/archive?path=/wk-data/message", nil)
		if err != nil {
			return err
		}
		defer rc.Close()
		message, err = messageFromArchive(rc)
		return err
	})
	if err != nil {
		return ""
	}
	return message
}

// The file is untrusted. Never extract the archive or follow a link.
// Bound the total transfer as well as the bytes returned in status.
func messageFromArchive(r io.Reader) (string, error) {
	const limit = 4096
	tr := tar.NewReader(io.LimitReader(r, 2<<20))
	header, err := tr.Next()
	if err != nil {
		return "", err
	}
	if header.Name != "message" || header.Typeflag != tar.TypeReg || header.Size > 1<<20 {
		return "", errors.New("unexpected termination file")
	}
	if header.Size > limit {
		if _, err := io.CopyN(io.Discard, tr, header.Size-limit); err != nil {
			return "", err
		}
	}
	b, err := io.ReadAll(io.LimitReader(tr, limit))
	return string(b), err
}
