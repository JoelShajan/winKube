package main

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	ktest "k8s.io/client-go/testing"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/utils/ptr"
)

func projectionFixture(t *testing.T) (*worker, *v1.Pod, v1.Volume) {
	t.Helper()
	p := sample()
	p.Labels = map[string]string{"site": "lab"}
	cfg := v1.ConfigMapProjection{LocalObjectReference: v1.LocalObjectReference{Name: "input"}, Items: []v1.KeyToPath{{Key: "key", Path: "nested/value"}, {Key: "bytes", Path: "raw", Mode: ptr.To(int32(0400))}}}
	secret := v1.SecretProjection{LocalObjectReference: v1.LocalObjectReference{Name: "private"}, Items: []v1.KeyToPath{{Key: "item", Path: "nested/value"}}}
	down := v1.DownwardAPIProjection{Items: []v1.DownwardAPIVolumeFile{{Path: "name", FieldRef: &v1.ObjectFieldSelector{FieldPath: "metadata.name"}}, {Path: "site", FieldRef: &v1.ObjectFieldSelector{FieldPath: "metadata.labels['site']"}}}}
	vol := v1.Volume{Name: "data", VolumeSource: v1.VolumeSource{Projected: &v1.ProjectedVolumeSource{DefaultMode: ptr.To(int32(0600)), Sources: []v1.VolumeProjection{{ConfigMap: &cfg}, {Secret: &secret}, {DownwardAPI: &down}}}}}
	p.Spec.Volumes = []v1.Volume{vol}
	p.Spec.Containers[0].VolumeMounts = []v1.VolumeMount{{Name: vol.Name, MountPath: "/data"}}
	client := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	client.AddReactor("get", "configmaps", func(a ktest.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() != p.Namespace {
			t.Fatal("wrong namespace")
		}
		return true, &v1.ConfigMap{Data: map[string]string{"key": "first", "other": "unused"}, BinaryData: map[string][]byte{"bytes": {0, 255}}}, nil
	})
	client.AddReactor("get", "secrets", func(a ktest.Action) (bool, runtime.Object, error) {
		if a.(ktest.GetAction).GetName() != "private" {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, "missing")
		}
		return true, &v1.Secret{Data: map[string][]byte{"item": []byte("second")}}, nil
	})
	return &worker{client: client, lifetime: t.Context()}, p, vol
}

func TestVolumeProjection(t *testing.T) {
	w, p, v := projectionFixture(t)
	fs, err := w.projectFiles(t.Context(), p, v)
	want := []contract.File{{Path: "name", Mode: 0600, Data: []byte(p.Name)}, {Path: "nested/value", Mode: 0600, Data: []byte("second")}, {Path: "raw", Mode: 0400, Data: []byte{0, 255}}, {Path: "site", Mode: 0600, Data: []byte("lab")}}
	if err != nil || !reflect.DeepEqual(fs, want) {
		t.Fatal(fs, err)
	}
	ref := v.Projected.Sources[1].Secret
	ref.Name = "missing"
	if _, err := w.projectFiles(t.Context(), p, v); err == nil {
		t.Fatal("missing required source")
	}
	ref.Optional = ptr.To(true)
	fs, err = w.projectFiles(t.Context(), p, v)
	if err != nil || string(fs[1].Data) != "first" {
		t.Fatal("optional source did not reveal earlier key")
	}
	ref.Name = "private"
	ref.Items[0].Key = "missing"
	ref.Optional = nil
	if _, err := w.projectFiles(t.Context(), p, v); err == nil {
		t.Fatal("missing required key")
	}
	ref.Optional = ptr.To(true)
	client := w.client.(*fakecore.FakeCoreV1)
	client.PrependReactor("get", "secrets", func(ktest.Action) (bool, runtime.Object, error) { return true, nil, errors.New("API unavailable") })
	if _, err := w.projectFiles(t.Context(), p, v); err == nil {
		t.Fatal("transient error treated as deletion")
	}
}

func TestVolumeCapabilityBoundary(t *testing.T) {
	_, p, v := projectionFixture(t)
	f := contract.Features{Files: true}
	if err := validate(p, f); err == nil {
		t.Fatal("snapshot-only provider accepted live volume")
	}
	f.LiveFiles = true
	if err := validate(p, f); err != nil {
		t.Fatal(err)
	}
	v.Projected.Sources = append(v.Projected.Sources, v1.VolumeProjection{ServiceAccountToken: &v1.ServiceAccountTokenProjection{Path: "token"}})
	if err := validate(p, f); err == nil {
		t.Fatal("identity projection silently omitted")
	}
}

func TestEmptyDirMemoryBudget(t *testing.T) {
	w, p, _ := projectionFixture(t)
	pool := quantities(1000, 256<<20, 3)
	w.allocatable.Store(&pool)
	dir := &v1.EmptyDirVolumeSource{Medium: v1.StorageMediumMemory}
	check := func(want int64) {
		t.Helper()
		got, err := w.memoryVolumeBytes(p, dir)
		if err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	check(256 << 20)
	p.Spec.Containers[0].Resources.Limits = v1.ResourceList{v1.ResourceMemory: resource.MustParse("128Mi")}
	check(128 << 20)
	q := resource.MustParse("16Mi")
	dir.SizeLimit = &q
	check(16 << 20)
}

type blockedRefresh struct {
	testProvider
	started chan string
}

func (b *blockedRefresh) RefreshVolume(ctx context.Context, sandbox, instance string, v contract.Volume) error {
	b.started <- sandbox + "/" + instance + "/" + v.Name
	<-ctx.Done()
	return ctx.Err()
}
func TestProjectionCancellationBeforeRetirement(t *testing.T) {
	w, p, _ := projectionFixture(t)
	backend := &blockedRefresh{started: make(chan string, 1)}
	w.backend = &contract.Provider{Extensions: backend}
	i := &cri.Container{Id: "current", PodSandboxId: "box", Metadata: &cri.ContainerMetadata{Name: "app"}}
	var r volumeRefresh
	w.refreshFiles(p, p.Spec.Containers[0], i, &r)
	if got := <-backend.started; got != "box/current/data" {
		t.Fatal(got)
	}
	w.refreshFiles(p, p.Spec.Containers[0], i, &r)
	if !r.drain() {
		if err := <-r.done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
	if len(backend.started) != 0 {
		t.Fatal("overlapping publications")
	}
}
