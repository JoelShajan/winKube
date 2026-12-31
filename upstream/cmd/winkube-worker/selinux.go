package main

import (
	"errors"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/selinux"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/kubernetes/pkg/securitycontext"
)

func labelOptions(opts *v1.SELinuxOptions) *cri.SELinuxOption {
	if opts == nil {
		return nil
	}
	return &cri.SELinuxOption{User: opts.User, Role: opts.Role, Type: opts.Type, Level: opts.Level}
}

func sandboxLabel(p *v1.Pod) *cri.SELinuxOption {
	if sc := p.Spec.SecurityContext; sc != nil {
		return labelOptions(sc.SELinuxOptions)
	}
	return nil
}

func memberLabel(p *v1.Pod, c *v1.Container) *cri.SELinuxOption {
	if (p.Spec.SecurityContext == nil || p.Spec.SecurityContext.SELinuxOptions == nil) && (c.SecurityContext == nil || c.SecurityContext.SELinuxOptions == nil) {
		return nil
	}
	return labelOptions(securitycontext.DetermineEffectiveSecurityContext(p, c).SELinuxOptions)
}

func checkLabel(opts *cri.SELinuxOption, f contract.Features) error {
	if opts == nil {
		return nil
	}
	if !f.SELinux || !f.SecurityContext {
		return errors.New("provider cannot enforce SELinux process labels")
	}
	return selinux.Check(opts)
}

// Private scratch volumes and file projections use recursive relabeling
// under both Kubernetes change policies. Never relabel a shared node path,
// persistent claim or image on behalf of one container.
func validateMemberLabel(p *v1.Pod, c *v1.Container, f contract.Features) error {
	opts := memberLabel(p, c)
	if err := checkLabel(opts, f); err != nil || opts == nil {
		return err
	}
	if sc := p.Spec.SecurityContext; sc != nil && sc.SELinuxChangePolicy != nil {
		switch *sc.SELinuxChangePolicy {
		case v1.SELinuxChangePolicyRecursive, v1.SELinuxChangePolicyMountOption:
		default:
			return errors.New("unsupported SELinux change policy")
		}
	}
	hosts := managedHosts(p, *c, f)
	if hosts && p.Spec.HostNetwork && f.HostPath && len(p.Spec.HostAliases) == 0 {
		return errors.New("cannot relabel a shared node hosts file")
	}
	resolver := f.ResolverFiles && (p.Spec.DNSConfig != nil || p.Spec.HostNetwork && p.Spec.DNSPolicy == v1.DNSClusterFirstWithHostNet)
	if (len(c.VolumeMounts) > 0 || hosts || resolver) && !f.SELinuxRelabel {
		return errors.New("provider cannot relabel SELinux volumes")
	}
	for _, m := range c.VolumeMounts {
		for _, v := range p.Spec.Volumes {
			if m.Name == v.Name && (v.HostPath != nil || v.PersistentVolumeClaim != nil || v.Image != nil) {
				return errors.New("SELinux requires private volume storage")
			}
		}
	}
	return nil
}
