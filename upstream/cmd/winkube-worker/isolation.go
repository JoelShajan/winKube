package main

import (
	"context"
	"errors"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/projection"
	v1 "k8s.io/api/core/v1"
	utilsysctl "k8s.io/component-helpers/node/util/sysctl"
	"k8s.io/kubernetes/pkg/kubelet/lifecycle"
	"k8s.io/kubernetes/pkg/kubelet/sysctl"
	"k8s.io/utils/ptr"
)

var errSysctl = errors.New("sysctl is not permitted in this Pod")

func podSysctls(p *v1.Pod) map[string]string {
	if p.Spec.SecurityContext == nil || len(p.Spec.SecurityContext.Sysctls) == 0 {
		return nil
	}
	settings := map[string]string{}
	for _, s := range p.Spec.SecurityContext.Sysctls {
		settings[utilsysctl.NormalizeName(s.Name)] = s.Value
	}
	return settings
}

// Apply the upstream kubelet's namespace rules against provider-supported
// names. Reject aliases that would overwrite an earlier normalized entry.
func validateSysctls(p *v1.Pod, features contract.Features) error {
	settings := podSysctls(p)
	if settings == nil {
		return nil
	}
	if len(settings) != len(p.Spec.SecurityContext.Sysctls) || contract.CheckSysctls(settings, features.Sysctls, p.Spec.HostNetwork) != nil {
		return errSysctl
	}
	allow, err := sysctl.NewAllowlist(features.Sysctls)
	if err != nil || !allow.Admit(context.Background(), &lifecycle.PodAdmitAttributes{Pod: p}).Admit {
		return errSysctl
	}
	return nil
}

func nodePath(v *v1.HostPathVolumeSource, node string) *projection.NodePath {
	return &projection.NodePath{Node: node, Path: v.Path, Type: string(ptr.Deref(v.Type, v1.HostPathUnset))}
}

func nodeMounts(c v1.Container, name string) (map[string]bool, error) {
	paths := map[string]bool{}
	for _, m := range c.VolumeMounts {
		if m.Name != name {
			continue
		}
		if m.SubPath != "" || m.SubPathExpr != "" {
			return nil, errors.New("hostPath subpaths are unsupported")
		}
		paths[m.MountPath] = m.ReadOnly
	}
	return paths, nil
}
