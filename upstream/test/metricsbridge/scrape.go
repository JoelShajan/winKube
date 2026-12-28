package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type sampler struct {
	pods    core.PodInterface
	runtime cri.RuntimeServiceClient
	owner   string
}

func matches(c *cri.Container, owner string, p *v1.Pod, status v1.ContainerStatus) bool {
	return c != nil && c.Id != "" && c.State == cri.ContainerState_CONTAINER_RUNNING &&
		c.Labels[contract.Cluster] == owner && c.Labels[contract.Node] == p.Spec.NodeName &&
		c.Labels[contract.PodUID] == string(p.UID) && c.GetMetadata().GetName() == status.Name &&
		status.State.Running != nil && status.ContainerID == "docker://"+c.Id
}

type counters struct {
	cpu, memory uint64
	stamp       int64
}

func reading(s *cri.ContainerStats, id string, now time.Time) (counters, error) {
	if s.GetAttributes().GetId() != id || s.GetCpu().GetUsageCoreNanoSeconds() == nil ||
		s.GetMemory().GetWorkingSetBytes() == nil {
		return counters{}, errors.New("incomplete runtime sample")
	}
	earlier, later := min(s.Cpu.Timestamp, s.Memory.Timestamp), max(s.Cpu.Timestamp, s.Memory.Timestamp)
	if earlier < now.Add(-15*time.Second).UnixNano() || later > now.Add(time.Second).UnixNano() || later-earlier > int64(5*time.Second) {
		return counters{}, errors.New("invalid sample time")
	}
	return counters{s.Cpu.UsageCoreNanoSeconds.Value, s.Memory.WorkingSetBytes.Value, earlier}, nil
}

func (c counters) write(out *bytes.Buffer, prefix, labels string) {
	ms := c.stamp / int64(time.Millisecond)
	fmt.Fprintf(out, "%s_cpu_usage_seconds_total%s %.9f %d\n", prefix, labels, float64(c.cpu)/1e9, ms)
	fmt.Fprintf(out, "%s_memory_working_set_bytes%s %d %d\n", prefix, labels, c.memory, ms)
}

// Export original CRI counters, never rates from winKube's metrics API.
// Report idle nodes as zero. An incomplete running Pod invalidates the
// scrape rather than reporting an artificially low workload total.
func (s sampler) scrape(ctx context.Context, node string) ([]byte, error) {
	pods, err := s.pods.List(ctx, meta.ListOptions{FieldSelector: "spec.nodeName=" + node})
	if err != nil {
		return nil, err
	}
	list, err := s.runtime.ListContainers(ctx, &cri.ListContainersRequest{})
	if err != nil {
		return nil, err
	}
	byID := map[string]*cri.Container{}
	for _, item := range list.Containers {
		byID[item.Id] = item
	}
	total := counters{stamp: time.Now().UnixNano()}
	var out bytes.Buffer
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName != node || p.DeletionTimestamp != nil || p.Status.Phase != v1.PodRunning {
			continue
		}
		if len(p.Status.ContainerStatuses) != len(p.Spec.Containers) {
			return nil, errors.New("incomplete Pod status")
		}
		for _, status := range p.Status.ContainerStatuses {
			c := byID[strings.TrimPrefix(status.ContainerID, "docker://")]
			if !matches(c, s.owner, p, status) {
				return nil, errors.New("container identity changed")
			}
			stats, err := s.runtime.ContainerStats(ctx, &cri.ContainerStatsRequest{ContainerId: c.Id})
			if err != nil {
				return nil, err
			}
			v, err := reading(stats.GetStats(), c.Id, time.Now())
			if err != nil {
				return nil, err
			}
			total.cpu += v.cpu
			total.memory += v.memory
			total.stamp = min(total.stamp, v.stamp)
			labels := fmt.Sprintf("{container=%q,namespace=%q,pod=%q}", status.Name, p.Namespace, p.Name)
			fmt.Fprintf(&out, "container_start_time_seconds%s %d\n", labels, status.State.Running.StartedAt.Unix())
			v.write(&out, "container", labels)
		}
	}
	total.write(&out, "node", "")
	return out.Bytes(), nil
}
