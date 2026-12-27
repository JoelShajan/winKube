package main

import (
	"context"
	"log"
	"time"

	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type podSlot struct {
	box      sandboxRef
	members  map[string]*slot
	retiring <-chan error
}

type slot struct {
	box      *sandboxRef
	pending  <-chan *failure
	cancel   context.CancelFunc
	retry    time.Time
	failures int
	failure  *failure
	health   health
	last     *v1.ContainerStateTerminated
}

func (s *slot) backoff(reason, message string) {
	s.failure = &failure{reason, message}
	s.retry = time.Now().Add(time.Duration(min(300, 2<<min(s.failures, 8))) * time.Second)
	s.failures++
}

func (s *podSlot) cancelStarts() bool {
	pending := false
	for _, member := range s.members {
		if member.pending == nil {
			continue
		}
		pending = true
		member.cancel()
		select {
		case <-member.pending:
			member.pending = nil
		default:
		}
	}
	return pending
}

func (w *worker) reconcile(ctx context.Context) error {
	list, err := w.client.Pods("").List(ctx, meta.ListOptions{FieldSelector: "spec.nodeName=" + nodeName})
	if err != nil {
		return err
	}
	live, boxes, err := w.inventory(ctx)
	if err != nil {
		return err
	}
	pods := map[string]*v1.Pod{}
	for i := range list.Items {
		p := &list.Items[i]
		if p.Spec.NodeName == nodeName {
			pods[string(p.UID)] = p
		}
	}
	for uid, s := range w.slots {
		if pods[uid] != nil && pods[uid].DeletionTimestamp == nil {
			continue
		}
		if s.retiring != nil {
			select {
			case err := <-s.retiring:
				if err != nil {
					log.Printf("remove %s: %v", uid, err)
				}
				delete(w.slots, uid)
			default:
			}
			delete(boxes, uid)
			delete(pods, uid)
			continue
		}
		if s.cancelStarts() {
			// Refresh the provider inventory once the cancelled start ends.
			delete(boxes, uid)
			delete(pods, uid)
			continue
		}
		delete(w.slots, uid)
	}
	for uid, box := range boxes {
		if pods[uid] == nil {
			if err := w.release(ctx, live[uid], box, 0); err != nil {
				return err
			}
		}
	}
	routes := map[string]route{}
	for uid, p := range pods {
		i := live[uid]
		if p.DeletionTimestamp != nil {
			// Stop asynchronously. A slow SIGTERM handler must not block
			// another Pod's status, probes or image pull.
			done := make(chan error, 1)
			w.slots[uid] = &podSlot{retiring: done}
			box := boxes[uid]
			go func() { done <- w.retire(p, i, box) }()
			continue
		}
		if w.slots[uid] == nil {
			w.slots[uid] = &podSlot{members: map[string]*slot{}}
			if len(i) > 0 {
				w.slots[uid].box.id = boxes[uid]
			}
		}
		s := w.slots[uid]
		if err := validate(p, w.backend.Capabilities()); err != nil {
			delete(live, uid)
			if !s.cancelStarts() && boxes[uid] != "" {
				if err := w.release(ctx, i, boxes[uid], 0); err != nil {
					return err
				}
				delete(w.slots, uid)
			}
			if err := w.syncPod(ctx, p, s, nil, err); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			continue
		}
		key := p.Namespace + "/" + p.Name + "/"
		for _, group := range [][]v1.Container{p.Spec.InitContainers, p.Spec.Containers} {
			for _, c := range group {
				if item := i[c.Name]; item != nil {
					r := route{container: c.Name, id: item.Id, uid: uid}
					routes[key+c.Name] = r
					if item.State == cri.ContainerState_CONTAINER_RUNNING {
						routes[key] = r
					}
				}
			}
		}
		if p.Status.Phase == v1.PodSucceeded || p.Status.Phase == v1.PodFailed {
			continue
		}
		if err := w.syncPod(ctx, p, s, i, nil); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	w.mu.Lock()
	w.routes = routes
	w.mu.Unlock()
	owned := map[string]string{}
	for uid, items := range live {
		if p := pods[uid]; p != nil && p.DeletionTimestamp == nil {
			for _, i := range items {
				if i.State == cri.ContainerState_CONTAINER_RUNNING {
					owned[uid] = i.Annotations[network.PodAddress]
					break
				}
			}
		}
	}
	return w.syncNetwork(ctx, owned, pods)
}

func (w *worker) retire(p *v1.Pod, i members, box string) error {
	grace := max(int64(0), int64(time.Until(p.DeletionTimestamp.Time).Seconds()+0.99))
	ctx, cancel := context.WithTimeout(w.lifetime, time.Duration(grace)*time.Second+20*time.Second)
	defer cancel()
	if err := w.release(ctx, i, box, grace); err != nil {
		return err
	}
	zero := int64(0)
	err := w.client.Pods(p.Namespace).Delete(ctx, p.Name, meta.DeleteOptions{GracePeriodSeconds: &zero, Preconditions: &meta.Preconditions{UID: &p.UID}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func restart(policy v1.RestartPolicy, code int32) bool {
	return policy == v1.RestartPolicyAlways || (policy == v1.RestartPolicyOnFailure && code != 0)
}
