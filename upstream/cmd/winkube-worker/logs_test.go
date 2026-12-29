package main

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

var instant = time.Date(2026, 3, 1, 2, 3, 4, 5, time.UTC)

type logProvider struct {
	testProvider
	records []contract.LogRecord
	calls   int
	failure error
}

func (p *logProvider) Logs(_ context.Context, _ string, _ contract.LogOptions, emit contract.LogSink) error {
	p.calls++
	for _, r := range p.records {
		if err := emit(r); err != nil {
			return err
		}
	}
	return p.failure
}

func line(data string) contract.LogRecord {
	return contract.LogRecord{Time: instant, Stream: "stdout", Data: []byte(data)}
}

func TestLogOptions(t *testing.T) {
	for _, raw := range []string{"limitBytes=-1", "tailLines=bad", "sinceSeconds=-2", "follow=maybe", "sinceTime=later", "sinceTime=bad&sinceSeconds=1", "stream=bad"} {
		q, _ := url.ParseQuery(raw)
		if _, err := parseLogs(q, instant); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, tc := range []struct{ query, want string }{
		{"", "before\nafter\n"}, {"limitBytes=4", "befo"}, {"limitBytes=7", "before\n"}, {"stream=Stderr", "after\n"},
		{"timestamps=true&limitBytes=10", "2026-03-01"}, {"sinceSeconds=1", "after\n"}, {"sinceTime=2026-03-01T02:03:04Z", "after\n"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			values, _ := url.ParseQuery(tc.query)
			opt, err := parseLogs(values, instant)
			if err != nil {
				t.Fatal(err)
			}
			var b bytes.Buffer
			emit := opt.sink(&b)
			for _, r := range []contract.LogRecord{{Time: instant.Add(-2 * time.Second), Stream: "stdout", Data: []byte("before\n")}, {Time: instant, Stream: "stderr", Data: []byte("after\n")}} {
				if err := emit(r); errors.Is(err, errLimit) {
					break
				} else if err != nil {
					t.Fatal(err)
				}
			}
			if b.String() != tc.want {
				t.Fatalf("got %q", b.String())
			}
		})
	}
}

func TestHistoryRetentionAndIsolation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	h, err := openHistory(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	r := route{uid: "one", container: "app", id: "current", previous: "test://old"}
	fake := &logProvider{records: []contract.LogRecord{line("one\n"), line("part"), line("ial\n"), line("last")}}
	if err := h.save(ctx, fake, r); err != nil {
		t.Fatal(err)
	}
	for tail, want := range map[int64]string{-1: "one\npartial\nlast", 0: "", 1: "last", 2: "partial\nlast", 3: "one\npartial\nlast"} {
		var b bytes.Buffer
		if err := h.read(ctx, r, tail, logQuery{limit: -1}.sink(&b)); err != nil || b.String() != want {
			t.Fatal(tail, err, b.String())
		}
	}
	w := worker{history: h, engine: "test", routes: map[string]route{"ns/pod/app": r}, backend: &contract.Provider{Extensions: fake}}
	req := httptest.NewRequest("GET", "/?previous=true&tailLines=2&limitBytes=6", nil)
	for k, v := range map[string]string{"namespace": "ns", "pod": "pod", "container": "app"} {
		req.SetPathValue(k, v)
	}
	out := httptest.NewRecorder()
	w.serveLogs(out, req, r)
	if out.Code != 200 || out.Body.String() != "partia" || fake.calls != 1 {
		t.Fatal(out.Code, out.Body.String())
	}
	for _, other := range []route{{uid: "two", container: r.container, previous: r.previous}, {uid: r.uid, container: "side", previous: r.previous}, {uid: r.uid, container: r.container, previous: "test://new"}} {
		if err := h.read(ctx, other, -1, nil); !errors.Is(err, errNoHistory) {
			t.Fatal("wrong archive selected")
		}
	}
	next := r
	next.previous = "test://new"
	fake.records = []contract.LogRecord{line("updated\n")}
	if err := h.save(ctx, fake, next); err != nil {
		t.Fatal(err)
	}
	if _, err := h.root.Stat(r.file()); !os.IsNotExist(err) {
		t.Fatal("old archive survived")
	}
	if err := h.root.WriteFile("unrelated.log", []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	w.forgetLogs(r.uid)
	if _, err := h.root.Stat(next.file()); !os.IsNotExist(err) {
		t.Fatal("archive leaked")
	}
	if _, err := h.root.Stat("unrelated.log"); err != nil {
		t.Fatal(err)
	}
}

func TestLogRotation(t *testing.T) {
	b := logWindow{limit: 120}
	for range 100 {
		if err := b.append(line("old\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.append(line("latest\n")); err != nil {
		t.Fatal(err)
	}
	if b.data.Len() > 120 || !strings.HasSuffix(b.data.String(), " stdout F latest\n") || !strings.HasPrefix(b.data.String(), "2026-") {
		t.Fatal(b.data.String())
	}
}

func TestArchiveFailureAllowsRestart(t *testing.T) {
	h, err := openHistory(t.TempDir(), 256)
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	recorder := record.NewFakeRecorder(4)
	fake := &logProvider{failure: errors.New("sensitive provider response")}
	w := worker{engine: "test", history: h, events: &eventReporter{recorder: recorder}, backend: &contract.Provider{Extensions: fake}, lifetime: t.Context()}
	p := sample()
	c := p.Spec.Containers[0]
	i := &cri.Container{Id: "abc", Metadata: &cri.ContainerMetadata{Attempt: 3}}
	s := new(slot)
	if w.archived(s, p, c, i) {
		t.Fatal("expected async copy")
	}
	deadline := time.Now().Add(3 * time.Second)
	for !w.archived(s, p, c, i) {
		if time.Now().After(deadline) {
			t.Fatal("archive hung")
		}
		time.Sleep(time.Millisecond)
	}
	w.startFailed(p, c, 3, &failure{reason: "FailedMount", message: "sensitive provider response"})
	for _, reason := range []string{"LogArchiveFailed", "FailedMount", "BackOff"} {
		select {
		case msg := <-recorder.Events:
			if !strings.HasPrefix(msg, v1.EventTypeWarning+" "+reason+" ") || strings.Contains(msg, "sensitive") {
				t.Fatal(msg)
			}
		default:
			t.Fatal("missing event", reason)
		}
	}
}
