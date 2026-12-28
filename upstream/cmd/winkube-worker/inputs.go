package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/kubernetes/third_party/forked/golang/expansion"
)

func (w *worker) values(ctx context.Context, ns, name string, secret, optional bool) (map[string][]byte, error) {
	if secret {
		obj, err := w.client.Secrets(ns).Get(ctx, name, meta.GetOptions{})
		if err != nil {
			if optional && apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("cannot read Secret %s", name)
		}
		return obj.Data, nil
	}
	obj, err := w.client.ConfigMaps(ns).Get(ctx, name, meta.GetOptions{})
	if err != nil {
		if optional && apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read ConfigMap %s", name)
	}
	values := map[string][]byte{}
	for k, v := range obj.Data {
		values[k] = []byte(v)
	}
	for k, v := range obj.BinaryData {
		values[k] = v
	}
	return values, nil
}

func (w *worker) environment(ctx context.Context, p *v1.Pod, c v1.Container) (map[string]string, error) {
	env := map[string]string{}
	for _, ref := range c.EnvFrom {
		var name string
		var opt *bool
		if a := ref.ConfigMapRef; a != nil {
			name, opt = a.Name, a.Optional
		} else if a := ref.SecretRef; a != nil {
			name, opt = a.Name, a.Optional
		} else {
			return nil, errors.New("invalid envFrom")
		}
		data, err := w.values(ctx, p.Namespace, name, ref.SecretRef != nil, enabled(opt))
		if err != nil {
			return nil, err
		}
		for k, v := range data {
			env[ref.Prefix+k] = string(v)
		}
	}
	for _, v := range c.Env {
		ref := v.ValueFrom
		if ref == nil {
			env[v.Name] = expansion.Expand(v.Value, expansion.MappingFuncFor(env))
			continue
		}
		if ref.FieldRef != nil {
			val, ok := map[string]string{"metadata.name": p.Name, "metadata.namespace": p.Namespace, "metadata.uid": string(p.UID), "spec.nodeName": p.Spec.NodeName, "spec.serviceAccountName": p.Spec.ServiceAccountName}[ref.FieldRef.FieldPath]
			if !ok {
				return nil, errors.New("unsupported fieldRef")
			}
			env[v.Name] = val
			continue
		}
		var name, key string
		var opt *bool
		if a := ref.ConfigMapKeyRef; a != nil {
			name, key, opt = a.Name, a.Key, a.Optional
		} else if a := ref.SecretKeyRef; a != nil {
			name, key, opt = a.Name, a.Key, a.Optional
		} else {
			return nil, errors.New("unsupported environment source")
		}
		data, err := w.values(ctx, p.Namespace, name, ref.SecretKeyRef != nil, enabled(opt))
		if err != nil {
			return nil, err
		}
		value, ok := data[key]
		if !ok {
			if enabled(opt) {
				continue
			}
			return nil, fmt.Errorf("missing key %s in %s", key, name)
		}
		env[v.Name] = string(value)
	}
	return env, nil
}

func (w *worker) volumes(ctx context.Context, p *v1.Pod, c v1.Container) (map[string]contract.Volume, error) {
	result := map[string]contract.Volume{}
	mounted := map[string]bool{}
	for _, m := range c.VolumeMounts {
		mounted[m.Name] = true
	}
	for _, v := range p.Spec.Volumes {
		if !mounted[v.Name] || v.Projected != nil {
			continue
		}
		spec := contract.Volume{Name: v.Name}
		if pvc := v.PersistentVolumeClaim; pvc != nil {
			uid, err := w.claim(ctx, p.Namespace, pvc.ClaimName)
			if err != nil {
				return nil, err
			}
			spec.ClaimUID = uid
			spec.ReadOnly = pvc.ReadOnly
		} else if v.EmptyDir == nil {
			spec.ReadOnly = true
			var name string
			var opt *bool
			var mode *int32
			if a := v.ConfigMap; a != nil {
				name, opt, mode = a.Name, a.Optional, a.DefaultMode
			} else if a := v.Secret; a != nil {
				name, opt, mode = a.SecretName, a.Optional, a.DefaultMode
			} else {
				return nil, errors.New("unsupported volume")
			}
			data, err := w.values(ctx, p.Namespace, name, v.Secret != nil, enabled(opt))
			if err != nil {
				return nil, err
			}
			perm := int64(0644)
			if mode != nil {
				perm = int64(*mode)
			}
			for k, b := range data {
				spec.Files = append(spec.Files, contract.File{Path: k, Mode: perm, Data: b})
			}
		}
		result[v.Name] = spec
	}
	return result, nil
}

// Resolve the image registry before selecting credentials. A Pod can name
// multiple Secrets, each scoped to a different registry or repository.
func (w *worker) auth(ctx context.Context, p *v1.Pod, image string) (*cri.AuthConfig, error) {
	repo, _, registry, err := contract.Image(image)
	if err != nil {
		return nil, err
	}
	for _, ref := range p.Spec.ImagePullSecrets {
		data, err := w.values(ctx, p.Namespace, ref.Name, true, false)
		if err != nil {
			return nil, err
		}
		var cfg struct {
			Auths map[string]struct{ Username, Password, Auth, IdentityToken string }
		}
		if json.Unmarshal(data[".dockerconfigjson"], &cfg) != nil {
			return nil, errors.New("invalid dockerconfigjson pull secret")
		}
		best, chosen := "", ""
		for server := range cfg.Auths {
			key := strings.TrimRight(strings.TrimPrefix(strings.TrimPrefix(server, "https://"), "http://"), "/")
			if key == "index.docker.io/v1" || key == "index.docker.io" {
				key = "docker.io"
			}
			if key != repo && !strings.HasPrefix(repo, key+"/") {
				continue
			}
			if len(key) > len(best) || (key == best && server < chosen) {
				best, chosen = key, server
			}
		}
		if chosen != "" {
			a := cfg.Auths[chosen]
			if a.Auth != "" {
				b, err := base64.StdEncoding.DecodeString(a.Auth)
				if err != nil {
					return nil, errors.New("malformed registry auth")
				}
				var ok bool
				a.Username, a.Password, ok = strings.Cut(string(b), ":")
				if !ok {
					return nil, errors.New("malformed registry auth")
				}
			}
			return &cri.AuthConfig{ServerAddress: registry, Username: a.Username, Password: a.Password, IdentityToken: a.IdentityToken}, nil
		}
	}
	return nil, nil
}
