package contract

import (
	"context"
	"path"
	"strings"
)

// TerminationPath is a container destination. Providers must allocate the
// backing file themselves and never use this string as a host path.
const TerminationPath = "io.winkube.termination-path"

// TerminationReader obtains the file for a confirmed exited attempt.
// An unavailable file yields an empty message and permits log fallback.
type TerminationReader interface {
	ReadTerminationMessage(context.Context, string) string
}

// ValidTerminationPath accepts clean absolute Linux file paths. Exclude
// kernel filesystems, devices, and files supplied by the network provider.
func ValidTerminationPath(dest string) bool {
	if !path.IsAbs(dest) || path.Clean(dest) != dest || dest == "/" || strings.ContainsAny(dest, "\\\x00\r\n") {
		return false
	}
	switch strings.SplitN(dest[1:], "/", 2)[0] {
	case "sys", "proc":
		return false
	case "dev":
		return strings.HasPrefix(dest, "/dev/termination-") && path.Dir(dest) == "/dev"
	}
	return dest != "/etc/hosts" && dest != "/etc/resolv.conf" && dest != "/etc/hostname"
}
