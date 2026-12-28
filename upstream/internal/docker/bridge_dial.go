package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
)

type bridgeConn struct {
	net.Conn
	cancel context.CancelFunc
}

// Close cancels the relay and closes the underlying connection.
func (c *bridgeConn) Close() error { c.cancel(); return c.Conn.Close() }

// Port-forward and probes travel through a Docker exec stream in the
// network helper. The workload does not need a published port or any tools.
func (d *dockerRuntime) bridgeDial(ctx context.Context, ip string, port int32) (net.Conn, error) {
	if net.ParseIP(ip).To4() == nil {
		return nil, errors.New("missing Pod address")
	}
	rows, err := d.helpers(ctx)
	if err != nil {
		return nil, err
	}
	relay := rows[d.bridge.dns]
	if relay.ID == "" || relay.State != "running" {
		return nil, errors.New("network helper unavailable")
	}
	a, b := net.Pipe()
	streamCtx, cancel := context.WithCancel(ctx)
	client := &bridgeConn{a, cancel}
	go func() {
		defer b.Close()
		_, _ = d.stream(streamCtx, relay.ID, []string{"/netd", "dial", fmt.Sprintf("%s:%d", ip, port)}, contract.Session{In: b, Out: b})
	}()
	client.SetReadDeadline(time.Now().Add(4 * time.Second))
	var ack [1]byte
	if _, err := io.ReadFull(client, ack[:]); err != nil || ack[0] != 1 {
		client.Close()
		return nil, fmt.Errorf("cannot reach Pod TCP port %d", port)
	}
	client.SetReadDeadline(time.Time{})
	return client, nil
}
