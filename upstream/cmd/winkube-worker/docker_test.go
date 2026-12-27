package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOnlyOwnedLoopbackBindings(t *testing.T) {
	backend := dockerRuntime{owner: "one", client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Query().Get("filters"), "io.winkube.cluster=one") {
			t.Fatal("unscoped container request")
		}
		// A backend may return more than we requested. Verify the label again.
		const data = `[
            {"Id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","State":"running",
             "Labels":{"io.winkube.pod":"abc","io.winkube.cluster":"one","io.winkube.attempt":"2"},
             "Ports":[{"IP":"127.0.0.1","Type":"tcp","PrivatePort":80,"PublicPort":12345},
                      {"IP":"0.0.0.0","Type":"tcp","PrivatePort":80,"PublicPort":45678}]},
            {"Id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
             "Labels":{"io.winkube.pod":"other","io.winkube.cluster":"two","io.winkube.attempt":"0"}}
        ]`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})}}
	items, err := backend.List(context.Background())
	if err != nil || len(items) != 1 || items["abc"].Address != "127.0.0.1:12345" || items["abc"].Attempt != 2 {
		t.Fatal(items, err)
	}
	if _, err := backend.Dial(context.Background(), items["abc"], 443); err == nil {
		t.Fatal("unexpected port accepted")
	}
}

func TestRemoteEngineRejected(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "tcp://example.invalid:1234")
	if _, err := newDocker(context.Background(), "test"); err == nil {
		t.Fatal("expected a local engine")
	}
}
