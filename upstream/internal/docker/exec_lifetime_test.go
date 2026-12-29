package docker

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
)

func TestExecLifetime(t *testing.T) {
	d := dockerRuntime{owned: map[string]string{"one": "pod", "two": "pod"}}
	cmd := []string{"check", "a b"}
	key, slot, err := d.reserveExec(t.Context(), "one", cmd)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := d.reserveExec(cancelled, "one", cmd); !errors.Is(err, context.Canceled) {
		t.Fatal("concurrent launch admitted", err)
	}
	for _, other := range []struct {
		id   string
		argv []string
	}{
		{"one", []string{"check", "a", "b"}},
		{"two", cmd},
	} {
		k, s, err := d.reserveExec(t.Context(), other.id, other.argv)
		if err != nil || k == key {
			t.Fatal("unrelated command blocked", err)
		}
		d.releaseExec(k, s)
	}
	slot.id = "prior"
	d.releaseExec(key, slot)
	for _, tc := range []struct {
		body  string
		allow bool
	}{
		{`{"ID":"prior","ContainerID":"one","Running":true,"ExitCode":0}`, false},
		{`{"ID":"prior","ContainerID":"one","Running":false,"ExitCode":null}`, false},
		{`{"ID":"prior","ContainerID":"other","Running":false,"ExitCode":0}`, false},
		{`{"ID":"foreign","ContainerID":"one","Running":false,"ExitCode":0}`, false},
		{`{"ID":"prior","ContainerID":"one","ExitCode":0}`, false},
		{`{"ID":"prior","ContainerID":"one","Running":false,"ExitCode":1}`, true},
	} {
		d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Path != "/v1.47/exec/prior/json" {
				t.Fatal("unexpected exec request")
			}
			return engineReply(200, tc.body), nil
		})}
		k, s, err := d.reserveExec(t.Context(), "one", cmd)
		if err != nil || s.id != "prior" {
			t.Fatal("lost exec identity", err)
		}
		if err = d.checkPreviousExec(t.Context(), k, s); (err == nil) != tc.allow {
			t.Fatal(tc.body, err)
		}
		d.releaseExec(k, s)
	}
	if len(d.execs) != 0 {
		t.Fatal("retained completed exec")
	}
}

func TestConcurrentExecReservations(t *testing.T) {
	d := dockerRuntime{owned: map[string]string{"one": "pod"}}
	var active atomic.Int32
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			key, slot, err := d.reserveExec(t.Context(), "one", []string{"check"})
			if err != nil {
				t.Error(err)
				return
			}
			defer d.releaseExec(key, slot)
			if active.Add(1) != 1 {
				t.Error("two holders for the same command")
			}
			active.Add(-1)
		})
	}
	wg.Wait()
	if len(d.execs) != 0 {
		t.Fatal("unreleased reservations")
	}
}
