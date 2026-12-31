package main

import (
	"errors"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

func TestRootDoesNotEnablePrivilege(t *testing.T) {
	p := sample()
	c := p.Spec.Containers[0]
	c.SecurityContext = &v1.SecurityContext{RunAsUser: ptr.To(int64(0))}
	got, err := securityContext(p, c, nil)
	if err != nil || got.RunAsUser == nil || got.RunAsUser.Value != 0 || got.Privileged || !got.NoNewPrivs {
		t.Fatal(got, err)
	}
	c.SecurityContext.Privileged = ptr.To(true)
	if _, err := securityContext(p, c, nil); err == nil {
		t.Fatal("silently downgraded a privileged request")
	}
	p.Spec.InitContainers = []v1.Container{c}
	if validate(p, contract.Features{InitContainers: true, SecurityContext: true}) == nil {
		t.Fatal("privileged init accepted")
	}
}

func TestSysctlAdmission(t *testing.T) {
	f := contract.Features{Sysctls: contract.SafeSysctls("")}
	p := sample()
	p.Spec.SecurityContext = &v1.PodSecurityContext{}
	for _, test := range []struct {
		name             string
		network, ipc, ok bool
	}{
		{"kernel.shm_rmid_forced", false, false, true},
		{"kernel/shm_rmid_forced", false, false, true},
		{"kernel.shm_rmid_forced", false, true, false},
		{"net.ipv4.tcp_syncookies", false, false, true},
		{"net.ipv4.tcp_syncookies", true, false, false},
		{"kernel.msgmax", false, false, false},
		{"net.ipv4.ip_forward", false, false, false},
	} {
		p.Spec.HostNetwork, p.Spec.HostIPC = test.network, test.ipc
		p.Spec.SecurityContext.Sysctls = []v1.Sysctl{{Name: test.name, Value: "1"}}
		err := validateSysctls(p, f)
		if (err == nil) != test.ok {
			t.Fatalf("unexpected decision for %+v: %v", test, err)
		}
	}
	p.Spec.SecurityContext.Sysctls = []v1.Sysctl{{Name: "kernel/shm_rmid_forced", Value: "1"}}
	if err := validate(p, f); err != nil {
		t.Fatal(err)
	}
	if sandbox(p).GetLinux().GetSysctls()["kernel.shm_rmid_forced"] != "1" {
		t.Fatal("missing normalized CRI sandbox setting")
	}
	if err := validateSysctls(p, contract.Features{}); !errors.Is(err, errSysctl) {
		t.Fatal("provider lacks sysctls")
	}
	p.Spec.SecurityContext.Sysctls = append(p.Spec.SecurityContext.Sysctls, v1.Sysctl{Name: "kernel.shm_rmid_forced", Value: "0"})
	if validateSysctls(p, f) == nil {
		t.Fatal("duplicate normalized sysctls accepted")
	}
}

func TestNodePathValidation(t *testing.T) {
	p := sample()
	p.Spec.Volumes = []v1.Volume{{Name: "data", VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/tmp/data", Type: ptr.To(v1.HostPathDirectoryOrCreate)}}}}
	c := &p.Spec.Containers[0]
	c.VolumeMounts = []v1.VolumeMount{{Name: "data", MountPath: "/a", ReadOnly: true}, {Name: "data", MountPath: "/b"}}
	f := contract.Features{HostPath: true, SubPath: true}
	if err := validate(p, f); err != nil {
		t.Fatal(err)
	}
	w := worker{}
	vols, err := w.volumes(t.Context(), p, *c, nil)
	v := vols["data"]
	if err != nil || v.NodePath == nil || v.NodePath.Node != w.name() || !v.NodeTargets["/a"] || v.NodeTargets["/b"] || len(v.NodeTargets) != 2 {
		t.Fatal(v, err)
	}
	c.VolumeMounts[0].SubPath = "nested"
	if validate(p, f) == nil {
		t.Fatal("unsupported node subpath accepted")
	}
}
