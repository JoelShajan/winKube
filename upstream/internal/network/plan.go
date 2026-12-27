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
	Records  map[string]Record
	Services map[string][]Listener // keyed by virtual IPv4 address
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
	ClientIP     bool
	// APIPort is set only for the local kubernetes.default TLS Service.
	APIPort int
}

type Config struct {
	DNS       bool
	Records   map[string]Record
	Listeners []Listener
}
