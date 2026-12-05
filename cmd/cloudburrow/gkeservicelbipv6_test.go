package main

import (
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// TestGKEDualStackServiceStatusAndRoutes2426 (#2426): a dual-stack
// Service's families reach its load balancer, its status takes both
// addresses in family order, and a rule whose route is IPv6 reaches the
// node's IPv6 address on the Service's node port.
func TestGKEDualStackServiceStatusAndRoutes2426(t *testing.T) {
	var k k8sService
	k.Metadata.Name, k.Metadata.Namespace = "web", "default"
	k.Spec.IPFamilies = []string{"IPv4", "IPv6"}
	k.Spec.Ports = []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 80, NodePort: 30080}}
	s := lbServiceOf(k)
	if !s.IPv4() || !s.IPv6() || fmt.Sprint(s.Families) != "[IPv4 IPv6]" {
		t.Fatalf("families %v", s.Families)
	}
	p, ok := statusPatch(k, "203.0.113.4", "2600:1900:4000:1::")
	if want := `{"status":{"loadBalancer":{"ingress":[{"ip":"203.0.113.4","ipMode":"VIP"},{"ip":"2600:1900:4000:1::","ipMode":"VIP"}]}}}`; !ok || p != want {
		t.Fatalf("status %s, want %s", p, want)
	}
	k.Status.LoadBalancer.Ingress = []struct{ IP, IPMode string }{{"203.0.113.4", "VIP"}, {"2600:1900:4000:1::", "VIP"}}
	if _, ok := statusPatch(k, "203.0.113.4", "2600:1900:4000:1::"); ok {
		t.Error("an unchanged dual-stack status is patched")
	}
	if _, ok := statusPatch(k, "203.0.113.4"); !ok {
		t.Error("a status losing its IPv6 address is not patched")
	}

	r := newGKELBRoutes()
	r.underlay["node-1"] = "172.18.0.5"
	r.byCluster["c"] = map[string]ruleRoute{
		"rule4":      {tcp: map[int]int{80: 30080}, udp: map[int]int{}},
		"rule4-ipv6": {tcp: map[int]int{80: 30080}, udp: map[int]int{80: 30081}, v6: true},
	}
	old := gkeNodeIPv6
	t.Cleanup(func() { gkeNodeIPv6 = old })
	lookups := 0
	gkeNodeIPv6 = func(node string) (string, error) {
		lookups++
		return "fc00:f853:ccd:e793::5", nil
	}
	if ip, port, err := r.target("node-1", "rule4", 80, false); err != nil || ip != "172.18.0.5" || port != 30080 {
		t.Errorf("IPv4 rule: %s %d %v", ip, port, err)
	}
	for i := 0; i < 2; i++ {
		if ip, port, err := r.target("node-1", "rule4-ipv6", 80, true); err != nil || ip != "fc00:f853:ccd:e793::5" || port != 30081 {
			t.Errorf("IPv6 rule: %s %d %v", ip, port, err)
		}
	}
	if lookups != 1 {
		t.Errorf("the node's IPv6 address was looked up %d times, want once", lookups)
	}
}
