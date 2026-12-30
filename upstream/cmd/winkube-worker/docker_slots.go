package main

import (
	"errors"
	"github.com/JoelShajan/winKube/internal/docker"
	"net/netip"
	"strings"
)

// Preflight and startup use the same saved address reservation.
func reserveDockerSlots(cidr string, settings workerSettings, opts *docker.Options) error {
	var adjacent netip.Addr
	name, address, ok := strings.Cut(settings.adjacentService, "=")
	if settings.adjacentService != "" {
		ip, err := netip.ParseAddr(address)
		if !ok || name == "" || err != nil || !ip.Is4() {
			return errors.New("invalid adjacent Service address")
		}
		adjacent = ip
	}
	return opts.ReserveAddresses(cidr, adjacent, name, settings.count)
}
