package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	storageclient "k8s.io/client-go/kubernetes/typed/storage/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
)

const (
	provisionPending = "local.winkube.io/provision-pending"
	storageFinalizer = "local.winkube.io/storage-protection"
	className        = "winkube-local"
	driverName       = "local.winkube.io"
	provisionedBy    = "pv.kubernetes.io/provisioned-by"
)

// Only this client can create persistent volumes. Pod reads use the node
// credential so the Node authorizer can check the assignment.
type provisioner struct {
	nodes   int
	api     core.CoreV1Interface
	classes storageclient.StorageClassInterface
	backend contract.PersistentStorage
}

func newProvisioner(node *rest.Config, backend contract.PersistentStorage, count int) (*provisioner, error) {
	cfg := rest.CopyConfig(node)
	cfg.CertFile = "pki/provisioner/client.crt"
	cfg.KeyFile = "pki/provisioner/client.key"
	api, err := core.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	sc, err := storageclient.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &provisioner{count, api, sc.StorageClasses(), backend}, nil
}

func (p *provisioner) run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		pass, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := p.reconcile(pass)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("local storage: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func supportedClaim(c *v1.PersistentVolumeClaim) bool {
	s := &c.Spec
	return c.UID != "" && ptr.Deref(s.StorageClassName, "") == className &&
		len(s.AccessModes) == 1 && s.AccessModes[0] == v1.ReadWriteOnce &&
		ptr.Deref(s.VolumeMode, v1.PersistentVolumeFilesystem) == v1.PersistentVolumeFilesystem &&
		s.Selector == nil && s.DataSource == nil && s.DataSourceRef == nil && s.VolumeAttributesClassName == nil &&
		s.Resources.Requests.Storage().Sign() > 0
}

func localPV(c *v1.PersistentVolumeClaim, policy v1.PersistentVolumeReclaimPolicy) *v1.PersistentVolume {
	uid := string(c.UID)
	return &v1.PersistentVolume{
		ObjectMeta: meta.ObjectMeta{Name: "pvc-" + uid, Finalizers: []string{storageFinalizer}, Annotations: map[string]string{provisionedBy: driverName}},
		Spec: v1.PersistentVolumeSpec{
			Capacity:    v1.ResourceList{v1.ResourceStorage: *c.Spec.Resources.Requests.Storage()},
			AccessModes: []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce}, VolumeMode: ptr.To(v1.PersistentVolumeFilesystem),
			PersistentVolumeReclaimPolicy: policy, StorageClassName: className,
			ClaimRef:               &v1.ObjectReference{Kind: "PersistentVolumeClaim", APIVersion: "v1", Name: c.Name, Namespace: c.Namespace, UID: c.UID},
			PersistentVolumeSource: v1.PersistentVolumeSource{CSI: &v1.CSIPersistentVolumeSource{Driver: driverName, VolumeHandle: uid}},
		},
	}
}

func managedPV(v *v1.PersistentVolume) bool {
	s := &v.Spec
	ref := s.ClaimRef
	return ref != nil && ref.UID != "" && ref.Kind == "PersistentVolumeClaim" && ref.Namespace != "" && ref.Name != "" &&
		v.Annotations[provisionedBy] == driverName && v.Name == "pvc-"+string(ref.UID) &&
		s.StorageClassName == className && s.CSI != nil && s.CSI.Driver == driverName && s.CSI.VolumeHandle == string(ref.UID) &&
		!s.CSI.ReadOnly && len(s.MountOptions) == 0 && ptr.Deref(s.VolumeMode, v1.PersistentVolumeFilesystem) == v1.PersistentVolumeFilesystem &&
		len(s.AccessModes) == 1 && s.AccessModes[0] == v1.ReadWriteOnce
}

// Verify both sides of the binding. A new claim can reuse an old name but
// must never inherit the previous claim’s backing volume by name alone.
func (w *worker) claim(ctx context.Context, ns, name string) (string, error) {
	c, err := w.client.PersistentVolumeClaims(ns).Get(ctx, name, meta.GetOptions{})
	if err != nil || !supportedClaim(c) || c.DeletionTimestamp != nil || c.Status.Phase != v1.ClaimBound || c.Spec.VolumeName != "pvc-"+string(c.UID) {
		return "", fmt.Errorf("claim %s is not bound to supported local storage", name)
	}
	v, err := w.client.PersistentVolumes().Get(ctx, c.Spec.VolumeName, meta.GetOptions{})
	if err != nil || !managedPV(v) || v.Annotations[provisionPending] != "" || v.DeletionTimestamp != nil || v.Status.Phase != v1.VolumeBound ||
		v.Spec.ClaimRef.UID != c.UID || v.Spec.ClaimRef.Namespace != ns || v.Spec.ClaimRef.Name != name {
		return "", fmt.Errorf("invalid volume binding for claim %s", name)
	}
	return string(c.UID), nil
}

func (p *provisioner) reconcile(ctx context.Context) error {
	class, err := p.classes.Get(ctx, className, meta.GetOptions{})
	if err != nil {
		return err
	}
	if class.Provisioner != driverName || class.DeletionTimestamp != nil || len(class.Parameters) != 0 || len(class.MountOptions) != 0 ||
		len(class.AllowedTopologies) != 0 || ptr.Deref(class.AllowVolumeExpansion, false) ||
		ptr.Deref(class.VolumeBindingMode, storage.VolumeBindingImmediate) != storage.VolumeBindingImmediate {
		return errors.New("unsupported local storage class")
	}
	policy := ptr.Deref(class.ReclaimPolicy, v1.PersistentVolumeReclaimDelete)
	if policy != v1.PersistentVolumeReclaimDelete && policy != v1.PersistentVolumeReclaimRetain {
		return errors.New("unsupported reclaim policy")
	}
	claims, err := p.api.PersistentVolumeClaims("").List(ctx, meta.ListOptions{})
	if err != nil {
		return err
	}
	volumes := p.api.PersistentVolumes()
	list, err := volumes.List(ctx, meta.ListOptions{})
	if err != nil {
		return err
	}
	present, existing := map[string]bool{}, map[string]*v1.PersistentVolume{}
	for _, c := range claims.Items {
		present[string(c.UID)] = true
	}
	var failures []error
	for _, v := range list.Items {
		existing[v.Name] = &v
		if !managedPV(&v) || !slices.Contains(v.Finalizers, storageFinalizer) || present[string(v.Spec.ClaimRef.UID)] {
			continue
		}
		if err := p.release(ctx, &v); err != nil && !apierrors.IsNotFound(err) {
			failures = append(failures, err)
		}
	}
	for _, c := range claims.Items {
		if c.DeletionTimestamp != nil || !supportedClaim(&c) {
			continue
		}
		name := "pvc-" + string(c.UID)
		if found := existing[name]; found != nil {
			if !managedPV(found) || found.Spec.ClaimRef.Namespace != c.Namespace || found.Spec.ClaimRef.Name != c.Name || found.Spec.ClaimRef.UID != c.UID {
				failures = append(failures, fmt.Errorf("conflicting volume identity %s", name))
				continue
			}
			if found.Annotations[provisionPending] == "true" && found.DeletionTimestamp == nil &&
				(c.Spec.VolumeName == "" || c.Spec.VolumeName == name) &&
				(c.Status.Phase == v1.ClaimPending || c.Status.Phase == v1.ClaimBound) {
				if err := p.prepareDisk(ctx, found); err != nil {
					failures = append(failures, err)
				}
			}
			continue
		}
		if c.Spec.VolumeName != "" || c.Status.Phase != v1.ClaimPending {
			continue
		}
		v := localPV(&c, policy)
		// All logical nodes on this PC share the engine's local storage.
		// Never reschedule an owned disk onto a separately enrolled machine.
		if p.nodes > 0 {
			affinity := &v1.NodeSelector{}
			for i := 0; i < p.nodes; i++ {
				affinity.NodeSelectorTerms = append(affinity.NodeSelectorTerms, v1.NodeSelectorTerm{MatchFields: []v1.NodeSelectorRequirement{{Key: "metadata.name", Operator: v1.NodeSelectorOpIn, Values: []string{nodeID(i).name()}}}})
			}
			v.Spec.NodeAffinity = &v1.VolumeNodeAffinity{Required: affinity}
		}
		// Commit the claim identity and finalizer before the first backend
		// write. On timeout or AlreadyExists wait for the next complete list.
		v.Annotations[provisionPending] = "true"
		created, err := volumes.Create(ctx, v, meta.CreateOptions{})
		if err != nil {
			failures = append(failures, fmt.Errorf("reserve volume %s: %w", name, err))
			continue
		}
		if created.Name != name || created.Spec.ClaimRef == nil || created.Spec.ClaimRef.Name != c.Name || created.Spec.ClaimRef.Namespace != c.Namespace {
			failures = append(failures, errors.New("unexpected provisioned volume identity"))
			continue
		}
		if err = p.prepareDisk(ctx, created); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Claim resolution refuses the volume until this conditional patch is
// visible. Replaying Provision for the same UID is safe after interruption.
func (p *provisioner) prepareDisk(ctx context.Context, v *v1.PersistentVolume) error {
	if !managedPV(v) || v.UID == "" || v.ResourceVersion == "" || v.DeletionTimestamp != nil ||
		!slices.Contains(v.Finalizers, storageFinalizer) || v.Annotations[provisionPending] != "true" {
		return errors.New("invalid volume reservation")
	}
	if err := p.backend.Provision(ctx, string(v.Spec.ClaimRef.UID)); err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": v.UID, "resourceVersion": v.ResourceVersion, "annotations": map[string]any{provisionPending: nil}}})
	if err != nil {
		return err
	}
	_, err = p.api.PersistentVolumes().Patch(ctx, v.Name, types.MergePatchType, patch, meta.PatchOptions{})
	return err
}

// First commit the delete decision in Kubernetes. The finalizer keeps the
// binding durable if the worker stops or the provider still has a mount.
func (p *provisioner) release(ctx context.Context, v *v1.PersistentVolume) error {
	volumes := p.api.PersistentVolumes()
	remove := v.Spec.PersistentVolumeReclaimPolicy == v1.PersistentVolumeReclaimDelete
	if v.DeletionTimestamp == nil {
		if !remove || v.Status.Phase != v1.VolumeReleased {
			return nil
		}
		return volumes.Delete(ctx, v.Name, meta.DeleteOptions{Preconditions: &meta.Preconditions{UID: &v.UID, ResourceVersion: &v.ResourceVersion}})
	}
	if remove {
		if v.Status.Phase == v1.VolumeBound {
			return nil
		}
		if err := p.backend.Reclaim(ctx, string(v.Spec.ClaimRef.UID)); err != nil {
			return err
		}
	}
	finalizers := slices.DeleteFunc(slices.Clone(v.Finalizers), func(f string) bool { return f == storageFinalizer })
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": v.UID, "resourceVersion": v.ResourceVersion, "finalizers": finalizers}})
	if err != nil {
		return err
	}
	_, err = volumes.Patch(ctx, v.Name, types.MergePatchType, patch, meta.PatchOptions{})
	return err
}
