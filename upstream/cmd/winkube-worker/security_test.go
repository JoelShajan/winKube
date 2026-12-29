package main

import (
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/utils/ptr"
)

func restrictedPod() *v1.Pod {
	p := sample()
	p.Spec.SecurityContext = &v1.PodSecurityContext{RunAsUser: ptr.To(int64(1001)), RunAsGroup: ptr.To(int64(1002)), RunAsNonRoot: ptr.To(true),
		SeccompProfile: &v1.SeccompProfile{Type: v1.SeccompProfileTypeRuntimeDefault}}
	p.Spec.Containers[0].SecurityContext = &v1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true), Capabilities: &v1.Capabilities{Drop: []v1.Capability{"ALL"}}}
	init := p.Spec.Containers[0].DeepCopy()
	init.Name = "init"
	init.SecurityContext.RunAsUser = ptr.To(int64(1003))
	p.Spec.InitContainers = []v1.Container{*init}
	return p
}

func TestRestrictedMembers(t *testing.T) {
	f := contract.Features{SecurityContext: true, RuntimeDefaultSeccomp: true, InitContainers: true}
	p := restrictedPod()
	if err := validate(p, f); err != nil {
		t.Fatal(err)
	}
	for _, c := range []v1.Container{p.Spec.InitContainers[0], p.Spec.Containers[0]} {
		cfg, err := containerConfig(p, c, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		sc := cfg.Linux.SecurityContext
		want := int64(1001)
		if c.Name == "init" {
			want = 1003
		}
		if sc.Seccomp == nil || sc.Seccomp.ProfileType != cri.SecurityProfile_RuntimeDefault ||
			sc.RunAsUser.Value != want || sc.RunAsGroup.Value != 1002 || !sc.NoNewPrivs || !sc.ReadonlyRootfs ||
			cfg.Annotations["winkube.local/non-root"] != "true" || len(sc.Capabilities.DropCapabilities) != 1 || sc.Capabilities.DropCapabilities[0] != "ALL" {
			t.Fatal("lost inherited restrictions", sc)
		}
	}
	p.Spec.SecurityContext.SeccompProfile = nil
	p.Spec.Containers[0].SecurityContext.SeccompProfile = &v1.SeccompProfile{Type: v1.SeccompProfileTypeRuntimeDefault}
	if err := validate(p, f); err != nil {
		t.Fatal(err)
	}
	f.RuntimeDefaultSeccomp = false
	if validate(p, f) == nil || validate(restrictedPod(), f) == nil {
		t.Fatal("accepted unavailable profile")
	}
}

func TestRejectUnsafeSecurityBeforeInit(t *testing.T) {
	f := contract.Features{SecurityContext: true, RuntimeDefaultSeccomp: true, InitContainers: true, MultiContainer: true}
	for _, scope := range []string{"pod", "init", "app", "second"} {
		for _, profile := range []v1.SeccompProfile{
			{}, {Type: v1.SeccompProfileTypeUnconfined},
			{Type: v1.SeccompProfileTypeLocalhost, LocalhostProfile: ptr.To("custom.json")},
			{Type: v1.SeccompProfileTypeRuntimeDefault, LocalhostProfile: ptr.To("extra")},
			{Type: "unknown"},
		} {
			p := restrictedPod()
			switch scope {
			case "pod":
				p.Spec.Containers[0].SecurityContext.SeccompProfile = p.Spec.SecurityContext.SeccompProfile
				p.Spec.SecurityContext.SeccompProfile = &profile
			case "init":
				p.Spec.InitContainers[0].SecurityContext.SeccompProfile = &profile
			case "app":
				p.Spec.Containers[0].SecurityContext.SeccompProfile = &profile
			case "second":
				second := p.Spec.Containers[0].DeepCopy()
				second.Name = "second"
				second.SecurityContext.SeccompProfile = &profile
				p.Spec.Containers = append(p.Spec.Containers, *second)
			}
			if validate(p, f) == nil {
				t.Fatalf("accepted %s %v", scope, profile)
			}
		}
	}
	for _, bad := range []func(*v1.Pod){
		func(p *v1.Pod) { p.Spec.SecurityContext.RunAsUser = ptr.To(int64(0)) },
		func(p *v1.Pod) { p.Spec.InitContainers[0].SecurityContext.RunAsUser = ptr.To(int64(-1)) },
		func(p *v1.Pod) { p.Spec.Containers[0].SecurityContext.RunAsGroup = ptr.To(int64(1 << 32)) },
		func(p *v1.Pod) { p.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation = ptr.To(true) },
		func(p *v1.Pod) { p.Spec.InitContainers[0].SecurityContext.Privileged = ptr.To(true) },
		func(p *v1.Pod) { p.Spec.Containers[0].SecurityContext.Capabilities.Add = []v1.Capability{"NET_ADMIN"} },
		func(p *v1.Pod) { p.Spec.SecurityContext.FSGroup = ptr.To(int64(1)) },
		func(p *v1.Pod) { p.Spec.HostNetwork = true },
		func(p *v1.Pod) {
			p.Annotations = map[string]string{"seccomp.security.alpha.kubernetes.io/pod": "unconfined"}
		},
		func(p *v1.Pod) {
			p.Annotations = map[string]string{"container.seccomp.security.alpha.kubernetes.io/app": "unconfined"}
		},
	} {
		p := restrictedPod()
		bad(p)
		if validate(p, f) == nil {
			t.Fatal("accepted unsafe Pod")
		}
	}
}
