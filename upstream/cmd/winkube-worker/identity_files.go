package main

import (
	"context"
	"errors"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	volumeutil "k8s.io/kubernetes/pkg/volume/util"
)

// A mixed volume containing a token or key requires confidential storage
// for the entire atomic generation, including any other projected sources.
func privateVolume(v v1.Volume) bool {
	if v.Projected != nil {
		for _, s := range v.Projected.Sources {
			if s.ServiceAccountToken != nil || s.PodCertificate != nil {
				return true
			}
		}
	}
	return false
}

func (n *nodeIdentity) identityFiles(ctx context.Context, p *v1.Pod, v v1.Volume, index int) ([]contract.File, error) {
	if n == nil || p.UID == "" || p.Namespace == "" || p.Name == "" || p.Spec.NodeName != n.node || p.DeletionTimestamp != nil || finished(p) {
		return nil, errors.New("projection requires a live Pod assigned to this node")
	}
	list, mode, user := sources(v)
	if user == nil {
		user = volumeutil.FsUserFrom(p)
	}
	source := list[index]
	var out []contract.File
	// Follow the ownership and file modes of pkg/volume/projected. Group
	// read permission, when requested, is applied by the volume provider.
	add := func(name string, data []byte, itemUser *int64) {
		if itemUser == nil {
			itemUser = user
		}
		perm := int64(mode)
		if itemUser != nil || groupFor(p) != nil {
			perm = 0600
		}
		out = append(out, contract.File{Path: name, Data: data, Mode: perm, User: itemUser})
	}
	switch {
	case source.ServiceAccountToken != nil:
		tp := source.ServiceAccountToken
		data, err := n.tokenFor(ctx, p, tp)
		if err != nil {
			return nil, err
		}
		add(tp.Path, data, tp.User)
	case source.ClusterTrustBundle != nil:
		tp := source.ClusterTrustBundle
		if n.trust == nil {
			return nil, errors.New("trust bundle manager unavailable")
		}
		var data []byte
		var err error
		switch {
		case tp.Name != nil:
			data, err = n.trust.GetTrustAnchorsByName(ctx, *tp.Name, enabled(tp.Optional))
		case tp.SignerName != nil && tp.LabelSelector == nil:
			// A nil selector matches nothing. Keep it distinct from the
			// empty selector, which selects all bundles for this signer.
			if !enabled(tp.Optional) {
				return nil, errors.New("cluster trust bundle unavailable")
			}
		case tp.SignerName != nil:
			data, err = n.trust.GetTrustAnchorsBySigner(ctx, *tp.SignerName, tp.LabelSelector, enabled(tp.Optional))
		default:
			return nil, errors.New("missing trust bundle selection")
		}
		if err != nil {
			return nil, errors.New("cluster trust bundle unavailable")
		}
		add(tp.Path, data, tp.User)
	case source.PodCertificate != nil:
		tp := source.PodCertificate
		if n.certs == nil {
			return nil, errors.New("certificate manager unavailable")
		}
		key, chain, err := n.certs.GetPodCertificateCredentialBundle(ctx, p.Namespace, p.Name, string(p.UID), v.Name, index)
		if err != nil || len(key) == 0 || len(chain) == 0 {
			return nil, errors.New("waiting for an issued Pod certificate")
		}
		if tp.CredentialBundlePath != "" {
			combined := make([]byte, 0, len(key)+len(chain))
			combined = append(combined, key...)
			add(tp.CredentialBundlePath, append(combined, chain...), tp.User)
		}
		if tp.KeyPath != "" {
			add(tp.KeyPath, key, tp.User)
		}
		if tp.CertificateChainPath != "" {
			add(tp.CertificateChainPath, chain, tp.User)
		}
	default:
		return nil, errors.New("unsupported projection source")
	}
	return out, nil
}
