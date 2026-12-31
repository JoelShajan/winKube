package contract

import (
	"slices"
	"testing"

	"k8s.io/kubernetes/pkg/util/kernel"
)

func TestKernelGatedSysctls(t *testing.T) {
	const name = "net.ipv4.tcp_keepalive_time"
	if slices.Contains(SafeSysctls("unknown"), name) || !slices.Contains(SafeSysctls(kernel.TCPKeepAliveTimeNamespacedKernelVersion+"-provider"), name) {
		t.Fatal("kernel gate mismatch")
	}
	for _, key := range []string{"kernel.msgmax", "net.ipv4.tcp_syncookies"} {
		if CheckSysctls(map[string]string{key: "1"}, SafeSysctls(""), true) == nil {
			t.Fatalf("allowed %s in shared namespace", key)
		}
	}
}
