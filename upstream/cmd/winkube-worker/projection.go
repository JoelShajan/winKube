package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/projection"
	v1 "k8s.io/api/core/v1"
	resourcehelper "k8s.io/component-helpers/resource"
	"k8s.io/kubernetes/pkg/fieldpath"
	kubecontainer "k8s.io/kubernetes/pkg/kubelet/container"
	"k8s.io/utils/ptr"
)

// Admission adds this projection unless automount is disabled. The worker
// does not issue tokens. Never skip a user data projection by name alone.
func apiAccess(v v1.Volume) bool {
	if v.Projected == nil || !strings.HasPrefix(v.Name, "kube-api-access-") {
		return false
	}
	// Match the standard layout from plugin/pkg/admission/serviceaccount.
	list := v.Projected.Sources
	if len(list) != 3 {
		return false
	}
	token, ca, ns := list[0].ServiceAccountToken, list[1].ConfigMap, list[2].DownwardAPI
	return token != nil && token.Path == "token" && token.Audience == "" &&
		ca != nil && ca.Name == "kube-root-ca.crt" && len(ca.Items) == 1 && ca.Items[0].Key == "ca.crt" && ca.Items[0].Path == "ca.crt" &&
		ns != nil && len(ns.Items) == 1 && ns.Items[0].Path == "namespace" && ns.Items[0].FieldRef != nil && ns.Items[0].FieldRef.FieldPath == "metadata.namespace"
}

func fileVolume(v v1.Volume) bool {
	return v.ConfigMap != nil || v.Secret != nil || v.DownwardAPI != nil || (v.Projected != nil && !apiAccess(v))
}

// Normalize standalone sources to the same ordered projection. Later sources
// replace an earlier file at the same path, as in the upstream projected plugin.
func sources(v v1.Volume) ([]v1.VolumeProjection, int32, *int64) {
	if s := v.ConfigMap; s != nil {
		return []v1.VolumeProjection{{ConfigMap: &v1.ConfigMapProjection{LocalObjectReference: s.LocalObjectReference, Items: s.Items, Optional: s.Optional}}}, ptr.Deref(s.DefaultMode, v1.ConfigMapVolumeSourceDefaultMode), s.DefaultUser
	}
	if s := v.Secret; s != nil {
		return []v1.VolumeProjection{{Secret: &v1.SecretProjection{LocalObjectReference: v1.LocalObjectReference{Name: s.SecretName}, Items: s.Items, Optional: s.Optional}}}, ptr.Deref(s.DefaultMode, v1.SecretVolumeSourceDefaultMode), s.DefaultUser
	}
	if s := v.DownwardAPI; s != nil {
		return []v1.VolumeProjection{{DownwardAPI: &v1.DownwardAPIProjection{Items: s.Items}}}, ptr.Deref(s.DefaultMode, v1.DownwardAPIVolumeSourceDefaultMode), s.DefaultUser
	}
	return v.Projected.Sources, ptr.Deref(v.Projected.DefaultMode, v1.ProjectedVolumeSourceDefaultMode), v.Projected.DefaultUser
}

func (w *worker) projectFiles(ctx context.Context, p *v1.Pod, v v1.Volume) ([]contract.File, error) {
	list, mode, owner := sources(v)
	files := map[string]contract.File{}
	put := func(name string, data []byte, perm *int32, user *int64) error {
		if user == nil {
			user = owner
		}
		if !contract.ValidLinuxID(user) {
			return errors.New("invalid volume file owner")
		}
		files[name] = contract.File{Path: name, Data: data, Mode: int64(ptr.Deref(perm, mode)), User: user}
		return nil
	}
	for _, source := range list {
		var name string
		var optional bool
		var items []v1.KeyToPath
		switch {
		case source.DownwardAPI != nil:
			for _, item := range source.DownwardAPI.Items {
				var value string
				var err error
				switch {
				case item.FieldRef != nil:
					value, err = fieldpath.ExtractFieldPathAsString(p, item.FieldRef.FieldPath)
				case item.ResourceFieldRef != nil:
					value, err = w.resourceValue(p, item.ResourceFieldRef.ContainerName, item.ResourceFieldRef)
				default:
					return nil, errors.New("missing downward API field")
				}
				if err != nil {
					return nil, errors.New("cannot project downward API field")
				}
				if err := put(item.Path, []byte(value), item.Mode, item.User); err != nil {
					return nil, err
				}
			}
			continue
		case source.Secret != nil:
			name, optional, items = source.Secret.Name, enabled(source.Secret.Optional), source.Secret.Items
		case source.ConfigMap != nil:
			name, optional, items = source.ConfigMap.Name, enabled(source.ConfigMap.Optional), source.ConfigMap.Items
		default:
			return nil, errors.New("unsupported projection source")
		}
		data, err := w.values(ctx, p.Namespace, name, source.Secret != nil, optional)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			for key, value := range data {
				if err := put(key, value, nil, nil); err != nil {
					return nil, err
				}
			}
			continue
		}
		for _, item := range items {
			value, ok := data[item.Key]
			if !ok {
				if optional {
					continue
				}
				return nil, fmt.Errorf("missing key %s in %s", item.Key, name)
			}
			if err := put(item.Path, value, item.Mode, item.User); err != nil {
				return nil, err
			}
		}
	}
	result := make([]contract.File, 0, len(files))
	for _, f := range files {
		result = append(result, f)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result, projection.Validate(result)
}

func groupFor(p *v1.Pod) *int64 {
	if p.Spec.SecurityContext == nil {
		return nil
	}
	return p.Spec.SecurityContext.FSGroup
}

// Kubernetes sizes a memory-backed emptyDir from the node, Pod and volume
// limits. A zero quantity is not an additional ceiling.
func (w *worker) memoryVolumeBytes(p *v1.Pod, dir *v1.EmptyDirVolumeSource) (int64, error) {
	pool := w.allocatable.Load()
	if pool == nil {
		return 0, errors.New("missing node memory capacity")
	}
	size := pool.Memory().Value()
	limits := resourcehelper.PodLimits(p, resourcehelper.PodResourcesOptions{})
	if n := limits.Memory().Value(); n > 0 {
		size = min(size, n)
	}
	if dir.SizeLimit != nil && dir.SizeLimit.Sign() > 0 {
		size = min(size, dir.SizeLimit.Value())
	}
	if size <= 0 {
		return 0, errors.New("no memory for emptyDir")
	}
	return size, nil
}

func resolveSubPaths(c v1.Container, env map[string]string) (map[string]map[string]string, error) {
	result := map[string]map[string]string{}
	for _, m := range c.VolumeMounts {
		name := m.SubPath
		if m.SubPathExpr != "" {
			vars := make([]kubecontainer.EnvVar, 0, len(env))
			for k, v := range env {
				vars = append(vars, kubecontainer.EnvVar{Name: k, Value: v})
			}
			expanded, err := kubecontainer.ExpandContainerVolumeMounts(m, vars)
			if err != nil {
				return nil, errors.New("missing subPathExpr variable")
			}
			name = expanded
		} else if name == "" {
			continue
		}
		if !projection.ValidPath(name) {
			return nil, errors.New("invalid volume subpath")
		}
		if result[m.Name] == nil {
			result[m.Name] = map[string]string{}
		}
		result[m.Name][m.MountPath] = name
	}
	return result, nil
}
