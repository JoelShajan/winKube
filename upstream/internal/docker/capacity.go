package docker

import (
	"context"
	"errors"
	"math"

	"github.com/JoelShajan/winKube/internal/contract"
)

// Capacity reports shared engine resources and the local Pod slots used
// to size the network. Remote workers report their reservations separately.
func (d *dockerRuntime) Capacity(ctx context.Context) (contract.Capacity, error) {
	var info struct {
		SecurityOptions                     []string
		NCPU, MemTotal                      int64
		CpuCfsQuota, CPUShares, MemoryLimit bool
	}
	if err := d.call(ctx, "GET", "/info", nil, &info); err != nil {
		return contract.Capacity{}, err
	}
	// Share the heartbeat's daemon snapshot with admission. Container
	// creation checks the engine again in case the default changed.
	d.runtimeDefault.Store(hasBuiltinSeccomp(info.SecurityOptions))
	if info.NCPU <= 0 || info.NCPU > math.MaxInt64/1000 || info.MemTotal <= 0 {
		return contract.Capacity{}, errors.New("Docker did not report usable CPU and memory capacity")
	}
	if !info.CpuCfsQuota || !info.CPUShares || !info.MemoryLimit {
		return contract.Capacity{}, errors.New("the Linux engine must support CPU quotas, CPU shares and memory limits")
	}
	return contract.Capacity{CPUMillis: info.NCPU * 1000, MemoryBytes: info.MemTotal, MaxPods: d.options.LocalSlots}, nil
}
