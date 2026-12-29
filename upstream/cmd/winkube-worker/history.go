package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/crilog"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Keep one completed attempt per member in the cluster's private directory.
// Only opaque keys derived from runtime identities reach the filesystem.
type logHistory struct {
	sweep time.Time
	root  *os.Root
	limit int
}

var errNoHistory = errors.New("previous log unavailable")
var archiveName = regexp.MustCompile("^[0-9a-f]{32}-[0-9a-f]{32}-[0-9a-f]{32}[.](log|tmp)$")

func logKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", sum[:16])
}
func (r route) prefix() string { return logKey(r.uid) + "-" + logKey(r.container) + "-" }
func (r route) file() string   { return r.prefix() + logKey(r.previous) + ".log" }

func openHistory(dir string, limit int) (*logHistory, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("invalid Pod log directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &logHistory{root: root, limit: limit}, nil
}
func (h *logHistory) close() { _ = h.root.Close() }

// Drop the oldest complete CRI records at the size boundary. F ends a
// line, P continues a line split by the provider.
type logWindow struct {
	data  bytes.Buffer
	limit int
}

func (b *logWindow) append(r contract.LogRecord) error {
	if r.Stream != "stdout" && r.Stream != "stderr" {
		return errors.New("invalid provider stream")
	}
	for len(r.Data) > 0 {
		n := min(len(r.Data), 16<<10)
		flag := " P "
		if i := bytes.IndexByte(r.Data[:n], '\n'); i >= 0 {
			n = i + 1
			flag = " F "
		}
		b.data.Write(r.Time.UTC().AppendFormat(nil, time.RFC3339Nano))
		b.data.WriteString(" " + r.Stream + flag)
		b.data.Write(r.Data[:n])
		if flag == " P " {
			b.data.WriteByte('\n')
		}
		r.Data = r.Data[n:]
		for b.data.Len() > b.limit {
			b.data.Next(bytes.IndexByte(b.data.Bytes(), '\n') + 1)
		}
	}
	return nil
}

// Keep the tail of the completed attempt. Publish it by rename so a concurrent
// request for previous logs cannot observe an incomplete archive.
func (h *logHistory) save(ctx context.Context, backend contract.Extensions, r route) error {
	window := logWindow{limit: h.limit}
	if err := backend.Logs(ctx, r.id, contract.LogOptions{Tail: -1}, window.append); err != nil {
		return err
	}
	name := r.file()
	tmp := strings.TrimSuffix(name, ".log") + ".tmp"
	if err := h.root.WriteFile(tmp, window.data.Bytes(), 0600); err != nil {
		return err
	}
	if err := h.root.Rename(tmp, name); err != nil {
		_ = h.root.Remove(tmp)
		return err
	}
	prefix := r.prefix()
	return h.prune(func(key string) bool { return strings.HasPrefix(key, prefix) && key != name })
}
func (h *logHistory) prune(remove func(string) bool) error {
	dir, err := h.root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		key := entry.Name()
		if !entry.IsDir() && archiveName.MatchString(key) && remove(key) {
			if err := h.root.Remove(key); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

// save publishes only complete archives. The temporary file is never a
// valid source, even while the runtime is removing the old container.
func (h *logHistory) available(r route) bool {
	if h == nil || r.previous == "" {
		return false
	}
	info, err := h.root.Stat(r.file())
	return err == nil && info.Mode().IsRegular()
}

func (h *logHistory) read(ctx context.Context, r route, tail int64, emit contract.LogSink) error {
	if h == nil || r.previous == "" {
		return errNoHistory
	}
	file, err := h.root.Open(r.file())
	if os.IsNotExist(err) {
		return errNoHistory
	}
	if err != nil {
		return err
	}
	defer file.Close()
	return crilog.Read(ctx, file, tail, nil, emit)
}

func (w *worker) forgetLogs(uid string) {
	if w.history == nil {
		return
	}
	prefix := logKey(uid) + "-"
	if err := w.history.prune(func(key string) bool { return strings.HasPrefix(key, prefix) }); err != nil {
		log.Print("Pod log cleanup failed")
	}
}

// Copy while the stopped instance still exists. A slow provider must not
// delay the reconciliation of other Pods. Failure must not prevent restart.
func (w *worker) archived(s *slot, p *v1.Pod, c v1.Container, i *cri.Container) bool {
	if w.history == nil || s.archivedID == i.Id {
		return true
	}
	if s.archive == nil {
		done := make(chan error, 1)
		s.archive = done
		r := route{container: c.Name, uid: string(p.UID), id: i.Id, previous: w.engine + "://" + i.Id}
		go func() {
			ctx, cancel := context.WithTimeout(w.lifetime, 10*time.Second)
			defer cancel()
			done <- w.history.save(ctx, w.backend, r)
		}()
		return false
	}
	select {
	case err := <-s.archive:
		s.archive = nil
		s.archivedID = i.Id
		if err != nil {
			w.event(p, c, i.Metadata.Attempt, v1.EventTypeWarning, "LogArchiveFailed", "Previous container log could not be saved")
		}
		return true
	default:
		return false
	}
}
