package main

import (
	"context"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/utils/ptr"
)

func TestSELinuxScopes(t *testing.T) {
	p := sample()
	p.Spec.SecurityContext = &v1.PodSecurityContext{
		SELinuxOptions: &v1.SELinuxOptions{Type: "container_t", Level: "s0:c0,c1"},
		Sysctls:        []v1.Sysctl{{Name: "kernel.shm_rmid_forced", Value: "1"}},
	}
	f := contract.Features{SecurityContext: true, Sysctls: contract.SafeSysctls(""), InitContainers: true, MultiContainer: true}
	if validate(p, f) == nil {
		t.Fatal("admitted Pod without enforcement")
	}
	f.SELinux = true
	init := p.Spec.Containers[0]
	init.Name = "init"
	init.SecurityContext = &v1.SecurityContext{SELinuxOptions: &v1.SELinuxOptions{Level: "s0"}}
	p.Spec.InitContainers = []v1.Container{init}
	if err := validate(p, f); err != nil {
		t.Fatal(err)
	}
	sb := sandbox(p).Linux
	if sb.GetSecurityContext().GetSelinuxOptions().GetLevel() != "s0:c0,c1" || sb.Sysctls["kernel.shm_rmid_forced"] != "1" {
		t.Fatal(sb)
	}
	sc, err := securityContext(p, init, nil)
	if err != nil || sc.SelinuxOptions.Type != "" || sc.SelinuxOptions.Level != "s0" || !sc.NoNewPrivs {
		t.Fatal(sc, err)
	}
	sc, err = securityContext(p, p.Spec.Containers[0], nil)
	if err != nil || sc.SelinuxOptions.Type != "container_t" || sc.SelinuxOptions.Level != "s0:c0,c1" {
		t.Fatal(sc, err)
	}

	p.Spec.SecurityContext = nil
	f.SELinux = false
	if validate(p, f) == nil {
		t.Fatal("init bypassed provider capability")
	}
	p.Spec.InitContainers = nil
	debug := v1.EphemeralContainer{EphemeralContainerCommon: v1.EphemeralContainerCommon(init)}
	p.Spec.EphemeralContainers = []v1.EphemeralContainer{debug}
	if validateDebugger(p, debug, f) == nil || validate(p, f) != nil {
		t.Fatal("debugger must fail independently")
	}
	f.SELinux = true
	if err := validateDebugger(p, debug, f); err != nil {
		t.Fatal(err)
	}
	p.Spec.Containers[0].SecurityContext = init.SecurityContext
	f.SELinux = false
	if validate(p, f) == nil {
		t.Fatal("application bypassed provider capability")
	}
}

type labelProvider struct {
	testProvider
	features contract.Features
	sb       *cri.PodSandboxConfig
	prepared contract.Volume
}

func (d *labelProvider) Capabilities() contract.Features { return d.features }
func (d *labelProvider) Prepare(_ context.Context, _, _ string, volume contract.Volume) (string, error) {
	d.prepared = volume
	return "private", nil
}
func (d *labelProvider) RunPodSandbox(ctx context.Context, r *cri.RunPodSandboxRequest) (*cri.RunPodSandboxResponse, error) {
	d.sb = r.Config
	return d.testProvider.RunPodSandbox(ctx, r)
}

func TestSELinuxProjectedSubpath(t *testing.T) {
	w, p, _ := projectionFixture(t)
	d := &labelProvider{features: contract.Features{
		SecurityContext: true, SELinux: true, SELinuxRelabel: true,
		Files: true, LiveFiles: true, SubPath: true, IdentityFiles: true,
	}}
	b, err := contract.Local(d, d, d)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	w.backend = b
	p.Spec.SecurityContext = &v1.PodSecurityContext{SELinuxOptions: &v1.SELinuxOptions{Level: "s0:c0,c1"}}
	p.Spec.Containers[0].VolumeMounts[0].SubPath = "nested/value"
	if err := validate(p, d.features); err != nil {
		t.Fatal(err)
	}
	if failure := w.start(t.Context(), &sandboxRef{}, p, p.Spec.Containers[0], 0); failure != nil {
		t.Fatal(failure)
	}
	if d.prepared.SubPaths["/data"] != "nested/value" || len(d.cfg.Mounts) != 1 {
		t.Fatal("lost projected subpath")
	}
	mount := d.cfg.Mounts[0]
	if !mount.SelinuxRelabel || !mount.Readonly || mount.ContainerPath != "/data" {
		t.Fatal(mount)
	}
}

// Exercise the generated CRI wire types. This test cannot establish kernel enforcement.
func TestSELinuxMountContract(t *testing.T) {
	d := &labelProvider{features: contract.Features{SecurityContext: true, SELinux: true, Volume: true}}
	b, err := contract.Local(d, d, d)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	w := worker{backend: b}
	p := sample()
	p.Spec.SecurityContext = &v1.PodSecurityContext{SELinuxOptions: &v1.SELinuxOptions{Level: "s0"}}
	p.Spec.Volumes = []v1.Volume{{Name: "scratch", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}}}
	p.Spec.Containers[0].VolumeMounts = []v1.VolumeMount{{Name: "scratch", MountPath: "/data"}}
	c := p.Spec.Containers[0]
	if validate(p, d.features) == nil || w.start(t.Context(), &sandboxRef{}, p, c, 0) == nil || d.boxes != 0 || d.pulled != 0 {
		t.Fatal("started before relabel capability check")
	}
	d.features.SELinuxRelabel = true
	for _, policy := range []v1.PodSELinuxChangePolicy{v1.SELinuxChangePolicyRecursive, v1.SELinuxChangePolicyMountOption} {
		p.Spec.SecurityContext.SELinuxChangePolicy = ptr.To(policy)
		if err := validate(p, d.features); err != nil {
			t.Fatal(err)
		}
		if fail := w.start(t.Context(), &sandboxRef{}, p, c, 0); fail != nil {
			t.Fatal(fail)
		}
		if d.sb.GetLinux().GetSecurityContext().GetSelinuxOptions().GetLevel() != "s0" || d.cfg.GetLinux().GetSecurityContext().GetSelinuxOptions().GetLevel() != "s0" || len(d.cfg.Mounts) != 1 || !d.cfg.Mounts[0].SelinuxRelabel {
			t.Fatal(d.sb, d.cfg)
		}
	}
	for _, source := range []v1.VolumeSource{{HostPath: &v1.HostPathVolumeSource{}}, {PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{}}, {Image: &v1.ImageVolumeSource{}}} {
		p.Spec.Volumes[0].VolumeSource = source
		if validateMemberLabel(p, &c, d.features) == nil {
			t.Fatal("allowed shared volume relabel")
		}
	}
}
