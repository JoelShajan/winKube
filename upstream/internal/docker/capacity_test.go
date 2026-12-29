package docker

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestEngineCapacity(t *testing.T) {
	const valid = `{"NCPU":12,"MemTotal":7980466176,"CpuCfsQuota":true,"CPUShares":true,"MemoryLimit":true}`
	for _, data := range []string{valid, "{}", strings.Replace(valid, "7980466176", "0", 1), strings.Replace(valid, "true", "false", 1), strings.Replace(valid, "12", "-1", 1)} {
		d := dockerRuntime{options: Options{LocalSlots: 220}, client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Path != "/v1.47/info" {
				t.Fatal(r.URL)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
		})}}
		c, err := d.Capacity(t.Context())
		if data == valid {
			if err != nil || c.CPUMillis != 12000 || c.MemoryBytes != 7980466176 || c.MaxPods != 220 {
				t.Fatal(c, err)
			}
		} else if err == nil {
			t.Fatal("invalid engine accepted")
		}
	}
}
