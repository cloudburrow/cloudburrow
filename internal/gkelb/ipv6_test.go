package gkelb_test

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
)

// A dual-stack cluster's IPv4 and IPv6 Services (#2426): a RequireDualStack
// external Service gets its IPv4 rule and an -ipv6 rule on a /96 of the
// subnet's external IPv6 range, each family's allow, deny and health
// check firewall rules, the -ipv6 resource annotations and both addresses
// in family order; an IPv6-only internal one gets the IPv6 rule alone, on
// the internal range; a mixed-protocol IPv6 Service gets an L3_DEFAULT
// -ipv6 rule on 1.36.2-gke.1498000 and later and an error before; the
// legacy load balancers and a single-stack cluster refuse IPv6. A
// connection to the IPv6 rule reaches a node, under the IPv6 firewall
// rules.
func TestIPv6AndDualStackServices2426(t *testing.T) {
	s, f := fixture(t)
	must := func(method, path string, body map[string]any) {
		t.Helper()
		if _, err := s.Call(method, "proj", path, nil, body); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	// The fixture's subnet made dual-stack with an external IPv6 range,
	// and an internal dual-stack subnet of its network, made ULA.
	so := get(t, s, sub)
	must("PATCH", "regions/us-central1/subnetworks/sub", map[string]any{"stackType": "IPV4_IPV6", "ipv6AccessType": "EXTERNAL",
		"fingerprint": so["fingerprint"]})
	must("PATCH", "global/networks/vpc", map[string]any{"enableUlaInternalIpv6": true})
	must("POST", "regions/us-central1/subnetworks", map[string]any{"name": "sub6", "network": nw,
		"ipCidrRange": "10.1.0.0/24", "stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"})
	c := cluster
	c.DualStack = true
	r := &gkelb.Reconciler{API: s}
	n := gkelb.NewL4Namer(c.KubeSystemUID)
	ext := gkelb.Service{Namespace: "default", Name: "web6", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f70", RBS: true,
		Families: []string{"IPv4", "IPv6"}, SourceRanges: []string{"203.0.113.0/24", "2001:db8::/32"},
		Ports: []gkelb.Port{{Protocol: "TCP", Port: 80, NodePort: 30080}}}
	res, made, _ := r.Sync(c, nodeList, []gkelb.Service{ext}, nil)
	g := res["default/web6"]
	if g.Err != nil {
		t.Fatal(g.Err)
	}
	rule6 := "projects/proj/regions/us-central1/forwardingRules/" + n.IPv6ForwardingRule("default", "web6", "TCP")
	if !strings.HasSuffix(rule6, "-ipv6") || len(g.Rules) != 2 || g.Rules[1] != rule6 {
		t.Fatalf("rules %v, want the IPv4 one and %s", g.Rules, rule6)
	}
	fr := get(t, s, rule6)
	if fr["ipVersion"] != "IPV6" || fr["IPProtocol"] != "TCP" || fr["loadBalancingScheme"] != "EXTERNAL" || !strings.HasSuffix(fmt.Sprint(fr["IPAddress"]), "/96") {
		t.Fatalf("IPv6 rule %v", fr)
	}
	if len(g.IPs) != 2 || g.IPs[0] != g.IP || strings.Contains(g.IPs[0], ":") || g.IPs[1]+"/96" != fr["IPAddress"] {
		t.Fatalf("addresses %v (IP %s), rule %v", g.IPs, g.IP, fr["IPAddress"])
	}
	if a, err := netip.ParseAddr(g.IPs[1]); err != nil || !a.Is6() {
		t.Fatalf("IPv6 address %q", g.IPs[1])
	}
	want := map[string]string{
		"service.kubernetes.io/backend-service":           n.Backend("default", "web6"),
		"service.kubernetes.io/healthcheck":               n.HealthCheck("default", "web6", true),
		"service.kubernetes.io/firewall-rule":             n.Backend("default", "web6"),
		"service.kubernetes.io/firewall-rule-for-hc":      n.HealthCheckFirewall("default", "web6", true),
		"service.kubernetes.io/firewall-rule-deny":        n.FirewallDeny("default", "web6"),
		"service.kubernetes.io/tcp-forwarding-rule":       n.ForwardingRule("default", "web6", "TCP"),
		"service.kubernetes.io/firewall-rule-ipv6":        n.Backend("default", "web6") + "-ipv6",
		"service.kubernetes.io/firewall-rule-deny-ipv6":   n.Backend("default", "web6") + "-deny-ipv6",
		"service.kubernetes.io/firewall-rule-for-hc-ipv6": "k8s2-" + n.ClusterUID() + "-l4-shared-hc-fw-ipv6",
		"service.kubernetes.io/tcp-forwarding-rule-ipv6":  n.ForwardingRule("default", "web6", "TCP") + "-ipv6",
	}
	if fmt.Sprint(g.Annotations) != fmt.Sprint(want) {
		t.Fatalf("annotations %v\nwant %v", g.Annotations, want)
	}
	for k := range want {
		found := false
		for _, a := range gkelb.ResourceAnnotations {
			found = found || a == k
		}
		if !found {
			t.Errorf("%s not in ResourceAnnotations", k)
		}
	}
	allow6 := get(t, s, "projects/proj/global/firewalls/"+n.IPv6Firewall("default", "web6"))
	if fmt.Sprint(allow6["sourceRanges"]) != "[2001:db8::/32]" || fmt.Sprint(allow6["destinationRanges"]) != "["+fmt.Sprint(fr["IPAddress"])+"]" ||
		allow6["priority"] != float64(999) {
		t.Fatalf("IPv6 allow rule %v", allow6)
	}
	allow4 := get(t, s, "projects/proj/global/firewalls/"+n.Backend("default", "web6"))
	if fmt.Sprint(allow4["sourceRanges"]) != "[203.0.113.0/24]" {
		t.Fatalf("IPv4 allow rule's sources %v", allow4["sourceRanges"])
	}
	deny6 := get(t, s, "projects/proj/global/firewalls/"+n.IPv6FirewallDeny("default", "web6"))
	if fmt.Sprint(deny6["sourceRanges"]) != "[::/0]" || deny6["priority"] != float64(1000) {
		t.Fatalf("IPv6 deny rule %v", deny6)
	}
	hc6 := get(t, s, "projects/proj/global/firewalls/"+n.IPv6HealthCheckFirewall("default", "web6", true))
	if fmt.Sprint(hc6["sourceRanges"]) != "["+gkelb.ExternalIPv6HealthCheckRange+" "+gkelb.InternalIPv6HealthCheckRange+"]" {
		t.Fatalf("IPv6 health check rule %v", hc6)
	}
	// A connection to the IPv6 rule's listener (this machine's own, ::1
	// to the IPv6 rules, which the allow rule's 2001:db8::/32 leaves out)
	// is denied; once the sources are everything it reaches a node.
	f.mu.Lock()
	f.ports[rule6] = []int{80}
	f.mu.Unlock()
	if _, err := s.Call("POST", "proj", "regions/us-central1/forwardingRules/"+strings.TrimPrefix(rule6, "projects/proj/regions/us-central1/forwardingRules/")+"/setLabels",
		nil, map[string]any{"labels": map[string]any{"x": "y"}, "labelFingerprint": fr["labelFingerprint"]}); err != nil {
		t.Fatalf("setLabels (to reopen the listeners): %v", err)
	}
	if got := read(t, s, rule6); got != "" {
		t.Fatalf("::1 outside 2001:db8::/32 got through: %q", got)
	}
	ext.SourceRanges = nil
	res, made, _ = r.Sync(c, nodeList, []gkelb.Service{ext}, made)
	if res["default/web6"].Err != nil {
		t.Fatal(res["default/web6"].Err)
	}
	if got := read(t, s, rule6); got != "hello from the pod\n" {
		t.Fatalf("IPv6 rule read %q", got)
	}

	// An IPv6-only internal Service on the internal dual-stack subnet
	// (networking.gke.io/internal-load-balancer-subnet).
	ci := c
	ilb := gkelb.Service{Namespace: "default", Name: "ilb6", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f71", Internal: true, Subnet: "sub6",
		Families: []string{"IPv6"}, Ports: []gkelb.Port{{Protocol: "UDP", Port: 53, NodePort: 30053}}}
	res2, made2, _ := r.Sync(ci, nodeList, []gkelb.Service{ilb}, nil)
	g = res2["default/ilb6"]
	if g.Err != nil {
		t.Fatal(g.Err)
	}
	if len(g.Rules) != 1 || !strings.HasSuffix(g.Rules[0], n.IPv6ForwardingRule("default", "ilb6", "UDP")) || len(g.IPs) != 1 || !strings.Contains(g.IP, ":") {
		t.Fatalf("IPv6-only internal %+v", g)
	}
	fr = get(t, s, g.Rules[0])
	if fr["ipVersion"] != "IPV6" || fr["loadBalancingScheme"] != "INTERNAL" || fmt.Sprint(fr["ports"]) != "[53]" {
		t.Fatalf("internal IPv6 rule %v", fr)
	}
	for _, k := range []string{"service.kubernetes.io/firewall-rule", "service.kubernetes.io/udp-forwarding-rule", "service.kubernetes.io/firewall-rule-deny-ipv6"} {
		if _, ok := g.Annotations[k]; ok {
			t.Errorf("IPv6-only internal Service has %s", k)
		}
	}
	if g.Annotations["service.kubernetes.io/udp-forwarding-rule-ipv6"] == "" || g.Annotations["service.kubernetes.io/firewall-rule-ipv6"] == "" {
		t.Fatalf("internal annotations %v", g.Annotations)
	}
	for _, rel := range made2 {
		if strings.HasSuffix(rel, "/forwardingRules/"+n.ForwardingRule("default", "ilb6", "UDP")) {
			t.Fatalf("an IPv4 rule for an IPv6-only Service: %v", made2)
		}
	}

	// A mixed-protocol IPv6 Service: one L3_DEFAULT -ipv6 rule on 1.36.2,
	// an error on 1.35.
	mixed := gkelb.Service{Namespace: "default", Name: "mix6", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f72", RBS: true,
		Families: []string{"IPv6", "IPv4"}, Ports: []gkelb.Port{{Protocol: "TCP", Port: 53, NodePort: 30054}, {Protocol: "UDP", Port: 53, NodePort: 30055}}}
	c36 := c
	c36.Version = "1.36.2-gke.1498000"
	res3, made3, _ := r.Sync(c36, nodeList, []gkelb.Service{mixed}, nil)
	g = res3["default/mix6"]
	if g.Err != nil {
		t.Fatal(g.Err)
	}
	if g.Annotations["service.kubernetes.io/l3-forwarding-rule-ipv6"] != n.ForwardingRule("default", "mix6", "L3_DEFAULT")+"-ipv6" ||
		!strings.Contains(g.IPs[0], ":") || strings.Contains(g.IPs[1], ":") {
		t.Fatalf("mixed IPv6 %+v", g)
	}
	if fr := get(t, s, "projects/proj/regions/us-central1/forwardingRules/"+g.Annotations["service.kubernetes.io/l3-forwarding-rule-ipv6"]); fr["allPorts"] != true || fr["ipVersion"] != "IPV6" {
		t.Fatalf("mixed IPv6 rule %v", fr)
	}
	c35 := c
	c35.Version = "1.35.2-gke.100"
	res4, _, _ := r.Sync(c35, nodeList, []gkelb.Service{mixed}, made3)
	if err := res4["default/mix6"].Err; err == nil || !strings.Contains(err.Error(), "mixed-protocol IPv6 Services need GKE 1.36.2-gke.1498000") {
		t.Fatalf("mixed IPv6 on 1.35: %v", err)
	}

	// The legacy load balancers and a single-stack cluster refuse IPv6.
	tp := ext
	tp.RBS = false
	legacy := c
	legacy.Subsetting = false
	legacyILB := ilb
	for _, x := range []struct {
		c    gkelb.Cluster
		s    gkelb.Service
		want string
	}{
		{c, tp, "needs a backend service based load balancer"},
		{legacy, legacyILB, "needs GKE subsetting"},
		{cluster, ext, "the cluster is not dual-stack"},
	} {
		res, _, _ := r.Sync(x.c, nodeList, []gkelb.Service{x.s}, nil)
		if err := res[x.s.Key()].Err; err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s on %+v: %v, want %q", x.s.Key(), x.c.Subsetting, err, x.want)
		}
	}
	_, left, _ := r.Sync(c, nodeList, nil, append(append(made, made2...), made3...))
	if len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}
