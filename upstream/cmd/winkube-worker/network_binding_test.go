package main

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	fakediscovery "k8s.io/client-go/kubernetes/typed/discovery/v1/fake"
	ktest "k8s.io/client-go/testing"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/utils/ptr"
)

func TestPodDomainOnSharedSandbox(t *testing.T) {
	p := sample()
	p.Spec.Hostname = "member"
	p.Spec.Subdomain = "store"
	p.Spec.Containers = append(p.Spec.Containers, v1.Container{Name: "side", Image: "example.invalid/side"})
	f := contract.Features{MultiContainer: true}
	if validate(p, f) == nil {
		t.Fatal("provider silently ignored the Pod domain")
	}
	f.PodDomain = true
	if err := validate(p, f); err != nil {
		t.Fatal(err)
	}
	sb := sandbox(p)
	if sb.Hostname != "member" || sb.Annotations[contract.PodDomain] != "store.lab.svc.cluster.local" || sb.Annotations[contract.SharedSandbox] != "true" {
		t.Fatal("incorrect sandbox identity")
	}
}

func TestNetworkPairSelection(t *testing.T) {
	for engine, name := range map[string]string{"docker": "docker", "cri": "runtime"} {
		for _, requested := range []string{"", "docker", "runtime", "other"} {
			got, err := selectNetwork(engine, requested)
			if requested == "" || requested == name {
				if err != nil || got != name {
					t.Fatal(engine, requested, got, err)
				}
			} else if err == nil {
				t.Fatal("unexpected pair", engine, requested)
			}
		}
	}
	if _, err := selectNetwork("unknown", ""); err == nil {
		t.Fatal("unknown runtime")
	}
}

type sandboxRecorder struct {
	testProvider
	dns *cri.DNSConfig
}

func (r *sandboxRecorder) RunPodSandbox(ctx context.Context, req *cri.RunPodSandboxRequest) (*cri.RunPodSandboxResponse, error) {
	r.dns = req.Config.DnsConfig
	return r.testProvider.RunPodSandbox(ctx, req)
}

// Use the same Pod and CRI server for both paths. The runtime creates one
// sandbox for both members. Only an integrated DNS provider supplies a
// cluster resolver. DNSDefault always retains the runtime's resolver.
func TestNetworkSelectionPreservesSandboxOwnership(t *testing.T) {
	for _, tc := range []struct {
		managed    bool
		policy     v1.DNSPolicy
		clusterDNS bool
	}{
		{true, v1.DNSClusterFirst, true},
		{true, v1.DNSDefault, false},
		{false, v1.DNSClusterFirst, false},
		{false, v1.DNSDefault, false},
	} {
		p := sample()
		p.Spec.DNSPolicy = tc.policy
		second := p.Spec.Containers[0].DeepCopy()
		second.Name = "second"
		p.Spec.Containers = append(p.Spec.Containers, *second)
		rec := &sandboxRecorder{testProvider: testProvider{local: true}}
		backend, err := contract.Local(rec, rec, rec)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(backend.Close)
		w := worker{backend: backend, owner: "lab", binding: network.Binding{Name: "runtime"}}
		if tc.managed {
			adapter := &standaloneNetwork{}
			w.binding = network.Binding{Name: "independent", Plane: adapter}
			dns, err := w.binding.Plane.OpenNetwork(t.Context(), "10.128.2.0/24")
			if err != nil {
				t.Fatal(err)
			}
			w.network = &networking{dns: dns}
		}
		var box sandboxRef
		for _, c := range p.Spec.Containers {
			if failure := w.start(t.Context(), &box, p, c, 0); failure != nil {
				t.Fatal(failure)
			}
		}
		if rec.boxes != 1 || rec.started != len(p.Spec.Containers) || (rec.dns != nil) != tc.clusterDNS {
			t.Fatal(tc, rec.boxes, rec.started, rec.dns)
		}
		if tc.clusterDNS && (len(rec.dns.Servers) != 1 || rec.dns.Servers[0] != w.network.dns || rec.dns.Searches[0] != p.Namespace+".svc."+network.Domain) {
			t.Fatal("incorrect cluster DNS", rec.dns)
		}
	}
}

// This provider has no CRI clients and the fake runtime has no bridge.
type standaloneNetwork struct {
	recordingNetwork
	closed bool
	reject bool
}

func (n *standaloneNetwork) Dial(_ context.Context, id string, port int32) (net.Conn, error) {
	if id != "current" || port != 8080 {
		return nil, errors.New("unexpected attempt")
	}
	client, server := net.Pipe()
	server.Close()
	return client, nil
}
func (n *standaloneNetwork) CloseNetwork(context.Context) error { n.closed = true; return nil }
func (n *standaloneNetwork) ApplyNetwork(ctx context.Context, p network.Plan) error {
	if n.reject {
		return errors.New("apply failed")
	}
	return n.recordingNetwork.ApplyNetwork(ctx, p)
}

func TestNetworkOperationsAreIndependentOfRuntime(t *testing.T) {
	n, svc, sl, owned := testPlan()
	api := &ktest.Fake{}
	api.AddReactor("list", "services", func(ktest.Action) (bool, runtime.Object, error) {
		return true, &v1.ServiceList{Items: []v1.Service{svc}}, nil
	})
	api.AddReactor("list", "endpointslices", func(ktest.Action) (bool, runtime.Object, error) {
		return true, &discovery.EndpointSliceList{Items: []discovery.EndpointSlice{*sl.DeepCopy()}}, nil
	})
	n.discovery = &fakediscovery.FakeDiscoveryV1{Fake: api}
	adapter := &standaloneNetwork{}
	w := worker{client: &fakecore.FakeCoreV1{Fake: api}, backend: &contract.Provider{Runtime: &snapshotRuntime{}, Extensions: &testProvider{}}, binding: network.Binding{Name: "runtime"}}
	if _, err := w.dialPod(t.Context(), "current", 8080); err == nil {
		t.Fatal("missing dialer succeeded")
	}
	if f := effectiveFeatures(contract.Features{Exec: true, TCP: true, Services: true, DNS: true, NetworkPolicy: true}, w.binding); !f.Exec || f.Services || f.TCP || f.NetworkPolicy || f.DNS {
		t.Fatal(f)
	}
	w.network = n
	w.binding = network.Binding{Name: "independent", Plane: adapter, Connections: adapter}
	if f := w.features(); !f.TCP || !f.Services || !f.DNS || f.NetworkPolicy {
		t.Fatal(f)
	}
	conn, err := w.dialPod(t.Context(), "current", 8080)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if _, err := w.dialPod(t.Context(), "old", 8080); err == nil {
		t.Fatal("stale handle")
	}
	pods := map[string]*v1.Pod{}
	attachments := map[string]network.Attachment{}
	for uid := range owned {
		pods[uid] = &v1.Pod{ObjectMeta: meta.ObjectMeta{Namespace: svc.Namespace, UID: types.UID(uid)}, Spec: v1.PodSpec{NodeName: nodeName}}
		attachments[uid] = network.Attachment{Node: nodeName, Sandbox: "sandbox-" + uid, Instance: "member-" + uid}
	}
	for i := range sl.Endpoints {
		sl.Endpoints[i].TargetRef = nil
	}
	if err := w.syncNetwork(t.Context(), owned, pods, attachments, nil); err != nil {
		t.Fatal(err)
	}
	before := adapter.got
	if before.Attachments["first"] != attachments["first"] || len(before.Services[svc.Spec.ClusterIP][0].Destinations) != len(owned) {
		t.Fatal(before)
	}
	links := n.services.Load()
	adapter.reject = true
	if err := w.syncNetwork(t.Context(), nil, nil, nil, nil); err == nil || n.services.Load() != links || adapter.got.Revision != before.Revision {
		t.Fatal("partial update published")
	}
	adapter.reject = false
	if err := w.syncNetwork(t.Context(), nil, nil, nil, nil); err != nil || adapter.got.Revision <= before.Revision || len(adapter.got.Services[svc.Spec.ClusterIP][0].Destinations) != 0 {
		t.Fatal("stale endpoint", err)
	}
	if err := w.cleanup(t.Context()); err != nil || !adapter.closed {
		t.Fatal("network cleanup", err)
	}
}

func TestManualEndpointRequiresUniqueLocalOwner(t *testing.T) {
	for _, mode := range []string{"local", "foreign", "duplicate", "unknown", "no sandbox", "other node", "selector", "deleted", "controller", "wrong ref"} {
		t.Run(mode, func(t *testing.T) {
			n, svc, sl, owned := testPlan()
			sl.Endpoints = sl.Endpoints[1:]
			ep := &sl.Endpoints[0]
			ep.TargetRef = nil
			p := &v1.Pod{ObjectMeta: meta.ObjectMeta{Namespace: svc.Namespace, UID: "first"}, Spec: v1.PodSpec{NodeName: nodeName}}
			pods := map[string]*v1.Pod{"first": p}
			attachment := network.Attachment{Node: nodeName, Sandbox: "box", Instance: "member"}
			switch mode {
			case "foreign":
				p.Namespace = "other"
			case "duplicate":
				owned["second"] = owned["first"]
			case "unknown":
				ep.Addresses = []string{"192.0.2.1"}
			case "no sandbox":
				attachment.Sandbox = ""
			case "other node":
				ep.NodeName = ptr.To("other")
			case "selector":
				svc.Spec.Selector = map[string]string{"app": "store"}
			case "deleted":
				now := meta.Now()
				p.DeletionTimestamp = &now
			case "controller":
				sl.Labels[discovery.LabelManagedBy] = "endpointslice-controller.k8s.io"
			case "wrong ref":
				ep.TargetRef = &v1.ObjectReference{Kind: "Pod", Namespace: svc.Namespace, UID: "old"}
			}
			services := []v1.Service{svc}
			slices := []discovery.EndpointSlice{sl}
			resolveLocalEndpoints(services, slices, owned, pods, map[string]network.Attachment{"first": attachment})
			got := n.plan(services, slices, owned, nil).Services[svc.Spec.ClusterIP][0].Destinations
			if (len(got) > 0) != (mode == "local") {
				t.Fatal(got)
			}
		})
	}
}
