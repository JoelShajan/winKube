package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	ktest "k8s.io/client-go/testing"
)

func nginx() *v1.Pod {
	return &v1.Pod{ObjectMeta: meta.ObjectMeta{Name: "demo", Namespace: "lab", UID: "abc"},
		Spec: v1.PodSpec{NodeName: nodeName, RestartPolicy: v1.RestartPolicyAlways, Containers: []v1.Container{{Image: "nginx:alpine", Name: "web"}}}}
}

func TestAdmission(t *testing.T) {
	p := nginx()
	if got, err := workload(p); err != nil || got.Image != nginxImage || got.UID != "abc" {
		t.Fatal(got, err)
	}
	for name, edit := range map[string]func(*v1.Pod){
		"sidecar":  func(p *v1.Pod) { p.Spec.Containers = append(p.Spec.Containers, v1.Container{}) },
		"host":     func(p *v1.Pod) { p.Spec.HostNetwork = true },
		"security": func(p *v1.Pod) { p.Spec.Containers[0].SecurityContext = &v1.SecurityContext{} },
		"mutable":  func(p *v1.Pod) { p.Spec.Containers[0].Image = "other:latest" },
		"mount":    func(p *v1.Pod) { p.Spec.Volumes = []v1.Volume{{Name: "data"}} },
		"custom":   func(p *v1.Pod) { p.Spec.Containers[0].Command = []string{"other"} },
		"port":     func(p *v1.Pod) { p.Spec.Containers[0].Ports = []v1.ContainerPort{{ContainerPort: 85}} },
	} {
		t.Run(name, func(t *testing.T) {
			p := nginx()
			edit(p)
			if _, err := workload(p); err == nil {
				t.Fatal("unexpected admission")
			}
		})
	}
}

// Prove that the reconcile loop can run against an independent implementation.
type memoryRuntime struct {
	items           map[string]Instance
	starts, removes int
	status          int
}

func (m *memoryRuntime) Check(context.Context) error                       { return nil }
func (m *memoryRuntime) List(context.Context) (map[string]Instance, error) { return m.items, nil }
func (m *memoryRuntime) Start(_ context.Context, s Workload) error {
	m.starts++
	m.items[s.UID] = Instance{ID: fmt.Sprintf("test://%d", m.starts), UID: s.UID, Attempt: s.Attempt, Running: true, Started: time.Now()}
	return nil
}
func (m *memoryRuntime) Remove(_ context.Context, i Instance) error {
	delete(m.items, i.UID)
	m.removes++
	return nil
}
func (m *memoryRuntime) Logs(context.Context, Instance, LogOptions, io.Writer) error {
	return errors.New("not available")
}
func (m *memoryRuntime) Dial(context.Context, Instance, int32) (net.Conn, error) {
	client, server := net.Pipe()
	status := m.status
	go func() {
		defer server.Close()
		buf := make([]byte, 512)
		server.Read(buf)
		fmt.Fprintf(server, "HTTP/1.1 %d Test\r\nContent-Length: 0\r\n\r\n", status)
	}()
	return client, nil
}

func TestRuntimeLifecycle(t *testing.T) {
	p := nginx()
	fake := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	fake.AddReactor("list", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
		list := &v1.PodList{}
		if p != nil {
			list.Items = []v1.Pod{*p.DeepCopy()}
		}
		return true, list, nil
	})
	fake.AddReactor("update", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "status" {
			t.Fatal("unexpected mutation")
		}
		p = a.(ktest.UpdateAction).GetObject().(*v1.Pod).DeepCopy()
		return true, p, nil
	})
	m := &memoryRuntime{items: map[string]Instance{}, status: 503}
	w := &worker{client: fake, backend: m, retries: map[string]time.Time{}}
	pass := func() {
		t.Helper()
		if err := w.reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	pass()
	if p.Status.ContainerStatuses[0].Ready {
		t.Fatal("HTTP 503 was ready")
	}
	m.status = 200
	pass()
	pass()
	if !p.Status.ContainerStatuses[0].Ready || m.starts != 1 {
		t.Fatal("expected one stable instance")
	}
	i := m.items["abc"]
	i.Running = false
	m.items["abc"] = i
	pass()
	pass()
	if m.starts != 2 || p.Status.ContainerStatuses[0].RestartCount != 1 {
		t.Fatal("missing restart")
	}
	p = nil
	pass()
	if len(m.items) != 0 || len(w.routes) != 0 || m.removes != 2 {
		t.Fatal("leaked runtime state")
	}
}

func TestDockerLogFrames(t *testing.T) {
	frames := []byte{1, 0, 0, 0, 0, 0, 0, 2, 'o', 'k', 2, 0, 0, 0, 0, 0, 0, 1, '!'}
	var out bytes.Buffer
	if err := copyLogFrames(&out, bytes.NewReader(frames)); err != nil || out.String() != "ok!" {
		t.Fatal(out.String(), err)
	}
	if err := copyLogFrames(io.Discard, bytes.NewReader(frames[:9])); err == nil {
		t.Fatal("accepted incomplete frame")
	}
}

func TestInvalidatesStaleContainerBeforeStart(t *testing.T) {
	p := nginx()
	p.Status.Phase = v1.PodRunning
	p.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "web", ContainerID: "old://123", Ready: true}}
	client := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	backend := &memoryRuntime{items: map[string]Instance{}}
	client.AddReactor("list", "pods", func(ktest.Action) (bool, runtime.Object, error) {
		return true, &v1.PodList{Items: []v1.Pod{*p}}, nil
	})
	cleared := false
	client.AddReactor("update", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
		update := a.(ktest.UpdateAction).GetObject().(*v1.Pod)
		c := update.Status.ContainerStatuses[0]
		cleared = backend.starts == 0 && !c.Ready && c.ContainerID == "" && c.RestartCount == 1
		return true, update, nil
	})
	w := worker{client: client, backend: backend, retries: map[string]time.Time{}}
	if err := w.reconcile(context.Background()); err != nil || !cleared || backend.starts != 1 {
		t.Fatal("stale readiness after restart", err)
	}
}
