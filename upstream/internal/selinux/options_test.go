package selinux

import (
	"testing"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestBaselineLabels(t *testing.T) {
	for _, opts := range []*cri.SELinuxOption{nil, {}, {Level: "s0"}, {Type: "container_t", Level: "s0:c0,c1"}, {Type: "container_init_t"}, {Type: "container_kvm_t"}, {Type: "container_engine_t", Level: "s0:c0.c1"}} {
		if err := Check(opts); err != nil {
			t.Fatal(opts, err)
		}
	}
	for _, opts := range []*cri.SELinuxOption{{User: "system_u"}, {Role: "system_r"}, {Type: "unconfined_t"}, {Type: "spc_t"}, {Level: "s0\x00"}, {Level: "s0:c"}, {Level: "s0:c0,"}, {Level: "disable"}} {
		if err := Check(opts); err == nil {
			t.Fatal("accepted", opts)
		}
	}
}
