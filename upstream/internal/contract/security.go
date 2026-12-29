package contract

import (
	"errors"
	"math"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// ValidLinuxID limits numeric identities to the range shared by the providers.
// An unset ID leaves selection to the image. Never truncate a supplied ID.
func ValidLinuxID(id *int64) bool {
	return id == nil || (*id >= 0 && *id <= math.MaxInt32)
}

// CheckLinuxSecurity rechecks translated settings before either provider
// acts on them. Never replace a rejected profile with a weaker default.
func CheckLinuxSecurity(cfg *cri.ContainerConfig) error {
	sc := cfg.GetLinux().GetSecurityContext()
	if sc == nil || sc.Privileged || !sc.NoNewPrivs || len(sc.GetCapabilities().GetAddCapabilities()) != 0 ||
		len(sc.GetCapabilities().GetAddAmbientCapabilities()) != 0 || sc.RunAsUsername != "" || sc.SeccompProfilePath != "" {
		return errors.New("unsafe container security context")
	}
	if p := sc.Seccomp; p != nil && (p.ProfileType != cri.SecurityProfile_RuntimeDefault || p.LocalhostRef != "") {
		return errors.New("unsupported seccomp profile")
	}
	uid, gid := sc.RunAsUser.GetValue(), sc.RunAsGroup.GetValue()
	if !ValidLinuxID(&uid) || !ValidLinuxID(&gid) || (sc.RunAsGroup != nil && sc.RunAsUser == nil) ||
		(cfg.Annotations["winkube.local/non-root"] == "true" && sc.RunAsUser != nil && uid == 0) {
		return errors.New("invalid Linux identity")
	}
	return nil
}
