package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func (d *dockerRuntime) Dial(ctx context.Context, id string, port int32) (net.Conn, error) {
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
		if pause := d.pauseID(uid); pause != "" {
			var box inspection
			if err := d.call(ctx, "GET", "/containers/"+pause+"/json", nil, &box); err != nil {
				return nil, err
			}
			i = box
		}
		if _, ok := i.NetworkSettings.Ports[fmt.Sprintf("%d/tcp", port)]; !ok {
			return nil, fmt.Errorf("undeclared TCP port %d", port)
		}
		return d.bridgeDial(ctx, i.NetworkSettings.Networks[d.bridge.name].IPAddress, port)
	}
	return nil, errors.New("Pod network not initialized")
}

func (d *dockerRuntime) Logs(ctx context.Context, id string, o contract.LogOptions, out io.Writer) error {
	if err := d.authorize(id); err != nil {
		return err
	}
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "follow": {strconv.FormatBool(o.Follow)}, "tail": {o.Tail}, "timestamps": {strconv.FormatBool(o.Timestamps)}, "since": {strconv.FormatInt(o.Since, 10)}}
	rc, err := d.request(ctx, "GET", "/containers/"+id+"/logs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	defer rc.Close()
	return copyFrames(out, out, rc)
}

func (d *dockerRuntime) StreamExec(ctx context.Context, id string, command []string, s contract.Session) (int, error) {
	if err := d.authorize(id); err != nil {
		return 0, err
	}
	return d.stream(ctx, id, command, s)
}
func (d *dockerRuntime) stream(ctx context.Context, id string, command []string, s contract.Session) (int, error) {
	if len(command) == 0 {
		return 0, errors.New("command required")
	}
	req := map[string]any{"Cmd": command, "AttachStdout": s.Out != nil, "AttachStderr": s.Err != nil, "AttachStdin": s.In != nil, "Tty": s.TTY}
	var created struct{ ID string }
	if err := d.call(ctx, "POST", "/containers/"+id+"/exec", req, &created); err != nil {
		return 0, err
	}
	conn, err := d.dial(ctx, "", "")
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	body, _ := json.Marshal(map[string]any{"Detach": false, "Tty": s.TTY})
	start, err := http.NewRequestWithContext(ctx, "POST", "http://docker/v1.47/exec/"+created.ID+"/start", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	start.Header.Set("Content-Type", "application/json")
	start.Header.Set("Connection", "Upgrade")
	start.Header.Set("Upgrade", "tcp")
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
			_, _ = io.Copy(conn, s.In)
			if half, ok := conn.(interface{ CloseWrite() error }); ok {
				_ = half.CloseWrite()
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
	var result struct {
		Running  bool
		ExitCode int
	}
	for n := 0; n < 30; n++ {
		if err = d.call(ctx, "GET", "/exec/"+created.ID+"/json", nil, &result); err != nil {
			return 0, err
		}
		if !result.Running {
			return result.ExitCode, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0, errors.New("exec exit code unavailable")
}

type cappedBuffer struct{ buffer bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := min(len(p), 64*1024-b.buffer.Len())
	_, _ = b.buffer.Write(p[:n])
	return len(p), nil
}
func (d *dockerRuntime) ExecSync(ctx context.Context, r *cri.ExecSyncRequest) (*cri.ExecSyncResponse, error) {
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(r.Timeout)*time.Second)
		defer cancel()
	}
	var out, stderr cappedBuffer
	code, err := d.StreamExec(ctx, r.ContainerId, r.Cmd, contract.Session{Out: &out, Err: &stderr})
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
