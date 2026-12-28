package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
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
	if tail == 0 {
		return nil
	}
	// The writer splits records at 16 KiB. Stream even the largest
	// configured archive with a fixed-size buffer per reader.
	reader := bufio.NewReaderSize(file, 32<<10)
	skip := int64(0)
	if tail > 0 {
		partial := false
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			line, err := reader.ReadSlice('\n')
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			_, _, flag, _, err := splitRecord(line)
			if err != nil {
				return err
			}
			partial = flag == 'P'
			if !partial {
				skip++
			}
		}
		if partial {
			skip++
		}
		skip -= tail
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		reader.Reset(file)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := reader.ReadSlice('\n')
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		stamp, stream, flag, msg, err := splitRecord(line)
		if err != nil {
			return err
		}
		if skip > 0 {
			if flag == 'F' {
				skip--
			}
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, string(stamp))
		if err != nil {
			return err
		}
		if flag == 'P' {
			msg = msg[:len(msg)-1]
		}
		if err := emit(contract.LogRecord{Time: t, Stream: string(stream), Data: msg}); err != nil {
			return err
		}
	}
}

func splitRecord(line []byte) (stamp, stream []byte, flag byte, msg []byte, err error) {
	stamp, rest, _ := bytes.Cut(line, []byte(" "))
	stream, rest, _ = bytes.Cut(rest, []byte(" "))
	if len(rest) < 3 || rest[1] != ' ' || (rest[0] != 'P' && rest[0] != 'F') || (string(stream) != "stdout" && string(stream) != "stderr") {
		return nil, nil, 0, nil, errors.New("invalid archived record")
	}
	return stamp, stream, rest[0], rest[2:], nil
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
