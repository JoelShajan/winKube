package docker

import (
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/projection"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestNodeGrantScope(t *testing.T) {
	key := mountKey{"pod", "member", "volume"}
	d := dockerRuntime{nodeMounts: map[mountKey]map[string]nodeGrant{key: {"/data": {"tmp/data", true}}}}
	if rel, err := d.nodeGrant(key, "/data", true); err != nil || rel != "tmp/data" {
		t.Fatal(rel, err)
	}
	if _, err := d.nodeGrant(key, "/data", false); err == nil {
		t.Fatal("lost read-only requirement")
	}
	if _, err := d.nodeGrant(key, "/other", true); err == nil {
		t.Fatal("accepted unknown destination")
	}
	if _, err := d.nodeGrant(mountKey{"other", "member", "volume"}, "/data", true); err == nil {
		t.Fatal("accepted another Pod")
	}
}

func TestNodeVolumeRequiresMatchingSandbox(t *testing.T) {
	d := dockerRuntime{owner: "lab", bridge: &bridge{nodes: map[string]nodeNamespace{"east": {ip: "10.0.0.1"}}},
		sandboxes: map[string]*cri.PodSandboxConfig{"pod": {Labels: map[string]string{contract.Node: "west"}}}}
	v := contract.Volume{NodePath: &projection.NodePath{Node: "east", Path: "/tmp/data", Type: "DirectoryOrCreate"}, NodeTargets: map[string]bool{"/data": false}}
	if _, err := d.prepareNodePath(t.Context(), "pod", v); err == nil {
		t.Fatal("accepted another node")
	}
}
