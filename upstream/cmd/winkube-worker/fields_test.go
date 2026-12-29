package main

import (
	"context"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	"google.golang.org/grpc"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/utils/ptr"
)

func TestPodFields(t *testing.T) {
	w := worker{id: 1}
	p := sample()
	p.Labels = map[string]string{"batch.kubernetes.io/job-completion-index": "3"}
	p.Annotations = map[string]string{"example.org/key": "$(X)"}
	for path, want := range map[string]string{
		"metadata.labels['batch.kubernetes.io/job-completion-index']": "3",
		"metadata.annotations['example.org/key']":                     "$(X)",
		"metadata.labels['absent']":                                   "",
		"metadata.uid":                                                string(p.UID), "metadata.namespace": p.Namespace, "metadata.name": p.Name,
		"spec.nodeName": p.Spec.NodeName, "status.hostIP": "127.0.0.2", "status.hostIPs": "127.0.0.2",
		"status.podIP": "10.2.3.4", "status.podIPs": "10.2.3.4",
	} {
		got, err := w.fieldValue(p, &v1.ObjectFieldSelector{FieldPath: path}, "10.2.3.4")
		if err != nil || got != want {
			t.Error(path, got, err)
		}
	}
	p.Status.PodIP = "10.0.0.99"
	for _, path := range []string{"metadata.annotations", "metadata.labels", "metadata.labels['bad key']", "spec.containers", "status.podIP"} {
		if _, err := w.fieldValue(p, &v1.ObjectFieldSelector{FieldPath: path}, ""); err == nil {
			t.Error("invalid or stale source", path)
		}
	}
}

func TestResourceFields(t *testing.T) {
	p := sample()
	w := worker{}
	pool := v1.ResourceList{v1.ResourceCPU: resource.MustParse("3200m"), v1.ResourceMemory: resource.MustParse("512Mi")}
	w.allocatable.Store(&pool)
	main := &p.Spec.Containers[0]
	main.Resources.Requests = v1.ResourceList{v1.ResourceCPU: resource.MustParse("125m"), v1.ResourceMemory: resource.MustParse("129Mi")}
	for _, tc := range []struct{ field, divisor, want string }{
		{"limits.cpu", "1", "4"}, {"limits.memory", "1Mi", "512"},
		{"requests.cpu", "1m", "125"}, {"requests.memory", "128Mi", "2"},
	} {
		got, err := w.resourceValue(p, main.Name, &v1.ResourceFieldSelector{Resource: tc.field, Divisor: resource.MustParse(tc.divisor)})
		if err != nil || got != tc.want {
			t.Error(tc, got, err)
		}
	}
	if len(main.Resources.Limits) != 0 {
		t.Fatal("injected limits changed the manifest")
	}
	for _, ref := range []*v1.ResourceFieldSelector{
		{Resource: "limits.cpu", ContainerName: "absent"}, {Resource: "requests.cpu", Divisor: resource.MustParse("-1")}, {Resource: "limits.unknown"},
	} {
		if _, err := w.resourceValue(p, main.Name, ref); err == nil {
			t.Error("invalid reference", ref)
		}
	}
}

func TestServiceLinkScope(t *testing.T) {
	p := sample()
	svc := func(ns, name, ip string) v1.Service {
		return v1.Service{ObjectMeta: meta.ObjectMeta{Name: name, Namespace: ns}, Spec: v1.ServiceSpec{Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}}, ClusterIP: ip}}
	}
	w := worker{network: &networking{}}
	w.network.services.Store(&v1.ServiceList{Items: []v1.Service{
		svc("default", "kubernetes", "10.0.0.1"), svc(p.Namespace, "kubernetes", "10.0.0.8"),
		svc("other", "private", "10.0.0.2"), svc(p.Namespace, "headless", "None"), svc(p.Namespace, "my-api", "10.0.0.3"),
	}})
	if env := w.serviceLinks(p); env["KUBERNETES_SERVICE_HOST"] != "10.0.0.1" || env["MY_API_SERVICE_HOST"] != "10.0.0.3" || env["PRIVATE_SERVICE_HOST"] != "" || env["HEADLESS_SERVICE_HOST"] != "" {
		t.Fatal("wrong scope", env)
	}
	c := p.Spec.Containers[0]
	c.Env = []v1.EnvVar{{Name: "MY_API_SERVICE_HOST", Value: "chosen"}}
	env, err := w.environment(t.Context(), p, c, "")
	if err != nil || env["MY_API_SERVICE_HOST"] != "chosen" {
		t.Fatal("explicit env overwritten")
	}
	p.Spec.EnableServiceLinks = ptr.To(false)
	if env := w.serviceLinks(p); env["MY_API_SERVICE_HOST"] != "" || env["KUBERNETES_SERVICE_HOST"] != "10.0.0.1" {
		t.Fatal("opt-out failed")
	}
}

type addressRuntime struct {
	cri.RuntimeServiceClient
	status *cri.PodSandboxStatus
}

func (a addressRuntime) PodSandboxStatus(context.Context, *cri.PodSandboxStatusRequest, ...grpc.CallOption) (*cri.PodSandboxStatusResponse, error) {
	return &cri.PodSandboxStatusResponse{Status: a.status}, nil
}

func TestAddressOwnership(t *testing.T) {
	for _, which := range []string{"valid", "absent", "uid", "label", "cluster", "node", "replacement", "unready", "loopback", "malformed"} {
		s := &cri.PodSandboxStatus{Id: "box", Metadata: &cri.PodSandboxMetadata{Uid: "uid"}, Labels: map[string]string{contract.Cluster: "lab", contract.PodUID: "uid", contract.Node: nodeName}, Network: &cri.PodSandboxNetworkStatus{Ip: "10.1.2.3"}}
		switch which {
		case "absent":
			s = nil
		case "uid":
			s.Metadata.Uid = "old"
		case "label":
			s.Labels[contract.PodUID] = "other"
		case "cluster":
			s.Labels[contract.Cluster] = "foreign"
		case "node":
			s.Labels[contract.Node] = "other"
		case "replacement":
			s.Id = "other"
		case "unready":
			s.State = cri.PodSandboxState_SANDBOX_NOTREADY
		case "loopback":
			s.Network.Ip = "127.0.0.1"
		case "malformed":
			s.Network.Ip = "invalid"
		}
		w := worker{owner: "lab", backend: &contract.Provider{Runtime: addressRuntime{status: s}}}
		ip, err := w.sandboxAddress(t.Context(), "box", "uid")
		if (err == nil) != (which == "valid") || (err == nil && ip != "10.1.2.3") {
			t.Error(which, ip, err)
		}
	}
}
