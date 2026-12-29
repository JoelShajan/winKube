// Package enrollment issues one short-lived Kubernetes node identity per
// approved worker. Both hosts verify the public file received out of band.
package enrollment

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var nodePattern = regexp.MustCompile(`^wk-[a-z0-9]([a-z0-9-]{0,58}[a-z0-9])?$`)

// Peer binds the Kubernetes identity and the serving endpoint to one machine.
type Peer struct {
	Name    string
	Address string
	Gateway string
	MaxPods uint `json:",omitempty"`
}
type request struct {
	Name, Address string
	CSR           []byte
}
type bundle struct {
	Peer
	Authority, Client, Server []byte
	API, Proxy                []byte
	RuntimeCA                 []byte `json:",omitempty"`
	ServiceCIDR               string
}

func validAddress(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.Is4() && a.String() == s && (a.IsPrivate() || a.IsLoopback())
}
func (p Peer) validate() error {
	if p.MaxPods > math.MaxInt32 {
		return errors.New("invalid worker Pod limit")
	}
	addr, err := netip.ParseAddrPort(p.Gateway)
	if !nodePattern.MatchString(p.Name) || !validAddress(p.Address) || err != nil || addr.Port() < 1024 || !validAddress(addr.Addr().String()) ||
		addr.Addr().IsLoopback() != netip.MustParseAddr(p.Address).IsLoopback() || addr.Addr().String() == p.Address {
		return errors.New("use a wk- node name and distinct private IPv4 addresses, or two loopback addresses for a simulation")
	}
	return nil
}

func save(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

func emit(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err = save(path, data); err != nil {
		return err
	}
	fmt.Printf("SHA256 %x\n", sha256.Sum256(data))
	return nil
}

func readPinned(path, digest string, value any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() > 64<<10 {
		return errors.New("expected a small public enrollment file")
	}
	data, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil {
		return err
	}
	if !strings.EqualFold(digest, fmt.Sprintf("%x", sha256.Sum256(data))) {
		return errors.New("enrollment fingerprint mismatch")
	}
	return json.Unmarshal(data, value)
}

// Request creates the private key on the joining computer. Only the signed
// request leaves that computer.
func Request(name, ip, out string) error {
	if !nodePattern.MatchString(name) || !validAddress(ip) {
		return errors.New("expected a wk- node name and a private IPv4 address")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: name}, IPAddresses: []net.IP{net.ParseIP(ip)}}, key)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err = save("worker.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
		return err
	}
	return emit(out, request{name, ip, csr})
}

func certificate(subject pkix.Name, now time.Time, serial int64) *x509.Certificate {
	return &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: subject, NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(30 * 24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true}
}

func issue(r request, p Peer, now time.Time) (bundle, error) {
	if err := p.validate(); err != nil {
		return bundle{}, err
	}
	csr, err := x509.ParseCertificateRequest(r.CSR)
	if err != nil || csr.CheckSignature() != nil || r.Name != p.Name || r.Address != p.Address || csr.Subject.CommonName != p.Name || len(csr.IPAddresses) != 1 || csr.IPAddresses[0].String() != p.Address {
		return bundle{}, errors.New("the request does not match the approved worker")
	}
	key, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return bundle{}, errors.New("unsupported worker key")
	}
	// Discard all requested certificate extensions. Only the operator determines
	// node identity, organization, address, validity and extended key usages.
	signer, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return bundle{}, err
	}
	ca := certificate(pkix.Name{CommonName: "winKube issuer " + p.Name}, now, 1)
	ca.IsCA = true
	ca.MaxPathLenZero = true
	ca.KeyUsage = x509.KeyUsageCertSign
	client := certificate(pkix.Name{CommonName: "system:node:" + p.Name, Organization: []string{"system:nodes"}}, now, 2)
	client.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	server := certificate(pkix.Name{CommonName: p.Name}, now, 3)
	server.IPAddresses = []net.IP{net.ParseIP(p.Address)}
	server.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	b := bundle{Peer: p}
	for dst, leaf := range map[*[]byte]*x509.Certificate{&b.Authority: ca, &b.Client: client, &b.Server: server} {
		pub := key
		if leaf == ca {
			pub = &signer.PublicKey
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, ca, pub, signer)
		if err != nil {
			return bundle{}, err
		}
		*dst = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	return b, nil
}

// Require a single public CA certificate. Never export arbitrary file
// contents in a public approval, even from the private state directory.
func publicCA(data []byte) bool {
	const header = "-----BEGIN CERTIFICATE-----"
	data = bytes.TrimSpace(data)
	if !bytes.HasPrefix(data, []byte(header)) || bytes.Count(data, []byte("-----BEGIN ")) != 1 {
		return false
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	return err == nil && cert.IsCA
}

// Approve installs a dedicated public trust root. The ephemeral issuer key
// never enters the approval file or the control-plane state directory.
func Approve(p Peer, in, digest, out string) error {
	var r request
	if err := readPinned(in, digest, &r); err != nil {
		return err
	}
	b, err := issue(r, p, time.Now())
	if err != nil {
		return err
	}
	peers, err := load()
	if err != nil {
		return err
	}
	for _, old := range peers {
		if p.Name == old.Name || p.Address == old.Address || p.Gateway != old.Gateway {
			return errors.New("each worker needs a distinct name and IP and the same gateway")
		}
	}
	b.API, err = os.ReadFile("pki/ca.crt")
	if err != nil {
		return err
	}
	b.Proxy, err = os.ReadFile("pki/worker/ca.crt")
	if err != nil {
		return err
	}
	// Keep the original network identity across rotation of the API CA.
	b.RuntimeCA, err = os.ReadFile("pki/runtime-owner.pem")
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if !publicCA(b.API) || !publicCA(b.Proxy) || (err == nil && !publicCA(b.RuntimeCA)) {
		return errors.New("expected a public certificate for each authority")
	}
	cidr, err := os.ReadFile("pki/service-cidr")
	if err != nil {
		return err
	}
	b.ServiceCIDR = strings.TrimSpace(string(cidr))
	if err = os.MkdirAll("pki/enrolled", 0700); err != nil {
		return err
	}
	if err = emit(out, b); err != nil {
		return err
	}
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return save(filepath.Join("pki/enrolled", p.Name+".json"), data)
}

// Revoke removes trust for future control-plane starts. The operator must
// hold the stopped cluster's exclusive state lock.
func Revoke(name string) error {
	if !nodePattern.MatchString(name) {
		return errors.New("invalid worker name")
	}
	return os.Remove(filepath.Join("pki/enrolled", name+".json"))
}

func load() ([]bundle, error) {
	entries, err := os.ReadDir("pki/enrolled")
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var peers []bundle
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join("pki/enrolled", entry.Name()))
		if err != nil {
			return nil, err
		}
		var b bundle
		if json.Unmarshal(data, &b) != nil || b.validate() != nil || b.Name+".json" != entry.Name() {
			return nil, errors.New("invalid enrolled worker record")
		}
		peers = append(peers, b)
	}
	return peers, nil
}

// Peers lists the approved host addresses for this control plane.
func Peers() ([]Peer, error) {
	records, err := load()
	if err != nil {
		return nil, err
	}
	peers := make([]Peer, 0, len(records))
	for _, b := range records {
		peers = append(peers, b.Peer)
	}
	return peers, nil
}

// Install verifies both leaves against the local private key before
// publishing a new credentials directory on the worker host.
func Install(name, in, digest string) error {
	var b bundle
	if err := readPinned(in, digest, &b); err != nil {
		return err
	}
	if b.validate() != nil || name != b.Name {
		return errors.New("approval belongs to another node")
	}
	key, err := os.ReadFile("worker.key")
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(b.Authority) {
		return errors.New("invalid node issuer")
	}
	for _, server := range []bool{false, true} {
		data, usage, host := b.Client, x509.ExtKeyUsageClientAuth, ""
		if server {
			data, usage, host = b.Server, x509.ExtKeyUsageServerAuth, b.Address
		}
		pair, err := tls.X509KeyPair(data, key)
		if err != nil {
			return err
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return err
		}
		if !server && (leaf.Subject.CommonName != "system:node:"+name || len(leaf.Subject.Organization) != 1 || leaf.Subject.Organization[0] != "system:nodes") {
			return errors.New("invalid client identity")
		}
		if _, err = leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{usage}, DNSName: host}); err != nil {
			return err
		}
	}
	if _, err = netip.ParsePrefix(b.ServiceCIDR); err != nil {
		return err
	}
	if !publicCA(b.API) || !publicCA(b.Proxy) || (b.RuntimeCA != nil && !publicCA(b.RuntimeCA)) {
		return errors.New("invalid public enrollment authority")
	}
	tmp, err := os.MkdirTemp(".", "join-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err = os.Mkdir(filepath.Join(tmp, "worker"), 0700); err != nil {
		return err
	}
	identity, err := json.Marshal(b.Peer)
	if err != nil {
		return err
	}
	if b.RuntimeCA != nil {
		if err = save(filepath.Join(tmp, "runtime-owner.pem"), b.RuntimeCA); err != nil {
			return err
		}
	}
	for rel, data := range map[string][]byte{"worker/node.key": key, "worker/server.key": key, "worker/node.crt": b.Client, "worker/server.crt": b.Server, "worker/ca.crt": b.Proxy, "ca.crt": b.API, "service-cidr": []byte(b.ServiceCIDR), "identity.json": identity} {
		if err = save(filepath.Join(tmp, rel), data); err != nil {
			return err
		}
	}
	return os.Rename(tmp, "pki")
}

// Identity reads the node-specific settings installed on the worker.
func Identity(name string) (Peer, error) {
	data, err := os.ReadFile("pki/identity.json")
	if err != nil {
		return Peer{}, err
	}
	var p Peer
	if json.Unmarshal(data, &p) != nil || p.validate() != nil || p.Name != name {
		return Peer{}, errors.New("invalid local worker identity")
	}
	return p, nil
}
