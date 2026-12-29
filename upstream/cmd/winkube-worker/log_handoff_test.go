package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Simulate removal after the runtime status check but before the log read.
type retiringLogs struct {
	testProvider
	beforeOpen func()
	partial    bool
}

func (l *retiringLogs) Logs(_ context.Context, _ string, _ contract.LogOptions, emit contract.LogSink) error {
	l.beforeOpen()
	if l.partial {
		if err := emit(line("partial\n")); err != nil {
			return err
		}
	}
	return errors.New("removed")
}

func TestPreviousLogHandoff(t *testing.T) {
	for _, mode := range []string{"before status", "during open", "partial", "new attempt", "replaced Pod"} {
		t.Run(mode, func(t *testing.T) {
			p := sample()
			p.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "app", LastTerminationState: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ContainerID: "test://first"}}}}
			h, err := openHistory(t.TempDir(), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer h.close()
			rt := &snapshotRuntime{state: &cri.ContainerStatus{Id: "first", State: cri.ContainerState_CONTAINER_EXITED}}
			logs := &retiringLogs{partial: mode == "partial"}
			api := &watchedStatus{stored: p}
			w := worker{engine: "test", client: api, history: h, backend: &contract.Provider{Runtime: rt, Extensions: logs}}
			w.publishPodRoutes(p, &p.Status, members{"app": {Id: "first", State: cri.ContainerState_CONTAINER_EXITED}})
			save := func() {
				r := route{uid: string(p.UID), container: "app", id: "first", previous: "test://first"}
				if err := h.save(t.Context(), &logProvider{records: []contract.LogRecord{line("original\n")}}, r); err != nil {
					t.Fatal(err)
				}
			}
			logs.beforeOpen = save
			if mode == "before status" || mode == "new attempt" || mode == "replaced Pod" {
				save()
				rt.statusErr = errors.New("removed")
				logs.beforeOpen = func() { t.Fatal("opened removed attempt") }
			}
			if mode == "new attempt" {
				api.onRead = func() {
					w.publishPodRoutes(p, &p.Status, members{"app": {Id: "second", State: cri.ContainerState_CONTAINER_RUNNING}})
				}
			}
			if mode == "replaced Pod" {
				p.UID = "replacement"
			}
			req := httptest.NewRequest("GET", "/?previous=true", nil)
			req.SetPathValue("namespace", p.Namespace)
			req.SetPathValue("pod", p.Name)
			req.SetPathValue("container", "app")
			out := httptest.NewRecorder()
			w.logs(out, req)
			if mode == "replaced Pod" {
				if out.Code != 404 {
					t.Fatal("archive crossed Pod identity")
				}
				return
			}
			want := "original\n"
			if logs.partial {
				want = "partial\n"
			}
			if out.Code != 200 || out.Body.String() != want {
				t.Fatal(out.Code, out.Body.String())
			}
		})
	}
}
