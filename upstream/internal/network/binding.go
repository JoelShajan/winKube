package network

import (
	"context"
	"net"
	"net/netip"
)

// Dialer connects only to a verified running container attempt. The handle
// is opaque to the worker and must not be interpreted as a host address.
type Dialer interface {
	Dial(context.Context, string, int32) (net.Conn, error)
}

// ClusterDialer connects the control plane to managed Pod addresses and
// Service listeners. An empty Pod UID denotes a Service. Never resolve a
// hostname or fall back to the host network for an unknown destination.
type ClusterDialer interface {
	DialCluster(context.Context, ClusterTarget) (net.Conn, error)
}

// ClusterTarget describes a TCP destination from a committed network plan.
// Pod connections must still match the observed sandbox and live instance.
type ClusterTarget struct {
	Address    netip.AddrPort
	PodUID     string
	Attachment Attachment
}

// Binding describes a selected network independently of the CRI clients.
// A nil Plane delegates Pod attachment and removal to the runtime without
// installing cluster routes. The dial path is an independent capability.
type Binding struct {
	Name        string
	Plane       Provider
	Connections Dialer
	Cluster     ClusterDialer
	Policy      bool
}

// Attachment identifies the sandbox attempt observed in a complete CRI
// inventory. Only the local provider can interpret the instance handle.
type Attachment struct {
	Node     string
	Sandbox  string
	Instance string
}
