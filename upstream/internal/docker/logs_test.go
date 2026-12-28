package docker

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
)

func frame(stream byte, data string) []byte {
	header := make([]byte, 8)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(data)))
	return append(header, data...)
}
func TestLogFrames(t *testing.T) {
	const stamp = "2026-03-01T02:03:04.123456789Z "
	large := strings.Repeat("x", 100000) + "\n"
	input := append(frame(1, stamp+large), frame(2, stamp+"warning\n")...)
	var stdout, stderr bytes.Buffer
	err := readLogFrames(bytes.NewReader(input), func(r contract.LogRecord) error {
		if r.Time.Nanosecond() != 123456789 || len(r.Data) > 32<<10 {
			t.Fatal("bad timestamp or frame size")
		}
		if r.Stream == "stderr" {
			stderr.Write(r.Data)
		} else {
			stdout.Write(r.Data)
		}
		return nil
	})
	if err != nil || stdout.String() != large || stderr.String() != "warning\n" {
		t.Fatal("bad log reconstruction", err)
	}
	stop := errors.New("limit")
	if err := readLogFrames(bytes.NewReader(input), func(contract.LogRecord) error { return stop }); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{frame(3, stamp+"a"), frame(1, "invalid"), input[:7], input[:100]} {
		if err := readLogFrames(bytes.NewReader(bad), func(contract.LogRecord) error { return nil }); err == nil {
			t.Fatal("invalid input accepted")
		}
	}
}
