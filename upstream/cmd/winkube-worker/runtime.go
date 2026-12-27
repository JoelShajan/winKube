package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type failure struct{ reason, message string }

func (w *worker) start(ctx context.Context, p *v1.Pod, attempt uint32) *failure {
	plan, err := w.translate(ctx, p, attempt)
	if err != nil {
		return &failure{"CreateContainerConfigError", err.Error()}
	}
	client := w.backend.Runtime
	cfg := plan.config
	cfg.Labels[contract.Cluster] = w.owner
	plan.sandbox.Labels[contract.Cluster] = w.owner
	if w.network != nil && p.Spec.DNSPolicy != v1.DNSDefault {
		plan.sandbox.DnsConfig = &cri.DNSConfig{Servers: []string{w.network.dns}, Searches: []string{p.Namespace + ".svc." + network.Domain, "svc." + network.Domain, network.Domain}, Options: []string{"ndots:5"}}
	}
	ref := cfg.Image
	available := false
	if plan.policy != v1.PullAlways {
		local, err := w.backend.Images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: ref})
		if err != nil {
			return &failure{"ImageInspectError", "cannot inspect image"}
		}
		available = local.Image != nil
	}
	if !available {
		if plan.policy == v1.PullNever {
			return &failure{"ErrImageNeverPull", "image is absent and pull policy is Never"}
		}
		if _, err := w.backend.Images.PullImage(ctx, &cri.PullImageRequest{Image: ref, Auth: plan.auth, SandboxConfig: plan.sandbox}); err != nil {
			return &failure{"ImagePullBackOff", "image pull failed. Check the reference, credentials and registry connection"}
		}
	}
	sb, err := client.RunPodSandbox(ctx, &cri.RunPodSandboxRequest{Config: plan.sandbox})
	if err != nil {
		return &failure{"CreatePodSandboxError", "provider could not prepare the sandbox"}
	}
	prepared := map[string]string{}
	for _, mount := range p.Spec.Containers[0].VolumeMounts {
		vol, ok := plan.volumes[mount.Name]
		if !ok {
			continue
		} // the automatically projected API credential is intentionally omitted
		if prepared[mount.Name] == "" {
			if vol.ReadOnly {
				vol.Name = fmt.Sprintf("%s-projection-%d", vol.Name, attempt)
			}
			src, err := w.backend.Prepare(ctx, sb.PodSandboxId, ref.Image, vol)
			if err != nil {
				return &failure{"FailedMount", "provider could not prepare volume " + vol.Name}
			}
			prepared[mount.Name] = src
		}
		cfg.Mounts = append(cfg.Mounts, &cri.Mount{ContainerPath: mount.MountPath, HostPath: prepared[mount.Name], Readonly: mount.ReadOnly || vol.ReadOnly})
	}
	created, err := client.CreateContainer(ctx, &cri.CreateContainerRequest{PodSandboxId: sb.PodSandboxId, Config: cfg, SandboxConfig: plan.sandbox})
	if err != nil {
		return &failure{"CreateContainerError", "provider rejected container configuration"}
	}
	if _, err = client.StartContainer(ctx, &cri.StartContainerRequest{ContainerId: created.ContainerId}); err != nil {
		_, _ = client.RemoveContainer(ctx, &cri.RemoveContainerRequest{ContainerId: created.ContainerId})
		return &failure{"RunContainerError", "check the command, executable and working directory"}
	}
	return nil
}

// Start each Pod independently. A registry timeout must not delay other
// Pods, their probes or the node heartbeat.
func (w *worker) launch(s *slot, p *v1.Pod, attempt uint32) {
	ctx, cancel := context.WithTimeout(w.lifetime, 4*time.Minute)
	done := make(chan *failure, 1)
	s.cancel = cancel
	s.pending = done
	go func() { defer cancel(); done <- w.start(ctx, p, attempt) }()
}

func (w *worker) inventory(ctx context.Context) (map[string]*cri.Container, map[string]string, error) {
	r := w.backend.Runtime
	list, err := r.ListContainers(ctx, &cri.ListContainersRequest{Filter: &cri.ContainerFilter{LabelSelector: map[string]string{contract.Cluster: w.owner}}})
	if err != nil {
		return nil, nil, err
	}
	boxes, err := r.ListPodSandbox(ctx, &cri.ListPodSandboxRequest{Filter: &cri.PodSandboxFilter{LabelSelector: map[string]string{contract.Cluster: w.owner}}})
	if err != nil {
		return nil, nil, err
	}
	instances := map[string]*cri.Container{}
	sandboxes := map[string]string{}
	for _, sb := range boxes.Items {
		if uid := sb.Labels[contract.PodUID]; uid != "" && sb.Labels[contract.Cluster] == w.owner {
			sandboxes[uid] = sb.Id
		}
	}
	for _, c := range list.Containers {
		if uid := c.Labels[contract.PodUID]; uid != "" && c.Labels[contract.Cluster] == w.owner {
			if instances[uid] != nil {
				return nil, nil, errors.New("multiple managed containers for one Pod UID")
			}
			instances[uid] = c
			sandboxes[uid] = c.PodSandboxId
		}
	}
	return instances, sandboxes, nil
}

func (w *worker) remove(ctx context.Context, i *cri.Container, grace int64) error {
	if i == nil {
		return nil
	}
	client := w.backend.Runtime
	if i.State == cri.ContainerState_CONTAINER_RUNNING {
		if _, err := client.StopContainer(ctx, &cri.StopContainerRequest{ContainerId: i.Id, Timeout: grace}); err != nil {
			return err
		}
	}
	_, err := client.RemoveContainer(ctx, &cri.RemoveContainerRequest{ContainerId: i.Id})
	return err
}
func (w *worker) release(ctx context.Context, i *cri.Container, box string, grace int64) error {
	if err := w.remove(ctx, i, grace); err != nil {
		return err
	}
	if box == "" {
		return nil
	}
	r := w.backend.Runtime
	if _, err := r.StopPodSandbox(ctx, &cri.StopPodSandboxRequest{PodSandboxId: box}); err != nil {
		return err
	}
	_, err := r.RemovePodSandbox(ctx, &cri.RemovePodSandboxRequest{PodSandboxId: box})
	return err
}

func (w *worker) cleanup(ctx context.Context) error {
	for _, s := range w.slots {
		if s.retiring != nil {
			select {
			case <-s.retiring:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if s.pending != nil {
			s.cancel()
			select {
			case <-s.pending:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	instances, boxes, err := w.inventory(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for uid, id := range boxes {
		if err := w.release(ctx, instances[uid], id, 0); err != nil {
			log.Printf("remove sandbox %s: %v", uid, err)
			failures = append(failures, err)
		}
	}
	if provider, ok := w.backend.Extensions.(network.Provider); ok {
		if err := provider.CloseNetwork(ctx); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
