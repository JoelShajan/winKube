package enrollment

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestCleanupJournal(t *testing.T) {
	t.Chdir(t.TempDir())
	session := Runtime{Name: "wk-lab", Owner: "first", Engine: "docker", Endpoint: "npipe:////./pipe/original"}
	if err := session.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := session.Begin(); err != nil {
		t.Fatal("same runtime cannot resume", err)
	}
	for _, other := range []Runtime{
		{session.Name, "new", session.Engine, session.Endpoint},
		{"wk-other", session.Owner, session.Engine, session.Endpoint},
		{session.Name, session.Owner, "cri", session.Endpoint},
		{session.Name, session.Owner, session.Engine, "npipe:////./pipe/other"},
	} {
		if other.Begin() == nil || other.Finish(nil) == nil {
			t.Fatal("replaced another session")
		}
	}
	if err := session.Finish(context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("lost provider error", err)
	}
	saved, err := Pending(session.Name, session.Owner)
	if err != nil || saved != session {
		t.Fatal("lost cleanup identity", err)
	}
	if err := saved.Finish(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Pending(session.Name, session.Owner); !os.IsNotExist(err) {
		t.Fatal("completed marker remains", err)
	}
	session.Endpoint = "tcp://example.invalid"
	if session.Begin() == nil {
		t.Fatal("saved a remote endpoint")
	}
	if err := os.WriteFile(cleanupFile, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if saved.Begin() == nil || saved.Finish(nil) == nil {
		t.Fatal("ignored corrupt cleanup record")
	}
}

func TestStopCancelsOutstandingRequest(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	call, end := context.WithTimeout(ctx, 2*time.Minute)
	defer end()
	done := make(chan struct{})
	go func() { defer close(done); WatchStop(ctx, cancel) }()
	if err := os.WriteFile("worker.stop", nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-call.Done():
		if call.Err() != context.Canceled {
			t.Fatal(call.Err())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stop did not interrupt the active call")
	}
	<-done
}
