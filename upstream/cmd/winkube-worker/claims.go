package main

import (
	"errors"

	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

var errClaimInUse = errors.New("ReadWriteOnce claim in use on another node")

type reservation struct {
	node string
	keys map[string]bool
}

// Only the group reconciliation loop mutates reservations. The provider
// still checks the PVC UID and PV binding before exposing a mount.
type claimTable map[string]reservation

// Reserve all claims together. ReadWriteOnce permits multiple Pods on one
// node, but a second node must wait for the first node to release its claim.
func (table claimTable) reserve(p *v1.Pod) bool {
	uid := string(p.UID)
	if existing, ok := table[uid]; ok {
		return existing.node == p.Spec.NodeName
	}
	var keys map[string]bool
	for _, vol := range p.Spec.Volumes {
		if pvc := vol.PersistentVolumeClaim; pvc != nil {
			if keys == nil {
				keys = map[string]bool{}
			}
			keys[p.Namespace+"/"+pvc.ClaimName] = true
		}
	}
	if len(keys) == 0 {
		return true
	}
	for _, other := range table {
		if other.node == p.Spec.NodeName {
			continue
		}
		for key := range keys {
			if other.keys[key] {
				return false
			}
		}
	}
	table[uid] = reservation{node: p.Spec.NodeName, keys: keys}
	return true
}

func running(instances members) bool {
	for _, i := range instances {
		if i.State == cri.ContainerState_CONTAINER_RUNNING {
			return true
		}
	}
	return false
}
