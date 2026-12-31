package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
)

const policyKey = "io.winkube.policy"

// Policy updates and container startup share this lock. A selected Pod
// receives its filter before any application or init process can run.
type guardState struct {
	sync.RWMutex
	desired   map[string]network.Policy
	installed map[string]installedFilter
}

// Hold the policy snapshot through the engine operation. Independent
// starts can share the read lock only when no filter can be installed
// or removed. A queued policy update blocks subsequent readers.
func (g *guardState) lockStart() func() {
	g.RLock()
	if len(g.desired) == 0 && len(g.installed) == 0 {
		return g.RUnlock
	}
	g.RUnlock()
	g.Lock()
	return g.Unlock
}

// Docker can reuse a container ID after recreating its network namespace.
// The old kernel rules no longer attest to the new namespace.
type installedFilter struct {
	sandbox, started string
	data             []byte
}

func allow(ip, proto string, port int32) network.Rule {
	return network.Rule{CIDR: ip + "/32", Protocol: proto, First: port, Last: port}
}

// The proxy checks both directions against the original Pod IPs. Allow
// just the relay hops needed by that connection in the private namespace.
func effectivePolicies(plan network.Plan, dns string) map[string]network.Policy {
	rules := plan.Policies
	if len(rules) == 0 {
		return rules
	}
	sources := map[string]string{}
	for uid, addr := range plan.Addresses {
		sources[addr] = uid
	}
	for uid, p := range rules {
		if self := plan.Addresses[uid]; self != "" {
			if p.Ingress.Isolated {
				p.Ingress.Allow = append(p.Ingress.Allow, allow(self, "", 0))
			}
			if p.Egress.Isolated {
				p.Egress.Allow = append(p.Egress.Allow, allow(self, "", 0))
			}
		}
		if p.Ingress.Isolated {
			// The trusted bridge helper originates probes and port-forward.
			p.Ingress.Allow = append(p.Ingress.Allow, allow(dns, "", 0))
		}
		if p.Egress.Isolated {
			for _, proto := range []string{"udp", "tcp"} {
				if p.Egress.Allows(dns, proto, 53) {
					p.Egress.Allow = append(p.Egress.Allow, allow("127.0.0.11", proto, 53))
				}
			}
		}
		rules[uid] = p
	}
	for vip, listeners := range plan.Services {
		for _, l := range listeners {
			for src, dests := range l.BySource {
				uid := sources[src]
				p := rules[uid]
				if len(dests) > 0 && p.Egress.Isolated {
					p.Egress.Allow = append(p.Egress.Allow, allow(vip, l.Protocol, l.Port))
					rules[uid] = p
				}
			}
			for _, dest := range l.Destinations {
				ip, raw, err := net.SplitHostPort(dest)
				port, parseErr := strconv.ParseInt(raw, 10, 32)
				if err != nil || parseErr != nil {
					continue
				}
				uid := sources[ip]
				p := rules[uid]
				if !p.Ingress.Isolated {
					continue
				}
				p.Ingress.Allow = append(p.Ingress.Allow, allow(vip, l.Protocol, int32(port)))
				if l.NodePort != 0 {
					frontend := netip.MustParseAddr(dns).Next().String()
					p.Ingress.Allow = append(p.Ingress.Allow, allow(frontend, l.Protocol, int32(port)))
				}
				rules[uid] = p
			}
		}
	}
	for _, p := range rules {
		for _, rs := range [][]network.Rule{p.Ingress.Allow, p.Egress.Allow} {
			sort.SliceStable(rs, func(i, j int) bool {
				a, b := rs[i], rs[j]
				if a.CIDR != b.CIDR {
					return a.CIDR < b.CIDR
				}
				if a.Protocol != b.Protocol {
					return a.Protocol < b.Protocol
				}
				if a.First != b.First {
					return a.First < b.First
				}
				return a.Last < b.Last
			})
		}
	}
	return rules
}

func (d *dockerRuntime) syncFilters(ctx context.Context, plan network.Plan) error {
	d.guards.Lock()
	defer d.guards.Unlock()
	d.guards.desired = effectivePolicies(plan, d.bridge.dns)
	if d.guards.installed == nil {
		d.guards.installed = map[string]installedFilter{}
	}
	var failures []error
	for uid, target := range plan.Attachments {
		id := target.Instance
		d.mu.Lock()
		valid := d.owned[id] == uid && uid != "" && target.Sandbox == uid
		d.mu.Unlock()
		if !valid {
			failures = append(failures, errors.New("invalid network policy target"))
			continue
		}
		if holder := d.pauseID(uid); holder != "" {
			id = holder
		}
		if err := d.ensureFilter(ctx, uid, id); err != nil {
			// Do not leave a running application with a weaker old filter.
			stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			stopErr := d.stopMembers(stopCtx, uid)
			cancel()
			failures = append(failures, fmt.Errorf("isolate Pod %s: %w", uid, errors.Join(err, stopErr)))
		}
	}
	return errors.Join(failures...)
}

func (d *dockerRuntime) ensureFilter(parent context.Context, uid, id string) error {
	policy := d.guards.desired[uid]
	before := d.guards.installed[id]
	if !policy.Isolated() && before.data == nil {
		return nil
	}
	data, err := json.Marshal(policy)
	if err != nil || len(data) > 120<<10 {
		return errors.New("network policy exceeds filter capacity")
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	if len(id) != 64 || !safeID.MatchString(uid) {
		return errors.New("invalid network namespace identity")
	}
	var target struct {
		Config     struct{ Labels map[string]string }
		HostConfig struct{ NetworkMode string }
		State      struct {
			Running   bool
			StartedAt string
		}
		NetworkSettings struct{ SandboxID string }
	}
	if err := d.call(ctx, "GET", "/containers/"+id+"/json", nil, &target); err != nil {
		return err
	}
	labels := target.Config.Labels
	if labels[ownerKey] != d.owner || (labels[podKey] != uid && labels[pauseKey] != uid) || target.HostConfig.NetworkMode != d.bridge.name || !target.State.Running {
		return errors.New("refusing to modify an unowned or inactive network")
	}
	sandbox, started := target.NetworkSettings.SandboxID, target.State.StartedAt
	if sandbox != "" && started != "" && sandbox == before.sandbox && started == before.started && bytes.Equal(data, before.data) {
		return nil
	}
	// Clear the cache first. A failed or interrupted helper must run again.
	delete(d.guards.installed, id)
	if err := d.applyFilter(ctx, uid, id, data); err != nil {
		return err
	}
	if policy.Isolated() {
		d.guards.installed[id] = installedFilter{sandbox, started, data}
	}
	return nil
}

// Run the bundled helper only in a verified, cluster-owned namespace.
// It has no mount, host network, engine socket or application credentials.
func (d *dockerRuntime) applyFilter(ctx context.Context, uid, id string, data []byte) error {
	body := map[string]any{
		"Image": d.bridge.image, "Cmd": []string{"/netd", "policy", string(data)}, "User": "0:0",
		"Labels": map[string]string{ownerKey: d.owner, policyKey: uid},
		"HostConfig": map[string]any{"NetworkMode": "container:" + id, "CapDrop": []string{"ALL"}, "CapAdd": []string{"NET_ADMIN"},
			"SecurityOpt": []string{"no-new-privileges"}, "ReadonlyRootfs": true, "PidsLimit": 32, "Memory": 64 << 20},
	}
	var h helper
	if err := d.call(ctx, "POST", "/containers/create", body, &h); err != nil {
		return err
	}
	if len(h.ID) != 64 {
		return errors.New("missing network helper identity")
	}
	defer func() {
		clean, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = d.removeHelper(clean, h)
	}()
	if err := d.call(ctx, "POST", "/containers/"+h.ID+"/start", nil, nil); err != nil {
		return err
	}
	var result struct{ StatusCode int }
	if err := d.call(ctx, "POST", "/containers/"+h.ID+"/wait?condition=not-running", nil, &result); err != nil {
		return err
	}
	if result.StatusCode != 0 {
		return fmt.Errorf("network filter failed (exit %d)", result.StatusCode)
	}
	return nil
}

// Only a worker interrupted between creation and cleanup can leave a
// filter helper. Never match an application by an inherited image label.
func (d *dockerRuntime) clearFilterHelpers(ctx context.Context) error {
	var rows []struct {
		ID      string
		Labels  map[string]string
		Command string
	}
	if err := d.call(ctx, "GET", "/containers/json?all=1&filters="+d.filter(), nil, &rows); err != nil {
		return err
	}
	for _, row := range rows {
		if row.Labels[ownerKey] != d.owner || row.Labels[podKey] != "" || !safeID.MatchString(row.Labels[policyKey]) || len(row.ID) != 64 || !strings.HasPrefix(row.Command, "/netd policy ") {
			continue
		}
		if err := d.removeHelper(ctx, helper{ID: row.ID}); err != nil {
			return err
		}
	}
	return nil
}
