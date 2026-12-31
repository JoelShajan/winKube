package external

import (
	"context"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type labelRuntime struct {
	cri.RuntimeServiceClient
	conditions []*cri.RuntimeCondition
	sandbox    *cri.RunPodSandboxRequest
	member     *cri.CreateContainerRequest
	started    bool
}

func (l *labelRuntime) Status(context.Context, *cri.StatusRequest, ...grpc.CallOption) (*cri.StatusResponse, error) {
	base := []*cri.RuntimeCondition{{Type: "RuntimeReady", Status: true}, {Type: "NetworkReady", Status: true}}
	return &cri.StatusResponse{Status: &cri.RuntimeStatus{Conditions: append(base, l.conditions...)}}, nil
}

func (l *labelRuntime) RunPodSandbox(_ context.Context, r *cri.RunPodSandboxRequest, _ ...grpc.CallOption) (*cri.RunPodSandboxResponse, error) {
	l.sandbox = r
	return &cri.RunPodSandboxResponse{PodSandboxId: "box"}, nil
}

func (l *labelRuntime) CreateContainer(_ context.Context, r *cri.CreateContainerRequest, _ ...grpc.CallOption) (*cri.CreateContainerResponse, error) {
	l.member = r
	return &cri.CreateContainerResponse{ContainerId: "member"}, nil
}

func (l *labelRuntime) StartContainer(context.Context, *cri.StartContainerRequest, ...grpc.CallOption) (*cri.StartContainerResponse, error) {
	l.started = true
	return &cri.StartContainerResponse{}, nil
}

func TestSELinuxCondition(t *testing.T) {
	yes := &cri.RuntimeCondition{Type: enforcingCondition, Status: true}
	no := &cri.RuntimeCondition{Type: enforcingCondition}
	for _, conditions := range [][]*cri.RuntimeCondition{nil, {no}, {yes, no}, {no, yes}, {yes, yes}, {{Type: "SELinux", Status: true}}} {
		if enforcing(&cri.StatusResponse{Status: &cri.RuntimeStatus{Conditions: conditions}}) {
			t.Fatal(conditions)
		}
	}
}

func TestSELinuxRecheck(t *testing.T) {
	ctx := t.Context()
	rt := &labelRuntime{}
	c := &client{RuntimeServiceClient: rt, config: Config{Handler: "selected"}, cluster: "lab", files: &logFiles{dir: t.TempDir(), paths: map[string]string{}}}
	c.features.SELinux = true
	c.features.Sysctls = contract.SafeSysctls("")
	labels := map[string]string{contract.Cluster: "lab", contract.PodUID: "pod"}
	sb := &cri.PodSandboxConfig{Metadata: &cri.PodSandboxMetadata{Uid: "pod"}, Labels: labels,
		Linux: &cri.LinuxPodSandboxConfig{Sysctls: map[string]string{"kernel.shm_rmid_forced": "1"}, SecurityContext: &cri.LinuxSandboxSecurityContext{SelinuxOptions: &cri.SELinuxOption{Level: "s0"}}}}
	req := &cri.RunPodSandboxRequest{Config: sb}
	if _, err := c.RunPodSandbox(ctx, req); status.Code(err) != codes.FailedPrecondition || rt.sandbox != nil {
		t.Fatal("stale negotiation", err)
	}
	enforced := []*cri.RuntimeCondition{{Type: enforcingCondition, Status: true}}
	rt.conditions = enforced
	if _, err := c.RunPodSandbox(ctx, req); err != nil {
		t.Fatal(err)
	}
	got := rt.sandbox.Config.Linux
	if rt.sandbox.RuntimeHandler != "selected" || got.SecurityContext.SelinuxOptions.Level != "s0" || got.SecurityContext.NamespaceOptions == nil || got.Sysctls["kernel.shm_rmid_forced"] != "1" {
		t.Fatal(rt.sandbox)
	}
	sc := &cri.LinuxContainerSecurityContext{NoNewPrivs: true}
	create := &cri.CreateContainerRequest{PodSandboxId: "box", SandboxConfig: sb, Config: &cri.ContainerConfig{
		Metadata: &cri.ContainerMetadata{Name: "app"}, Labels: labels, Image: &cri.ImageSpec{Image: "alpine"}, Linux: &cri.LinuxContainerConfig{SecurityContext: sc}}}
	if _, err := c.CreateContainer(ctx, create); err == nil || rt.member != nil {
		t.Fatal("missing effective label accepted")
	}
	sc.SelinuxOptions = &cri.SELinuxOption{Type: "unconfined_t"}
	if _, err := c.CreateContainer(ctx, create); err == nil || rt.member != nil {
		t.Fatal("invalid domain forwarded")
	}
	sc.SelinuxOptions = &cri.SELinuxOption{Type: "container_t", Level: "s0:c0,c1"}
	rt.conditions = nil
	if _, err := c.CreateContainer(ctx, create); status.Code(err) != codes.FailedPrecondition || rt.member != nil {
		t.Fatal("create after condition disappeared", err)
	}
	rt.conditions = enforced
	if _, err := c.CreateContainer(ctx, create); err != nil {
		t.Fatal(err)
	}
	gotSC := rt.member.Config.Linux.SecurityContext
	if gotSC.SelinuxOptions.Level != "s0:c0,c1" || gotSC.SelinuxOptions.Type != "container_t" || gotSC.Seccomp == nil || !gotSC.NoNewPrivs {
		t.Fatal(gotSC)
	}
	rt.conditions = nil
	start := &cri.StartContainerRequest{ContainerId: "member"}
	if _, err := c.StartContainer(ctx, start); status.Code(err) != codes.FailedPrecondition || rt.started {
		t.Fatal("start after condition disappeared", err)
	}
	rt.conditions = enforced
	if _, err := c.StartContainer(ctx, start); err != nil || !rt.started {
		t.Fatal("start failed", err)
	}
}
