package main

import (
	"flag"
	"testing"
	"testing/synctest"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/docker"
	"github.com/JoelShajan/winKube/internal/enrollment"
	v1 "k8s.io/api/core/v1"
)

func TestKubeletDefaults(t *testing.T) {
	s := defaultSettings()
	client := nodeID(0).config("", s)
	if client.QPS != 50 || client.Burst != 100 || s.logMiB != 10 || s.logFiles != 5 || s.dockerPIDs != 0 {
		t.Fatal("unexpected defaults", s)
	}
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	s.flags(fs)
	if err := fs.Parse([]string{"--kube-api-qps=30", "--kube-api-burst=60", "--log-files=2", "--docker-pids-limit=512"}); err != nil {
		t.Fatal(err)
	}
	client = nodeID(1).config("", s)
	if client.QPS != 30 || client.Burst != 60 || s.logFiles != 2 || s.dockerPIDs != 512 {
		t.Fatal("overrides lost", s)
	}
}

func TestRetrySchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s slot
		for _, delay := range []time.Duration{10, 20, 40, 80, 160, 300, 300} {
			s.backoff("CrashLoopBackOff", "")
			if got := time.Until(s.retry); got != delay*time.Second {
				t.Fatal(got)
			}
		}
	})
}

func TestNodeSlotReservations(t *testing.T) {
	peers := []enrollment.Peer{{Name: "wk-first"}, {Name: "wk-next", MaxPods: 220}}
	for _, count := range []int{1, 2, 5, 10, 100, 111} {
		local, remote, err := slotReservations(count, 0, nil, peers)
		if err != nil || local != int64(count)*110 || remote != 330 {
			t.Fatal(local, remote, err)
		}
		engine := contract.Capacity{CPUMillis: 12000, MemoryBytes: 8 << 30, MaxPods: local}
		var cpu, memory int64
		for n := range count {
			part := share(engine, nodeID(n), count)
			if part.MaxPods != 110 {
				t.Fatal(part)
			}
			cpu += part.CPUMillis
			memory += part.MemoryBytes
		}
		if cpu != engine.CPUMillis || memory != engine.MemoryBytes {
			t.Fatal("duplicated resources")
		}
	}
	if n, _, err := slotReservations(1, 0, &peers[1], nil); err != nil || n != 220 {
		t.Fatal(n, err)
	}
	if _, _, err := slotReservations(1, 111, &peers[0], nil); err == nil {
		t.Fatal("exceeded approved slots")
	}
}

func TestFixedSlotReservations(t *testing.T) {
	settings := defaultSettings()
	settings.count = 5
	settings.adjacentService = "right=10.132.214.0"
	const cidr = "10.132.208.0/24"
	for _, tc := range []struct {
		perNode uint
		remote  int64
		fits    bool
	}{
		{102, 1, true}, {102, 2, true}, {110, 0, true}, {1, 512, false}, {153, 0, false},
	} {
		local := int64(tc.perNode) * int64(settings.count)
		err := reserveDockerSlots(cidr, settings, &docker.Options{LocalSlots: local, PeerSlots: tc.remote})
		if (err == nil) != tc.fits {
			t.Fatal(tc, err)
		}
	}
}

func TestPodsPerCore(t *testing.T) {
	c := contract.Capacity{CPUMillis: 3500, MemoryBytes: 1 << 30, MaxPods: 110}
	for _, tc := range []struct {
		budget nodeBudget
		want   int64
	}{
		{nodeBudget{}, 110},
		{nodeBudget{podsPerCore: 10}, 35},
		{nodeBudget{podsPerCore: 10, cpu: 750}, 7},
		{nodeBudget{podsPerCore: 100}, 110},
		{nodeBudget{podsPerCore: 10, pods: 3}, 3},
	} {
		_, a, err := tc.budget.apply(c)
		if err != nil || a.Pods().Value() != tc.want {
			t.Fatal(tc, err, a[v1.ResourcePods])
		}
	}
	if _, _, err := (nodeBudget{cpu: 500, podsPerCore: 1}).apply(c); err == nil {
		t.Fatal("accepted zero slots")
	}
}
