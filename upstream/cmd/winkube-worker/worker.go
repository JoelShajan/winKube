package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
)

const nodeName = "winkube-local"
const nginxImage = "docker.io/library/nginx@sha256:25a0ee122bb000ec1286aa01f6dd34c8e01fb1a2c730e723398c513093cdc2c8"

type route struct {
	container string
	instance  Instance
}

type worker struct {
	client  core.CoreV1Interface
	backend Runtime
	port    int32
	mu      sync.RWMutex
	routes  map[string]route
	retries map[string]time.Time
}

func (w *worker) heartbeat(ctx context.Context) error {
	nodes := w.client.Nodes()
	n, err := nodes.Get(ctx, nodeName, meta.GetOptions{})
	if apierrors.IsNotFound(err) {
		n, err = nodes.Create(ctx, &v1.Node{ObjectMeta: meta.ObjectMeta{Name: nodeName, Labels: map[string]string{
			v1.LabelHostname: nodeName, v1.LabelOSStable: "linux", v1.LabelArchStable: "amd64",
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
	check, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if err := w.backend.Check(check); err != nil {
		ready.Status = v1.ConditionFalse
		ready.Reason = "RuntimeUnavailable"
		ready.Message = "Check the local container engine and worker log."
	}
	for _, old := range n.Status.Conditions {
		if old.Type == ready.Type && old.Status == ready.Status {
			ready.LastTransitionTime = old.LastTransitionTime
		}
	}
	capacity := v1.ResourceList{v1.ResourceCPU: resource.MustParse("8"), v1.ResourceMemory: resource.MustParse("1Gi"), v1.ResourcePods: resource.MustParse("8")}
	n.Status.Capacity = capacity
	n.Status.Allocatable = capacity
	n.Status.Conditions = []v1.NodeCondition{ready}
	n.Status.Addresses = []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: "127.0.0.1"}}
	n.Status.DaemonEndpoints.KubeletEndpoint.Port = w.port
	n.Status.NodeInfo.OperatingSystem = "linux"
	n.Status.NodeInfo.Architecture = "amd64"
	n.Status.NodeInfo.KubeletVersion = "v1.37.4-winkube"
	_, err = nodes.UpdateStatus(ctx, n, meta.UpdateOptions{})
	return err
}

// Never pass a Pod command, mount or service account credential to the runtime.
func workload(p *v1.Pod) (Workload, error) {
	s := p.Spec
	if len(s.Containers) != 1 || len(s.InitContainers) != 0 || len(s.EphemeralContainers) != 0 || s.HostNetwork || s.HostPID || s.HostIPC || s.RestartPolicy != v1.RestartPolicyAlways {
		return Workload{}, errors.New("expected one container and restartPolicy Always")
	}
	c := s.Containers[0]
	switch c.Image {
	case "nginx:alpine", "docker.io/library/nginx:alpine", nginxImage:
	default:
		return Workload{}, errors.New("unsupported image: use nginx:alpine")
	}
	if s.SecurityContext != nil && !reflect.DeepEqual(*s.SecurityContext, v1.PodSecurityContext{}) {
		return Workload{}, errors.New("custom Pod security context is unsupported")
	}
	if len(c.Command)+len(c.Args)+len(c.Env)+len(c.EnvFrom)+len(c.VolumeDevices) > 0 ||
		c.SecurityContext != nil || c.Lifecycle != nil || c.StartupProbe != nil ||
		c.ReadinessProbe != nil || c.LivenessProbe != nil || c.WorkingDir != "" ||
		c.Stdin || c.TTY || len(c.Resources.Limits)+len(c.Resources.Requests) > 0 {
		return Workload{}, errors.New("custom container options are unsupported")
	}
	for _, v := range s.Volumes {
		if !strings.HasPrefix(v.Name, "kube-api-access-") || v.Projected == nil {
			return Workload{}, errors.New("volumes are unsupported")
		}
	}
	for _, m := range c.VolumeMounts {
		if !strings.HasPrefix(m.Name, "kube-api-access-") || m.MountPath != "/var/run/secrets/kubernetes.io/serviceaccount" || !m.ReadOnly {
			return Workload{}, errors.New("mounts are unsupported")
		}
	}
	for _, port := range c.Ports {
		if port.ContainerPort != 80 || port.HostPort != 0 || port.Protocol != v1.ProtocolTCP {
			return Workload{}, errors.New("only TCP port 80 is supported")
		}
	}
	return Workload{UID: string(p.UID), Image: nginxImage}, nil
}

func probe(ctx context.Context, backend Runtime, i Instance) bool {
	conn, err := backend.Dial(ctx, i, 80)
	if err != nil {
		return false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err = fmt.Fprint(conn, "HEAD / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"); err != nil {
		return false
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: "HEAD"})
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode == http.StatusOK
}

func (w *worker) report(ctx context.Context, p *v1.Pod, i Instance, ok bool, reason, msg string) error {
	c := p.Spec.Containers[0]
	now := meta.Now()
	state := v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: reason, Message: msg}}
	phase := v1.PodPending
	if i.Running {
		phase = v1.PodRunning
		state = v1.ContainerState{Running: &v1.ContainerStateRunning{StartedAt: meta.NewTime(i.Started)}}
	}
	condition := v1.ConditionFalse
	if ok {
		condition = v1.ConditionTrue
	}
	statuses := []v1.ContainerStatus{{Name: c.Name, Image: c.Image, ImageID: i.ImageID, ContainerID: i.ID, Ready: ok, State: state, RestartCount: i.Attempt}}
	conditions := []v1.PodCondition{}
	for _, old := range p.Status.Conditions {
		if old.Type != v1.PodReady && old.Type != v1.ContainersReady && old.Type != v1.PodInitialized {
			conditions = append(conditions, old)
		}
	}
	for _, kind := range []v1.PodConditionType{v1.PodInitialized, v1.ContainersReady, v1.PodReady} {
		v := v1.PodCondition{Type: kind, Status: condition, LastTransitionTime: now, Reason: reason, Message: msg}
		if kind == v1.PodInitialized {
			v.Status = v1.ConditionTrue
			v.Reason = "Initialized"
			v.Message = ""
		}
		for _, old := range p.Status.Conditions {
			if old.Type == kind && old.Status == v.Status {
				v.LastTransitionTime = old.LastTransitionTime
			}
		}
		conditions = append(conditions, v)
	}
	if reflect.DeepEqual(p.Status.Conditions, conditions) && reflect.DeepEqual(p.Status.ContainerStatuses, statuses) && p.Status.Phase == phase {
		return nil
	}
	p.Status.Conditions = conditions
	p.Status.ContainerStatuses = statuses
	p.Status.Phase = phase
	p.Status.HostIP = "127.0.0.1"
	if p.Status.StartTime == nil {
		p.Status.StartTime = &now
	}
	_, err := w.client.Pods(p.Namespace).UpdateStatus(ctx, p, meta.UpdateOptions{})
	return err
}

func (w *worker) reconcile(ctx context.Context) error {
	list, err := w.client.Pods("").List(ctx, meta.ListOptions{FieldSelector: "spec.nodeName=" + nodeName})
	if err != nil {
		return err
	}
	instances, err := w.backend.List(ctx)
	if err != nil {
		return err
	}
	next := map[string]route{}
	desired := map[string]bool{}
	for idx := range list.Items {
		p := &list.Items[idx]
		uid := string(p.UID)
		if p.Spec.NodeName != nodeName || p.DeletionTimestamp != nil || p.Status.Phase == v1.PodSucceeded || p.Status.Phase == v1.PodFailed {
			continue
		}
		if _, err := workload(p); err == nil {
			desired[uid] = true
		}
	}
	for uid, i := range instances {
		if !desired[uid] {
			if err := w.backend.Remove(ctx, i); err != nil {
				return err
			}
			delete(instances, uid)
		}
	}
	for uid := range w.retries {
		if !desired[uid] {
			delete(w.retries, uid)
		}
	}
	for idx := range list.Items {
		p := &list.Items[idx]
		if p.Spec.NodeName != nodeName {
			continue
		}
		if p.DeletionTimestamp != nil {
			zero := int64(0)
			err := w.client.Pods(p.Namespace).Delete(ctx, p.Name, meta.DeleteOptions{GracePeriodSeconds: &zero, Preconditions: &meta.Preconditions{UID: &p.UID}})
			if err != nil && !apierrors.IsNotFound(err) {
				log.Printf("finalize %s: %v", p.Name, err)
			}
			continue
		}
		if p.Status.Phase == v1.PodSucceeded || p.Status.Phase == v1.PodFailed {
			continue
		}
		spec, err := workload(p)
		if err != nil {
			if err := w.report(ctx, p, Instance{}, false, "UnsupportedSpec", err.Error()); err != nil {
				log.Print(err)
			}
			continue
		}
		i, exists := instances[spec.UID]
		if !i.Running {
			if time.Now().Before(w.retries[spec.UID]) {
				continue
			}
			if exists {
				if err := w.backend.Remove(ctx, i); err != nil {
					log.Print(err)
					continue
				}
				spec.Attempt = i.Attempt + 1
			}
			if len(p.Status.ContainerStatuses) > 0 {
				prev := p.Status.ContainerStatuses[0]
				count := prev.RestartCount
				if prev.ContainerID != "" {
					count++
				}
				spec.Attempt = max(spec.Attempt, count)
			}
			waiting := Instance{Attempt: spec.Attempt}
			if err := w.report(ctx, p, waiting, false, "ContainerCreating", "Starting container"); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return err
			}
			if err := w.backend.Start(ctx, spec); err != nil {
				w.retries[spec.UID] = time.Now().Add(5 * time.Second)
				log.Printf("start %s: %v", p.Name, err)
				_ = w.report(ctx, p, waiting, false, "ContainerStartFailed", "Check winkube logs winkube-worker")
			}
			continue
		}
		key := p.Namespace + "/" + p.Name
		next[key] = route{container: p.Spec.Containers[0].Name, instance: i}
		ok := probe(ctx, w.backend, i)
		reason := "WaitingForHTTP"
		if ok {
			reason = "ContainerReady"
		}
		if err := w.report(ctx, p, i, ok, reason, ""); err != nil {
			log.Printf("%s: %v", key, err)
		}
	}
	w.mu.Lock()
	w.routes = next
	w.mu.Unlock()
	return nil
}

func (w *worker) cleanup(ctx context.Context) error {
	instances, err := w.backend.List(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, i := range instances {
		if err := w.backend.Remove(ctx, i); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
