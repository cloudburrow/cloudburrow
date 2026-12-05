package gkelb_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// dualStack2518 makes the fixture's subnet dual-stack with external IPv6
// and returns the dual-stack cluster.
func dualStack2518(t *testing.T, s *compute.Server) gkelb.Cluster {
	t.Helper()
	so := get(t, s, sub)
	if _, err := s.Call("PATCH", "proj", "regions/us-central1/subnetworks/sub", nil, map[string]any{"stackType": "IPV4_IPV6", "ipv6AccessType": "EXTERNAL",
		"fingerprint": so["fingerprint"]}); err != nil {
		t.Fatal(err)
	}
	c := cluster
	c.DualStack = true
	return c
}

// spec.loadBalancerIP never names an IPv6 address (#2518, ingress-gce's
// IPv4ToUse and IPv6ToUse, pkg/l4/address/to_use.go master 3b16d969d):
// an IPv6 one is the user's IPConfigurationError, on the IPv4 rule and
// the IPv6 rule alike, the internal load balancer's wrapped as
// EnsureInternalLoadBalancer wraps it; any loadBalancerIP on an
// IPv6-only Service is refused too; an IPv4 one on a dual-stack Service
// is the IPv4 rule's, the IPv6 rule's address being any.
func TestIPv6LoadBalancerIPRefused2518(t *testing.T) {
	s, _ := fixture(t)
	c := dualStack2518(t, s)
	r := &gkelb.Reconciler{API: s}
	const v6 = "2600:1900:4000:1::"
	const reason6 = `IP configuration error: "` + v6 + `" spec.loadBalancerIP does not support IPv6 addresses; reserve a static IPv6 address and set its name in the "networking.gke.io/load-balancer-ip-addresses" annotation instead`
	dual := svc2516("dual", "e1", 80)
	dual.RBS, dual.Families, dual.IP = true, []string{"IPv4", "IPv6"}, v6
	only6 := svc2516("only6", "e2", 81)
	only6.RBS, only6.Families, only6.IP = true, []string{"IPv6"}, v6
	ilb := svc2516("ilb", "e3", 82)
	ilb.Internal, ilb.Families, ilb.IP = true, []string{"IPv6"}, v6
	v4on6 := svc2516("v4on6", "e4", 83)
	v4on6.RBS, v4on6.Families, v4on6.IP = true, []string{"IPv6"}, "203.0.113.40"
	if _, err := s.Call(http.MethodPost, "proj", "regions/us-central1/addresses", nil, map[string]any{"name": "keep4"}); err != nil {
		t.Fatal(err)
	}
	ip4 := addresses(t, s)["keep4"]
	ok := svc2516("ok", "e5", 84)
	ok.RBS, ok.Families, ok.IP = true, []string{"IPv4", "IPv6"}, ip4
	res, _, _ := r.Sync(c, nodeList, []gkelb.Service{dual, only6, ilb, v4on6, ok}, nil)
	var ipc *gkelb.IPConfigurationError
	for _, k := range []string{"default/dual", "default/only6"} {
		err := res[k].Err
		if !errors.As(err, &ipc) || !gkelb.IsUserError(err) || err.Error() != reason6 {
			t.Errorf("%s: %v, want %q", k, err, reason6)
		}
		if len(res[k].Rules) != 0 {
			t.Errorf("%s: rules %v, want none", k, res[k].Rules)
		}
	}
	if err := res["default/ilb"].Err; !errors.As(err, &ipc) || !gkelb.IsUserError(err) ||
		err.Error() != "EnsureInternalLoadBalancer error: address.IPv6ToUse returned error: "+reason6 {
		t.Errorf("ilb: %v", err)
	}
	const reasonOnly6 = `IP configuration error: "203.0.113.40" spec.loadBalancerIP is not supported on IPv6-only Services (spec.ipFamilies: [IPv6]) because it can only specify an IPv4 address; remove spec.loadBalancerIP, or reserve a static IPv6 address and set its name in the "networking.gke.io/load-balancer-ip-addresses" annotation`
	if err := res["default/v4on6"].Err; !errors.As(err, &ipc) || err.Error() != reasonOnly6 {
		t.Errorf("v4on6: %v, want %q", err, reasonOnly6)
	}
	g := res["default/ok"]
	if g.Err != nil || len(g.IPs) != 2 || g.IPs[0] != ip4 || !strings.Contains(g.IPs[1], ":") {
		t.Fatalf("ok: %+v, want %s and an IPv6 address", g, ip4)
	}
	// The IPv4 static address annotation wins over an IPv6
	// loadBalancerIP on the IPv4 side (MixedStaticIP), and the IPv6 side
	// still refuses it.
	ann := svc2516("ann", "e6", 85)
	ann.RBS, ann.StaticIPNames, ann.IP = true, "keep4", v6
	res, _, _ = r.Sync(c, nodeList, []gkelb.Service{ann}, nil)
	if g := res["default/ann"]; g.Err != nil || g.IP != ip4 || len(g.Events) != 1 || g.Events[0].Reason != "MixedStaticIP" {
		t.Fatalf("ann: %+v", g)
	}
}

// A network tier change of an existing backend service based external
// Service (#2518, ingress-gce's HoldExternalIPv4): the old tier's rule is
// torn down, then the old rule's address, ephemeral and released with
// it, is asked for in the new tier; Compute Engine answers 400 (no
// resource of the project holds it), and address.Manager finds no
// address of that IP, the user's IPConfigurationError. The next sync
// takes a new address in the new tier.
func TestNetworkTierChange2518(t *testing.T) {
	s, _ := fixture(t)
	api := &counting{API: s}
	r := &gkelb.Reconciler{API: api}
	web := svc2516("web", "f1", 80)
	web.RBS, web.NetworkTier, web.NetworkTierSet = true, "Premium", true
	res, made, _ := r.Sync(cluster, nodeList, []gkelb.Service{web}, nil)
	g := res["default/web"]
	if g.Err != nil {
		t.Fatal(g.Err)
	}
	old := g.IP
	web.NetworkTier = "Standard"
	res, made, _ = r.Sync(cluster, nodeList, []gkelb.Service{web}, made)
	err := res["default/web"].Err
	var ipc *gkelb.IPConfigurationError
	want := `IP configuration error: "` + old + `" address not found. Check if the IP is valid and is reserved in your VPC.`
	if !errors.As(err, &ipc) || !gkelb.IsUserError(err) || err.Error() != want {
		t.Fatalf("the tier change: %v, want %q", err, want)
	}
	if _, err := s.Call(http.MethodGet, "proj", strings.TrimPrefix(g.Rule, "projects/proj/"), nil, nil); err == nil {
		t.Fatalf("the Premium rule %s is still there", g.Rule)
	}
	if a := addresses(t, s); len(a) != 0 {
		t.Fatalf("addresses %v after the failed sync, want none", a)
	}
	res, _, _ = r.Sync(cluster, nodeList, []gkelb.Service{web}, made)
	g2 := res["default/web"]
	if g2.Err != nil || g2.IP == "" {
		t.Fatalf("the next sync: %+v", g2)
	}
	if fr := get(t, s, g2.Rule); fr["networkTier"] != "STANDARD" || fr["IPAddress"] != g2.IP {
		t.Fatalf("the Standard rule %v", fr)
	}
	if a := addresses(t, s); len(a) != 0 {
		t.Fatalf("addresses %v after the next sync, want none", a)
	}
}

// The NetLB's IPv6 hold (#2518): a new address is reserved as a NETLB
// one; on a later sync the rule's own /96 is promoted under the rule's
// name (IN_USE by it, NETLB) and released, the rule keeping it.
func TestIPv6HoldEndpointType2518(t *testing.T) {
	s, _ := fixture(t)
	c := dualStack2518(t, s)
	var bodies []map[string]any
	api := &recording{API: s, posts: &bodies}
	r := &gkelb.Reconciler{API: api}
	web := svc2516("web6", "a7", 80)
	web.RBS, web.Families = true, []string{"IPv4", "IPv6"}
	res, made, _ := r.Sync(c, nodeList, []gkelb.Service{web}, nil)
	g := res["default/web6"]
	if g.Err != nil {
		t.Fatal(g.Err)
	}
	rule6 := g.Rules[1]
	name6 := rule6[strings.LastIndex(rule6, "/")+1:]
	var first map[string]any
	for _, b := range bodies {
		if b["name"] == name6 && b["ipVersion"] == "IPV6" {
			first = b
		}
	}
	if first == nil || first["ipv6EndpointType"] != "NETLB" {
		t.Fatalf("the first hold's reservation %v, want ipv6EndpointType NETLB", first)
	}
	bodies = bodies[:0]
	api.promoted = map[string]any{}
	res, _, _ = r.Sync(c, nodeList, []gkelb.Service{web}, made)
	if g2 := res["default/web6"]; g2.Err != nil || g2.IPs[1] != g.IPs[1] {
		t.Fatalf("second sync: %+v", g2)
	}
	p := api.promoted[name6]
	if p == nil {
		t.Fatalf("the rule's /96 was not promoted: %v", bodies)
	}
	pm := p.(map[string]any)
	if pm["status"] != "IN_USE" || pm["ipv6EndpointType"] != "NETLB" || pm["address"] != g.IPs[1] {
		t.Fatalf("the promoted address %v", pm)
	}
	if a := addresses(t, s); len(a) != 0 {
		t.Fatalf("addresses %v after the second sync, want none (released)", a)
	}
	if fr := get(t, s, rule6); fr["IPAddress"] != g.IPs[1]+"/96" {
		t.Fatalf("the IPv6 rule %v after the release", fr)
	}
}

// recording records each address insert's body and, once promoted is
// set, the address each insert made.
type recording struct {
	gkelb.API
	posts    *[]map[string]any
	promoted map[string]any
}

func (c *recording) Call(method, project, path string, query map[string][]string, body map[string]any) (map[string]any, error) {
	out, err := c.API.Call(method, project, path, query, body)
	if method == http.MethodPost && strings.HasSuffix(path, "/addresses") {
		*c.posts = append(*c.posts, body)
		if c.promoted != nil && err == nil {
			name, _ := body["name"].(string)
			if a, gerr := c.API.Call(http.MethodGet, project, path+"/"+name, nil, nil); gerr == nil {
				c.promoted[name] = a
			}
		}
	}
	return out, err
}
