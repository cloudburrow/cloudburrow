package main

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"sigs.k8s.io/yaml"
)

// TestAlloyDBOutboundPolicy2573: a server without outbound public IP may
// reach DNS, the cluster's pods, the kind network but its gateway (this
// machine), and this machine's published ports, and nothing else.
func TestAlloyDBOutboundPolicy2573(t *testing.T) {
	e := newAlloyDBEngine(config.Config{Name: "dev"}, nil)
	e.inspectKindNetwork = func(context.Context) (string, error) {
		return "fc00:f853:ccd:e793::/64 fc00:f853:ccd:e793::1 172.18.0.0/16 172.18.0.1 ", nil
	}
	e.publishedPorts = func() []int { return []int{27001, 27085} }
	got := e.egress(context.Background())
	if want := (alloyDBEgress{Network: "172.18.0.0/16", Gateway: "172.18.0.1", Ports: []int{27001, 27085}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("egress = %+v, want %+v", got, want)
	}
	var p struct {
		Metadata struct {
			Name      string
			Namespace string
			Labels    map[string]string
		}
		Spec struct {
			PodSelector struct{ MatchLabels map[string]string } `json:"podSelector"`
			PolicyTypes []string                                `json:"policyTypes"`
			Egress      []struct {
				To []struct {
					NamespaceSelector *map[string]any `json:"namespaceSelector"`
					IPBlock           *struct {
						CIDR   string   `json:"cidr"`
						Except []string `json:"except"`
					} `json:"ipBlock"`
				} `json:"to"`
				Ports []struct {
					Protocol string
					Port     int
				} `json:"ports"`
			} `json:"egress"`
		}
	}
	m := alloyDBOutboundPolicy("cb", "dev", "alloydb-abc", got)
	if err := yaml.Unmarshal([]byte(m), &p); err != nil {
		t.Fatalf("%v\n%s", err, m)
	}
	if p.Metadata.Name != "alloydb-abc-outbound" || p.Metadata.Namespace != "cb" || p.Metadata.Labels["cloudburrow.dev/owned"] != "true" ||
		p.Spec.PodSelector.MatchLabels["app"] != "alloydb-abc" || !reflect.DeepEqual(p.Spec.PolicyTypes, []string{"Egress"}) {
		t.Errorf("the policy's metadata or selector:\n%s", m)
	}
	if len(p.Spec.Egress) != 4 {
		t.Fatalf("%d egress rules, want 4 (DNS, pods, the kind network, the published ports):\n%s", len(p.Spec.Egress), m)
	}
	dns, pods, kind, ports := p.Spec.Egress[0], p.Spec.Egress[1], p.Spec.Egress[2], p.Spec.Egress[3]
	if len(dns.To) != 0 || len(dns.Ports) != 2 || dns.Ports[0].Port != 53 || dns.Ports[1].Port != 53 {
		t.Errorf("the DNS rule: %+v", dns)
	}
	if len(pods.To) != 1 || pods.To[0].NamespaceSelector == nil || len(pods.Ports) != 0 {
		t.Errorf("the pods' rule: %+v", pods)
	}
	if len(kind.To) != 1 || kind.To[0].IPBlock == nil || kind.To[0].IPBlock.CIDR != "172.18.0.0/16" ||
		!reflect.DeepEqual(kind.To[0].IPBlock.Except, []string{"172.18.0.1/32"}) || len(kind.Ports) != 0 {
		t.Errorf("the kind network's rule: %+v", kind)
	}
	if len(ports.To) != 0 || len(ports.Ports) != 2 || ports.Ports[0].Port != 27001 || ports.Ports[1].Port != 27085 || ports.Ports[0].Protocol != "TCP" {
		t.Errorf("the published ports' rule: %+v", ports)
	}

	// The kind network read once; with no ports and no network, DNS and
	// the pods alone.
	e.inspectKindNetwork = func(context.Context) (string, error) { t.Fatal("the kind network inspected twice"); return "", nil }
	_ = e.egress(context.Background())
	if m := alloyDBOutboundPolicy("cb", "dev", "alloydb-abc", alloyDBEgress{}); strings.Contains(m, "ipBlock") || strings.Count(m, "\n    - ") != 2 {
		t.Errorf("a policy with nothing else to reach:\n%s", m)
	}
}

// TestClusterHostPublishedPorts2573: the published ports are the
// services' bound ports, before Start publishes them too.
func TestClusterHostPublishedPorts2573(t *testing.T) {
	h := &clusterHost{services: func() map[string]string {
		return map[string]string{"alloydb-ml": "127.0.0.1:27090", "storage": "127.0.0.1:27001", "off": "", "zero": "127.0.0.1:0"}
	}}
	if got := h.PublishedPorts(); !reflect.DeepEqual(got, []int{27001, 27090}) {
		t.Errorf("PublishedPorts = %v, want [27001 27090]", got)
	}
	h.ports = map[string]int{"relay": 27100}
	if got := h.PublishedPorts(); !reflect.DeepEqual(got, []int{27001, 27090, 27100}) {
		t.Errorf("PublishedPorts after Start = %v", got)
	}
	if (*clusterHost)(nil).PublishedPorts() != nil {
		t.Error("a nil cluster host has published ports")
	}
}
