package docker

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestStatsOwnershipAndWorkingSet(t *testing.T) {
	for _, tc := range []struct {
		stats string
		want  uint64
	}{
		{`"inactive_file":25`, 75}, {`"total_inactive_file":10,"inactive_file":5`, 90}, {`"inactive_file":101`, 0}, {"", 100},
	} {
		d := dockerRuntime{owned: map[string]string{"here": "pod"}, client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Path != "/v1.47/containers/here/stats" || r.URL.Query().Get("one-shot") != "true" || r.URL.Query().Get("stream") != "false" {
				t.Fatal("unexpected request", r.URL)
			}
			body := fmt.Sprintf(`{"read":"2026-02-01T12:00:00Z","cpu_stats":{"cpu_usage":{"total_usage":123}},"memory_stats":{"usage":100,"stats":{%s}}}`, tc.stats)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
		if _, err := d.ContainerStats(t.Context(), &cri.ContainerStatsRequest{ContainerId: "foreign"}); err == nil {
			t.Fatal("foreign stats")
		}
		result, err := d.ContainerStats(t.Context(), &cri.ContainerStatsRequest{ContainerId: "here"})
		if err != nil || result.Stats.Memory.WorkingSetBytes.Value != tc.want || result.Stats.Cpu.UsageCoreNanoSeconds.Value != 123 {
			t.Fatal(result, err)
		}
	}
}
