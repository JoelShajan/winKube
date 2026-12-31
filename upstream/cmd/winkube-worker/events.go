package main

import (
	"context"
	"log/slog"

	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
)

// Use the Kubernetes broadcaster for async delivery, aggregation and retry.
// Never record provider response bodies, probe output, arguments or env.
type eventReporter struct {
	recorder record.EventRecorder
	close    func()
}

// Several events for a Pod can share a clock tick on Windows. Let the
// API assign distinct names. The broadcaster tracks returned names for
// subsequent patches to repeated events.
type namedEventSink struct{ record.EventSink }

// Create asks the API server to allocate an event name. Several events for
// one Pod can share a clock tick. The broadcaster uses the returned name
// for subsequent updates.
func (s namedEventSink) Create(event *v1.Event) (*v1.Event, error) {
	request := event.DeepCopy()
	request.Name = ""
	request.GenerateName = "winkube-worker-"
	return s.EventSink.Create(request)
}

func startEvents(ctx context.Context, client core.CoreV1Interface, name string) *eventReporter {
	broadcaster := record.NewBroadcaster(record.WithContext(ctx))
	broadcaster.StartRecordingToSink(namedEventSink{&core.EventSinkImpl{Interface: client.Events("")}})
	source := v1.EventSource{Component: "winkube-worker", Host: name}
	return &eventReporter{broadcaster.NewRecorder(scheme.Scheme, source), broadcaster.Shutdown}
}

func (w *worker) event(p *v1.Pod, c v1.Container, attempt uint32, kind, reason, message string) {
	if w.events == nil {
		return
	}
	field := ""
	if c.Name != "" {
		field = "spec.containers{" + c.Name + "}"
		for _, debug := range p.Spec.EphemeralContainers {
			if debug.Name == c.Name {
				field = "spec.ephemeralContainers{" + c.Name + "}"
				break
			}
		}
		for _, init := range p.Spec.InitContainers {
			if init.Name == c.Name {
				field = "spec.initContainers{" + c.Name + "}"
				break
			}
		}
	}
	ref := &v1.ObjectReference{Kind: "Pod", APIVersion: "v1", Namespace: p.Namespace, Name: p.Name, UID: p.UID, FieldPath: field}
	w.events.recorder.Event(ref, kind, reason, message)
	level := slog.LevelInfo
	if kind == v1.EventTypeWarning {
		level = slog.LevelWarn
	}
	slog.Log(context.Background(), level, message, "node", w.name(), "reason", reason, "namespace", p.Namespace, "pod", p.Name, "uid", string(p.UID), "container", c.Name, "attempt", attempt)
}

func (w *worker) startFailed(p *v1.Pod, c v1.Container, attempt uint32, f *failure) {
	reason, message := "Failed", "Container start failed"
	switch f.reason {
	case "FailedPostStartHook":
		reason, message = f.reason, "PostStart hook failed"
	case "StopContainerError":
		reason, message = f.reason, "Container stop failed"
	case "FailedPrecondition":
		reason, message = "FailedPrecondition", "Check runtime support for the requested isolation settings"
	case "FailedMount":
		reason, message = "FailedMount", "Could not prepare a volume"
	case "ErrImageNeverPull":
		reason, message = f.reason, "Image is absent and the pull policy is Never"
	case "ImagePullBackOff":
		message = "Could not pull the container image"
	case "CreateContainerConfigError":
		message = "Check container configuration and referenced inputs"
	case "CreatePodSandboxError":
		message = "Could not prepare the Pod sandbox"
	case "RunContainerError":
		message = "Check the command and working directory"
	}
	w.event(p, c, attempt, v1.EventTypeWarning, reason, message)
	w.event(p, c, attempt, v1.EventTypeWarning, "BackOff", "Delaying the next start attempt")
}
