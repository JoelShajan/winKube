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

// ServiceStager lets a provider defer new listeners when provisioning a
// burst would delay updates to existing routes. Only remove new addresses
// from the supplied map. The next reconciliation rebuilds it from the API.
type ServiceStager interface {
	StageServices(map[string][]Listener)
}

// NodeProvider provisions a private network namespace for each local Node.
// Its addresses must remain stable until CloseNetwork. The control plane
// never binds its Windows listeners to these workload addresses.
type NodeProvider interface {
	OpenNodes(context.Context, []string) (map[string]string, error)
}

// PodAddress identifies the verified IPv4 address in container annotations.
const PodAddress = "io.winkube.pod-ip"

// Domain is the cluster DNS suffix used for Service and Pod records.
const Domain = "cluster.local"

// Plan describes a complete cluster snapshot. Revision increases within one
// coordinator session. Failed attempts consume their revision too.
type Plan struct {
	Addresses     map[string]string     // Pod UID to active IPv4 address
	Policies      map[string]Policy     // selected Pod UID to effective rules
	Attachments   map[string]Attachment // local Pod UID to its current sandbox
	Revision      uint64
	Records       map[string]Record
	NodeListeners map[string][]Listener // keyed by logical node name
	Services      map[string][]Listener // keyed by virtual IPv4 address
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
	Bind         string // optional IPv4 address in the listener's namespace
	Port         int32
	Protocol     string
	NodePort     int32
	Destinations []string
	BySource     map[string][]string // nil means unrestricted
	// Preserve the original policy for NodePort when ClusterIP traffic
	// has a stricter node-local scope. Never serialize this snapshot.
	nodePortView *Listener
	External     []string // permitted endpoints for the host NodePort
	ClientIP     bool
	// APIPort is set only for the local kubernetes.default TLS Service.
	APIPort int
}
