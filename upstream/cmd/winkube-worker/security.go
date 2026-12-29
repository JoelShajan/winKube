package main

import (
	"errors"
	"strings"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Check both scopes even when a container overrides the Pod. An unsupported
// setting on any member must stop the entire Pod before init containers run.
func validateProfiles(p *v1.Pod, f contract.Features) error {
	for key := range p.Annotations {
		if key == "seccomp.security.alpha.kubernetes.io/pod" || strings.HasPrefix(key, "container.seccomp.security.alpha.kubernetes.io/") ||
			strings.HasPrefix(key, "container.apparmor.security.beta.kubernetes.io/") {
			return errors.New("legacy security profile annotations are unsupported")
		}
	}
	if sc := p.Spec.SecurityContext; sc != nil && sc.SeccompProfile != nil {
		if !f.SecurityContext || !f.RuntimeDefaultSeccomp {
			return capability(false, "RuntimeDefault seccomp")
		}
	}
	return nil
}

func applySeccomp(p *v1.Pod, c v1.Container, dst *cri.LinuxContainerSecurityContext) error {
	var pod, member *v1.SeccompProfile
	if sc := p.Spec.SecurityContext; sc != nil {
		pod = sc.SeccompProfile
	}
	if sc := c.SecurityContext; sc != nil {
		member = sc.SeccompProfile
	}
	for _, profile := range []*v1.SeccompProfile{pod, member} {
		if profile == nil {
			continue
		}
		if profile.Type != v1.SeccompProfileTypeRuntimeDefault || profile.LocalhostProfile != nil {
			return errors.New("only RuntimeDefault seccomp is supported")
		}
		dst.Seccomp = &cri.SecurityProfile{ProfileType: cri.SecurityProfile_RuntimeDefault}
	}
	return nil
}
