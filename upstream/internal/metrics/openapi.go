package metrics

import "net/http"

// The aggregator requests OpenAPI v2 separately from resource discovery.
// Export only the read operations implemented by this extension.
func openAPI(w http.ResponseWriter, _ *http.Request) {
	type object = map[string]any
	definitions, paths := object{}, object{}
	text := object{"type": "string"}
	usageSchema := object{"type": "object", "additionalProperties": text, "description": "CPU in cores and working set memory in bytes."}
	for _, version := range []string{"v1", "v1beta1"} {
		prefix := "io.k8s.metrics.pkg.apis.metrics." + version + "."
		for _, kind := range []string{"PodMetrics", "NodeMetrics"} {
			properties := object{"metadata": object{"type": "object"}, "window": text, "timestamp": object{"type": "string", "format": "date-time"}}
			if kind == "PodMetrics" {
				properties["containers"] = object{"type": "array", "items": object{"type": "object", "properties": object{"name": text, "usage": usageSchema}}}
			} else {
				properties["usage"] = usageSchema
			}
			for _, suffix := range []string{"", "List"} {
				fields := properties
				if suffix == "List" {
					fields = object{"metadata": object{"type": "object"}, "items": object{"type": "array", "items": object{"$ref": "#/definitions/" + prefix + kind}}}
				}
				definitions[prefix+kind+suffix] = object{"type": "object", "properties": fields, "x-kubernetes-group-version-kind": []object{{"group": group, "version": version, "kind": kind + suffix}}}
			}
		}
		for _, route := range []struct {
			path, kind string
			params     []string
		}{
			{"/pods", "PodMetricsList", nil}, {"/namespaces/{namespace}/pods", "PodMetricsList", []string{"namespace"}},
			{"/namespaces/{namespace}/pods/{name}", "PodMetrics", []string{"namespace", "name"}},
			{"/nodes", "NodeMetricsList", nil}, {"/nodes/{name}", "NodeMetrics", []string{"name"}},
		} {
			params := []object{}
			for _, name := range route.params {
				params = append(params, object{"name": name, "in": "path", "type": "string", "required": true})
			}
			paths["/apis/"+group+"/"+version+route.path] = object{"get": object{
				"parameters": params, "responses": object{"200": object{"description": "OK", "schema": object{"$ref": "#/definitions/" + prefix + route.kind}}},
			}}
		}
	}
	jsonResponse(w, 200, object{"swagger": "2.0", "info": object{"title": "winKube resource metrics", "version": "1"}, "paths": paths, "definitions": definitions})
}
