package docker

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestMemoryDecreaseRequiresHeadroom(t *testing.T) {
	d := dockerRuntime{owned: map[string]string{"live": "pod"}}
	d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/live/json"):
			return engineReply(200, `{"State":{"Running":true},"HostConfig":{"Memory":134217728,"CpuShares":256}}`), nil
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/live/stats"):
			return engineReply(200, `{"read":"2026-01-01T00:00:00Z","cpu_stats":{"cpu_usage":{"total_usage":1}},"memory_stats":{"usage":67108864}}`), nil
		default:
			t.Fatal("sent unsafe decrease to the engine", r.URL.Path)
			return nil, nil
		}
	})}
	req := &cri.UpdateContainerResourcesRequest{ContainerId: "live", Linux: &cri.LinuxContainerResources{CpuShares: 256, MemoryLimitInBytes: 64 << 20}}
	if _, err := d.UpdateContainerResources(t.Context(), req); status.Code(err) != codes.FailedPrecondition {
		t.Fatal("expected current usage to block the decrease", err)
	}
}

func TestUpdateOwnedResources(t *testing.T) {
	var changes map[string]int64
	d := dockerRuntime{owned: map[string]string{"live": "pod"}}
	d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/containers/live/json"):
			return engineReply(200, `{"State":{"Running":true},"HostConfig":{"Memory":67108864,"MemorySwap":134217728,"CpuQuota":25000,"CpuPeriod":100000,"CpuShares":256}}`), nil
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/containers/live/update"):
			if err := json.NewDecoder(r.Body).Decode(&changes); err != nil {
				t.Fatal(err)
			}
			return engineReply(200, "{}"), nil
		default:
			t.Fatal("unexpected request", r.URL.Path)
			return nil, nil
		}
	})}
	req := &cri.UpdateContainerResourcesRequest{ContainerId: "unknown", Linux: &cri.LinuxContainerResources{CpuShares: 512, MemoryLimitInBytes: 128 << 20}}
	if _, err := d.UpdateContainerResources(t.Context(), req); err == nil {
		t.Fatal("accepted foreign attempt")
	}
	req.ContainerId = "live"
	if _, err := d.UpdateContainerResources(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if changes["Memory"] != 128<<20 || changes["MemorySwap"] != 192<<20 || changes["CpuQuota"] != -1 || changes["CpuShares"] != 512 || len(changes) != 4 {
		t.Fatal(changes)
	}
}
