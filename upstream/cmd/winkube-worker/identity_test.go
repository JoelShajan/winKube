package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	auth "k8s.io/api/authentication/v1"
	v1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/kubernetes/pkg/kubelet/podcertificate"
	"k8s.io/utils/ptr"
)

type recordedTokens struct {
	namespace, account string
	request            *auth.TokenRequest
	status             auth.TokenRequestStatus
	err                error
	forgot             types.UID
}

func (s *recordedTokens) GetServiceAccountToken(namespace, name string, req *auth.TokenRequest) (*auth.TokenRequest, error) {
	s.namespace, s.account, s.request = namespace, name, req.DeepCopy()
	return &auth.TokenRequest{Status: s.status}, s.err
}

func (s *recordedTokens) DeleteServiceAccountToken(uid types.UID) { s.forgot = uid }

func identityVolume(sources ...v1.VolumeProjection) v1.Volume {
	return v1.Volume{Name: "identity", VolumeSource: v1.VolumeSource{Projected: &v1.ProjectedVolumeSource{Sources: sources}}}
}

func TestBoundProjection(t *testing.T) {
	p := sample()
	p.Spec.ServiceAccountName = "reader"
	p.Spec.SecurityContext = &v1.PodSecurityContext{RunAsUser: ptr.To(int64(1001))}
	tp := &v1.ServiceAccountTokenProjection{Path: "token", Audience: "example.invalid", ExpirationSeconds: ptr.To(int64(600))}
	v := identityVolume(v1.VolumeProjection{ServiceAccountToken: tp})
	sa := &v1.ServiceAccount{ObjectMeta: meta.ObjectMeta{Namespace: p.Namespace, Name: "reader", UID: "original"}}
	tokens := &recordedTokens{status: auth.TokenRequestStatus{Token: "fixture", ExpirationTimestamp: meta.NewTime(time.Now().Add(time.Hour))}}
	n := &nodeIdentity{node: p.Spec.NodeName, client: fake.NewSimpleClientset(sa), tokens: tokens}
	w := &worker{identity: n}
	files, err := w.projectFiles(t.Context(), p, v)
	if err != nil || len(files) != 1 || files[0].Mode != 0600 || ptr.Deref(files[0].User, -1) != 1001 || files[0].Path != "token" || string(files[0].Data) != "fixture" {
		t.Fatal("incorrect token projection", err)
	}
	expected := auth.TokenRequestSpec{Audiences: []string{tp.Audience}, ExpirationSeconds: tp.ExpirationSeconds, BoundObjectRef: &auth.BoundObjectReference{APIVersion: "v1", Kind: "Pod", Name: p.Name, UID: p.UID}}
	if tokens.account != sa.Name || tokens.namespace != sa.Namespace || tokens.request.UID != sa.UID || !reflect.DeepEqual(tokens.request.Spec, expected) {
		t.Fatal("incorrect ServiceAccount or Pod binding")
	}
	n.forget(p.UID)
	if tokens.forgot != p.UID {
		t.Fatal("cache entry was not retired")
	}
	sa.UID = "replacement"
	n.client = fake.NewSimpleClientset(sa)
	tp.Audience = ""
	if _, err = w.projectFiles(t.Context(), p, v); err != nil || tokens.request.UID != sa.UID || tokens.request.Spec.Audiences != nil {
		t.Fatal("stale account or audience")
	}
	tokens.err = errors.New("private-response")
	if files, err = w.projectFiles(t.Context(), p, v); err == nil || strings.Contains(err.Error(), "private-response") || files != nil {
		t.Fatal("API error not contained")
	}
	tokens.err = nil
	tokens.status.ExpirationTimestamp = meta.NewTime(time.Now().Add(-time.Minute))
	if _, err = w.projectFiles(t.Context(), p, v); err == nil {
		t.Fatal("expired token published")
	}
	tokens.request = nil
	n.client = fake.NewSimpleClientset()
	if _, err = w.projectFiles(t.Context(), p, v); err == nil || tokens.request != nil {
		t.Fatal("request for missing account")
	}
}

type trustFixture struct{}

func (trustFixture) GetTrustAnchorsByName(_ context.Context, name string, optional bool) ([]byte, error) {
	if name == "missing" && optional {
		return nil, nil
	}
	return nil, errors.New("missing")
}
func (trustFixture) GetTrustAnchorsBySigner(_ context.Context, signer string, selector *meta.LabelSelector, optional bool) ([]byte, error) {
	if signer != "test.invalid/ca" || selector == nil || !optional {
		return nil, errors.New("invalid query")
	}
	return []byte("trust"), nil
}

func TestTrustSelection(t *testing.T) {
	p := sample()
	w := &worker{identity: &nodeIdentity{node: p.Spec.NodeName, trust: trustFixture{}}}
	q := &v1.ClusterTrustBundleProjection{Path: "ca.pem", SignerName: ptr.To("test.invalid/ca"), LabelSelector: &meta.LabelSelector{}, Optional: ptr.To(true)}
	v := identityVolume(v1.VolumeProjection{ClusterTrustBundle: q})
	check := func(want string) {
		t.Helper()
		f, err := w.projectFiles(t.Context(), p, v)
		if err != nil || len(f) != 1 || string(f[0].Data) != want || f[0].Path != q.Path {
			t.Fatal("incorrect trust selection", err)
		}
	}
	check("trust")
	q.LabelSelector = nil
	check("")
	q.SignerName = nil
	q.Name = ptr.To("missing")
	check("")
	q.Optional = nil
	if _, err := w.projectFiles(t.Context(), p, v); err == nil {
		t.Fatal("mounted without required trust anchors")
	}
}

type certificateFixture struct {
	podcertificate.Manager
	issue, track, forget int
	key, chain           string
}

func (f *certificateFixture) TrackPod(context.Context, *v1.Pod)  { f.track++ }
func (f *certificateFixture) ForgetPod(context.Context, *v1.Pod) { f.forget++ }
func (f *certificateFixture) GetPodCertificateCredentialBundle(_ context.Context, ns, name, uid, volume string, index int) ([]byte, []byte, error) {
	f.issue++
	if ns != "lab" || name != "demo" || uid != "abc" || volume != "identity" || index != 1 {
		return nil, nil, errors.New("incorrect certificate scope")
	}
	return []byte(f.key), []byte(f.chain), nil
}

func TestCertificateLifecycle(t *testing.T) {
	f := &certificateFixture{key: "key"}
	n := &nodeIdentity{node: nodeName, certs: f, lifetime: t.Context(), trust: trustFixture{}}
	p := sample()
	v := identityVolume(v1.VolumeProjection{ClusterTrustBundle: &v1.ClusterTrustBundleProjection{Path: "ca", Name: ptr.To("missing"), Optional: ptr.To(true)}},
		v1.VolumeProjection{PodCertificate: &v1.PodCertificateProjection{CredentialBundlePath: "bundle", KeyPath: "key", CertificateChainPath: "chain"}})
	p.Spec.Volumes = []v1.Volume{v}
	w := &worker{identity: n}
	for _, mutate := range []func(*v1.Pod){
		func(p *v1.Pod) { p.Spec.NodeName = "another" },
		func(p *v1.Pod) { p.Status.Phase = v1.PodSucceeded },
		func(p *v1.Pod) { p.DeletionTimestamp = ptr.To(meta.Now()) },
		func(p *v1.Pod) { p.UID = "" },
	} {
		other := p.DeepCopy()
		mutate(other)
		n.track(other, nil, 0)
		if _, err := n.identityFiles(t.Context(), other, v, 1); err == nil || f.issue != 0 || f.track != 0 {
			t.Fatal("credential access outside an active Pod")
		}
	}
	n.track(p, nil, 0)
	n.track(p, nil, 0)
	stored, ok := n.pods.GetPodByUID(p.UID)
	if !ok || stored == p || f.track != 1 || !privateVolume(v) {
		t.Fatal("incorrect issuing manager registration")
	}
	if files, err := w.projectFiles(t.Context(), p, v); err == nil || files != nil {
		t.Fatal("partial key pair published")
	}
	for _, generation := range []string{"first", "next"} {
		f.key, f.chain = "key-"+generation, "chain-"+generation
		files, err := w.projectFiles(t.Context(), p, v)
		if err != nil || len(files) != 4 {
			t.Fatal("certificate projection failed", err)
		}
		got := map[string]string{}
		for _, file := range files {
			got[file.Path] = string(file.Data)
		}
		if got["bundle"] != f.key+f.chain || got["key"] != f.key || got["chain"] != f.chain {
			t.Fatal("mixed certificate generations")
		}
	}
	n.forget(p.UID)
	n.forget(p.UID)
	if len(n.pods.GetPods()) != 0 || f.forget != 1 {
		t.Fatal("certificate state retained")
	}
}
