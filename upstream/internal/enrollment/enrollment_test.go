package enrollment

import (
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
		{"wk-host", "8.8.8.8", "10.0.0.1:17500"},
		{"wk-host", "10.0.0.2", "0.0.0.0:17500"},
		{"wk-host", "10.0.0.2", "127.0.0.1:17500"},
		{"wk-host", "10.0.0.2", "10.0.0.2:17500"},
		{"wk-host", "10.0.0.2", "10.0.0.1:80"},
		{"../wk-host", "10.0.0.2", "10.0.0.1:17500"},
		{"winkube-local", "10.0.0.2", "10.0.0.1:17500"},
	} {
		if p.validate() == nil {
			t.Fatal("accepted invalid peer", p)
		}
	}
	if (Peer{"wk-host", "10.0.0.2", "10.0.0.1:17500"}).validate() != nil {
		t.Fatal("private lab refused")
	}
}

func TestWorkerIdentity(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	p := Peer{"wk-host", "127.0.0.3", "127.0.0.1:18190"}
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
	data, _ := json.Marshal(b)
	if strings.Contains(string(data), "PRIVATE KEY") {
		t.Fatal("private data in approval")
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
