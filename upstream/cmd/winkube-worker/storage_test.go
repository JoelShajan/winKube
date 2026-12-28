package main

import (
	"context"
	"errors"
	"testing"

	v1 "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakecore "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	fakestorage "k8s.io/client-go/kubernetes/typed/storage/v1/fake"
	ktest "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func testClaim() *v1.PersistentVolumeClaim {
	c := &v1.PersistentVolumeClaim{ObjectMeta: meta.ObjectMeta{Name: "files", Namespace: "lab", UID: "claim-one"}}
	c.Spec.StorageClassName = ptr.To(className)
	c.Spec.Resources.Requests = v1.ResourceList{v1.ResourceStorage: resource.MustParse("64Mi")}
	c.Spec.AccessModes = []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce}
	return c
}

func TestBindingIdentity(t *testing.T) {
	c := testClaim()
	pv := localPV(c, v1.PersistentVolumeReclaimDelete)
	c.Spec.VolumeName = pv.Name
	pv.Status.Phase = v1.VolumeBound
	c.Status.Phase = v1.ClaimBound
	client := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	client.AddReactor("get", "persistentvolumeclaims", func(a ktest.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() != c.Namespace {
			t.Fatal("wrong claim namespace")
		}
		return true, c, nil
	})
	client.AddReactor("get", "persistentvolumes", func(a ktest.Action) (bool, runtime.Object, error) { return true, pv, nil })
	w := worker{client: client}
	read := func() error { _, err := w.claim(context.Background(), "lab", "files"); return err }
	if err := read(); err != nil {
		t.Fatal(err)
	}
	original := pv.DeepCopy()
	for name, mutate := range map[string]func(){
		"pending":   func() { pv.Annotations[provisionPending] = "true" },
		"namespace": func() { pv.Spec.ClaimRef.Namespace = "other" },
		"claim":     func() { pv.Spec.ClaimRef.UID = "claim-two" },
		"driver":    func() { pv.Spec.CSI.Driver = "foreign.local" },
		"handle":    func() { pv.Spec.CSI.VolumeHandle = "claim-two" },
		"class":     func() { pv.Spec.StorageClassName = "other" },
		"deleting":  func() { pv.DeletionTimestamp = ptr.To(meta.Now()) },
		"mode":      func() { pv.Spec.VolumeMode = ptr.To(v1.PersistentVolumeBlock) },
	} {
		t.Run(name, func(t *testing.T) {
			pv = original.DeepCopy()
			mutate()
			if read() == nil {
				t.Fatal("unsafe volume binding")
			}
		})
	}
	pv = original
	c.DeletionTimestamp = ptr.To(meta.Now())
	if read() == nil {
		t.Fatal("accepted a terminating claim")
	}
}

type fakeDisk struct {
	calls int
	err   error
}

func (*fakeDisk) Provision(context.Context, string) error { return nil }
func (d *fakeDisk) Reclaim(context.Context, string) error { d.calls++; return d.err }

func TestReclaimRequiresCommittedDeletion(t *testing.T) {
	ctx := context.Background()
	disk := &fakeDisk{}
	client := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	p := provisioner{api: client, backend: disk}
	v := localPV(testClaim(), v1.PersistentVolumeReclaimRetain)
	v.Status.Phase = v1.VolumeReleased
	v.UID = "pv-one"
	v.ResourceVersion = "3"
	if err := p.release(ctx, v); err != nil || disk.calls != 0 || len(client.Actions()) != 0 {
		t.Fatal("retained data touched")
	}
	v.Spec.PersistentVolumeReclaimPolicy = v1.PersistentVolumeReclaimDelete
	changed := errors.New("policy changed")
	client.AddReactor("delete", "persistentvolumes", func(a ktest.Action) (bool, runtime.Object, error) {
		pre := a.(ktest.DeleteAction).GetDeleteOptions().Preconditions
		if pre == nil || *pre.UID != v.UID || *pre.ResourceVersion != v.ResourceVersion {
			t.Fatal("unconditional delete")
		}
		return true, nil, changed
	})
	if !errors.Is(p.release(ctx, v), changed) || disk.calls != 0 {
		t.Fatal("deleted backing data before API commit")
	}
	v.DeletionTimestamp = ptr.To(meta.Now())
	disk.err = errors.New("mounted")
	if p.release(ctx, v) == nil || len(client.Actions()) != 1 {
		t.Fatal("removed finalizer on error")
	}
	disk.err = nil
	if err := p.release(ctx, v); err != nil || disk.calls != 2 || client.Actions()[1].GetVerb() != "patch" {
		t.Fatal("failed to retry reclaim", err)
	}
}

type reservationDisk struct {
	provisioned []string
	removed     []string
}

func (d *reservationDisk) Provision(_ context.Context, id string) error {
	d.provisioned = append(d.provisioned, id)
	return nil
}
func (d *reservationDisk) Reclaim(_ context.Context, id string) error {
	d.removed = append(d.removed, id)
	return nil
}

func TestReservationPrecedesBackendAndSurvivesInterruption(t *testing.T) {
	ctx := t.Context()
	claim := testClaim()
	claim.Status.Phase = v1.ClaimPending
	api := &fakecore.FakeCoreV1{Fake: &ktest.Fake{}}
	sc := &fakestorage.FakeStorageV1{Fake: &ktest.Fake{}}
	sc.AddReactor("get", "storageclasses", func(ktest.Action) (bool, runtime.Object, error) {
		return true, &storage.StorageClass{Provisioner: driverName}, nil
	})
	disk := &reservationDisk{}
	p := &provisioner{api: api, classes: sc.StorageClasses(), backend: disk}
	var pv *v1.PersistentVolume
	api.AddReactor("list", "persistentvolumeclaims", func(ktest.Action) (bool, runtime.Object, error) {
		list := &v1.PersistentVolumeClaimList{}
		if claim != nil {
			list.Items = []v1.PersistentVolumeClaim{*claim}
		}
		return true, list, nil
	})
	api.AddReactor("list", "persistentvolumes", func(ktest.Action) (bool, runtime.Object, error) {
		list := &v1.PersistentVolumeList{}
		if pv != nil {
			list.Items = []v1.PersistentVolume{*pv.DeepCopy()}
		}
		return true, list, nil
	})
	var createErr error
	api.AddReactor("create", "persistentvolumes", func(action ktest.Action) (bool, runtime.Object, error) {
		if createErr != nil {
			return true, nil, createErr
		}
		pv = action.(ktest.CreateAction).GetObject().(*v1.PersistentVolume).DeepCopy()
		pv.UID = "pv"
		pv.ResourceVersion = "1"
		return true, pv, nil
	})
	for _, err := range []error{context.DeadlineExceeded, apierrors.NewAlreadyExists(v1.Resource("persistentvolumes"), "pvc-claim-one")} {
		createErr = err
		if p.reconcile(ctx) == nil || len(disk.provisioned) != 0 {
			t.Fatal("backend called before reservation")
		}
	}
	createErr = nil
	api.AddReactor("patch", "persistentvolumes", func(action ktest.Action) (bool, runtime.Object, error) {
		if pv.DeletionTimestamp != nil {
			return true, pv, nil
		}
		if len(disk.provisioned) == 1 {
			return true, nil, context.DeadlineExceeded
		}
		delete(pv.Annotations, provisionPending)
		return true, pv, nil
	})
	if p.reconcile(ctx) == nil || pv.Annotations[provisionPending] != "true" || len(disk.provisioned) != 1 {
		t.Fatal("lost interrupted reservation")
	}
	claim.Status.Phase = v1.ClaimBound
	claim.Spec.VolumeName = pv.Name
	if err := p.reconcile(ctx); err != nil || len(disk.provisioned) != 2 || disk.provisioned[0] != disk.provisioned[1] {
		t.Fatal("retry after binding", err)
	}
	if err := p.reconcile(ctx); err != nil || len(disk.provisioned) != 2 {
		t.Fatal("recreated completed disk", err)
	}
	claim = nil
	pv.Status.Phase = v1.VolumeReleased
	api.AddReactor("delete", "persistentvolumes", func(ktest.Action) (bool, runtime.Object, error) {
		pv.DeletionTimestamp = ptr.To(meta.Now())
		return true, nil, nil
	})
	if err := p.reconcile(ctx); err != nil || len(disk.removed) != 0 {
		t.Fatal("early reclaim", err)
	}
	if err := p.reconcile(ctx); err != nil || len(disk.removed) != 1 || disk.removed[0] != "claim-one" {
		t.Fatal("reclaim", err)
	}
}
