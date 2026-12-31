// Package selinux validates Linux process label requests at the worker and CRI boundaries.
package selinux

import (
	"errors"
	"regexp"

	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/pod-security-admission/policy"
)

// Use the newest Baseline check in the pinned Kubernetes module. Apply it
// to each label separately so a rejected debugger cannot stop a running Pod.
var baseline = policy.CheckSELinuxOptions().Versions

// Accept numeric sensitivities and optional category sets. The enforcing
// runtime validates the values against its own policy and category range.
var level = regexp.MustCompile(`^s[0-9]+(:c[0-9]+(\.c[0-9]+)?(,c[0-9]+(\.c[0-9]+)?)*)?$`)

// Check rejects settings outside the supported subset without echoing
// user-supplied labels in Pod events or provider errors.
func Check(opts *cri.SELinuxOption) error {
	if opts == nil {
		return nil
	}
	spec := &v1.PodSpec{SecurityContext: &v1.PodSecurityContext{SELinuxOptions: &v1.SELinuxOptions{
		User: opts.User, Role: opts.Role, Type: opts.Type, Level: opts.Level,
	}}}
	if !baseline[len(baseline)-1].CheckPod(nil, spec).Allowed {
		return errors.New("SELinux user, role or type violates Kubernetes Baseline policy")
	}
	if opts.Level != "" && !level.MatchString(opts.Level) {
		return errors.New("unsupported SELinux level")
	}
	return nil
}
