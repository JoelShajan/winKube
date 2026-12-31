package main

import (
	"context"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	ktest "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestMultiContainerGates(t *testing.T) {
	p := sample()
	c := p.Spec.Containers[0]
	c.Name = "init"
	p.Spec.InitContainers = []v1.Container{c}
	f := contract.Features{MultiContainer: true, PersistentVolumes: true, SecurityContext: true}
	if validate(p, f) == nil {
		t.Fatal("missing init capability")
	}
	f.InitContainers = true
	c.Name = "helper"
	c.Ports = []v1.ContainerPort{{ContainerPort: 8080, Protocol: v1.ProtocolTCP}}
	p.Spec.Containers = append(p.Spec.Containers, c)
	p.Spec.Volumes = []v1.Volume{{Name: "v", VolumeSource: v1.VolumeSource{PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: "c"}}}}
	f.TCP = true
	if err := validate(p, f); err != nil {
		t.Fatal(err)
	}
	sb := sandbox(p)
	if sb.Annotations[contract.SharedSandbox] != "true" || len(sb.PortMappings) != 1 || sb.PortMappings[0].ContainerPort != 8080 {
		t.Fatal(sb)
	}
	f.PersistentVolumes = false
	if validate(p, f) == nil {
		t.Fatal("missing storage capability")
	}
	f.PersistentVolumes = true
	for _, c := range []*v1.Container{&p.Spec.InitContainers[0], &p.Spec.Containers[1]} {
		for _, sc := range []*v1.SecurityContext{{Privileged: ptr.To(true)}, {AllowPrivilegeEscalation: ptr.To(true)}, {Capabilities: &v1.Capabilities{Add: []v1.Capability{"SYS_ADMIN"}}}} {
			c.SecurityContext = sc
			if validate(p, f) == nil {
				t.Fatal("allowed elevated member", c.Name)
			}
		}
		c.SecurityContext = nil
	}
	p.Spec.InitContainers[0].RestartPolicy = ptr.To(v1.ContainerRestartPolicyAlways)
	if err := validate(p, f); err != nil {
		t.Fatal(err)
	}
	p.Spec.Containers = p.Spec.Containers[:1]
	f.MultiContainer = false
	if validate(p, f) == nil {
		t.Fatal("accepted a sidecar without concurrent container support")
	}
}
func TestMemberOutcomes(t *testing.T) {
	up := v1.ContainerStatus{Ready: true, State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}}
	waiting := waitingStatus(v1.Container{}, "ContainerCreating", "")
	ok := v1.ContainerStatus{State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{}}}
	fail := v1.ContainerStatus{State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 2}}}
	restarting := waiting
	restarting.LastTerminationState = fail.State
	for _, tc := range []struct {
		a, b  v1.ContainerStatus
		phase v1.PodPhase
		ready bool
	}{
		{up, up, v1.PodRunning, true},
		{up, waiting, v1.PodPending, false},
		{waiting, up, v1.PodPending, false},
		{up, restarting, v1.PodRunning, false},
		{restarting, restarting, v1.PodRunning, false},
		{fail, up, v1.PodRunning, false},
		{ok, fail, v1.PodFailed, false},
		{ok, ok, v1.PodSucceeded, false},
		{waiting, waiting, v1.PodPending, false},
	} {
		if phase, ready := outcome([]v1.ContainerStatus{tc.a, tc.b}); phase != tc.phase || ready != tc.ready {
			t.Fatal(phase, ready)
		}
	}
}

func TestRegistryPathScope(t *testing.T) {
	p := sample()
	p.Spec.ImagePullSecrets = []v1.LocalObjectReference{{Name: "registry"}}
	client := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	client.AddReactor("get", "secrets", func(a ktest.Action) (bool, runtime.Object, error) {
		return true, &v1.Secret{Data: map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"example.invalid/team":{"username":"team"},"example.invalid/team/app":{"username":"app"}}}`)}}, nil
	})
	w := worker{client: client}
	for path, user := range map[string]string{"team/test": "team", "team/app": "app", "team-other/app": "", "elsewhere": ""} {
		cfg, err := w.auth(context.Background(), p, "example.invalid/"+path+":v1")
		if err != nil || cfg.GetUsername() != user {
			t.Fatal(path, err)
		}
	}
}
