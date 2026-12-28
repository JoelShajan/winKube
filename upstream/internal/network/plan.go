// Package network defines the data plane without a container runtime or
// Kubernetes client dependency. Providers consume whole, replaceable snapshots.
package network

import "context"

type Provider interface {
	OpenNetwork(context.Context, string) (string, error)
	ApplyNetwork(context.Context, Plan) error
	CloseNetwork(context.Context) error
}

const PodAddress = "io.winkube.pod-ip"
const Domain = "cluster.local"

type Plan struct {
	Addresses map[string]string // Pod UID to active IPv4 address
	Policies  map[string]Policy // selected Pod UID to effective rules
	Targets   map[string]string // live Pod UID to a verified container handle
	Records   map[string]Record
	Services  map[string][]Listener // keyed by virtual IPv4 address
}

type Record struct {
	Addresses []string
	Alias     string
	SRV       []Location
}
type Location struct {
	Target string
	Port   uint16
}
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

type Config struct {
	DNS       bool
	Records   map[string]Record
	Listeners []Listener
}
