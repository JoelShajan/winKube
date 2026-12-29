package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type messageProvider struct {
	testProvider
	text, file string
	err        error
	calls      int
}

func (m *messageProvider) Capabilities() contract.Features {
	return contract.Features{TerminationFile: true}
}
func (m *messageProvider) ReadTerminationMessage(context.Context, string) string { return m.file }
func (m *messageProvider) Logs(_ context.Context, id string, o contract.LogOptions, sink contract.LogSink) error {
	m.calls++
	if id != "attempt" || o.Tail != 80 || o.Follow {
		return errors.New("unexpected log request")
	}
	if err := sink(contract.LogRecord{Data: []byte(m.text)}); err != nil {
		return err
	}
	return m.err
}

func TestTerminationMessages(t *testing.T) {
	m := &messageProvider{text: "private application output"}
	w := worker{backend: &contract.Provider{Extensions: m}}
	p := sample()
	c := p.Spec.Containers[0]
	state := &cri.ContainerStatus{Id: "attempt", ExitCode: 1, Message: "runtime diagnostic"}
	read := func() string { return w.terminationMessage(t.Context(), p, c, state) }
	if read() != "" || m.calls != 0 {
		t.Fatal("exposed logs without opt-in")
	}
	c.TerminationMessagePolicy = v1.TerminationMessageFallbackToLogsOnError
	state.ExitCode = 0
	if read() != "" || m.calls != 0 {
		t.Fatal("exposed logs on success")
	}
	state.ExitCode = 1
	m.file = strings.Repeat("a", 6000) + "done"
	if got := read(); len(got) != 4096 || !strings.HasSuffix(got, "done") || m.calls != 0 {
		t.Fatal("file precedence or truncation")
	}
	p.Spec.InitContainers = make([]v1.Container, 5)
	if len(read()) != 2048 {
		t.Fatal("ignored aggregate limit")
	}
	m.file = ""
	m.text = strings.Repeat("x\n", 120)
	if read() != strings.Repeat("x\n", 80) {
		t.Fatal("incorrect tail line count")
	}
	m.text = strings.Repeat("€", 5000)
	if got := read(); len(got) > 2048 || len(got) < 2045 || !utf8.ValidString(got) {
		t.Fatal("invalid UTF-8 boundary")
	}
	m.err = errors.New("provider error")
	if read() != "" {
		t.Fatal("partial failed read disclosed")
	}
	state.Reason = "ContainerCannotRun"
	calls := m.calls
	if read() != "" || calls != m.calls {
		t.Fatal("read logs of unstarted attempt")
	}
}

func TestMessageMountBoundary(t *testing.T) {
	p := sample()
	c := p.Spec.Containers[0]
	c.TerminationMessagePath = v1.TerminationMessagePathDefault
	if validateMessagePath(c, contract.Features{}) != nil {
		t.Fatal("implicit default rejected")
	}
	c.TerminationMessagePath = "/tmp/message"
	if validateMessagePath(c, contract.Features{}) == nil {
		t.Fatal("missing file capability accepted")
	}
	f := contract.Features{TerminationFile: true}
	for _, name := range []string{"../outside", "/a/../b", "/", "/proc/self/status", "/sys/file", "/dev/null", "/etc/hosts", "C:\\file", "/data\\dest"} {
		c.TerminationMessagePath = name
		if validateMessagePath(c, f) == nil {
			t.Error("accepted unsafe destination", name)
		}
	}
	c.TerminationMessagePath = "/tmp/message"
	for _, mount := range []string{"/tmp", "/tmp/message", "/tmp/message/conflict"} {
		c.VolumeMounts = []v1.VolumeMount{{MountPath: mount}}
		if validateMessagePath(c, f) == nil {
			t.Error("accepted overlap", mount)
		}
	}
}
