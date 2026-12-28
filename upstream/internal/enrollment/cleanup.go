package enrollment

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/JoelShajan/winKube/internal/runtimepipe"
)

const cleanupFile = "worker.cleanup"

// Runtime identifies the endpoint and enrollment that own a joined worker's
// containers. The record never includes private keys or registry credentials.
type Runtime struct {
	Name     string
	Owner    string
	Engine   string
	Endpoint string
}

// RuntimeOwner checks possession of the enrolled key without requiring a live
// control plane. A retired or expired worker can remove only its own objects.
func RuntimeOwner(name string) (string, error) {
	cert, err := os.ReadFile("pki/worker/node.crt")
	if err != nil {
		return "", err
	}
	key, err := os.ReadFile("pki/worker/node.key")
	if err != nil {
		return "", err
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return "", err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || leaf.IsCA || leaf.Subject.CommonName != "system:node:"+name ||
		len(leaf.Subject.Organization) != 1 || leaf.Subject.Organization[0] != "system:nodes" {
		return "", errors.New("unexpected worker certificate")
	}
	// Keep the v0.9.3 owner label so existing containers remain recoverable.
	return fmt.Sprintf("%x", sha256.Sum256(cert))[:24], nil
}

// Pending loads the saved local endpoint. Always derive owner from the
// installed key pair. Never let the record select another runtime owner.
func Pending(name, owner string) (Runtime, error) {
	data, err := os.ReadFile(cleanupFile)
	if err != nil {
		return Runtime{}, err
	}
	var r Runtime
	if json.Unmarshal(data, &r) != nil || r.Name != name || r.Owner != owner || (r.Engine != "docker" && r.Engine != "cri") {
		return Runtime{}, errors.New("invalid worker cleanup record or changed enrollment")
	}
	if _, err := runtimepipe.Path(r.Endpoint); err != nil {
		return Runtime{}, err
	}
	return r, nil
}

// Begin records the original provider before any mutation. The launcher holds
// the worker directory lock. A crash may leave a session to resume or clean up.
func (r Runtime) Begin() error {
	old, err := Pending(r.Name, r.Owner)
	if err == nil {
		if old != r {
			return errors.New("worker cleanup pending on another runtime. Run worker stop before switching")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := runtimepipe.Path(r.Endpoint); err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(".", "worker-cleanup-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), cleanupFile)
}

// Finish preserves the record on failure and checks its identity again before
// clearing it. The operator can repeat worker stop to retry local cleanup.
func (r Runtime) Finish(cleanupErr error) error {
	if cleanupErr != nil {
		return fmt.Errorf("worker cleanup incomplete. Restore the original runtime and repeat worker stop %s: %w", r.Name, cleanupErr)
	}
	actual, err := Pending(r.Name, r.Owner)
	if err != nil {
		return err
	}
	if actual != r {
		return errors.New("worker cleanup record changed")
	}
	return os.Remove(cleanupFile)
}

// WatchStop cancels in-flight provider and Kubernetes requests without waiting
// for reconciliation to finish. The launcher owns the private stop file.
func WatchStop(ctx context.Context, cancel context.CancelFunc) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat("worker.stop"); !errors.Is(err, os.ErrNotExist) {
			cancel()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
