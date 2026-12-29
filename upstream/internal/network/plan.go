// Package network defines the data plane without a container runtime or
// Kubernetes client dependency. Providers consume whole, replaceable snapshots.
package network

import (
	"context"
	"net/netip"
)

// AddressProvider reports the active Pod range for peer verification.
// The provider must exclude Service and infrastructure addresses.
type AddressProvider interface {
	PodRange() netip.Prefix
}

// Provider owns a lab's network. OpenNetwork returns the DNS address.
// ApplyNetwork replaces the desired state. CloseNetwork releases lab resources.
type Provider interface {
	OpenNetwork(context.Context, string) (string, error)
	ApplyNetwork(context.Context, Plan) error
	CloseNetwork(context.Context) error
}

// PodAddress identifies the verified IPv4 address in container annotations.
const PodAddress = "io.winkube.pod-ip"

// Domain is the cluster DNS suffix used for Service and Pod records.
const Domain = "cluster.local"

// Plan describes one complete network reconciliation. Addresses and Targets
// refer to the same set of Pod identities used to evaluate policy.
type Plan struct {
	Addresses map[string]string // Pod UID to active IPv4 address
	Policies  map[string]Policy // selected Pod UID to effective rules
	Targets   map[string]string // live Pod UID to a verified container handle
	Records   map[string]Record
	Services  map[string][]Listener // keyed by virtual IPv4 address
}

// Record holds the address, alias or SRV answers for a DNS name.
type Record struct {
	Addresses []string
	Alias     string
	SRV       []Location
}

// Location identifies a named port target in an SRV answer.
type Location struct {
	Target string
	Port   uint16
}

// Listener describes one Service port and its eligible backend addresses.
// BySource preserves client identity across the relay. External applies to
// connections from a host NodePort.
type Listener struct {
	Port         int32
	Protocol     string
	NodePort     int32
	Destinations []string
	BySource     map[string][]string // nil means unrestricted
	External     []string            // permitted endpoints for the host NodePort
	ClientIP     bool
	// APIPort is set only for the local kubernetes.default TLS Service.
	APIPort int
}

// Config is the subset of a plan sent to one network helper.
type Config struct {
	// RelayDeadline is the Unix deadline for accepting new connections. DNS
	// does not use this field. Each complete reconciliation can extend it.
	RelayDeadline int64
	DNS           bool
	Records       map[string]Record
	Listeners     []Listener
}
