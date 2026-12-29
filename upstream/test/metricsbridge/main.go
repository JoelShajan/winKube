// Command metricsbridge supplies a kubelet scrape surface for the isolated
// Metrics Server experiment. It is outside the worker and release binaries.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/JoelShajan/winKube/internal/docker"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/cert"
)

func main() {
	// All relative inputs are in the private PKI directory of a new test lab.
	cfg, err := clientcmd.BuildConfigFromFlags("", "experiment.conf")
	if err != nil || cfg.BearerToken == "" || cfg.Host != "https://127.0.0.1:19360" {
		log.Fatal("expected disposable metrics profile")
	}
	client, err := core.NewForConfig(cfg)
	if err != nil {
		log.Fatal(err)
	}
	ca, err := os.ReadFile("ca.crt")
	if err != nil {
		log.Fatal(err)
	}
	owner := fmt.Sprintf("%x", sha256.Sum256(ca))[:24]
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	provider, err := docker.New(ctx, owner, docker.Options{LogMiB: 1, LogFiles: 5, LocalSlots: 110})
	if err != nil {
		log.Fatal(err)
	}
	defer provider.Close()
	source := sampler{client.Pods(""), provider.Runtime, owner}
	// Match only the nine loopback identities in this fixture. Never bind an
	// address supplied by a Node object or accept a path from a workload.
	ips := make([]net.IP, 9)
	for i := range ips {
		ips[i] = net.IPv4(127, 0, 0, byte(i+1))
	}
	public, private, err := cert.GenerateSelfSignedCertKey("localhost", ips, nil)
	if err != nil {
		log.Fatal(err)
	}
	pair, err := tls.X509KeyPair(public, private)
	if err != nil {
		log.Fatal(err)
	}
	failed := make(chan error, len(ips))
	for i, ip := range ips {
		node := "winkube-local"
		if i > 0 {
			node += fmt.Sprintf("-%d", i+1)
		}
		listener, err := net.Listen("tcp4", net.JoinHostPort(ip.String(), "19365"))
		if err != nil {
			log.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.Handle("GET /metrics/resource", authenticated(cfg.BearerToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			deadline, stop := context.WithTimeout(r.Context(), 4*time.Second)
			defer stop()
			result, err := source.scrape(deadline, node)
			if err != nil {
				log.Printf("%s: %v", node, err)
				http.Error(w, "sample unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = w.Write(result)
		})))
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second, IdleTimeout: 30 * time.Second,
			TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}
		defer srv.Close()
		go func() { failed <- srv.ServeTLS(listener, "", "") }()
	}
	if err = os.WriteFile("scrape-ca.crt", public, 0600); err != nil {
		log.Fatal(err)
	}
	select {
	case err = <-failed:
		log.Fatal(err)
	case <-ctx.Done():
		return
	}
}

// Metrics Server sends its short-lived Kubernetes token to the pinned
// scrape endpoint. Only this test identity may read counters.
func authenticated(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte("Bearer " + token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if token == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
