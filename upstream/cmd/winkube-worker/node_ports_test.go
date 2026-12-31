package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
	v1 "k8s.io/api/core/v1"
	scheduler "k8s.io/kube-scheduler/framework"
	"k8s.io/utils/ptr"
)

func TestNodePortOwnership(t *testing.T) {
	p := sample()
	port := v1.ContainerPort{ContainerPort: 8080, HostPort: 54323, HostIP: "127.0.0.1", Protocol: v1.ProtocolTCP}
	p.Spec.Containers[0].Ports = []v1.ContainerPort{port}
	w := worker{network: &networking{nodes: map[string]string{nodeName: "10.0.0.5", "other": "10.0.0.6"}}}
	if validate(p, contract.Features{TCP: true}) == nil {
		t.Fatal("accepted hostPort on an unsupported provider")
	}
	if err := w.validateNodePorts(p); err != nil {
		t.Fatal(err)
	}
	ports := scheduler.HostPortInfo{}
	if !reservePorts(ports, p) || reservePorts(ports, p) {
		t.Fatal("duplicate port reservation")
	}
	p.Spec.Containers[0].Ports[0].HostIP = "10.0.0.6"
	if w.validateNodePorts(p) == nil {
		t.Fatal("accepted another node's IP")
	}
	p.Spec.Containers[0].Ports[0].HostIP = w.address()
	if !reservePorts(ports, p) {
		t.Fatal("two distinct host IPs conflicted")
	}
	p.Spec.Containers[0].Ports[0].Protocol = v1.ProtocolUDP
	if !reservePorts(ports, p) {
		t.Fatal("UDP conflicted with TCP")
	}
	p.Spec.Containers[0].Ports[0].HostIP = ""
	if reservePorts(ports, p) {
		t.Fatal("wildcard masked an assigned port")
	}
	p.Spec.Containers[0].Ports = nil
	p.Spec.InitContainers = []v1.Container{{Ports: []v1.ContainerPort{port}, RestartPolicy: ptr.To(v1.ContainerRestartPolicyAlways)}}
	if reservePorts(ports, p) {
		t.Fatal("native sidecar bypassed reservation")
	}
}

func TestNodeListeners(t *testing.T) {
	p := sample()
	p.Spec.Containers[0].Ports = []v1.ContainerPort{{ContainerPort: 8080, HostPort: 54323, HostIP: "127.0.0.1", Protocol: v1.ProtocolTCP}}
	n := networking{nodes: map[string]string{nodeName: "10.0.0.5", "other": "10.0.0.6"}}
	plan := routePlan()
	plan.Services["10.0.0.2"][0].NodePort = 31000
	plan.Services["10.0.0.2"][0].ClientIP = true
	pods := map[string]*v1.Pod{"uid": p}
	routes := n.nodeListeners(plan, pods)
	for node, ip := range n.nodes {
		l := routes[node][0]
		if l.Bind != ip || l.Port != 31000 || !l.ClientIP || l.Destinations[0] != "10.0.1.1:8080" {
			t.Fatal("lost node route", l)
		}
	}
	if len(routes["other"]) != 1 || len(routes[nodeName]) != 2 || routes[nodeName][1].Bind != "127.0.0.1" {
		t.Fatal("host port escaped node", routes)
	}
	plan.Policies = map[string]network.Policy{"uid": {Ingress: network.Direction{Isolated: true}}}
	if len(n.nodeListeners(plan, pods)[nodeName]) != 1 {
		t.Fatal("published isolated host port")
	}
}

func TestPodResolverSettings(t *testing.T) {
	p := sample()
	p.Spec.DNSConfig = &v1.PodDNSConfig{Nameservers: []string{"10.0.0.1", "10.0.0.2"}, Searches: []string{"svc.cluster.local", "example.org"}, Options: []v1.PodDNSConfigOption{{Name: "ndots", Value: ptr.To("2")}, {Name: "rotate"}}}
	cfg := podDNS(p, "10.0.0.1")
	if !slices.Equal(cfg.Options, []string{"ndots:2", "rotate"}) || len(cfg.Servers) != 2 || len(cfg.Searches) != 4 {
		t.Fatal(cfg)
	}
	p.Spec.DNSPolicy = v1.DNSNone
	cfg = podDNS(p, "10.0.0.3")
	if !slices.Equal(cfg.Servers, p.Spec.DNSConfig.Nameservers) || !slices.Equal(cfg.Searches, p.Spec.DNSConfig.Searches) {
		t.Fatal("mixed in cluster settings")
	}
	p.Spec.HostAliases = []v1.HostAlias{{IP: "10.0.0.4", Hostnames: []string{"first", "second"}}}
	c := p.Spec.Containers[0]
	sb := sandbox(p)
	sb.DnsConfig = cfg
	plan := &plan{volumes: map[string]contract.Volume{}}
	f := contract.Features{CustomDNS: true, ResolverFiles: true, HostAliases: true}
	if err := validateResolver(p, f); err != nil {
		t.Fatal(err)
	}
	if err := addNetworkFiles(p, &c, plan, sb, "10.0.0.7", f); err != nil {
		t.Fatal(err)
	}
	v := plan.volumes["winkube-network"]
	if !v.ReadOnly || len(v.Files) != 2 || !strings.Contains(string(v.Files[0].Data), "10.0.0.4\tfirst\tsecond\n") || !strings.Contains(string(v.Files[1].Data), "options ndots:2 rotate\n") {
		t.Fatal("incorrect network files")
	}
	if err := addNetworkFiles(p, &c, plan, sb, "10.0.0.7", f); err == nil {
		t.Fatal("duplicate file mount accepted")
	}
	p.Spec.DNSConfig.Options[0].Value = ptr.To("2\nnameserver other")
	if validateResolver(p, f) == nil {
		t.Fatal("accepted multiline DNS option")
	}
	p.Spec.DNSConfig = nil
	p.Spec.DNSPolicy = v1.DNSClusterFirst
	p.Spec.HostNetwork = true
	if podDNS(p, "10.0.0.1") != nil {
		t.Fatal("host network should inherit provider DNS")
	}
	p.Spec.DNSPolicy = v1.DNSClusterFirstWithHostNet
	if podDNS(p, "10.0.0.1") == nil {
		t.Fatal("missing cluster DNS")
	}
}
