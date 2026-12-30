package main

import (
	"context"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/component-helpers/apimachinery/lease"
	"k8s.io/kubernetes/pkg/kubelet/util"
	"k8s.io/utils/clock"
)

// Use the same controller and owner-reference helper as kubelet. The
// upstream node lifecycle controller observes the Lease independently of
// capacity updates. Separate credentials keep renewals scoped to this node.
func (w *worker) connectNode(ctx context.Context, config *rest.Config) error {
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}
	w.client = client.CoreV1()
	// Long-lived watches are canceled with the worker, independent of the
	// short request deadline used for ordinary API calls.
	watchConfig := rest.CopyConfig(config)
	watchConfig.Timeout = 0
	watches, err := kubernetes.NewForConfig(watchConfig)
	if err != nil {
		return err
	}
	w.identity = &nodeIdentity{client: client, watches: watches, lifetime: ctx, node: w.name()}
	const duration = 40
	name := w.name()
	w.lease = lease.NewController(
		clock.RealClock{}, client, name, duration, nil, duration*time.Second/4,
		name, v1.NamespaceNodeLease, util.SetNodeOwnerFunc(ctx, client, name),
	)
	return nil
}
