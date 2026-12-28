package docker

import (
	"context"
	"errors"
	"net/url"
	"time"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type usageSample struct {
	Read time.Time `json:"read"`
	CPU  struct {
		Usage struct {
			Total *uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
	} `json:"cpu_stats"`
	Memory struct {
		Usage *uint64           `json:"usage"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
}

// ContainerStats reads one cumulative CPU counter and memory sample.
// One-shot reads avoid an open engine stream per container.
func (d *dockerRuntime) ContainerStats(ctx context.Context, req *cri.ContainerStatsRequest) (*cri.ContainerStatsResponse, error) {
	id := req.GetContainerId()
	if err := d.authorize(id); err != nil {
		return nil, err
	}
	var sample usageSample
	if err := d.call(ctx, "GET", "/containers/"+url.PathEscape(id)+"/stats?stream=false&one-shot=true", nil, &sample); err != nil {
		return nil, err
	}
	if sample.Read.IsZero() || sample.CPU.Usage.Total == nil || sample.Memory.Usage == nil {
		return nil, errors.New("incomplete container statistics")
	}
	// cgroup v1 reports a hierarchical total. v2 uses inactive_file.
	inactive, ok := sample.Memory.Stats["total_inactive_file"]
	if !ok {
		inactive = sample.Memory.Stats["inactive_file"]
	}
	used := *sample.Memory.Usage
	working := used - min(used, inactive)
	stamp := sample.Read.UnixNano()
	return &cri.ContainerStatsResponse{Stats: &cri.ContainerStats{
		Attributes: &cri.ContainerAttributes{Id: id},
		Cpu:        &cri.CpuUsage{Timestamp: stamp, UsageCoreNanoSeconds: &cri.UInt64Value{Value: *sample.CPU.Usage.Total}},
		Memory:     &cri.MemoryUsage{Timestamp: stamp, WorkingSetBytes: &cri.UInt64Value{Value: working}, UsageBytes: &cri.UInt64Value{Value: used}},
	}}, nil
}
