package enrollment

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sum(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func TestPeerBoundary(t *testing.T) {
	for _, p := range []Peer{
		{Name: "wk-host", Address: "8.8.8.8", Gateway: "10.0.0.1:17500"},
		{Name: "wk-host", Address: "10.0.0.2", Gateway: "0.0.0.0:17500"},
		{Name: "wk-host", Address: "10.0.0.2", Gateway: "127.0.0.1:17500"},
		{Name: "wk-host", Address: "10.0.0.2", Gateway: "10.0.0.2:17500"},
		{Name: "wk-host", Address: "10.0.0.2", Gateway: "10.0.0.1:80"},
		{Name: "../wk-host", Address: "10.0.0.2", Gateway: "10.0.0.1:17500"},
		{Name: "winkube-local", Address: "10.0.0.2", Gateway: "10.0.0.1:17500"},
	} {
		if p.validate() == nil {
			t.Fatal("accepted invalid peer", p)
		}
	}
	if (Peer{Name: "wk-host", Address: "10.0.0.2", Gateway: "10.0.0.1:17500"}).validate() != nil {
		t.Fatal("private lab refused")
	}
}

func TestWorkerIdentity(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	p := Peer{Name: "wk-host", Address: "127.0.0.3", Gateway: "127.0.0.1:18190"}
	if err := Request(p.Name, p.Address, "request"); err != nil {
		t.Fatal(err)
	}
	if err := Request(p.Name, p.Address, "second"); err == nil {
		t.Fatal("overwrote worker key")
	}
	var r request
	if err := readPinned("request", "bad", &r); err == nil {
		t.Fatal("accepted tampered request")
	}
	if err := readPinned("request", sum(t, "request"), &r); err != nil {
		t.Fatal(err)
	}
	wrong := p
	wrong.Name = "wk-other"
	if _, err := issue(r, wrong, time.Now()); err == nil {
		t.Fatal("name mismatch")
	}
	old, err := issue(r, p, time.Now().Add(-31*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	old.ServiceCIDR = "10.128.0.0/24"
	if err = emit("expired", old); err != nil {
		t.Fatal(err)
	}
	if err = Install(p.Name, "expired", sum(t, "expired")); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatal("expired identity", err)
	}
	if err = os.MkdirAll("control/pki/worker", 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir("control")
	for file, data := range map[string][]byte{"pki/ca.crt": old.Authority, "pki/worker/ca.crt": old.Authority, "pki/service-cidr": []byte(old.ServiceCIDR)} {
		if err = os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	original, err := issue(r, p, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("pki/runtime-owner.pem", original.Authority, 0600); err != nil {
		t.Fatal(err)
	}
	in, out := filepath.Join(root, "request"), filepath.Join(root, "approval")
	if err = Approve(p, in, sum(t, in), out); err != nil {
		t.Fatal(err)
	}
	if err = Approve(p, in, sum(t, in), "again"); err == nil {
		t.Fatal("duplicate approval")
	}
	peers, err := Peers()
	if err != nil || len(peers) != 1 || peers[0] != p {
		t.Fatal(peers, err)
	}
	if err = Revoke(p.Name); err != nil {
		t.Fatal(err)
	}
	if peers, err = Peers(); err != nil || len(peers) != 0 {
		t.Fatal("peer remains trusted")
	}
	t.Chdir(root)
	var b bundle
	if err = readPinned(out, sum(t, out), &b); err != nil {
		t.Fatal(err)
	}
	checkApproval(t, out)
	if !bytes.Equal(b.RuntimeCA, original.Authority) {
		t.Fatal("lost original network authority")
	}
	if err = Install(wrong.Name, out, sum(t, out)); err == nil {
		t.Fatal("installed different name")
	}
	if err = Install(p.Name, out, sum(t, out)); err != nil {
		t.Fatal(err)
	}
	if got, err := Identity(p.Name); err != nil || got != p {
		t.Fatal(got, err)
	}
	if got, err := os.ReadFile("pki/runtime-owner.pem"); err != nil || !bytes.Equal(got, original.Authority) {
		t.Fatal("wrong network identity after rotation", err)
	}
	block, _ := pem.Decode(b.Client)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil || leaf.IsCA || leaf.Subject.CommonName != "system:node:wk-host" || len(leaf.Subject.Organization) != 1 || leaf.Subject.Organization[0] != "system:nodes" {
		t.Fatal("invalid subject")
	}
	for _, file := range []string{"pki/admin.key", "pki/admin.conf", "pki/ca.key", "pki/worker/proxy.key"} {
		if _, err = os.Stat(file); !os.IsNotExist(err) {
			t.Fatal("unexpected privileged file", file)
		}
	}
}

// JSON encodes byte slices as base64. Check every field from the original
// wire object, including fields that the bundle decoder would ignore.
func checkApproval(t *testing.T, path string) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := readPinned(path, sum(t, path), &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Name", "Address", "Gateway", "ServiceCIDR"} {
		var s string
		if err := json.Unmarshal(fields[name], &s); err != nil || s == "" {
			t.Fatal("invalid approval metadata", name)
		}
		delete(fields, name)
	}
	for _, name := range []string{"Authority", "Client", "Server", "API", "Proxy", "RuntimeCA"} {
		var raw []byte
		if err := json.Unmarshal(fields[name], &raw); err != nil {
			t.Fatal("missing certificate", name)
		}
		block, rest := pem.Decode(raw)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(rest) != 0 || !bytes.HasPrefix(raw, []byte("-----BEGIN CERTIFICATE-----")) {
			t.Fatal("expected certificate only", name)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			t.Fatal(err)
		}
		delete(fields, name)
	}
	if len(fields) != 0 {
		t.Fatal("unexpected field in public approval")
	}
}

func TestRejectMixedAuthorityFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	p := Peer{Name: "wk-east", Address: "127.0.0.2", Gateway: "127.0.0.1:19420"}
	if err := Request(p.Name, p.Address, "request"); err != nil {
		t.Fatal(err)
	}
	var r request
	if err := readPinned("request", sum(t, "request"), &r); err != nil {
		t.Fatal(err)
	}
	b, err := issue(r, p, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	private := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("test only")})
	for _, bad := range [][]byte{nil, private, b.Client, bytes.Join([][]byte{b.Authority, private}, nil), bytes.Join([][]byte{private, b.Authority}, nil)} {
		if publicCA(bad) {
			t.Fatal("accepted invalid public authority")
		}
	}
}
