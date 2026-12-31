// Package relay describes the configuration shared by the Docker network
// adapter and its Linux helper. Other providers consume network.Plan directly.
package relay

import "github.com/JoelShajan/winKube/internal/network"

// Config is the subset of a plan sent to one network helper.
type Config struct {
	Node bool
	// RelayDeadline is the Unix deadline for accepting new connections. DNS
	// does not use this field. Each complete reconciliation can extend it.
	RelayDeadline int64
	DNS           bool
	Records       map[string]network.Record
	Listeners     []network.Listener
}
