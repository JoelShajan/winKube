package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/enrollment"
	"github.com/JoelShajan/winKube/internal/external"
	"github.com/JoelShajan/winKube/internal/runtimepipe"
	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"google.golang.org/grpc"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestLocalCAKeepsOriginalOwner(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("pki", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("pki/ca.crt", []byte("current"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := localCA(); err != nil || string(data) != "current" {
		t.Fatal("missing initial owner", err)
	}
	for _, v := range []string{"original\r\n", "", "  "} {
		if err := os.WriteFile("pki/runtime-owner.pem", []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
		data, err := localCA()
		if v == "original\r\n" {
			if err != nil || string(data) != v {
				t.Fatal("changed owner bytes", err)
			}
		} else if err == nil {
			t.Fatal("accepted empty owner")
		}
	}
	if err := os.Remove("pki/runtime-owner.pem"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("pki/runtime-owner.pem", 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := localCA(); err == nil {
		t.Fatal("ignored an unreadable runtime owner")
	}
}

// The test runtime deliberately returns an unfiltered list and rejects the
// first removal. No live cluster, workload or real engine is involved.
type cleanupFixture struct {
	cri.UnimplementedRuntimeServiceServer
	owner    string
	attempts atomic.Int32
	foreign  atomic.Bool
}

func (f *cleanupFixture) Version(context.Context, *cri.VersionRequest) (*cri.VersionResponse, error) {
	return &cri.VersionResponse{RuntimeApiVersion: "v1", RuntimeName: "cleanup"}, nil
}
func (f *cleanupFixture) ListContainers(context.Context, *cri.ListContainersRequest) (*cri.ListContainersResponse, error) {
	return &cri.ListContainersResponse{}, nil
}
func (f *cleanupFixture) ListPodSandbox(context.Context, *cri.ListPodSandboxRequest) (*cri.ListPodSandboxResponse, error) {
	var out cri.ListPodSandboxResponse
	for _, owner := range []string{f.owner, "replacement"} {
		out.Items = append(out.Items, &cri.PodSandbox{Id: owner, Metadata: &cri.PodSandboxMetadata{Uid: owner}, Labels: map[string]string{contract.Cluster: owner, contract.PodUID: owner, contract.Node: "wk-test"}})
	}
	return &out, nil
}
func (f *cleanupFixture) StopPodSandbox(_ context.Context, r *cri.StopPodSandboxRequest) (*cri.StopPodSandboxResponse, error) {
	if r.PodSandboxId != f.owner {
		f.foreign.Store(true)
	}
	return &cri.StopPodSandboxResponse{}, nil
}
func (f *cleanupFixture) RemovePodSandbox(_ context.Context, r *cri.RemovePodSandboxRequest) (*cri.RemovePodSandboxResponse, error) {
	if r.PodSandboxId != f.owner {
		f.foreign.Store(true)
	}
	if f.attempts.Add(1) == 1 {
		return nil, errors.New("fixture refuses first cleanup")
	}
	return &cri.RemovePodSandboxResponse{}, nil
}

func writeExpiredIdentity(t *testing.T) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "system:node:wk-test", Organization: []string{"system:nodes"}}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(-time.Minute)}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for file, block := range map[string]*pem.Block{"node.crt": {Type: "CERTIFICATE", Bytes: der}, "node.key": {Type: "PRIVATE KEY", Bytes: private}} {
		if err := os.WriteFile("pki/worker/"+file, pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOfflineCleanupWithExpiredIdentity(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("pki/worker", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("pki/identity.json", []byte(`{"Name":"wk-test","Address":"127.0.0.2","Gateway":"127.0.0.1:19420"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("pki/ca.crt", []byte("offline"), 0600); err != nil {
		t.Fatal(err)
	}
	writeExpiredIdentity(t)
	owner, err := enrollment.RuntimeOwner("wk-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enrollment.RuntimeOwner("wk-other"); err == nil {
		t.Fatal("accepted wrong node")
	}
	session := enrollment.Runtime{Name: "wk-test", Owner: owner, Engine: "cri", Endpoint: "npipe://./pipe/winkube-cleanup-" + rand.Text()}
	if err := session.Begin(); err != nil {
		t.Fatal(err)
	}
	path, err := runtimepipe.Path(session.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: "D:P(A;;GA;;;" + user.User.Sid.String() + ")"})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &cleanupFixture{owner: owner}
	server := grpc.NewServer()
	cri.RegisterRuntimeServiceServer(server, fixture)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	cleanup := func() error {
		return run("", "", false, true, 4, nodeBudget{}, 1, defaultProbeConcurrency, external.Config{}, false, session.Name)
	}
	if cleanup() == nil || fixture.attempts.Load() != 1 {
		t.Fatal("lost cleanup failure")
	}
	if saved, err := enrollment.Pending(session.Name, owner); err != nil || saved != session {
		t.Fatal("lost record", err)
	}
	if err := cleanup(); err != nil || fixture.attempts.Load() != 2 || fixture.foreign.Load() {
		t.Fatal("failed scoped cleanup", err)
	}
	if _, err := enrollment.Pending(session.Name, owner); !os.IsNotExist(err) {
		t.Fatal("stale record", err)
	}
	if err := session.Begin(); err != nil {
		t.Fatal(err)
	}
	writeExpiredIdentity(t)
	if cleanup() == nil || fixture.attempts.Load() != 2 {
		t.Fatal("changed identity used a previous record")
	}
}
