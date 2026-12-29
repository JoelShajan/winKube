package docker

import (
	"context"
	"errors"
	"math"

	"github.com/JoelShajan/winKube/internal/contract"
)

// Each Pod uses a single IP. Leave room in the bridge's /25 allocation
// pool for the engine and local service frontends.
const podCeiling = 110

// Capacity derives CPU and memory from the engine. Reserve addresses in
// the Pod allocation pool for the bridge and local Service frontends.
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
	return contract.Capacity{CPUMillis: info.NCPU * 1000, MemoryBytes: info.MemTotal, MaxPods: podCeiling}, nil
}
