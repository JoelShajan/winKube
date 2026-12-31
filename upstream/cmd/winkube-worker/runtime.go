package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type failure struct{ reason, message, postStartID string }

// Each Pod uses one CRI sandbox across all starts and retries. A failed
// creation can be retried without blocking image pulls in other Pods.
type sandboxRef struct {
	images map[string]string
	mu     sync.Mutex
	id     string
}

func (s *sandboxRef) ensure(ctx context.Context, client cri.RuntimeServiceClient, cfg *cri.PodSandboxConfig) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.id == "" {
		sb, err := client.RunPodSandbox(ctx, &cri.RunPodSandboxRequest{Config: cfg})
		if err != nil {
			return "", err
		}
		if sb.GetPodSandboxId() == "" {
			return "", errors.New("empty sandbox identifier")
		}
		s.id = sb.PodSandboxId
	}
	return s.id, nil
}

func (w *worker) start(ctx context.Context, box *sandboxRef, p *v1.Pod, c v1.Container, attempt uint32) *failure {
	features := w.features()
	if err := checkLabel(sandboxLabel(p), features); err != nil {
		return &failure{reason: "UnsupportedSpec", message: err.Error()}
	}
	if err := validateMemberLabel(p, &c, features); err != nil {
		return &failure{reason: "UnsupportedSpec", message: err.Error()}
	}
	client := w.backend.Runtime
	sb := sandbox(p)
	sb.Labels[contract.Node] = w.name()
	sb.Labels[contract.Cluster] = w.owner
	dns := w.sharedDNS
	if w.network != nil {
		dns = w.network.dns
	}
	sb.DnsConfig = podDNS(p, dns)
	if w.hasNodeNetwork() {
		sb.Annotations[contract.NodeLoopback] = w.id.address()
	}
	var podIP string
	if needsPodIP(c) || managedHosts(p, c, features) {
		id, err := box.ensure(ctx, client, sb)
		if err != nil {
			return &failure{reason: "CreatePodSandboxError", message: "provider could not prepare the sandbox"}
		}
		podIP, err = w.sandboxAddress(ctx, id, string(p.UID))
		if err != nil {
			return &failure{reason: "CreateContainerConfigError", message: "verified Pod IP unavailable"}
		}
	}
	plan, err := w.translate(ctx, p, c, attempt, podIP)
	if err != nil {
		if errors.Is(err, errMount) {
			return &failure{reason: "FailedMount", message: err.Error()}
		}
		return &failure{reason: "CreateContainerConfigError", message: err.Error()}
	}
	if err := addNetworkFiles(p, &c, plan, sb, podIP, features); err != nil {
		return &failure{reason: "CreateContainerConfigError", message: err.Error()}
	}
	cfg := plan.config
	relabel := cfg.GetLinux().GetSecurityContext().GetSelinuxOptions() != nil
	cfg.Labels[contract.Cluster] = w.owner
	cfg.Labels[contract.Node] = w.name()
	ref := cfg.Image
	available := false
	if plan.policy != v1.PullAlways {
		local, err := w.backend.Images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: ref})
		if err != nil {
			return &failure{reason: "ImageInspectError", message: "cannot inspect image"}
		}
		available = local.Image != nil
	}
	if !available {
		if plan.policy == v1.PullNever {
			return &failure{reason: "ErrImageNeverPull", message: "image is absent and pull policy is Never"}
		}
		w.event(p, c, attempt, v1.EventTypeNormal, "Pulling", "Pulling container image")
		if _, err := w.backend.Images.PullImage(ctx, &cri.PullImageRequest{Image: ref, Auth: plan.auth, SandboxConfig: sb}); err != nil {
			return &failure{reason: "ImagePullBackOff", message: "image pull failed. Check the reference, credentials and registry connection"}
		}
		w.event(p, c, attempt, v1.EventTypeNormal, "Pulled", "Pulled container image")
	} else {
		w.event(p, c, attempt, v1.EventTypeNormal, "Pulled", "Container image already available")
	}
	id, err := box.ensure(ctx, client, sb)
	if err != nil {
		return &failure{reason: "CreatePodSandboxError", message: "provider could not prepare the sandbox"}
	}
	prepared := map[string]string{}
	if cleanup, ok := w.backend.Extensions.(contract.PreparedVolumeReleaser); ok {
		defer func() {
			if len(prepared) != 0 {
				sources := make([]string, 0, len(prepared))
				for _, source := range prepared {
					sources = append(sources, source)
				}
				cleanup.DiscardPrepared(id, c.Name, sources)
			}
		}()
	}
	if batch, ok := w.backend.Extensions.(contract.ProjectionBatcher); ok {
		var files []contract.Volume
		for _, v := range plan.volumes {
			if v.ReadOnly && v.ClaimUID == "" && v.NodePath == nil {
				files = append(files, v)
			}
		}
		if len(files) > 0 {
			prepared, err = batch.PrepareFiles(ctx, id, files)
			if err != nil {
				return &failure{reason: "FailedMount", message: "provider could not prepare file volumes"}
			}
			for _, v := range files {
				if prepared[v.Name] == "" {
					return &failure{reason: "FailedMount", message: "missing prepared file volume"}
				}
			}
		}
	}
	for _, mount := range c.VolumeMounts {
		if image, ok := plan.images[mount.Name]; ok {
			resolved, err := w.volumeImage(ctx, box, sb, p, image)
			if err != nil {
				return &failure{reason: "FailedMount", message: "cannot resolve volume image for " + image.Name}
			}
			cfg.Mounts = append(cfg.Mounts, &cri.Mount{Image: &cri.ImageSpec{Image: resolved}, ImageSubPath: plan.paths[mount.Name][mount.MountPath], ContainerPath: mount.MountPath, Readonly: true})
			continue
		}
		vol, ok := plan.volumes[mount.Name]
		if !ok {
			continue
		}
		if prepared[mount.Name] == "" {
			vol.Container = c.Name
			src, err := w.backend.Prepare(ctx, id, ref.Image, vol)
			if err != nil {
				return &failure{reason: "FailedMount", message: "provider could not prepare volume " + vol.Name}
			}
			prepared[mount.Name] = src
		}
		cfg.Mounts = append(cfg.Mounts, &cri.Mount{ContainerPath: mount.MountPath, HostPath: prepared[mount.Name], SelinuxRelabel: relabel, Readonly: mount.ReadOnly || vol.ReadOnly})
	}
	created, err := client.CreateContainer(ctx, &cri.CreateContainerRequest{PodSandboxId: id, Config: cfg, SandboxConfig: sb})
	if err != nil {
		if status.Code(err) == codes.FailedPrecondition {
			return &failure{reason: "FailedPrecondition", message: "provider could not enforce the container security or network policy"}
		}
		return &failure{reason: "CreateContainerError", message: "provider rejected container configuration"}
	}
	if created.GetContainerId() == "" {
		return &failure{reason: "CreateContainerError", message: "missing container identity"}
	}
	prepared = nil // The runtime now owns the mounts until RemoveContainer.
	w.event(p, c, attempt, v1.EventTypeNormal, "Created", "Created container")
	if _, err = client.StartContainer(ctx, &cri.StartContainerRequest{ContainerId: created.ContainerId}); err != nil {
		_, _ = client.RemoveContainer(ctx, &cri.RemoveContainerRequest{ContainerId: created.ContainerId})
		if status.Code(err) == codes.FailedPrecondition {
			return &failure{reason: "FailedPrecondition", message: "provider could not start the container. Check policy support"}
		}
		return &failure{reason: "RunContainerError", message: "check the command, executable and working directory"}
	}
	w.event(p, c, attempt, v1.EventTypeNormal, "Started", "Started container")
	if c.Lifecycle != nil && c.Lifecycle.PostStart != nil {
		if err := w.runHook(ctx, p, c, created.ContainerId, c.Lifecycle.PostStart); err != nil {
			// Deletion cancels a pending start. Leave the live container to
			// retirement so preStop can use the remaining grace period.
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil
			}
			// Keep the failed attempt for logs and normal restart-policy handling.
			stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = client.StopContainer(stop, &cri.StopContainerRequest{ContainerId: created.ContainerId})
			return &failure{reason: "FailedPostStartHook", message: "PostStart hook failed", postStartID: created.ContainerId}
		}
	}
	return nil
}

// Start each Pod independently. A registry timeout must not delay other
// Pods, their probes or the node heartbeat.
func (w *worker) launch(s *slot, p *v1.Pod, c v1.Container, attempt uint32) {
	ctx, cancel := context.WithTimeout(w.lifetime, 4*time.Minute)
	done := make(chan *failure, 1)
	s.resources.launched = c.Resources.DeepCopy()
	s.cancel = cancel
	s.pending = done
	go func() { defer cancel(); done <- w.start(ctx, s.box, p, c, attempt) }()
}

type members map[string]*cri.Container

var errMissingSandbox = errors.New("container sandbox absent from inventory")

// Retirement can remove a sandbox between the two CRI list calls. Retry
// both lists together once. Never mix records from different attempts.
func (w *worker) inventory(ctx context.Context) (map[string]members, map[string]*cri.PodSandbox, error) {
	items, boxes, err := w.readInventory(ctx)
	if errors.Is(err, errMissingSandbox) && ctx.Err() == nil {
		return w.readInventory(ctx)
	}
	return items, boxes, err
}

// Join container and sandbox lists by Pod UID and runtime sandbox ID. Reject
// ambiguous results before any cleanup can act on an incomplete ownership map.
func (w *worker) readInventory(ctx context.Context) (map[string]members, map[string]*cri.PodSandbox, error) {
	r := w.backend.Runtime
	list, err := r.ListContainers(ctx, &cri.ListContainersRequest{Filter: &cri.ContainerFilter{LabelSelector: map[string]string{contract.Cluster: w.owner}}})
	if err != nil {
		return nil, nil, err
	}
	boxes, err := r.ListPodSandbox(ctx, &cri.ListPodSandboxRequest{Filter: &cri.PodSandboxFilter{LabelSelector: map[string]string{contract.Cluster: w.owner}}})
	if err != nil {
		return nil, nil, err
	}
	if list == nil || boxes == nil {
		return nil, nil, errors.New("missing runtime inventory")
	}
	instances := map[string]members{}
	sandboxes := map[string]*cri.PodSandbox{}
	seenBoxes, seenMembers := map[string]bool{}, map[string]bool{}
	for _, sb := range boxes.GetItems() {
		if sb == nil || (sb.Labels[contract.Cluster] == w.owner && sb.Labels[contract.PodUID] == "") {
			return nil, nil, errors.New("incomplete sandbox inventory")
		}
		if uid := sb.Labels[contract.PodUID]; uid != "" && sb.Labels[contract.Cluster] == w.owner {
			if sb.Id == "" || seenBoxes[sb.Id] || sandboxes[uid] != nil || (sb.State != cri.PodSandboxState_SANDBOX_READY && sb.State != cri.PodSandboxState_SANDBOX_NOTREADY) {
				return nil, nil, errors.New("missing or duplicate sandbox ID")
			}
			seenBoxes[sb.Id] = true
			sandboxes[uid] = sb
		}
	}
	for _, c := range list.GetContainers() {
		if c == nil || (c.Labels[contract.Cluster] == w.owner && c.Labels[contract.PodUID] == "") {
			return nil, nil, errors.New("incomplete container inventory")
		}
		if uid := c.Labels[contract.PodUID]; uid != "" && c.Labels[contract.Cluster] == w.owner {
			name := c.GetMetadata().GetName()
			if sandboxes[uid] == nil && c.PodSandboxId != "" {
				return nil, nil, errMissingSandbox
			}
			if instances[uid] == nil {
				instances[uid] = members{}
			}
			if c.Id == "" || seenMembers[c.Id] || c.PodSandboxId == "" || sandboxes[uid].GetId() != c.PodSandboxId || name == "" || instances[uid][name] != nil {
				return nil, nil, errors.New("invalid or duplicate Pod member")
			}
			instances[uid][name] = c
			seenMembers[c.Id] = true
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
func (w *worker) release(ctx context.Context, instances members, box string, grace int64) error {
	return w.releasePod(ctx, instances, box, grace, nil, nil)
}

func (w *worker) releasePod(ctx context.Context, instances members, box string, grace int64, p *v1.Pod, prior *podSlot) error {
	if p != nil && grace > 0 {
		if err := w.stopMembers(ctx, p, instances, prior, p.DeletionTimestamp.Time); err != nil {
			return err
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(instances))
	for _, i := range instances {
		wg.Go(func() {
			if p != nil && grace > 0 {
				_, err := w.backend.Runtime.RemoveContainer(ctx, &cri.RemoveContainerRequest{ContainerId: i.Id})
				errs <- err
			} else {
				errs <- w.remove(ctx, i, grace)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return err
		}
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

func (w *worker) waitForStarts(ctx context.Context) error {
	for _, s := range w.slots {
		if f := s.finishing; f != nil && f.stopping != nil {
			select {
			case <-f.stopping:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if s.retiring != nil {
			select {
			case <-s.retiring:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		for _, s := range s.members {
			if task := s.resources.task; task != nil {
				task.cancel()
				select {
				case <-task.done:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if !s.refresh.drain() {
				select {
				case <-s.refresh.done:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if s.archive != nil {
				select {
				case <-s.archive:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if s.pending == nil {
				continue
			}
			s.cancel()
			select {
			case <-s.pending:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

func (w *worker) cleanup(ctx context.Context) error {
	instances, boxes, err := w.inventory(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for uid, box := range boxes {
		if err := w.release(ctx, instances[uid], box.Id, 0); err != nil {
			log.Printf("remove sandbox %s: %v", uid, err)
			failures = append(failures, err)
		}
	}
	if storage, ok := w.backend.Extensions.(contract.NodeStorage); ok {
		if err := storage.ReleaseNodeStorage(ctx); err != nil {
			failures = append(failures, err)
		}
	}
	if provider := w.binding.Plane; provider != nil {
		if err := provider.CloseNetwork(ctx); err != nil {
			failures = append(failures, err)
		}
	}
	if w.history != nil {
		if err := w.history.prune(func(string) bool { return true }); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
