package docker

import (
	"strings"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
)

func TestTerminalLogs(t *testing.T) {
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	line := strings.Repeat("abc", 8192)
	input := stamp + " " + line + "\r\n" + stamp + " partial"
	var out strings.Builder
	if err := readDockerLogs(strings.NewReader(input), func(r contract.LogRecord) error {
		if r.Time.Format(time.RFC3339Nano) != stamp || r.Stream != "stdout" {
			t.Fatal("lost terminal record metadata")
		}
		out.Write(r.Data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if out.String() != line+"\r\npartial" {
		t.Fatal("terminal output changed")
	}
	if readDockerLogs(strings.NewReader("2026 invalid\n"), func(contract.LogRecord) error { return nil }) == nil {
		t.Fatal("missing timestamp accepted")
	}
}
