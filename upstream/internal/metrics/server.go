package metrics

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	api "k8s.io/metrics/pkg/apis/metrics"
	"k8s.io/metrics/pkg/apis/metrics/install"
)

const group = "metrics.k8s.io"

var codecs = func() serializer.CodecFactory {
	scheme := runtime.NewScheme()
	install.Install(scheme)
	return serializer.NewCodecFactory(scheme)
}()

// Server builds the authenticated metrics API handler. The worker supplies
// the loopback listener and serving certificate.
func (c *Collector) Server() (*http.Server, error) {
	data, err := os.ReadFile("pki/metrics/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, errors.New("invalid metrics issuer")
	}
	config := &tls.Config{
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS12,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || state.PeerCertificates[0].Subject.CommonName != "winkube-metrics-proxy" {
				return errors.New("only the API aggregation proxy may connect")
			}
			return nil
		},
	}
	return &http.Server{Handler: c.handler(), TLSConfig: config, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}, nil
}

func jsonResponse(w http.ResponseWriter, code int, obj any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(obj)
}

func (c *Collector) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /openapi/v2", openAPI)
	for _, version := range []string{"v1", "v1beta1"} {
		gv := schema.GroupVersion{Group: group, Version: version}
		path := "GET /apis/" + gv.String()
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			jsonResponse(w, 200, meta.APIResourceList{
				TypeMeta: meta.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"}, GroupVersion: gv.String(),
				APIResources: []meta.APIResource{
					{Name: "nodes", Kind: "NodeMetrics", Verbs: meta.Verbs{"get", "list"}},
					{Name: "pods", Namespaced: true, Kind: "PodMetrics", Verbs: meta.Verbs{"get", "list"}},
				},
			})
		})
		for _, resource := range []string{"/nodes", "/nodes/{name}", "/pods", "/namespaces/{namespace}/pods", "/namespaces/{namespace}/pods/{name}"} {
			mux.HandleFunc(path+resource, func(w http.ResponseWriter, r *http.Request) {
				c.serve(w, r, gv, strings.HasPrefix(resource, "/nodes"))
			})
		}
	}
	return mux
}

func (s snapshot) selectMetrics(nodes bool, ns, name string, selector labels.Selector) runtime.Object {
	matches := func(m meta.ObjectMeta) bool {
		return (ns == "" || m.Namespace == ns) && (name == "" || m.Name == name) && selector.Matches(labels.Set(m.Labels))
	}
	if nodes {
		list := &api.NodeMetricsList{Items: []api.NodeMetrics{}}
		for i := range s.nodes {
			item := &s.nodes[i]
			if !matches(item.ObjectMeta) {
				continue
			}
			if name != "" {
				return item
			}
			list.Items = append(list.Items, *item)
		}
		if name != "" {
			return nil
		}
		sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Name < list.Items[j].Name })
		return list
	}
	list := &api.PodMetricsList{Items: []api.PodMetrics{}}
	for i := range s.pods {
		item := &s.pods[i]
		if !matches(item.ObjectMeta) {
			continue
		}
		if name != "" {
			return item
		}
		list.Items = append(list.Items, *item)
	}
	if name != "" {
		return nil
	}
	sort.Slice(list.Items, func(i, j int) bool {
		a, b := list.Items[i], list.Items[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	return list
}

func (c *Collector) serve(w http.ResponseWriter, r *http.Request, gv schema.GroupVersion, nodes bool) {
	selector, err := labels.Parse(r.URL.Query().Get("labelSelector"))
	if err != nil {
		http.Error(w, "invalid label selector", 400)
		return
	}
	obj := c.snapshot().selectMetrics(nodes, r.PathValue("namespace"), r.PathValue("name"), selector)
	if obj == nil {
		jsonResponse(w, 404, meta.Status{TypeMeta: meta.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: meta.StatusFailure, Code: 404, Reason: meta.StatusReasonNotFound, Message: "metrics not available for this resource"})
		return
	}
	media := runtime.ContentTypeJSON
	if strings.Contains(r.Header.Get("Accept"), runtime.ContentTypeProtobuf) {
		media = runtime.ContentTypeProtobuf
	}
	info, ok := runtime.SerializerInfoForMediaType(codecs.SupportedMediaTypes(), media)
	if !ok {
		http.Error(w, "unsupported format", 406)
		return
	}
	data, err := runtime.Encode(codecs.EncoderForVersion(info.Serializer, gv), obj)
	if err != nil {
		http.Error(w, "metrics encoding failed", 500)
		return
	}
	w.Header().Set("Content-Type", media)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}
