package docker

import (
	"fmt"
	"net/netip"
)

// ReserveAddresses keeps Docker's automatic pool intact when it fits.
// An adjacent Service range can prevent expansion to the next prefix.
// Use free addresses beside the helpers for local sandboxes in that case.
// Joined workers always use the automatic pool that the coordinator verifies.
func (o *Options) ReserveAddresses(cidr string, adjacent netip.Addr, profile string, nodes int) error {
	o.fixedIPs = nil
	automatic, err := automaticCapacity(cidr, adjacent)
	if err != nil {
		return err
	}
	total := o.LocalSlots + o.PeerSlots
	if total <= automatic {
		return nil
	}
	spare := availableBesideHelpers(cidr, automatic)
	capacity := min(maxPoolSlots, automatic+int64(len(spare)))
	if o.PeerSlots > automatic {
		return fmt.Errorf("approved peers need %d addresses but only %d fit in the automatic Pod pool", o.PeerSlots, automatic)
	}
	if total > capacity {
		scope := "the available IPv4 network"
		if adjacent.IsValid() {
			scope = fmt.Sprintf("the space beside profile %s (%s)", profile, adjacent)
		}
		perNode := (capacity - o.PeerSlots) / int64(nodes)
		if perNode < 1 {
			return fmt.Errorf("Service range %s has %d Pod addresses in %s with %d reserved for peers. Reduce the node count or peer reservations", cidr, capacity, scope, o.PeerSlots)
		}
		return fmt.Errorf("Service range %s needs %d Pod addresses but only %d fit in %s. Set max_pods to %d or less under [node] in cluster.toml", cidr, total, capacity, scope, perNode)
	}
	o.fixedIPs = spare[:total-automatic]
	return nil
}

// Derive the exclusions from the actual layout. Docker reserves the network
// and broadcast addresses of the bridge, not of each internal address range.
func availableBesideHelpers(cidr string, slots int64) []string {
	if cidr == "10.96.0.0/12" {
		return nil
	}
	subnet, gw, pool, resolver, err := layout(cidr, slots)
	if err != nil {
		return nil
	}
	bridge := netip.MustParsePrefix(subnet)
	dynamic := netip.MustParsePrefix(pool)
	gateway, dns := netip.MustParseAddr(gw), netip.MustParseAddr(resolver)
	helpers := netip.PrefixFrom(gateway, netip.MustParsePrefix(cidr).Bits()).Masked()
	var ips []string
	for ip := helpers.Addr(); helpers.Contains(ip); ip = ip.Next() {
		if ip == gateway || ip == dns || ip == dns.Next() || dynamic.Contains(ip) || ip == bridge.Addr() || !bridge.Contains(ip.Next()) {
			continue
		}
		ips = append(ips, ip.String())
	}
	return ips
}

const fixedAddressKey = "io.winkube.sandbox-address"

// The caller holds pauseMu through both creation and start. Docker confirms
// the reservation at start. Inventory rebuilds the map after a worker exit.
func (d *dockerRuntime) freeAddress() string {
	for _, ip := range d.options.fixedIPs {
		if d.fixedHolders[ip] == "" {
			return ip
		}
	}
	return ""
}
