package main

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"testing"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	fakediscovery "k8s.io/client-go/kubernetes/typed/discovery/v1/fake"
	ktest "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func testPlan() (*networking, v1.Service, discovery.EndpointSlice, map[string]string) {
	n := &networking{cidr: netip.MustParsePrefix("10.128.2.0/24"), apiPort: 16443}
	s := v1.Service{ObjectMeta: meta.ObjectMeta{Name: "store", Namespace: "sales"}, Spec: v1.ServiceSpec{
		ClusterIP: "10.128.2.100", Ports: []v1.ServicePort{{Name: "api", Protocol: v1.ProtocolTCP, Port: 9090, NodePort: 31020}},
	}}
	slice := discovery.EndpointSlice{ObjectMeta: meta.ObjectMeta{Namespace: "sales", Labels: map[string]string{discovery.LabelServiceName: "store"}},
		AddressType: discovery.AddressTypeIPv4,
		Ports:       []discovery.EndpointPort{{Name: ptr.To("api"), Protocol: ptr.To(v1.ProtocolTCP), Port: ptr.To(int32(4500))}},
	}
	owned := map[string]string{"first": "10.128.3.130", "second": "10.128.3.131"}
	for _, uid := range []string{"second", "first"} {
		slice.Endpoints = append(slice.Endpoints, discovery.Endpoint{Addresses: []string{owned[uid]}, TargetRef: &v1.ObjectReference{Kind: "Pod", Namespace: "sales", UID: types.UID(uid)}})
	}
	return n, s, slice, owned
}

func TestServiceReplacement(t *testing.T) {
	n, svc, slice, owned := testPlan()
	svc.UID = "new"
	slice.Labels[discovery.LabelManagedBy] = "endpointslice-controller.k8s.io"
	for _, tc := range []struct {
		name, kind, service string
		uid                 types.UID
		want                bool
	}{
		{"old", "Service", svc.Name, "old", false},
		{"current", "Service", svc.Name, svc.UID, true},
		{"wrong name", "Service", "other", svc.UID, false},
		{"wrong kind", "Pod", svc.Name, svc.UID, false},
		{"absent", "", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sl := slice.DeepCopy()
			if tc.kind != "" {
				sl.OwnerReferences = []meta.OwnerReference{{APIVersion: "v1", Kind: tc.kind, Name: tc.service, UID: tc.uid, Controller: ptr.To(true)}}
			}
			services := []v1.Service{svc}
			filtered := currentSlices(services, []discovery.EndpointSlice{*sl})
			plan := n.plan(services, []discovery.EndpointSlice{*sl}, owned, nil)
			if (len(filtered) != 0) != tc.want || (len(plan.Services[svc.Spec.ClusterIP][0].Destinations) != 0) != tc.want {
				t.Fatal("wrong generation in forwarding plan")
			}
			services[0].Spec.ClusterIP = v1.ClusterIPNone
			if (len(n.plan(services, []discovery.EndpointSlice{*sl}, owned, nil).Records["store.sales.svc.cluster.local."].Addresses) != 0) != tc.want {
				t.Fatal("wrong generation in headless DNS")
			}
		})
	}
}

func TestEndpointSelection(t *testing.T) {
	n, s, sl, owned := testPlan()
	build := func() network.Plan { return n.plan([]v1.Service{s}, []discovery.EndpointSlice{sl, sl}, owned, nil) }
	check := func(want ...string) {
		t.Helper()
		l := build().Services[s.Spec.ClusterIP][0]
		if l.Port != 9090 || l.NodePort != 31020 || !reflect.DeepEqual(l.Destinations, want) {
			t.Fatal(l)
		}
	}
	check("10.128.3.130:4500", "10.128.3.131:4500")
	sl.Endpoints[0].Conditions.Ready = ptr.To(false)
	check("10.128.3.130:4500")
	s.Spec.PublishNotReadyAddresses = true
	check("10.128.3.130:4500", "10.128.3.131:4500")
	sl.Endpoints[0].Conditions.Terminating = ptr.To(true)
	check("10.128.3.130:4500")
	sl.Endpoints[1].Addresses = []string{"127.0.0.1"}
	check()
	sl.Endpoints[1].Addresses = []string{owned["first"]}
	sl.Namespace = "other"
	check()
	sl.Namespace = "sales"
	sl.Ports[0].Name = ptr.To("wrong")
	check()
	sl.Ports[0].Name = ptr.To("api")
	sl.Ports[0].Protocol = ptr.To(v1.ProtocolUDP)
	check()
	s.Spec.ClusterIP = "127.0.0.1"
	if len(build().Services) != 0 {
		t.Fatal("off-network target")
	}
}

func TestHeadlessAndSRV(t *testing.T) {
	n, s, sl, owned := testPlan()
	s.Spec.ClusterIP = v1.ClusterIPNone
	sl.Endpoints[1].Hostname = ptr.To("shard")
	p := n.plan([]v1.Service{s}, []discovery.EndpointSlice{sl}, owned, nil)
	name := "store.sales.svc.cluster.local."
	if len(p.Services) != 0 || len(p.Records[name].Addresses) != 2 || p.Records["shard."+name].Addresses[0] != owned["first"] {
		t.Fatal(p)
	}
	if r := p.Records["_api._tcp."+name].SRV; len(r) != 2 || r[0].Port != 4500 {
		t.Fatal(r)
	}
	s.Spec.Type = v1.ServiceTypeExternalName
	s.Spec.ExternalName = "demo.example"
	if n.plan([]v1.Service{s}, nil, owned, nil).Records[name].Alias != "demo.example." {
		t.Fatal("CNAME")
	}
}

// An alternative runtime can consume the same plan without Docker types.
type recordingNetwork struct{ got network.Plan }

func (*recordingNetwork) OpenNetwork(context.Context, string) (string, error) {
	return "10.128.3.2", nil
}
func (p *recordingNetwork) ApplyNetwork(_ context.Context, plan network.Plan) error {
	p.got = plan
	return nil
}
func (*recordingNetwork) CloseNetwork(context.Context) error { return nil }

var _ network.Provider = (*recordingNetwork)(nil)

func TestSnapshotHandoff(t *testing.T) {
	n, service, slice, owned := testPlan()
	client := &ktest.Fake{}
	ready := true
	client.AddReactor("list", "services", func(ktest.Action) (bool, runtime.Object, error) {
		return true, &v1.ServiceList{Items: []v1.Service{service}}, nil
	})
	client.AddReactor("list", "endpointslices", func(ktest.Action) (bool, runtime.Object, error) {
		if !ready {
			return true, nil, errors.New("discovery not available")
		}
		return true, &discovery.EndpointSliceList{Items: []discovery.EndpointSlice{slice}}, nil
	})
	backend := &recordingNetwork{}
	binding := network.Binding{Plane: backend}
	n.discovery = &fakediscovery.FakeDiscoveryV1{Fake: client}
	w := &worker{binding: binding, network: n, client: &fakecore.FakeCoreV1{Fake: client}}
	pods := map[string]*v1.Pod{}
	for uid := range owned {
		pods[uid] = &v1.Pod{ObjectMeta: meta.ObjectMeta{Namespace: "sales"}}
	}
	if err := w.syncNetwork(context.Background(), owned, pods, nil, nil); err != nil {
		t.Fatal(err)
	}
	routes := backend.got.Services[service.Spec.ClusterIP]
	if len(routes) != 1 || len(routes[0].Destinations) != 2 {
		t.Fatal(backend.got)
	}
	ready = false
	if err := w.syncNetwork(context.Background(), nil, nil, nil, nil); err == nil {
		t.Fatal("discovery failure lost")
	}
	if len(backend.got.Services[service.Spec.ClusterIP][0].Destinations) != 2 {
		t.Fatal("transient failure cleared the last good snapshot")
	}
	ready = true
	if err := w.syncNetwork(context.Background(), nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(backend.got.Services[service.Spec.ClusterIP][0].Destinations) != 0 {
		t.Fatal("removed endpoints retained")
	}
}
