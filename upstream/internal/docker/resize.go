package docker

import (
	"context"
	"errors"
	"math"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func (i inspection) resources() *cri.LinuxContainerResources {
	h := i.HostConfig
	return &cri.LinuxContainerResources{CpuShares: h.CpuShares, CpuQuota: h.CpuQuota, CpuPeriod: h.CpuPeriod, MemoryLimitInBytes: h.Memory}
}

// UpdateContainerResources changes the running attempt in place. Send only
// changed fields. Docker interprets zero as "unchanged" on the update API.
func (d *dockerRuntime) UpdateContainerResources(ctx context.Context, r *cri.UpdateContainerResourcesRequest) (*cri.UpdateContainerResourcesResponse, error) {
	id, target := r.GetContainerId(), r.GetLinux()
	if target == nil || target.CpuShares <= 0 || target.MemoryLimitInBytes < 0 || target.CpuQuota < 0 || target.CpuQuota > 0 && target.CpuPeriod <= 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid Linux resource update")
	}
	current, err := d.inspect(ctx, id)
	if err != nil {
		return nil, err
	}
	if !current.State.Running {
		return nil, status.Error(codes.FailedPrecondition, "container is not running")
	}
	old := current.HostConfig
	changes := map[string]int64{}
	if old.CpuShares != target.CpuShares {
		changes["CpuShares"] = target.CpuShares
	}
	if max(old.CpuQuota, 0) != target.CpuQuota || target.CpuQuota > 0 && old.CpuPeriod != target.CpuPeriod {
		changes["CpuQuota"] = target.CpuQuota
		if target.CpuQuota == 0 {
			// The Linux CFS quota interface uses -1 to remove a bandwidth limit.
			changes["CpuQuota"] = -1
		} else {
			changes["CpuPeriod"] = target.CpuPeriod
		}
	}
	if limit := target.MemoryLimitInBytes; limit != old.Memory {
		if limit == 0 {
			return nil, status.Error(codes.Unimplemented, "Docker cannot clear a running memory limit")
		}
		if old.Memory == 0 || limit < old.Memory {
			stats, err := d.ContainerStats(ctx, &cri.ContainerStatsRequest{ContainerId: id})
			if err != nil {
				return nil, err
			}
			if stats.Stats.Memory.UsageBytes.Value >= uint64(limit) {
				return nil, status.Error(codes.FailedPrecondition, "memory usage exceeds requested limit")
			}
		}
		changes["Memory"] = limit
		// MemorySwap is the combined allowance. Preserve any existing swap
		// budget, including an unlimited setting, when changing the RAM limit.
		if old.MemorySwap >= 0 {
			swap := max(int64(0), old.MemorySwap-old.Memory)
			if swap > math.MaxInt64-limit {
				return nil, errors.New("memory and swap exceed runtime range")
			}
			changes["MemorySwap"] = limit + swap
		}
	}
	if len(changes) > 0 {
		if err := d.call(ctx, "POST", "/containers/"+id+"/update", changes, nil); err != nil {
			return nil, err
		}
	}
	return &cri.UpdateContainerResourcesResponse{}, nil
}
