package main

import (
	"context"
	"errors"
	"sync"
	"time"

	auth "k8s.io/api/authentication/v1"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
	"k8s.io/kubernetes/pkg/kubelet/clustertrustbundle"
	"k8s.io/kubernetes/pkg/kubelet/podcertificate"
	"k8s.io/kubernetes/pkg/kubelet/token"
	"k8s.io/utils/clock"
)

type tokenStore interface {
	GetServiceAccountToken(string, string, *auth.TokenRequest) (*auth.TokenRequest, error)
	DeleteServiceAccountToken(types.UID)
}

// The node client is the only API identity used to request credentials.
// Providers never receive a kubeconfig or a signing key.
type nodeIdentity struct {
	client   kubernetes.Interface
	watches  kubernetes.Interface
	lifetime context.Context
	node     string
	tokens   tokenStore
	trust    clustertrustbundle.Manager
	certs    podcertificate.Manager
	pods     certificatePods
}

// The issuing manager processes a separate queue. Only publish immutable
// copies of admitted Pods from this node, indexed by UID rather than name.
type certificatePods struct {
	mu   sync.RWMutex
	pods map[types.UID]*v1.Pod
}

func (c *certificatePods) GetPodByUID(uid types.UID) (*v1.Pod, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.pods[uid]
	return p, ok
}
func (c *certificatePods) GetPods() []*v1.Pod {
	c.mu.RLock()
	defer c.mu.RUnlock()
	pods := make([]*v1.Pod, 0, len(c.pods))
	for _, p := range c.pods {
		pods = append(pods, p)
	}
	return pods
}

func byField(key, value string) informers.SharedInformerOption {
	return informers.WithTweakListOptions(func(o *meta.ListOptions) { o.FieldSelector = fields.OneTermEqualSelector(key, value).String() })
}

// Only reconciliation initializes managers. It does so before starting any
// projection that uses them. The informer selectors mirror kubelet's watches
// and the API server's Node authorizer requirements.
func (n *nodeIdentity) track(p *v1.Pod, recorder record.EventRecorder, maxPods int64) {
	if p.Spec.NodeName != n.node || p.UID == "" || p.DeletionTimestamp != nil || finished(p) {
		return
	}
	needsCertificate := false
	for _, v := range p.Spec.Volumes {
		if v.Projected == nil {
			continue
		}
		for _, s := range v.Projected.Sources {
			switch {
			case s.ServiceAccountToken != nil && n.tokens == nil:
				n.tokens = token.NewManager(n.client)
			case s.ClusterTrustBundle != nil && n.trust == nil:
				// Same cache sizing as pkg/kubelet/kubelet.go for this node.
				n.trust = clustertrustbundle.NewLazyInformerManager(n.lifetime, n.watches, 2*int(maxPods))
			case s.PodCertificate != nil:
				needsCertificate = true
			}
		}
	}
	if !needsCertificate {
		return
	}
	if n.certs == nil {
		requests := informers.NewSharedInformerFactoryWithOptions(n.watches, 0, byField("spec.nodeName", n.node))
		nodes := informers.NewSharedInformerFactoryWithOptions(n.watches, 0, byField("metadata.name", n.node))
		issuer := podcertificate.NewIssuingManager(n.client, &n.pods, recorder, requests.Certificates().V1().PodCertificateRequests(), nodes.Core().V1().Nodes(), types.NodeName(n.node), clock.RealClock{})
		requests.Start(n.lifetime.Done())
		nodes.Start(n.lifetime.Done())
		n.certs = issuer
		go issuer.Run(n.lifetime)
	}
	if _, ok := n.pods.GetPodByUID(p.UID); ok {
		return
	}
	n.pods.mu.Lock()
	if n.pods.pods == nil {
		n.pods.pods = map[types.UID]*v1.Pod{}
	}
	n.pods.pods[p.UID] = p.DeepCopy()
	n.pods.mu.Unlock()
	n.certs.TrackPod(n.lifetime, p)
}

// Call after joining pending starts and refreshes. An in-flight token
// request must not repopulate a retired Pod's cache.
func (n *nodeIdentity) forget(uid types.UID) {
	if n == nil {
		return
	}
	if n.tokens != nil {
		n.tokens.DeleteServiceAccountToken(uid)
	}
	n.pods.mu.Lock()
	old := n.pods.pods[uid]
	delete(n.pods.pods, uid)
	n.pods.mu.Unlock()
	if old != nil {
		n.certs.ForgetPod(n.lifetime, old)
	}
}

func (n *nodeIdentity) tokenFor(ctx context.Context, p *v1.Pod, s *v1.ServiceAccountTokenProjection) ([]byte, error) {
	if n.tokens == nil || p.Spec.ServiceAccountName == "" {
		return nil, errors.New("missing ServiceAccount identity")
	}
	account, err := n.client.CoreV1().ServiceAccounts(p.Namespace).Get(ctx, p.Spec.ServiceAccountName, meta.GetOptions{})
	if err != nil || account.UID == "" || account.DeletionTimestamp != nil {
		return nil, errors.New("ServiceAccount is unavailable")
	}
	req := &auth.TokenRequest{
		ObjectMeta: meta.ObjectMeta{UID: account.UID},
		Spec: auth.TokenRequestSpec{
			ExpirationSeconds: s.ExpirationSeconds,
			BoundObjectRef:    &auth.BoundObjectReference{APIVersion: "v1", Kind: "Pod", Name: p.Name, UID: p.UID},
		},
	}
	if s.Audience != "" {
		req.Spec.Audiences = []string{s.Audience}
	}
	result, err := n.tokens.GetServiceAccountToken(p.Namespace, p.Spec.ServiceAccountName, req)
	if err != nil || result == nil || result.Status.Token == "" || !result.Status.ExpirationTimestamp.After(time.Now()) || ctx.Err() != nil {
		return nil, errors.New("bound ServiceAccount token unavailable")
	}
	return []byte(result.Status.Token), nil
}
