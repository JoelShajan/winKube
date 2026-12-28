package runtimepipe

import (
	"net"
	"testing"

	"golang.org/x/sys/windows"
)

func TestOwnerPolicy(t *testing.T) {
	sid := func(value string) *windows.SID {
		t.Helper()
		s, err := windows.StringToSid(value)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	user := sid("S-1-5-21-1-2-3-1000")
	for _, tc := range []struct {
		name  string
		owner *windows.SID
		want  bool
	}{
		{"current account", sid("S-1-5-21-1-2-3-1000"), true},
		{"LocalSystem", sid("S-1-5-18"), true},
		{"Administrators", sid("S-1-5-32-544"), true},
		{"other account", sid("S-1-5-21-1-2-3-1001"), false},
		{"Users", sid("S-1-5-32-545"), false},
		{"missing", nil, false},
	} {
		if trusted(tc.owner, user) != tc.want {
			t.Errorf("unexpected trust decision for %s", tc.name)
		}
	}
}

func TestMissingPipeHandle(t *testing.T) {
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	if verify(left) == nil {
		t.Fatal("accepted a connection without an inspectable pipe handle")
	}
}

func TestDialRejectsUnvalidatedPaths(t *testing.T) {
	for _, path := range []string{`\\remote\pipe\example`, `\\.\pipe\a\b`, `\\.\pipe\..`, `C:\example`} {
		if conn, err := Dial(t.Context(), path); err == nil {
			conn.Close()
			t.Fatal("expected a local runtime pipe")
		}
	}
}
