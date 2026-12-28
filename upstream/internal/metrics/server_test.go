package metrics

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	api "k8s.io/metrics/pkg/apis/metrics"
)

func TestReadOnlyAPI(t *testing.T) {
	r := &fakeRuntime{at: int64(time.Second)}
	c := New(r)
	c.Replace(fixture())
	c.collect(t.Context())
	r.at += int64(interval)
	c.collect(t.Context())
	h := c.handler()
	schema := httptest.NewRecorder()
	h.ServeHTTP(schema, httptest.NewRequest("GET", "/openapi/v2", nil))
	var doc struct {
		Paths       map[string]any
		Definitions map[string]any
	}
	if err := json.Unmarshal(schema.Body.Bytes(), &doc); err != nil || len(doc.Paths) != 10 || len(doc.Definitions) != 8 {
		t.Fatal("missing metrics OpenAPI", err)
	}
	for _, v := range []string{"v1beta1", "v1"} {
		prefix := "/apis/metrics.k8s.io/" + v
		for _, tc := range []struct {
			method, path string
			code         int
		}{
			{"GET", "", 200}, {"GET", "/nodes", 200}, {"GET", "/nodes/first", 200}, {"GET", "/nodes/missing", 404},
			{"GET", "/pods", 200}, {"GET", "/namespaces/a/pods/web", 200}, {"GET", "/namespaces/c/pods/web", 404},
			{"GET", "/pods?labelSelector=bad%3D%3D%3D", 400}, {"POST", "/pods", 405},
		} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(tc.method, prefix+tc.path, nil))
			if w.Code != tc.code {
				t.Fatal(tc.path, w.Code, w.Body.String())
			}
		}
		for _, format := range []string{runtime.ContentTypeJSON, runtime.ContentTypeProtobuf} {
			req := httptest.NewRequest("GET", prefix+"/pods?labelSelector=app%3Dweb", nil)
			req.Header.Set("Accept", format)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			obj, gvk, err := codecs.UniversalDecoder().Decode(w.Body.Bytes(), nil, nil)
			if err != nil || gvk.Version != v || w.Header().Get("Content-Type") != format {
				t.Fatal(format, gvk, err)
			}
			list := obj.(*api.PodMetricsList)
			if len(list.Items) != 1 || list.Items[0].Namespace != "a" {
				t.Fatal("selector returned unrelated pod")
			}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", prefix+"/namespaces/b/pods", nil))
		var body struct {
			Items []struct{ Metadata struct{ Namespace string } }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Items) != 1 || body.Items[0].Metadata.Namespace != "b" {
			t.Fatal("namespace filter", err)
		}
	}
}
