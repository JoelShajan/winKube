package main

import (
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
)

func TestCountUsesProviderPool(t *testing.T) {
	pool := contract.Capacity{CPUMillis: 1000, MemoryBytes: 1 << 30, MaxPods: 20}
	for _, count := range []int{1, 8, 9, 20} {
		if err := checkNodeCount(pool, count); err != nil {
			t.Fatal(count, err)
		}
	}
	if checkNodeCount(pool, 21) == nil {
		t.Fatal("no slot for last node")
	}
	pool.CPUMillis = 5
	if checkNodeCount(pool, 6) == nil {
		t.Fatal("zero CPU share")
	}
	if nodeID(255).address() != "127.0.1.0" {
		t.Fatal("loopback address wrapped")
	}
}
