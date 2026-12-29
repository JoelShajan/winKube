package docker

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestSandboxAddressAfterRecovery(t *testing.T) {
	id := strings.Repeat("1", 64)
	good := `{"Id":"` + id + `","State":{"Running":true},"Config":{"Labels":{"io.winkube.sandbox":"uid","io.winkube.cluster":"lab","io.winkube.node":"node"}},"NetworkSettings":{"Networks":{"winkube-lab":{"IPAddress":"10.0.0.3"}}}}`
	for name, body := range map[string]string{
		"valid":            good,
		"foreign":          strings.Replace(good, `"lab"`, `"other"`, 1),
		"other-pod":        strings.Replace(good, `"uid"`, `"other"`, 1),
		"different-bridge": strings.Replace(good, "winkube-lab", "winkube-other", 1),
		"replacement":      strings.Replace(good, id, strings.Repeat("2", 64), 1),
		"stopped":          strings.Replace(good, "true", "false", 1),
		"missing-node":     strings.Replace(good, `"node"`, `""`, 1),
		"reassigned":       good,
	} {
		d := dockerRuntime{owner: "lab", pauses: map[string]string{"uid": id}, sandboxes: map[string]*cri.PodSandboxConfig{"uid": {Metadata: &cri.PodSandboxMetadata{Uid: "uid"}}}}
		if name == "reassigned" {
			d.sandboxes["uid"].Labels = map[string]string{contract.Node: "other"}
		}
		d.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Path != "/v1.47/containers/"+id+"/json" {
				t.Fatal(r.Method, r.URL)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		res, err := d.PodSandboxStatus(t.Context(), &cri.PodSandboxStatusRequest{PodSandboxId: "uid"})
		if name == "valid" {
			if err != nil || res.Status.Network.Ip != "10.0.0.3" || res.Status.Labels[contract.Node] != "node" || res.Status.Labels[contract.Cluster] != "lab" || res.Status.Labels[contract.PodUID] != "uid" {
				t.Fatal(res, err)
			}
		} else if err == nil {
			t.Error("accepted", name)
		}
	}
}
