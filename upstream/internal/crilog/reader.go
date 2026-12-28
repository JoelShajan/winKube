// Package crilog reads bounded CRI stdout/stderr records from an already
// opened file. The caller is responsible for authorizing the instance.
package crilog

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
)

// Read tails logical lines including fragments. A non-nil running
// callback enables follow mode and reports when the writer has stopped.
func Read(ctx context.Context, file *os.File, tail int64, running func() bool, emit contract.LogSink) error {
	if tail == 0 {
		if running == nil {
			return nil
		}
		if _, err := file.Seek(0, io.SeekEnd); err != nil {
			return err
		}
	}
	// The writer splits records at 16 KiB. Stream even the largest
	// configured archive with a fixed-size buffer per reader.
	reader := bufio.NewReaderSize(file, 256<<10)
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
	var nextCheck time.Time
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := reader.ReadSlice('\n')
		if err == io.EOF {
			if running == nil {
				return nil
			}
			if len(line) > 0 {
				if _, err := file.Seek(-int64(len(line)), io.SeekCurrent); err != nil {
					return err
				}
				reader.Reset(file)
			}
			if time.Now().After(nextCheck) {
				if !running() {
					running = nil
					continue
				}
				nextCheck = time.Now().Add(time.Second)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
			continue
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
