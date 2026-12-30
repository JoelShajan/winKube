package main

import (
	"context"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Tag changes must not switch a volume underneath an existing sandbox.
func TestImageVolumePullPolicy(t *testing.T) {
	for _, tc := range []struct {
		policy    v1.PullPolicy
		local     bool
		wantPull  bool
		wantError bool
	}{
		{v1.PullAlways, true, true, false},
		{v1.PullIfNotPresent, true, false, false},
		{v1.PullIfNotPresent, false, true, false},
		{v1.PullNever, false, false, true},
		{v1.PullNever, true, false, false},
	} {
		t.Run(string(tc.policy), func(t *testing.T) {
			fake := &testProvider{local: tc.local}
			backend, err := contract.Local(fake, fake, fake)
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			w := worker{backend: backend}
			p := sample()
			v := v1.Volume{Name: "content", VolumeSource: v1.VolumeSource{Image: &v1.ImageVolumeSource{Reference: "example.invalid/data:stable", PullPolicy: tc.policy}}}
			box := &sandboxRef{id: "sandbox"}
			first, err := w.volumeImage(t.Context(), box, sandbox(p), p, v)
			if (err != nil) != tc.wantError {
				t.Fatal(err)
			}
			if !tc.wantError {
				next, err := w.volumeImage(t.Context(), box, sandbox(p), p, v)
				if err != nil || first == "" || first != next {
					t.Fatal("unstable resolution", err)
				}
			}
			if tc.wantPull && fake.pulled != 1 || !tc.wantPull && fake.pulled != 0 {
				t.Fatal("unexpected image pull", fake.pulled)
			}
		})
	}
}

type fileBatch struct {
	testProvider
	prepared, discarded []string
}

func (b *fileBatch) PrepareFiles(_ context.Context, _ string, files []contract.Volume) (map[string]string, error) {
	out := map[string]string{}
	for _, v := range files {
		b.prepared = append(b.prepared, v.Name)
		out[v.Name] = "handle-" + v.Name
	}
	return out, nil
}
func (b *fileBatch) DiscardPrepared(_, _ string, sources []string) { b.discarded = sources }
func (b *fileBatch) CreateContainer(_ context.Context, r *cri.CreateContainerRequest) (*cri.CreateContainerResponse, error) {
	b.cfg = r.Config
	return nil, context.Canceled
}

func TestUnpublishedBatchRollsBack(t *testing.T) {
	w, p, v := projectionFixture(t)
	second := *v.DeepCopy()
	second.Name = "second"
	p.Spec.Volumes = append(p.Spec.Volumes, second)
	c := p.Spec.Containers[0]
	c.VolumeMounts = append(c.VolumeMounts, v1.VolumeMount{Name: second.Name, MountPath: "/second"})
	b := &fileBatch{testProvider: testProvider{local: true}}
	backend, err := contract.Local(b, b, b)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	w.backend = backend
	failure := w.start(t.Context(), &sandboxRef{}, p, c, 0)
	if failure == nil || failure.reason != "CreateContainerError" || len(b.prepared) != 2 || len(b.discarded) != 2 {
		t.Fatal("batch ownership", failure, b.prepared, b.discarded)
	}
	for _, m := range b.cfg.Mounts {
		if !m.Readonly {
			t.Fatal("writable projection")
		}
	}
}
