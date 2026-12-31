package docker

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOnlyOwnedLoopbackBindings(t *testing.T) {
	backend := dockerRuntime{owner: "one", owned: map[string]string{}, sandboxes: map[string]*cri.PodSandboxConfig{}, client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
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
	items, err := backend.ListContainers(context.Background(), &cri.ListContainersRequest{})
	if err != nil || len(items.Containers) != 1 || items.Containers[0].Metadata.Attempt != 2 {
		t.Fatal(items, err)
	}
	if backend.authorize(strings.Repeat("b", 64)) == nil {
		t.Fatal("foreign container authorized")
	}
}

func TestRemoteEngineRejected(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "tcp://example.invalid:1234")
	if _, err := New(context.Background(), "test", Options{LocalSlots: 110, LogMiB: 4, LogFiles: 5}); err == nil {
		t.Fatal("expected a local engine")
	}
}
func TestDockerLogFrames(t *testing.T) {
	frames := []byte{1, 0, 0, 0, 0, 0, 0, 2, 'o', 'k', 2, 0, 0, 0, 0, 0, 0, 1, '!'}
	var out bytes.Buffer
	if err := copyFrames(&out, &out, bytes.NewReader(frames)); err != nil || out.String() != "ok!" {
		t.Fatal(out.String(), err)
	}
	if err := copyFrames(io.Discard, io.Discard, bytes.NewReader(frames[:9])); err == nil {
		t.Fatal("accepted incomplete frame")
	}
}
func TestDynamicPortMappings(t *testing.T) {
	sb := &cri.PodSandboxConfig{}
	im := imageInfo{}
	im.Config.ExposedPorts = map[string]any{"2345/tcp": struct{}{}, "123/udp": struct{}{}}
	ports, err := exposedPorts(sb, im)
	if err != nil || len(ports) != 1 || ports["2345/tcp"] == nil {
		t.Fatal(ports, err)
	}
	sb.PortMappings = []*cri.PortMapping{{ContainerPort: 8888}, {ContainerPort: 9000}}
	ports, err = exposedPorts(sb, im)
	if err != nil || len(ports) != 2 || ports["8888/tcp"] == nil || ports["9000/tcp"] == nil {
		t.Fatal(ports, err)
	}
	sb.PortMappings[0].HostPort = 1234
	if _, err := exposedPorts(sb, im); err == nil {
		t.Fatal("host port override accepted")
	}
}
func TestSharedNamespaceUsesApplicationImagePorts(t *testing.T) {
	d := dockerRuntime{client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/images/app-id/json") {
			t.Fatal(req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"Id":"app-id","Config":{"ExposedPorts":{"2345/tcp":{},"123/udp":{}}}}`))}, nil
	})}}
	var holder inspection
	if !d.declaredPort(t.Context(), holder, "app-id", 2345) || d.declaredPort(t.Context(), holder, "app-id", 123) {
		t.Fatal("wrong image port selection")
	}
	holder.NetworkSettings.Ports = map[string][]struct{ HostIP, HostPort string }{"8888/tcp": nil}
	if !d.declaredPort(t.Context(), holder, "app-id", 8888) || d.declaredPort(t.Context(), holder, "app-id", 2345) {
		t.Fatal("image overrode declared Pod ports")
	}
}

func TestIndexWithoutPlatformIsNotAnImage(t *testing.T) {
	d := dockerRuntime{client: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"Id":"manifest-index"}`))}, nil
	})}}
	result, err := d.ImageStatus(context.Background(), &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: "team/tool:tag"}})
	if err != nil || result.Image != nil {
		t.Fatal("incomplete image treated as available")
	}
}
