package external

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/crilog"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type logFiles struct {
	root  *os.Root
	dir   string
	mu    sync.RWMutex
	paths map[string]string
}

func openLogs(dir string) (*logFiles, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(absolute, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(absolute)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("invalid runtime log directory")
	}
	root, err := os.OpenRoot(absolute)
	if err != nil {
		return nil, err
	}
	return &logFiles{root: root, dir: absolute, paths: map[string]string{}}, nil
}
func (f *logFiles) close() { _ = f.root.Close() }

// Never open a runtime-supplied path. Regenerate our assigned CRI log
// filename from the authorized Pod and attempt during rediscovery.
func logName(uid string, m *cri.ContainerMetadata) string {
	h := sha256.Sum256([]byte(uid + "\x00" + m.Name))
	return fmt.Sprintf("%x-%d.log", h[:16], m.Attempt)
}
func (f *logFiles) track(id, path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths[id] = path
}
func (f *logFiles) path(id string) string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.paths[id]
}
func (f *logFiles) owns(id string) bool { return f.path(id) != "" }
func (f *logFiles) forget(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := f.paths[id]
	if name == "" {
		return nil
	}
	if err := f.root.Remove(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	delete(f.paths, id)
	return nil
}

// Logs reads the file assigned to an owned attempt. A runtime response
// cannot supply an alternate host path.
func (c *client) Logs(ctx context.Context, id string, opt contract.LogOptions, emit contract.LogSink) error {
	path := c.files.path(id)
	if path == "" {
		return errors.New("unknown log target")
	}
	file, err := c.files.root.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("invalid runtime log file")
	}
	var running func() bool
	if opt.Follow {
		running = func() bool {
			state, err := c.ContainerStatus(ctx, &cri.ContainerStatusRequest{ContainerId: id})
			return err == nil && state.GetStatus().GetState() == cri.ContainerState_CONTAINER_RUNNING
		}
	}
	return crilog.Read(ctx, file, opt.Tail, running, emit)
}
