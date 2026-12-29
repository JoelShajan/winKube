package main

import (
	"context"
	"errors"
	"net/netip"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	podresource "k8s.io/kubernetes/pkg/api/v1/resource"
	"k8s.io/kubernetes/pkg/fieldpath"
	"k8s.io/kubernetes/pkg/kubelet/envvars"
)

func needsPodIP(c v1.Container) bool {
	for _, e := range c.Env {
		if e.ValueFrom != nil && e.ValueFrom.FieldRef != nil {
			switch e.ValueFrom.FieldRef.FieldPath {
			case "status.podIP", "status.podIPs":
				return true
			}
		}
	}
	return false
}

// Resolve the address of the current sandbox before expanding command arguments.
// An address left in Pod status can belong to a previous attempt.
func (w *worker) sandboxAddress(ctx context.Context, id, uid string) (string, error) {
	reply, err := w.backend.Runtime.PodSandboxStatus(ctx, &cri.PodSandboxStatusRequest{PodSandboxId: id})
	if err != nil {
		return "", err
	}
	s := reply.GetStatus()
	if id == "" || uid == "" || w.owner == "" || s.GetId() != id || s.GetState() != cri.PodSandboxState_SANDBOX_READY ||
		s.GetMetadata().GetUid() != uid || s.Labels[contract.Cluster] != w.owner || s.Labels[contract.PodUID] != uid ||
		s.Labels[contract.Node] != w.name() {
		return "", errors.New("sandbox identity mismatch")
	}
	addr, err := netip.ParseAddr(s.GetNetwork().GetIp())
	if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() {
		return "", errors.New("invalid sandbox address")
	}
	return addr.String(), nil
}

func (w *worker) fieldValue(p *v1.Pod, ref *v1.ObjectFieldSelector, podIP string) (string, error) {
	if ref.APIVersion != "" && ref.APIVersion != "v1" {
		return "", errors.New("unsupported fieldRef version")
	}
	switch ref.FieldPath {
	case "metadata.name", "metadata.namespace", "metadata.uid":
		return fieldpath.ExtractFieldPathAsString(p, ref.FieldPath)
	case "spec.nodeName":
		return p.Spec.NodeName, nil
	case "spec.serviceAccountName":
		return p.Spec.ServiceAccountName, nil
	case "status.hostIP", "status.hostIPs":
		return w.address(), nil
	case "status.podIP", "status.podIPs":
		if podIP == "" {
			return "", errors.New("missing Pod IP")
		}
		return podIP, nil
	}
	if key, _, ok := fieldpath.SplitMaybeSubscriptedPath(ref.FieldPath); ok && (key == "metadata.labels" || key == "metadata.annotations") {
		value, err := fieldpath.ExtractFieldPathAsString(p, ref.FieldPath)
		if err == nil {
			return value, nil
		}
	}
	return "", errors.New("unsupported fieldRef")
}

func (w *worker) resourceValue(p *v1.Pod, name string, ref *v1.ResourceFieldSelector) (string, error) {
	switch ref.Resource {
	case "limits.cpu", "limits.memory", "requests.cpu", "requests.memory":
	default:
		return "", errors.New("unsupported resourceFieldRef")
	}
	if ref.Divisor.Sign() < 0 {
		return "", errors.New("invalid resource divisor")
	}
	if ref.ContainerName != "" {
		name = ref.ContainerName
	}
	pool := w.allocatable.Load()
	if pool == nil {
		return "", errors.New("node allocatable unavailable")
	}
	return podresource.ExtractResourceValueByContainerNameAndNodeAllocatable(ref, p, name, *pool)
}

// Explicit env and envFrom values override links. Only the API Service is
// shared across namespaces and remains available with enableServiceLinks=false.
func (w *worker) serviceLinks(p *v1.Pod) map[string]string {
	env := map[string]string{}
	if w.network == nil {
		return env
	}
	list := w.network.services.Load()
	if list == nil {
		return env
	}
	var services []*v1.Service
	for i := range list.Items {
		s := &list.Items[i]
		if len(s.Spec.Ports) == 0 || s.DeletionTimestamp != nil {
			continue
		}
		api := s.Namespace == v1.NamespaceDefault && s.Name == "kubernetes"
		local := s.Name != "kubernetes" && s.Namespace == p.Namespace && (p.Spec.EnableServiceLinks == nil || *p.Spec.EnableServiceLinks)
		if api || local {
			services = append(services, s)
		}
	}
	for _, v := range envvars.FromServices(services) {
		env[v.Name] = v.Value
	}
	return env
}
