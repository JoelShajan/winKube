package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// A Windows message pipe flushes its handle during CloseWrite. Full close
// must not release that handle until the flush returns. Cancellation still
// interrupts pending reads and writes without waiting for the input pump.
type streamShutdown struct {
	conn             net.Conn
	mu               sync.Mutex
	flushing, closed bool
}

func (s *streamShutdown) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	flushing := s.flushing
	s.mu.Unlock()
	if flushing {
		_ = s.conn.SetDeadline(time.Now())
	} else {
		_ = s.conn.Close()
	}
}

func (s *streamShutdown) finishInput() {
	half, ok := s.conn.(interface{ CloseWrite() error })
	if !ok {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.flushing = true
	s.mu.Unlock()
	_ = half.CloseWrite()
	s.mu.Lock()
	s.flushing = false
	closePending := s.closed
	s.mu.Unlock()
	if closePending {
		_ = s.conn.Close()
	}
}

// A namespace holder has no application image. When the Pod declares no
// TCP ports, preserve the image fallback used during container creation.
// Resolve the owned attempt's immutable image ID, never a mutable tag.
func (d *dockerRuntime) declaredPort(ctx context.Context, network inspection, image string, port int32) bool {
	key := fmt.Sprintf("%d/tcp", port)
	if len(network.NetworkSettings.Ports) > 0 {
		_, ok := network.NetworkSettings.Ports[key]
		return ok
	}
	if image == "" {
		return false
	}
	im, err := d.inspectImage(ctx, image)
	if err != nil || im.ID != image {
		return false
	}
	ports, err := exposedPorts(&cri.PodSandboxConfig{}, im)
	return err == nil && ports[key] != nil
}

// Dial connects to a port in the owned container's network namespace.
func (b *bridgeProvider) Dial(ctx context.Context, id string, port int32) (net.Conn, error) {
	d := b.engine
	if port < 1 || port > 65535 {
		return nil, errors.New("invalid port")
	}
	i, err := d.inspect(ctx, id)
	if err != nil {
		return nil, err
	}
	if d.bridge != nil {
		d.mu.Lock()
		uid := d.owned[id]
		d.mu.Unlock()
		image := i.Image
		nodeMode := i.HostConfig.NetworkMode
		if pause := d.pauseID(uid); pause != "" {
			var box inspection
			if err := d.call(ctx, "GET", "/containers/"+pause+"/json", nil, &box); err != nil {
				return nil, err
			}
			i = box
		}
		if !d.declaredPort(ctx, i, image, port) {
			return nil, fmt.Errorf("undeclared TCP port %d", port)
		}
		ip := i.NetworkSettings.Networks[d.bridge.name].IPAddress
		if i.Config.Labels[contract.NodeNetwork] == "true" {
			node := d.bridge.nodes[i.Config.Labels[contract.Node]]
			if node.id == "" || nodeMode != "container:"+node.id || i.Config.Labels[ownerKey] != d.owner || i.Config.Labels[pauseKey] != uid {
				return nil, errors.New("node attachment changed")
			}
			ip = node.ip
		}
		return d.bridgeDial(ctx, ip, port)
	}
	return nil, errors.New("Pod network not initialized")
}

// StreamExec connects the requested streams to a Docker exec session and
// returns the process exit code separately from transport errors.
func (d *dockerRuntime) StreamExec(ctx context.Context, id string, command []string, s contract.Session) (int, error) {
	if err := d.authorize(id); err != nil {
		return 0, err
	}
	return d.stream(ctx, id, command, s)
}
func (d *dockerRuntime) stream(ctx context.Context, id string, command []string, s contract.Session) (int, error) {
	return d.runExec(ctx, id, command, s, nil)
}

func (d *dockerRuntime) runExec(ctx context.Context, id string, command []string, s contract.Session, slot *execSlot) (int, error) {
	if len(command) == 0 {
		return 0, errors.New("command required")
	}
	req := map[string]any{"Cmd": command, "AttachStdout": s.Out != nil, "AttachStderr": s.Err != nil, "AttachStdin": s.In != nil, "Tty": s.TTY}
	var created struct{ ID string }
	if err := d.call(ctx, "POST", "/containers/"+id+"/exec", req, &created); err != nil {
		return 0, err
	}
	if _, err := hex.DecodeString(created.ID); err != nil || len(created.ID) != 64 {
		return 0, errors.New("invalid exec identity")
	}
	conn, err := d.dial(ctx, "", "")
	if err != nil {
		return 0, err
	}
	shutdown := &streamShutdown{conn: conn}
	defer shutdown.close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, shutdown.close)
	defer stop()
	body, _ := json.Marshal(map[string]any{"Detach": false, "Tty": s.TTY})
	start, err := http.NewRequestWithContext(ctx, "POST", "http://docker/v1.47/exec/"+created.ID+"/start", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	start.Header.Set("Content-Type", "application/json")
	start.Header.Set("Connection", "Upgrade")
	start.Header.Set("Upgrade", "tcp")
	if slot != nil {
		// A failed write can still reach the engine. Retain the ID until
		// the final inspection confirms that the command has exited.
		slot.id = created.ID
	}
	if err = start.Write(conn); err != nil {
		return 0, err
	}
	input := bufio.NewReader(conn)
	resp, err := http.ReadResponse(input, start)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != 101 {
		return 0, fmt.Errorf("exec upgrade failed: %s", resp.Status)
	}
	if s.In != nil {
		go func() {
			if _, err := io.Copy(conn, s.In); err == nil && ctx.Err() == nil {
				shutdown.finishInput()
			}
		}()
	}
	if s.Resize != nil {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case sz, ok := <-s.Resize:
					if !ok {
						return
					}
					_ = d.call(ctx, "POST", fmt.Sprintf("/exec/%s/resize?h=%d&w=%d", created.ID, sz.Height, sz.Width), nil, nil)
				}
			}
		}()
	}
	if s.Out == nil {
		s.Out = io.Discard
	}
	if s.Err == nil {
		s.Err = io.Discard
	}
	if s.TTY {
		_, err = io.Copy(s.Out, input)
	} else {
		err = copyFrames(s.Out, s.Err, input)
	}
	if err != nil {
		return 0, err
	}
	for n := 0; n < 30; n++ {
		var result execState
		if err = d.call(ctx, "GET", "/exec/"+created.ID+"/json", nil, &result); err != nil {
			return 0, err
		}
		if result.exited(created.ID, id) {
			if slot != nil {
				slot.id = ""
			}
			return *result.ExitCode, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0, errors.New("exec exit code unavailable")
}

type cappedBuffer struct{ buffer bytes.Buffer }

// Write retains at most 64 KiB and accepts the remainder so the producer
// can finish even when a probe emits more output than the worker retains.
func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := min(len(p), 64*1024-b.buffer.Len())
	_, _ = b.buffer.Write(p[:n])
	return len(p), nil
}

// ExecSync captures bounded stdout and stderr for the lifetime of a probe.
func (d *dockerRuntime) ExecSync(ctx context.Context, r *cri.ExecSyncRequest) (*cri.ExecSyncResponse, error) {
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(r.Timeout)*time.Second)
		defer cancel()
	}
	var out, stderr cappedBuffer
	key, slot, err := d.reserveExec(ctx, r.ContainerId, r.Cmd)
	if err != nil {
		return nil, err
	}
	defer d.releaseExec(key, slot)
	if err := d.checkPreviousExec(ctx, key, slot); err != nil {
		return nil, err
	}
	code, err := d.runExec(ctx, r.ContainerId, r.Cmd, contract.Session{Out: &out, Err: &stderr}, slot)
	if err != nil {
		return nil, err
	}
	return &cri.ExecSyncResponse{Stdout: out.buffer.Bytes(), Stderr: stderr.buffer.Bytes(), ExitCode: int32(code)}, nil
}

// Docker multiplexes stdout and stderr with an eight-byte header for non-TTY containers.
func copyFrames(stdout, stderr io.Writer, in io.Reader) error {
	var header [8]byte
	for {
		if _, err := io.ReadFull(in, header[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if header[0] != 1 && header[0] != 2 {
			return errors.New("unexpected Docker stream")
		}
		out := stdout
		if header[0] == 2 {
			out = stderr
		}
		if _, err := io.CopyN(out, in, int64(binary.BigEndian.Uint32(header[4:]))); err != nil {
			return err
		}
		if f, ok := out.(http.Flusher); ok {
			f.Flush()
		}
	}
}
