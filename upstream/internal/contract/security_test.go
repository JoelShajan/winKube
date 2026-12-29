package contract

import (
	"testing"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestLinuxSecurityBoundary(t *testing.T) {
	if CheckLinuxSecurity(nil) == nil || CheckLinuxSecurity(&cri.ContainerConfig{}) == nil {
		t.Fatal("missing context accepted")
	}
	for name, sc := range map[string]*cri.LinuxContainerSecurityContext{
		"privileged":                {Privileged: true},
		"unconfined":                {Seccomp: &cri.SecurityProfile{ProfileType: cri.SecurityProfile_Unconfined}},
		"local":                     {Seccomp: &cri.SecurityProfile{ProfileType: cri.SecurityProfile_Localhost, LocalhostRef: "profile"}},
		"mixed":                     {Seccomp: &cri.SecurityProfile{LocalhostRef: "unexpected"}},
		"legacy":                    {SeccompProfilePath: "unconfined"},
		"capability":                {Capabilities: &cri.Capability{AddCapabilities: []string{"SYS_ADMIN"}}},
		"ambient":                   {Capabilities: &cri.Capability{AddAmbientCapabilities: []string{"NET_RAW"}}},
		"root":                      {RunAsUser: &cri.Int64Value{Value: 0}},
		"group alone":               {RunAsGroup: &cri.Int64Value{Value: 1000}},
		"invalid UID":               {RunAsUser: &cri.Int64Value{Value: -1}},
		"overflow":                  {RunAsUser: &cri.Int64Value{Value: 1 << 32}},
		"named user":                {RunAsUsername: "root"},
		"missing no-new-privileges": {},
	} {
		sc.NoNewPrivs = name != "missing no-new-privileges"
		cfg := &cri.ContainerConfig{Linux: &cri.LinuxContainerConfig{SecurityContext: sc}, Annotations: map[string]string{"winkube.local/non-root": "true"}}
		if CheckLinuxSecurity(cfg) == nil {
			t.Error("accepted", name)
		}
	}
}
