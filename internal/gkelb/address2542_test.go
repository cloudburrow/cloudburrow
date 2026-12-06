package gkelb_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
)

// The GKE subsetting internal load balancer's IPv6 hold (#2542,
// L4.EnsureInternalLoadBalancer, pkg/l4/resources/l4.go, ingress-gce
// master 3b16d969d): an INTERNAL Premium address manager of the IPv6
// rule's name on the Service's subnet reserves a new /96 (ipVersion IPV6,
// no ipv6EndpointType) and releases it once the rule holds it; a later
// sync promotes the rule's own /96 (address and prefixLength 96, the
// subnet kept) IN_USE by the rule and releases it, the rule keeping its
// address. A dual-stack Service holds the IPv4 address first, then the
// IPv6 one, before any rule is made.
func TestILBIPv6Hold2542(t *testing.T) {
	s, _ := fixture(t)
	must := func(method, path string, body map[string]any) {
		t.Helper()
		if _, err := s.Call(method, "proj", path, nil, body); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	must("PATCH", "global/networks/vpc", map[string]any{"enableUlaInternalIpv6": true})
	must("POST", "regions/us-central1/subnetworks", map[string]any{"name": "sub6", "network": nw,
		"ipCidrRange": "10.1.0.0/24", "stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"})
	c := cluster
	c.DualStack = true
	var bodies []map[string]any
	api := &recording{API: s, posts: &bodies}
	r := &gkelb.Reconciler{API: api}
	n := gkelb.NewL4Namer(c.KubeSystemUID)
	ilb := gkelb.Service{Namespace: "default", Name: "ilb6", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f81", Internal: true, Subnet: "sub6",
		Families: []string{"IPv4", "IPv6"}, Ports: []gkelb.Port{{Protocol: "TCP", Port: 80, NodePort: 30081}}}
	res, made, _ := r.Sync(c, nodeList, []gkelb.Service{ilb}, nil)
	g := res["default/ilb6"]
	if g.Err != nil {
		t.Fatal(g.Err)
	}
	name4, name6 := n.ForwardingRule("default", "ilb6", "TCP"), n.IPv6ForwardingRule("default", "ilb6", "TCP")
	if len(bodies) != 2 || bodies[0]["name"] != name4 || bodies[1]["name"] != name6 {
		t.Fatalf("the holds' reservations %v, want %s then %s", bodies, name4, name6)
	}
	b6 := bodies[1]
	if b6["ipVersion"] != "IPV6" || b6["addressType"] != "INTERNAL" || !strings.HasSuffix(str(b6["subnetwork"]), "/subnetworks/sub6") ||
		b6["ipv6EndpointType"] != nil || b6["networkTier"] != nil || b6["address"] != nil {
		t.Fatalf("the IPv6 hold's reservation %v", b6)
	}
	if len(g.IPs) != 2 || !strings.Contains(g.IPs[1], ":") {
		t.Fatalf("ilb6: %+v", g)
	}
	rule6 := "projects/proj/regions/us-central1/forwardingRules/" + name6
	if fr := get(t, s, rule6); fr["IPAddress"] != g.IPs[1]+"/96" || fr["loadBalancingScheme"] != "INTERNAL" {
		t.Fatalf("the IPv6 rule %v", fr)
	}
	if a := addresses(t, s); len(a) != 0 {
		t.Fatalf("addresses %v after the first sync, want none (released)", a)
	}

	bodies = bodies[:0]
	api.promoted = map[string]any{}
	res, _, _ = r.Sync(c, nodeList, []gkelb.Service{ilb}, made)
	if g2 := res["default/ilb6"]; g2.Err != nil || g2.IPs[1] != g.IPs[1] || g2.IPs[0] != g.IPs[0] {
		t.Fatalf("second sync: %+v, want %v", g2, g.IPs)
	}
	p, _ := api.promoted[name6].(map[string]any)
	if p == nil {
		t.Fatalf("the rule's /96 was not promoted: %v", bodies)
	}
	if p["status"] != "IN_USE" || p["address"] != g.IPs[1] || p["prefixLength"] != 96.0 || p["addressType"] != "INTERNAL" ||
		p["purpose"] != "GCE_ENDPOINT" || p["ipv6EndpointType"] != nil {
		t.Fatalf("the promoted address %v", p)
	}
	if u, _ := p["users"].([]any); len(u) != 1 || !strings.HasSuffix(str(u[0]), rule6) {
		t.Fatalf("the promoted address %v", p)
	}
	if a := addresses(t, s); len(a) != 0 {
		t.Fatalf("addresses %v after the second sync, want none (released)", a)
	}
	if fr := get(t, s, rule6); fr["IPAddress"] != g.IPs[1]+"/96" {
		t.Fatalf("the IPv6 rule %v after the release", fr)
	}

	// The IPv6 hold's failure is wrapped as EnsureInternalLoadBalancer
	// wraps it, and no rule of a new Service is made: an annotated
	// address of the wrong type (EXTERNAL) is the user's.
	so := get(t, s, sub)
	must("PATCH", "regions/us-central1/subnetworks/sub", map[string]any{"stackType": "IPV4_IPV6", "ipv6AccessType": "EXTERNAL",
		"fingerprint": so["fingerprint"]})
	must("POST", "regions/us-central1/addresses", map[string]any{"name": "ext6", "addressType": "EXTERNAL", "ipVersion": "IPV6",
		"ipv6EndpointType": "NETLB", "subnetwork": sub})
	bad := gkelb.Service{Namespace: "default", Name: "bad6", UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f82", Internal: true, Subnet: "sub6",
		Families: []string{"IPv6"}, StaticIPNames: "ext6", Ports: []gkelb.Port{{Protocol: "TCP", Port: 81, NodePort: 30082}}}
	res, _, _ = r.Sync(c, nodeList, []gkelb.Service{bad}, nil)
	err := res["default/bad6"].Err
	var ipc *gkelb.IPConfigurationError
	if !errors.As(err, &ipc) || !strings.HasPrefix(err.Error(), "EnsureInternalLoadBalancer error: ipv6AddrMgr.HoldAddress() returned error reserved address (\"ext6\") is not valid, err: ") ||
		!strings.Contains(err.Error(), `address type mismatch, expected "INTERNAL", actual: "EXTERNAL"`) {
		t.Fatalf("bad6: %v", err)
	}
	if _, err := s.Call(http.MethodGet, "proj", "regions/us-central1/forwardingRules/"+n.IPv6ForwardingRule("default", "bad6", "TCP"), nil, nil); err == nil {
		t.Fatal("bad6's IPv6 rule was made")
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}
