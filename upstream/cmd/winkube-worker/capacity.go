package main

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// A zero ceiling uses all of the provider capacity. These are placement
// budgets. They do not change the Windows supervisor's Job Object limits.
type nodeBudget struct{ cpu, memory, pods, podsPerCore uint }

func quantities(cpu, memory, pods int64) v1.ResourceList {
	return v1.ResourceList{
		v1.ResourceCPU:    *resource.NewMilliQuantity(cpu, resource.DecimalSI),
		v1.ResourceMemory: *resource.NewQuantity(memory, resource.BinarySI),
		v1.ResourcePods:   *resource.NewQuantity(pods, resource.DecimalSI),
	}
}
func emptyResources() v1.ResourceList { return quantities(0, 0, 0) }

func (b nodeBudget) apply(c contract.Capacity) (v1.ResourceList, v1.ResourceList, error) {
	if c.CPUMillis <= 0 || c.MemoryBytes <= 0 || c.MaxPods <= 0 || c.MaxPods > math.MaxInt32 {
		return nil, nil, errors.New("invalid runtime capacity")
	}
	if b.cpu > math.MaxUint32 || b.memory > math.MaxUint32 || b.pods > math.MaxInt32 || b.podsPerCore > math.MaxInt32 {
		return nil, nil, errors.New("invalid node budget")
	}
	ceiling := func(total int64, cap uint) int64 {
		if cap == 0 {
			return total
		}
		return min(total, int64(cap))
	}
	cpu := ceiling(c.CPUMillis, b.cpu)
	pods := ceiling(c.MaxPods, b.pods)
	if b.podsPerCore != 0 {
		// A local node can own a fraction of a core. Round down to whole
		// Pod slots. Check the ceiling before multiplying to avoid overflow.
		rate := int64(b.podsPerCore)
		if cpu <= pods*1000/rate {
			pods = cpu * rate / 1000
		}
		if pods == 0 {
			return nil, nil, errors.New("pods-per-core leaves no Pod slots on this node")
		}
	}
	return quantities(c.CPUMillis, c.MemoryBytes, c.MaxPods),
		quantities(cpu, ceiling(c.MemoryBytes, b.memory<<20), pods), nil
}

func (w *worker) nodeResources(ctx context.Context) (v1.ResourceList, v1.ResourceList, error) {
	raw, err := w.readCapacity(ctx)
	if err != nil {
		return nil, nil, err
	}
	return w.budget.apply(raw)
}

func (w *worker) readCapacity(ctx context.Context) (contract.Capacity, error) {
	if err := checkRuntime(ctx, w.backend); err != nil {
		return contract.Capacity{}, err
	}
	provider, ok := w.backend.Extensions.(contract.CapacityProvider)
	if !ok || !w.backend.Capabilities().NodeCapacity {
		return contract.Capacity{}, errors.New("runtime lacks node capacity reporting")
	}
	return provider.Capacity(ctx)
}

// Split one provider pool before applying per-node ceilings. Keep the
// remainder on the lowest numbered nodes so allocations stay deterministic.
func share(raw contract.Capacity, index nodeID, count int) contract.Capacity {
	divide := func(total int64) int64 {
		n := int64(count)
		part := total / n
		if int64(index) < total%n {
			part++
		}
		return part
	}
	return contract.Capacity{CPUMillis: divide(raw.CPUMillis), MemoryBytes: divide(raw.MemoryBytes), MaxPods: divide(raw.MaxPods)}
}

func checkNodeCount(pool contract.Capacity, count int) error {
	if _, _, err := (nodeBudget{}).apply(pool); err != nil {
		return err
	}
	// Every node must have at least one Pod slot and a nonzero share of
	// both compute resources. The provider determines the available pool.
	if count < 1 || int64(count) > min(pool.MaxPods, pool.CPUMillis, pool.MemoryBytes) {
		return fmt.Errorf("cannot divide %d Pod slots, %dm CPU and %d memory bytes among %d nodes", pool.MaxPods, pool.CPUMillis, pool.MemoryBytes, count)
	}
	return nil
}
