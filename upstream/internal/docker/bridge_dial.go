package docker

import (
	"context"
	"errors"
	"github.com/JoelShajan/winKube/internal/relay"
	"net"
	"net/netip"
	"sync"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
)

// A helper replacement must not reuse the previous helper's channel.
type bridgeTunnel struct {
	mu     sync.Mutex
	helper string
	client *relay.Tunnel
	closed bool
}

func (t *bridgeTunnel) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	if t.client != nil {
		t.client.Close()
	}
}

// DialCluster revalidates the network attachment before using the trusted
// bridge helper. Service traffic goes through the existing relay. The
// control plane does not need to expose a Pod port on Windows.
func (b *bridgeProvider) DialCluster(ctx context.Context, t network.ClusterTarget) (net.Conn, error) {
	d := b.engine
	addr := t.Address.Addr()
	if d.bridge == nil || !addr.Is4() || !addr.IsGlobalUnicast() || t.Address.Port() == 0 {
		return nil, errors.New("invalid cluster destination")
	}
	ip := addr.String()
	if t.PodUID != "" {
		instance := t.Attachment.Instance
		d.mu.Lock()
		uid := d.owned[instance]
		d.mu.Unlock()
		if uid != t.PodUID || t.Attachment.Sandbox != uid {
			return nil, errors.New("stale Pod attachment")
		}
		i, err := d.inspect(ctx, instance)
		if err != nil || !i.State.Running {
			return nil, errors.New("Pod attempt unavailable")
		}
		if pause := d.pauseID(uid); pause != "" {
			var box inspection
			if err := d.call(ctx, "GET", "/containers/"+pause+"/json", nil, &box); err != nil || !box.State.Running {
				return nil, errors.New("sandbox unavailable")
			}
			i = box
		}
		if i.NetworkSettings.Networks[d.bridge.name].IPAddress != ip {
			return nil, errors.New("Pod address changed")
		}
	} else {
		helpers, err := d.helpers(ctx)
		if err != nil || ip == d.bridge.dns || helpers[ip].ID == "" || helpers[ip].State != "running" {
			return nil, errors.New("Service relay unavailable")
		}
	}
	return d.bridgeDial(ctx, ip, int32(t.Address.Port()))
}

// Port-forward and probes travel through a Docker exec stream in the
// network helper. The workload does not need a published port or any tools.
func (d *dockerRuntime) bridgeDial(ctx context.Context, ip string, port int32) (net.Conn, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() || port < 1 || port > 65535 {
		return nil, errors.New("missing Pod address")
	}
	rows, err := d.helpers(ctx)
	if err != nil {
		return nil, err
	}
	helper := rows[d.bridge.dns]
	if helper.ID == "" || helper.State != "running" {
		return nil, errors.New("network helper unavailable")
	}
	t := &d.bridge.tunnel
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errors.New("network closed")
	}
	if t.helper != helper.ID {
		if t.client != nil {
			t.client.Close()
		}
		t.helper = helper.ID
		t.client = relay.NewTunnel(func(ctx context.Context, conn net.Conn) {
			_, _ = d.stream(ctx, helper.ID, []string{"/netd", "tunnel"}, contract.Session{In: conn, Out: conn})
		})
	}
	client := t.client
	t.mu.Unlock()
	return client.Dial(ctx, netip.AddrPortFrom(addr, uint16(port)))
}
