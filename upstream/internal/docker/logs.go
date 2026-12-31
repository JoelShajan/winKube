package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
)

// Logs preserves stream identity and timestamps for the worker's log handler.
// The callback must consume each fragment before it returns.
func (d *dockerRuntime) Logs(ctx context.Context, id string, o contract.LogOptions, emit contract.LogSink) error {
	if err := d.authorize(id); err != nil {
		return err
	}
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}, "follow": {strconv.FormatBool(o.Follow)}}
	if o.Tail >= 0 {
		q.Set("tail", strconv.FormatInt(o.Tail, 10))
	}
	if !o.Since.IsZero() {
		q.Set("since", fmt.Sprintf("%d.%09d", o.Since.Unix(), o.Since.Nanosecond()))
	}
	rc, err := d.request(ctx, "GET", "/containers/"+id+"/logs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	defer rc.Close()
	return readDockerLogs(rc, emit)
}

// Docker returns a single raw stream for a TTY. With timestamps enabled,
// each raw record starts with the year, while a framed stream starts with
// the binary stdout or stderr tag. This also works after worker recovery.
func readDockerLogs(in io.Reader, emit contract.LogSink) error {
	r := bufio.NewReader(in)
	first, err := r.Peek(1)
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	if first[0] < '0' || first[0] > '9' {
		return readLogFrames(r, emit)
	}
	rec := contract.LogRecord{Stream: "stdout"}
	for {
		line, err := r.ReadSlice('\n')
		if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
			return err
		}
		if len(line) == 0 {
			return nil
		}
		if rec.Time.IsZero() {
			stamp, data, ok := bytes.Cut(line, []byte(" "))
			if !ok {
				return errors.New("missing terminal log timestamp")
			}
			t, e := time.Parse(time.RFC3339Nano, string(stamp))
			if e != nil {
				return errors.New("invalid terminal log timestamp")
			}
			rec.Time = t
			line = data
		}
		rec.Data = line
		if e := emit(rec); e != nil {
			return e
		}
		if err == io.EOF {
			return nil
		}
		if err == nil {
			rec.Time = time.Time{}
		}
	}
}

// Docker multiplexes timestamped lines in stdout/stderr frames. Stream
// large frames in bounded fragments instead of allocating the frame size.
func readLogFrames(in io.Reader, emit contract.LogSink) error {
	var header [8]byte
	buf := make([]byte, 32<<10)
	for {
		if _, err := io.ReadFull(in, header[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		rec := contract.LogRecord{}
		switch header[0] {
		case 1:
			rec.Stream = "stdout"
		case 2:
			rec.Stream = "stderr"
		default:
			return errors.New("invalid log stream")
		}
		left := int64(binary.BigEndian.Uint32(header[4:]))
		for left > 0 {
			n, err := io.ReadFull(in, buf[:min(left, int64(len(buf)))])
			if err != nil {
				return err
			}
			left -= int64(n)
			chunk := buf[:n]
			if rec.Time.IsZero() {
				stamp, data, ok := bytes.Cut(chunk, []byte(" "))
				if !ok {
					return errors.New("missing log timestamp")
				}
				rec.Time, err = time.Parse(time.RFC3339Nano, string(stamp))
				if err != nil {
					return errors.New("invalid log timestamp")
				}
				chunk = data
			}
			rec.Data = chunk
			if err := emit(rec); err != nil {
				return err
			}
		}
	}
}
