package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"text/tabwriter"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	podresource "k8s.io/component-helpers/resource"
)

var onePod = *resource.NewQuantity(1, resource.DecimalSI)
var placementResources = []v1.ResourceName{v1.ResourceCPU, v1.ResourceMemory, v1.ResourcePods}

func finished(p *v1.Pod) bool {
	return p.Status.Phase == v1.PodSucceeded || p.Status.Phase == v1.PodFailed
}

// Use the same effective requests as the scheduler, including the peak
// resource requirement of sequential init containers and Pod overhead.
func requests(p *v1.Pod) v1.ResourceList {
	result := podresource.PodRequests(p, podresource.PodResourcesOptions{UseStatusResources: true})
	result[v1.ResourcePods] = onePod
	return result
}

func addResources(dst, src v1.ResourceList) {
	for k, amount := range src {
		if !slices.Contains(placementResources, k) && !extended(k) {
			continue
		}
		q := dst[k]
		q.Add(amount)
		dst[k] = q
	}
}

type resourceReport struct {
	Node        string          `json:"node"`
	Ready       bool            `json:"ready"`
	Cordoned    bool            `json:"cordoned"`
	Capacity    v1.ResourceList `json:"capacity"`
	Allocatable v1.ResourceList `json:"allocatable"`
	Requested   v1.ResourceList `json:"requested"`
	Limits      v1.ResourceList `json:"limits"`
	Remaining   v1.ResourceList `json:"remaining"`
}

func summarize(n *v1.Node, pods []v1.Pod) resourceReport {
	r := resourceReport{Node: n.Name, Cordoned: n.Spec.Unschedulable, Capacity: n.Status.Capacity, Allocatable: n.Status.Allocatable, Requested: emptyResources(), Limits: emptyResources(), Remaining: emptyResources()}
	for _, c := range n.Status.Conditions {
		if c.Type == v1.NodeReady {
			r.Ready = c.Status == v1.ConditionTrue
		}
	}
	for i := range pods {
		p := &pods[i]
		if p.Spec.NodeName != n.Name || finished(p) {
			continue
		}
		addResources(r.Requested, requests(p))
		addResources(r.Limits, podresource.PodLimits(p, podresource.PodResourcesOptions{}))
	}
	delete(r.Limits, v1.ResourcePods)
	for _, k := range resourceNames(r.Allocatable, r.Requested) {
		q := r.Allocatable[k].DeepCopy()
		q.Sub(r.Requested[k])
		if q.Sign() < 0 {
			q.Set(0)
		}
		r.Remaining[k] = q
	}
	return r
}

func (r resourceReport) print(out io.Writer, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(out).Encode(r)
	}
	tab := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tab, "Node %s    Ready %t    Cordoned %t\n", r.Node, r.Ready, r.Cordoned)
	fmt.Fprintln(tab, "RESOURCE\tCAPACITY\tALLOCATABLE\tREQUESTS\tLIMITS\tREMAINING")
	for _, k := range resourceNames(r.Capacity, r.Allocatable, r.Requested, r.Limits) {
		fmt.Fprint(tab, k)
		for _, values := range []v1.ResourceList{r.Capacity, r.Allocatable, r.Requested, r.Limits, r.Remaining} {
			q, ok := values[k]
			if !ok {
				fmt.Fprint(tab, "\t-")
				continue
			}
			fmt.Fprint(tab, "\t", q.String())
		}
		fmt.Fprintln(tab)
	}
	return tab.Flush()
}

// This read-only command uses the existing node identity and no runtime
// connection. Keep namespace and node filtering consistent with reconcile.
func showResources(api string, settings workerSettings, target string, asJSON bool, out io.Writer) error {
	count := settings.count
	endpoint, err := url.Parse(api)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() != "127.0.0.1" || endpoint.Port() == "" || endpoint.User != nil || endpoint.Path != "" || endpoint.RawQuery != "" {
		return errors.New("expected local cluster API")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var reports []resourceReport
	for index := range count {
		id := nodeID(index)
		if target != "" && id.name() != target {
			continue
		}
		client, err := core.NewForConfig(id.config(api, settings))
		if err != nil {
			return err
		}
		n, err := client.Nodes().Get(ctx, id.name(), meta.GetOptions{})
		if err != nil {
			return err
		}
		pods, err := client.Pods("").List(ctx, meta.ListOptions{FieldSelector: "spec.nodeName=" + id.name()})
		if err != nil {
			return err
		}
		reports = append(reports, summarize(n, pods.Items))
	}
	if len(reports) == 0 {
		return errors.New("unknown worker")
	}
	if asJSON && len(reports) > 1 {
		return json.NewEncoder(out).Encode(reports)
	}
	for _, r := range reports {
		if err := r.print(out, asJSON); err != nil {
			return err
		}
	}
	return nil
}
