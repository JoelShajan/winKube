package network

import (
	"context"
	"net"
)

// Dialer connects only to a verified running container attempt. The handle
// is opaque to the worker and must not be interpreted as a host address.
type Dialer interface {
	Dial(context.Context, string, int32) (net.Conn, error)
}

// Binding describes a selected network independently of the CRI clients.
// A nil Plane delegates Pod attachment and removal to the runtime without
// installing cluster routes. The dial path is an independent capability.
type Binding struct {
	Name        string
	Plane       Provider
	Connections Dialer
	Policy      bool
}

// Attachment identifies the sandbox attempt observed in a complete CRI
// inventory. Only the local provider can interpret the instance handle.
type Attachment struct {
	Node     string
	Sandbox  string
	Instance string
}
