package main

import (
	"context"
	"errors"

	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Resolve an image through the same CRI image service and registry
// credentials as the workload. One sandbox uses one immutable resolution
// per volume across member starts, even when the registry tag changes.
func (w *worker) volumeImage(ctx context.Context, box *sandboxRef, sb *cri.PodSandboxConfig, p *v1.Pod, v v1.Volume) (string, error) {
	box.mu.Lock()
	defer box.mu.Unlock()
	if image := box.images[v.Name]; image != "" {
		return image, nil
	}
	spec := &cri.ImageSpec{Image: v.Image.Reference}
	images := w.backend.Images
	var id string
	if v.Image.PullPolicy != v1.PullAlways {
		local, err := images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: spec})
		if err != nil {
			return "", err
		}
		id = local.GetImage().GetId()
	}
	if id == "" {
		if v.Image.PullPolicy == v1.PullNever {
			return "", errors.New("volume image not present")
		}
		var auth *cri.AuthConfig
		if len(p.Spec.ImagePullSecrets) > 0 {
			var err error
			auth, err = w.auth(ctx, p, spec.Image)
			if err != nil {
				return "", err
			}
		}
		pulled, err := images.PullImage(ctx, &cri.PullImageRequest{Image: spec, Auth: auth, SandboxConfig: sb})
		if err != nil {
			return "", err
		}
		id = pulled.GetImageRef()
	}
	if id == "" {
		return "", errors.New("empty volume image identity")
	}
	if box.images == nil {
		box.images = map[string]string{}
	}
	box.images[v.Name] = id
	return id, nil
}
