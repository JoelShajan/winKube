package main

import (
	"context"
	"errors"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Each slot has at most one refresh in flight. Only reconciliation mutates
// this state. A provider failure keeps the previous complete snapshot.
type volumeRefresh struct {
	instance, version string
	next              time.Time
	done              <-chan error
	cancel            context.CancelFunc
}

// drain cancels I/O before replacement or removal of the attempt.
func (r *volumeRefresh) drain() bool {
	if r.done == nil {
		return true
	}
	r.cancel()
	select {
	case <-r.done:
		r.done = nil
		return true
	default:
		return false
	}
}

func refreshable(p *v1.Pod, c v1.Container) []v1.Volume {
	var result []v1.Volume
	for _, v := range p.Spec.Volumes {
		if !fileVolume(v) {
			continue
		}
		for _, m := range c.VolumeMounts {
			// A subPath is bound to its original file for the entire attempt.
			if m.Name == v.Name && m.SubPath == "" && m.SubPathExpr == "" {
				result = append(result, v)
				break
			}
		}
	}
	return result
}

func (w *worker) refreshFiles(p *v1.Pod, c v1.Container, i *cri.Container, r *volumeRefresh) {
	if r.done != nil {
		select {
		case err := <-r.done:
			r.done = nil
			if err != nil && !errors.Is(err, context.Canceled) {
				w.event(p, c, i.Metadata.Attempt, v1.EventTypeWarning, "FailedMount", "Volume refresh failed. Retaining the previous files.")
			}
		default:
			return
		}
	}
	if r.instance == i.Id && r.version == p.ResourceVersion && time.Now().Before(r.next) {
		return
	}
	volumes := refreshable(p, c)
	if len(volumes) == 0 {
		return
	}
	provider, ok := w.backend.Extensions.(contract.ProjectionUpdater)
	if !ok {
		return
	}
	// Match the upstream KubeletConfiguration syncFrequency default in
	// pkg/kubelet/apis/config/v1beta1/defaults.go. Pod changes wake it early.
	r.next = time.Now().Add(time.Minute)
	r.instance, r.version = i.Id, p.ResourceVersion
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(w.lifetime, time.Minute)
	r.done, r.cancel = done, cancel
	// Status updates and deletion can run while the API reads are pending.
	current := p.DeepCopy()
	sandbox, instance := i.PodSandboxId, i.Id
	go func() {
		defer cancel()
		var failures []error
		for _, v := range volumes {
			if ctx.Err() != nil {
				done <- ctx.Err()
				return
			}
			files, err := w.projectFiles(ctx, current, v)
			if err == nil {
				err = provider.RefreshVolume(ctx, sandbox, instance, contract.Volume{Name: v.Name, Container: c.Name, Files: files, ReadOnly: true, Sensitive: privateVolume(v), FSGroup: groupFor(current)})
			}
			if err != nil {
				failures = append(failures, err)
			}
		}
		done <- errors.Join(failures...)
	}()
}
