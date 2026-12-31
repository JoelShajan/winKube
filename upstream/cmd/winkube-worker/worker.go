package main

import (
	"context"
	"errors"
	"maps"
	"sync"
	"sync/atomic"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/enrollment"
	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/component-helpers/apimachinery/lease"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const nodeName = "winkube-local"

type route struct {
	container         string
	uid, id, previous string
}

type worker struct {
	identity    *nodeIdentity
	published   atomic.Pointer[snapshot]
	verified    *peerInventory
	peer        *enrollment.Peer
	lease       lease.Controller
	sharedDNS   string
	metadata    atomic.Pointer[meta.ObjectMeta]
	id          nodeID
	budget      nodeBudget
	allocatable atomic.Pointer[v1.ResourceList]
	history     *logHistory
	checks      *probePool
	events      *eventReporter
	network     *networking
	binding     network.Binding
	owner       string
	client      core.CoreV1Interface
	backend     *contract.Provider
	engine      string
	lifetime    context.Context
	port        int32
	mu          sync.RWMutex
	routes      map[string]route
	slots       map[string]*podSlot
}

func (w *worker) name() string {
	if w.peer != nil {
		return w.peer.Name
	}
	return w.id.name()
}
func (w *worker) hasNodeNetwork() bool { return w.network != nil && w.network.nodes[w.name()] != "" }
func (w *worker) address() string {
	if w.hasNodeNetwork() {
		return w.network.nodes[w.name()]
	}
	if w.peer != nil {
		return w.peer.Address
	}
	return w.id.address()
}

func checkRuntime(ctx context.Context, p *contract.Provider) error {
	r, err := p.Runtime.Status(ctx, &cri.StatusRequest{})
	if err != nil {
		return err
	}
	for _, c := range r.GetStatus().GetConditions() {
		if c.Type == "RuntimeReady" && c.Status {
			return nil
		}
	}
	return errors.New("provider is not ready")
}

func (w *worker) heartbeat(ctx context.Context) error {
	capacity, allocatable, err := w.nodeResources(ctx)
	return w.publish(ctx, capacity, allocatable, err, false)
}

// Update status separately from the Node spec so that heartbeat updates retain
// operator changes such as a cordon or a new taint.
func (w *worker) publish(ctx context.Context, capacity, allocatable v1.ResourceList, checkErr error, maintenance bool) error {
	name := w.name()
	nodes := w.client.Nodes()
	n, err := nodes.Get(ctx, name, meta.GetOptions{})
	if apierrors.IsNotFound(err) {
		n, err = nodes.Create(ctx, &v1.Node{Spec: v1.NodeSpec{Unschedulable: maintenance}, ObjectMeta: meta.ObjectMeta{Name: name, Labels: map[string]string{
			v1.LabelHostname: name, v1.LabelOSStable: "linux", v1.LabelArchStable: "amd64",
			"winkube.local/worker": "http",
		}}}, meta.CreateOptions{})
	}
	if err != nil {
		return err
	}
	if n.Labels["winkube.local/worker"] != "http" {
		return errors.New("node name already in use")
	}
	now := meta.Now()
	ready := v1.NodeCondition{Type: v1.NodeReady, Status: v1.ConditionTrue, Reason: "RuntimeReady", LastHeartbeatTime: now, LastTransitionTime: now}
	if checkErr != nil {
		if w.allocatable.Load() == nil && len(n.Status.Capacity) == 0 {
			return checkErr
		}
		capacity = n.Status.Capacity.DeepCopy()
		allocatable = emptyResources()
		w.allocatable.Store(nil)
		ready.Status = v1.ConditionFalse
		ready.Reason = "RuntimeUnavailable"
		ready.Message = "Check runtime availability and resource reporting."
	}
	if maintenance {
		ready.Status = v1.ConditionFalse
		ready.Reason = "Maintenance"
		ready.Message = "Worker stopped for maintenance."
		allocatable = emptyResources()
		w.allocatable.Store(nil)
	}
	for _, old := range n.Status.Conditions {
		if old.Type == ready.Type && old.Status == ready.Status {
			ready.LastTransitionTime = old.LastTransitionTime
		}
	}
	if checkErr == nil {
		// A conflict retry must not reuse a counter removed by the operator.
		capacity = capacity.DeepCopy()
		allocatable = allocatable.DeepCopy()
		if maintenance {
			extendedCapacity(n, capacity, nil)
		} else {
			extendedCapacity(n, capacity, allocatable)
		}
	}
	n.Status.Capacity = capacity
	n.Status.Allocatable = allocatable
	n.Status.Conditions = []v1.NodeCondition{ready}
	n.Status.Addresses = []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: w.address()}}
	if w.hasNodeNetwork() {
		n.Status.Addresses = append(n.Status.Addresses, v1.NodeAddress{Type: v1.NodeHostName, Address: w.name()})
	}
	n.Status.DaemonEndpoints.KubeletEndpoint.Port = w.port
	n.Status.NodeInfo.ContainerRuntimeVersion = w.engine + "://cri-v1"
	n.Status.NodeInfo.OperatingSystem = "linux"
	n.Status.NodeInfo.Architecture = "amd64"
	n.Status.NodeInfo.KubeletVersion = "v1.37.4-winkube"
	_, err = nodes.UpdateStatus(ctx, n, meta.UpdateOptions{})
	if err == nil && checkErr == nil && !maintenance {
		w.metadata.Store(&meta.ObjectMeta{Name: name, UID: n.UID, Labels: maps.Clone(n.Labels)})
		w.allocatable.Store(&allocatable)
	}
	return err
}
