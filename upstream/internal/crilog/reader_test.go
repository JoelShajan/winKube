package crilog

import (
	"context"
	"errors"
	"github.com/JoelShajan/winKube/internal/contract"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "current.log")
	data := "2026-01-01T01:02:03Z stdout F old\n2026-01-01T01:02:04.012Z stderr P part\n2026-01-01T01:02:04.013Z stderr F ial\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var buf strings.Builder
	if err := Read(t.Context(), file, 1, nil, func(r contract.LogRecord) error {
		if r.Stream != "stderr" {
			t.Fatal(r)
		}
		buf.Write(r.Data)
		return nil
	}); err != nil || buf.String() != "partial\n" {
		t.Fatal(buf.String(), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Read(ctx, file, 0, func() bool { return true }, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
