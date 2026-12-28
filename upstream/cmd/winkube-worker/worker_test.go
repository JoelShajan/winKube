package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	ktest "k8s.io/client-go/testing"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func sample() *v1.Pod {
	return &v1.Pod{ObjectMeta: meta.ObjectMeta{Name: "demo", Namespace: "lab", UID: "abc"},
		Spec: v1.PodSpec{NodeName: nodeName, RestartPolicy: v1.RestartPolicyAlways, Containers: []v1.Container{{Name: "app", Image: "example.invalid/team/tool:v2", ImagePullPolicy: v1.PullIfNotPresent}}}}
}

func TestProviderGates(t *testing.T) {
	p := sample()
	if err := validate(p, contract.Features{}); err != nil {
		t.Fatal(err)
	}
	for want, mutate := range map[string]func(*v1.Pod){
		"multi-container Pod": func(p *v1.Pod) { p.Spec.Containers = append(p.Spec.Containers, v1.Container{}) },
		"host namespaces":     func(p *v1.Pod) { p.Spec.HostPID = true },
		"elevated": func(p *v1.Pod) {
			yes := true
			p.Spec.Containers[0].SecurityContext = &v1.SecurityContext{Privileged: &yes}
		},
		"TCP support": func(p *v1.Pod) {
			p.Spec.Containers[0].Ports = []v1.ContainerPort{{Protocol: v1.ProtocolTCP, ContainerPort: 6000}}
		},
		"only emptyDir": func(p *v1.Pod) {
			p.Spec.Volumes = []v1.Volume{{VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/tmp"}}}}
		},
		"emptyDir support": func(p *v1.Pod) {
			p.Spec.Volumes = []v1.Volume{{VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}}}
		},
		"resources": func(p *v1.Pod) {
			p.Spec.Containers[0].Resources.Limits = v1.ResourceList{v1.ResourceCPU: resource.MustParse("250m")}
		},
		"registry": func(p *v1.Pod) { p.Spec.ImagePullSecrets = []v1.LocalObjectReference{{Name: "reg"}} },
		"exec": func(p *v1.Pod) {
			p.Spec.Containers[0].LivenessProbe = &v1.Probe{ProbeHandler: v1.ProbeHandler{Exec: &v1.ExecAction{}}}
		},
	} {
		t.Run(want, func(t *testing.T) {
			p := sample()
			mutate(p)
			if err := validate(p, contract.Features{}); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatal(err)
			}
		})
	}
}

func TestTranslation(t *testing.T) {
	p := sample()
	c := &p.Spec.Containers[0]
	c.Command = []string{"$(TOOL)"}
	c.Args = []string{"$$HOME", "$(UNSET)"}
	c.WorkingDir = "/work"
	c.Ports = []v1.ContainerPort{{Name: "api", ContainerPort: 5432, Protocol: v1.ProtocolTCP}}
	c.ReadinessProbe = &v1.Probe{ProbeHandler: v1.ProbeHandler{TCPSocket: &v1.TCPSocketAction{Port: intstr.FromString("api")}}}
	c.Resources.Limits = v1.ResourceList{v1.ResourceCPU: resource.MustParse("500m"), v1.ResourceMemory: resource.MustParse("128Mi")}
	config, err := containerConfig(p, *c, 3, map[string]string{"TOOL": "binary"})
	if err != nil || config.WorkingDir != "/work" || config.Command[0] != "binary" || config.Args[0] != "$HOME" || config.Args[1] != "$(UNSET)" || config.Metadata.Attempt != 3 {
		t.Fatal(config, err)
	}
	if config.Linux.Resources.CpuQuota != 50000 || config.Linux.Resources.MemoryLimitInBytes != 128<<20 {
		t.Fatal(config)
	}
	sb := sandbox(p)
	if len(sb.PortMappings) != 1 || sb.PortMappings[0].ContainerPort != 5432 {
		t.Fatal(sb)
	}
}

func TestBackoffAndProbes(t *testing.T) {
	if restart(v1.RestartPolicyNever, 9) || restart(v1.RestartPolicyOnFailure, 0) || !restart(v1.RestartPolicyOnFailure, 9) || !restart(v1.RestartPolicyAlways, 0) {
		t.Fatal("restart policy")
	}
	var s slot
	s.backoff("CrashLoopBackOff", "")
	first := s.retry
	s.backoff("CrashLoopBackOff", "")
	if s.retry.Sub(first) < time.Second {
		t.Fatal("retry did not grow")
	}
	state := sequence{}
	pr := &v1.Probe{SuccessThreshold: 2, FailureThreshold: 3}
	state.observe(true, pr)
	if state.passed {
		t.Fatal("premature ready")
	}
	state.observe(true, pr)
	state.observe(false, pr)
	state.observe(false, pr)
	if !state.passed {
		t.Fatal("premature failure")
	}
	state.observe(false, pr)
	if !state.failed || state.passed {
		t.Fatal("ignored failure")
	}
	if !(&worker{}).probes(context.Background(), &health{}, sample().Spec.Containers[0], "example", time.Now()).ready {
		t.Fatal("ports are optional")
	}
}

func TestSecretScopedToRegistry(t *testing.T) {
	p := sample()
	p.Spec.ImagePullSecrets = []v1.LocalObjectReference{{Name: "reg"}}
	client := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	client.AddReactor("get", "secrets", func(a ktest.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() != "lab" {
			t.Fatal(a.GetNamespace())
		}
		return true, &v1.Secret{Data: map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"example.invalid":{"auth":"YTpi"}}}`)}}, nil
	})
	w := worker{client: client}
	if a, err := w.auth(context.Background(), p, p.Spec.Containers[0].Image); err != nil || a.Username != "a" || a.Password != "b" {
		t.Fatal("credential was not decoded")
	}
	p.Spec.Containers[0].Image = "example.invalid.evil/tool:v1"
	if a, err := w.auth(context.Background(), p, p.Spec.Containers[0].Image); err != nil || a != nil {
		t.Fatal("credential scope widened")
	}
}

// This provider uses the actual generated CRI services over in-process
// gRPC. There is no Docker dependency in these worker contract tests.
type testProvider struct {
	cri.UnimplementedRuntimeServiceServer
	cri.UnimplementedImageServiceServer
	local                  bool
	pulled, started, boxes int
	cfg                    *cri.ContainerConfig
}

func (p *testProvider) Capabilities() contract.Features { return contract.Features{} }
func (p *testProvider) Dial(context.Context, string, int32) (net.Conn, error) {
	return nil, errors.New("no network")
}
func (p *testProvider) Logs(context.Context, string, contract.LogOptions, contract.LogSink) error {
	return errors.New("no logs")
}
func (p *testProvider) Prepare(context.Context, string, string, contract.Volume) (string, error) {
	return "", errors.New("no mounts")
}
func (p *testProvider) StreamExec(context.Context, string, []string, contract.Session) (int, error) {
	return 1, errors.New("no exec")
}
func (p *testProvider) ImageStatus(context.Context, *cri.ImageStatusRequest) (*cri.ImageStatusResponse, error) {
	r := &cri.ImageStatusResponse{}
	if p.local {
		r.Image = &cri.Image{Id: "local-image"}
	}
	return r, nil
}
func (p *testProvider) PullImage(context.Context, *cri.PullImageRequest) (*cri.PullImageResponse, error) {
	p.pulled++
	return &cri.PullImageResponse{ImageRef: "test"}, nil
}
func (p *testProvider) RunPodSandbox(context.Context, *cri.RunPodSandboxRequest) (*cri.RunPodSandboxResponse, error) {
	p.boxes++
	return &cri.RunPodSandboxResponse{PodSandboxId: "test-box"}, nil
}
func (p *testProvider) CreateContainer(_ context.Context, r *cri.CreateContainerRequest) (*cri.CreateContainerResponse, error) {
	if r.PodSandboxId != "test-box" {
		return nil, errors.New("wrong sandbox")
	}
	p.cfg = r.Config
	return &cri.CreateContainerResponse{ContainerId: "test-container"}, nil
}
func (p *testProvider) StartContainer(_ context.Context, r *cri.StartContainerRequest) (*cri.StartContainerResponse, error) {
	if r.ContainerId != "test-container" {
		return nil, errors.New("wrong container")
	}
	p.started++
	return &cri.StartContainerResponse{}, nil
}
func TestCRIProvider(t *testing.T) {
	for _, tc := range []struct {
		policy        v1.PullPolicy
		local         bool
		pulls, starts int
	}{
		{v1.PullAlways, true, 1, 1}, {v1.PullIfNotPresent, true, 0, 1}, {v1.PullIfNotPresent, false, 1, 1}, {v1.PullNever, true, 0, 1}, {v1.PullNever, false, 0, 0},
	} {
		fake := &testProvider{local: tc.local}
		b, err := contract.Local(fake, fake, fake)
		if err != nil {
			t.Fatal(err)
		}
		p := sample()
		p.Spec.Containers[0].ImagePullPolicy = tc.policy
		w := worker{backend: b}
		f := w.start(context.Background(), &sandboxRef{}, p, p.Spec.Containers[0], 2)
		b.Close()
		if fake.pulled != tc.pulls || fake.started != tc.starts {
			t.Fatal(tc, f)
		}
		if tc.starts == 0 {
			if f == nil || f.reason != "ErrImageNeverPull" {
				t.Fatal(f)
			}
		} else if f != nil || fake.cfg.Metadata.Attempt != 2 {
			t.Fatal(f)
		}
	}
}
func TestProbeTargetIsolation(t *testing.T) {
	p := sample()
	c := &p.Spec.Containers[0]
	c.ReadinessProbe = &v1.Probe{ProbeHandler: v1.ProbeHandler{HTTPGet: &v1.HTTPGetAction{Host: "example.invalid", Port: intstr.FromInt(8080)}}}
	if err := validate(p, contract.Features{TCP: true}); err == nil {
		t.Fatal("allowed an arbitrary probe destination")
	}
}
func TestMissingProviderFeatures(t *testing.T) {
	p := sample()
	p.Spec.Volumes = []v1.Volume{{Name: "config", VolumeSource: v1.VolumeSource{ConfigMap: &v1.ConfigMapVolumeSource{}}}}
	if err := validate(p, contract.Features{}); err == nil || !strings.Contains(err.Error(), "provider lacks") {
		t.Fatal(err)
	}
}
func TestOneSandboxForAllMembers(t *testing.T) {
	fake := &testProvider{local: true}
	backend, err := contract.Local(fake, fake, fake)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	w := worker{backend: backend}
	p := sample()
	init, peer := p.Spec.Containers[0], p.Spec.Containers[0]
	init.Name = "seed"
	peer.Name = "peer"
	p.Spec.InitContainers = []v1.Container{init}
	p.Spec.Containers = append(p.Spec.Containers, peer)
	box := &sandboxRef{}
	for _, c := range []v1.Container{init, p.Spec.Containers[0], peer, peer} {
		if f := w.start(context.Background(), box, p, c, 0); f != nil || fake.cfg.Metadata.Name != c.Name {
			t.Fatal(c.Name, f)
		}
	}
	if fake.boxes != 1 || fake.started != 4 {
		t.Fatal("unexpected CRI lifecycle", fake.boxes, fake.started)
	}
}
