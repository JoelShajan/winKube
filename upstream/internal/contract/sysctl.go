package contract

import (
	"errors"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/version"
	utilsysctl "k8s.io/component-helpers/node/util/sysctl"
	"k8s.io/kubernetes/pkg/util/kernel"
)

// SafeSysctls follows the pinned kubelet safe_sysctls.go. The upstream
// discovery function reads the local kernel and returns nil on Windows.
// Use the workload provider's kernel release and upstream version gates.
func SafeSysctls(release string) []string {
	names := []string{"kernel.shm_rmid_forced", "net.ipv4.ip_local_port_range", "net.ipv4.tcp_syncookies", "net.ipv4.ping_group_range", "net.ipv4.ip_unprivileged_port_start"}
	base, _, _ := strings.Cut(release, "-")
	v, err := version.ParseGeneric(base)
	if err != nil {
		return names
	}
	for _, s := range []struct{ name, minimum string }{
		{"ip_local_reserved_ports", kernel.IPLocalReservedPortsNamespacedKernelVersion},
		{"tcp_keepalive_time", kernel.TCPKeepAliveTimeNamespacedKernelVersion},
		{"tcp_fin_timeout", kernel.TCPFinTimeoutNamespacedKernelVersion},
		{"tcp_keepalive_intvl", kernel.TCPKeepAliveIntervalNamespacedKernelVersion},
		{"tcp_keepalive_probes", kernel.TCPKeepAliveProbesNamespacedKernelVersion},
		{"tcp_rmem", kernel.TCPReceiveMemoryNamespacedKernelVersion},
		{"tcp_wmem", kernel.TCPTransmitMemoryNamespacedKernelVersion},
		{"tcp_slow_start_after_idle", kernel.TCPSlowStartAfterIdleNamespacedKernelVersion},
		{"tcp_notsent_lowat", kernel.TCPNotSentLowatNamespacedKernelVersion},
	} {
		if v.AtLeast(version.MustParseGeneric(s.minimum)) {
			names = append(names, "net.ipv4."+s.name)
		}
	}
	return names
}

// CheckSysctls rechecks normalized names at the CRI boundary. A network
// sysctl must never affect another Pod in a shared node namespace.
func CheckSysctls(values map[string]string, allowed []string, sharedNetwork bool) error {
	for key, value := range values {
		ns, _, pattern := utilsysctl.GetNamespace(key)
		if pattern || !slices.Contains(allowed, key) || strings.ContainsAny(value, "\x00\r\n") ||
			(ns != utilsysctl.IPCNamespace && (ns != utilsysctl.NetNamespace || sharedNetwork)) {
			return errors.New("sysctl is not allowed in this sandbox")
		}
	}
	return nil
}
