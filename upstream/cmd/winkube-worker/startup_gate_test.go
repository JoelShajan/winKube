package main

import (
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
)

func TestSupervisorGate(t *testing.T) {
	for _, s := range []string{"", "ready", "stop!\n", "ready\n"} {
		if (awaitSupervisor(strings.NewReader(s)) == nil) != (s == "ready\n") {
			t.Fatalf("unexpected grant for %q", s)
		}
	}
}

func TestWaitingContainerReportsNotStarted(t *testing.T) {
	s := waitingStatus(v1.Container{Name: "app"}, "PodInitializing", "")
	if s.Started == nil || *s.Started || s.Ready || s.State.Waiting == nil {
		t.Fatal(s)
	}
}
