package main

import (
	"errors"
	"flag"
	"math"

	"github.com/JoelShajan/winKube/internal/enrollment"
)

// Match the pinned kubelet configuration defaults in
// pkg/kubelet/apis/config/v1beta1/defaults.go.
const defaultMaxPods = 110

type workerSettings struct {
	waitForAPI              bool
	logMiB, logFiles        int
	count, probeConcurrency int
	apiQPS, apiBurst        int
	dockerPIDs              int
	egressPort              uint
	networkName             string
	adjacentService         string
}

func defaultSettings() workerSettings {
	return workerSettings{logMiB: 10, logFiles: 5, count: 1, probeConcurrency: defaultProbeConcurrency, apiQPS: 50, apiBurst: 100}
}

func (s *workerSettings) flags(f *flag.FlagSet) {
	f.BoolVar(&s.waitForAPI, "wait-for-api", false, "wait for supervisor authorization on stdin after runtime setup")
	f.IntVar(&s.logMiB, "log-mib", s.logMiB, "log retention per file in MiB")
	f.IntVar(&s.logFiles, "log-files", s.logFiles, "container log files including the active file")
	f.UintVar(&s.egressPort, "egress-port", 0, "supervisor-assigned cluster egress listener")
	f.StringVar(&s.networkName, "network", "", "network provider (docker or runtime)")
	f.StringVar(&s.adjacentService, "adjacent-service", "", "nearest profile name and Service address")
	f.IntVar(&s.dockerPIDs, "docker-pids-limit", 0, "optional PID limit per Docker workload container")
	f.IntVar(&s.count, "nodes", s.count, "number of local worker nodes")
	f.IntVar(&s.probeConcurrency, "probe-concurrency", s.probeConcurrency, "maximum concurrent health probes across local nodes")
	f.IntVar(&s.apiQPS, "kube-api-qps", s.apiQPS, "API client requests per second")
	f.IntVar(&s.apiBurst, "kube-api-burst", s.apiBurst, "API client burst capacity")
}

func (s workerSettings) validate() error {
	if s.count < 1 || s.count >= 1<<24-1 {
		return errors.New("worker count must be positive and fit the loopback address space")
	}
	if s.egressPort > math.MaxUint16 {
		return errors.New("invalid egress port")
	}
	if s.dockerPIDs < 0 {
		return errors.New("invalid Docker PID limit")
	}
	if s.probeConcurrency < 1 || s.logFiles < 1 || s.apiQPS < 1 || s.apiBurst < 1 {
		return errors.New("probe-concurrency, log-files, kube-api-qps and kube-api-burst must be positive")
	}
	return nil
}

func podLimit(value uint) int64 {
	if value == 0 {
		return defaultMaxPods
	}
	return int64(value)
}

// Count each logical node once. Remote slots consume addresses, without
// increasing the CPU, memory or Pod capacity advertised by the local group.
func slotReservations(count int, requested uint, peer *enrollment.Peer, peers []enrollment.Peer) (int64, int64, error) {
	if requested > math.MaxInt32 || count < 1 || count > math.MaxInt32 {
		return 0, 0, errors.New("invalid node count or Pod slots")
	}
	perNode := podLimit(requested)
	if peer != nil {
		reserved := podLimit(peer.MaxPods)
		if requested == 0 {
			perNode = reserved
		}
		if perNode > reserved {
			return 0, 0, errors.New("requested Pod slots exceed the worker approval")
		}
	}
	local := perNode * int64(count)
	var remote int64
	for _, p := range peers {
		if p.MaxPods > math.MaxInt32 || remote > math.MaxInt32-podLimit(p.MaxPods) {
			return 0, 0, errors.New("invalid approved Pod slots")
		}
		remote += podLimit(p.MaxPods)
	}
	return local, remote, nil
}
