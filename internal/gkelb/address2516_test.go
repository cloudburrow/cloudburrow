package gkelb_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
)

func svc2516(name, uid string, port int) gkelb.Service {
	return gkelb.Service{Namespace: "default", Name: name, UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f" + uid,
		Ports: []gkelb.Port{{Protocol: "TCP", Port: port, NodePort: 30000 + port}}}
}

// The static IP name annotation (#2516, ingress-gce's IPv4ToUse and
// annotations.addressFromAnnotation): a backend service based external
// Service takes the named address, which is never released; with
// spec.loadBalancerIP as well it records MixedStaticIP; a name that is no
// address name is the user's ErrInvalidStaticIPName; a name with no
// address is skipped.
func TestStaticIPNameAnnotation2516(t *testing.T) {
	s, _ := fixture(t)
	api := &counting{API: s}
	r := &gkelb.Reconciler{API: api}
	if _, err := s.Call(http.MethodPost, cluster.Project, "regions/us-central1/addresses", nil, map[string]any{"name": "web-ip"}); err != nil {
		t.Fatal(err)
	}
	ip := addresses(t, s)["web-ip"]
	named := svc2516("named", "b1", 80)
	named.RBS, named.StaticIPNames = true, "missing-ip, web-ip"
	mixed := svc2516("mixed", "b2", 81)
	mixed.RBS, mixed.StaticIPNames, mixed.IP = true, "web-ip", ip
	bad := svc2516("bad", "b3", 82)
	bad.RBS, bad.StaticIPNames = true, "Web_IP"
	gone := svc2516("gone", "b4", 83)
	gone.RBS, gone.StaticIPNames = true, "no-such-ip"
	res, _, _ := r.Sync(cluster, nodeList, []gkelb.Service{named, bad, gone}, nil)
	if g := res["default/named"]; g.Err != nil || g.IP != ip || len(g.Events) != 0 {
		t.Fatalf("named: %+v, want %s and no Event", g, ip)
	}
	if g := res["default/gone"]; g.Err != nil || g.IP == "" || g.IP == ip {
		t.Fatalf("gone: %+v, want an ephemeral address", g)
	}
	err := res["default/bad"].Err
	if !errors.Is(err, gkelb.ErrInvalidStaticIPName) || !gkelb.IsUserError(err) ||
		!strings.Contains(err.Error(), `invalid static IP address name: "Web_IP" in annotation networking.gke.io/load-balancer-ip-addresses: must be the name of a static address reserved in GCP.`) {
		t.Fatalf("bad: %v (user error %v)", err, gkelb.IsUserError(err))
	}
	for _, w := range api.writes {
		if strings.Contains(w, "/addresses/web-ip") {
			t.Fatalf("the user's address was written: %s", w)
		}
	}
	if a := addresses(t, s); len(a) != 1 || a["web-ip"] != ip {
		t.Fatalf("addresses %v, want only web-ip", a)
	}
	// The same address named by the annotation and loadBalancerIP: the
	// Event, and the address. (The rule of "named" holds it, so it goes
	// first.)
	res, _, _ = r.Sync(cluster, nodeList, []gkelb.Service{mixed}, nil)
	want := gkelb.Event{Type: "Normal", Reason: "MixedStaticIP",
		Message: `Found both .Spec.LoadBalancerIP and "networking.gke.io/load-balancer-ip-addresses" annotation. Consider using annotation only.`}
	if g := res["default/mixed"]; g.Err != nil || g.IP != ip || len(g.Events) != 1 || g.Events[0] != want {
		t.Fatalf("mixed: %+v", g)
	}
}

// The network tier annotation (#2516): a backend service based external
// Service's rule and address are in the annotation's tier, steady over a
// second sync; a user's address in the other tier is the user's
// NetworkTierError; IPv6 in Standard is the user's
// UnsupportedNetworkTierError.
func TestNetworkTierAnnotation2516(t *testing.T) {
	s, _ := fixture(t)
	r := &gkelb.Reconciler{API: s}
	web := svc2516("web", "c1", 80)
	web.RBS, web.NetworkTier, web.NetworkTierSet = true, "Standard", true
	res, made, _ := r.Sync(cluster, nodeList, []gkelb.Service{web}, nil)
	g := res["default/web"]
	if g.Err != nil {
		t.Fatal(g.Err)
	}
	if fr := get(t, s, g.Rule); fr["networkTier"] != "STANDARD" {
		t.Fatalf("rule %v, want STANDARD", fr)
	}
	if a := addresses(t, s); len(a) != 0 {
		t.Fatalf("addresses %v after the sync, want none", a)
	}
	// A second sync keeps the Standard rule and its address.
	res, made, _ = r.Sync(cluster, nodeList, []gkelb.Service{web}, made)
	if g2 := res["default/web"]; g2.Err != nil || g2.IP != g.IP || get(t, s, g2.Rule)["networkTier"] != "STANDARD" {
		t.Fatalf("second sync: %+v", g2)
	}
	// A user's Standard address asked for in Premium.
	if _, err := s.Call(http.MethodPost, cluster.Project, "regions/us-central1/addresses", nil, map[string]any{"name": "std", "networkTier": "STANDARD"}); err != nil {
		t.Fatal(err)
	}
	user := svc2516("user", "c2", 81)
	user.RBS, user.IP, user.NetworkTier, user.NetworkTierSet = true, addresses(t, s)["std"], "Premium", true
	res, _, _ = r.Sync(cluster, nodeList, []gkelb.Service{web, user}, made)
	var nt *gkelb.NetworkTierError
	if err := res["default/user"].Err; !errors.As(err, &nt) || !gkelb.IsUserError(err) {
		t.Fatalf("user: %v, want a NetworkTierError", err)
	}
}

// IPv6 in Standard tier is refused (ingress-gce's
// L4NetLB.ensureIPv6ForwardingRule), and the NetLB's IPv6 address is
// held: reserved under the rule's name, released after, the rule keeping
// it over a second sync; an IPv6 address the annotation names is the
// rule's and stays reserved (#2516).
func TestIPv6Hold2516(t *testing.T) {
	s, _ := fixture(t)
	so := get(t, s, sub)
	if _, err := s.Call("PATCH", "proj", "regions/us-central1/subnetworks/sub", nil, map[string]any{"stackType": "IPV4_IPV6", "ipv6AccessType": "EXTERNAL",
		"fingerprint": so["fingerprint"]}); err != nil {
		t.Fatal(err)
	}
	c := cluster
	c.DualStack = true
	api := &counting{API: s}
	r := &gkelb.Reconciler{API: api}
	web := svc2516("web6", "d1", 80)
	web.RBS, web.Families = true, []string{"IPv4", "IPv6"}
	res, made, _ := r.Sync(c, nodeList, []gkelb.Service{web}, nil)
	g := res["default/web6"]
	if g.Err != nil {
		t.Fatal(g.Err)
	}
	rule6 := g.Rules[1]
	held := false
	for _, w := range api.writes {
		held = held || w == "DELETE regions/us-central1/addresses/"+rule6[strings.LastIndex(rule6, "/")+1:]
	}
	if !held {
		t.Fatalf("the IPv6 address was not held and released: %v", api.writes)
	}
	if a := addresses(t, s); len(a) != 0 {
		t.Fatalf("addresses %v after the sync, want none", a)
	}
	ip6 := g.IPs[1]
	res, made, _ = r.Sync(c, nodeList, []gkelb.Service{web}, made)
	if g2 := res["default/web6"]; g2.Err != nil || g2.IPs[1] != ip6 {
		t.Fatalf("second sync: %+v, want %s", g2, ip6)
	}
	// The annotation's IPv6 address.
	if _, err := s.Call(http.MethodPost, "proj", "regions/us-central1/addresses", nil, map[string]any{"name": "web6-v6", "ipVersion": "IPV6", "ipv6EndpointType": "NETLB",
		"subnetwork": sub}); err != nil {
		t.Fatal(err)
	}
	want := strings.Split(addresses(t, s)["web6-v6"], "/")[0]
	web.StaticIPNames = "web6-v6"
	res, made, _ = r.Sync(c, nodeList, []gkelb.Service{web}, made)
	if g3 := res["default/web6"]; g3.Err != nil || g3.IPs[1] != want {
		t.Fatalf("annotated: %+v, want %s", g3, want)
	}
	if a := addresses(t, s); len(a) != 1 || a["web6-v6"] == "" {
		t.Fatalf("addresses %v, want web6-v6 alone", a)
	}
	std := svc2516("std6", "d2", 81)
	std.RBS, std.Families, std.NetworkTier, std.NetworkTierSet = true, []string{"IPv4", "IPv6"}, "Standard", true
	res, _, _ = r.Sync(c, nodeList, []gkelb.Service{web, std}, made)
	err := res["default/std6"].Err
	var unt *gkelb.UnsupportedNetworkTierError
	if !errors.As(err, &unt) || !gkelb.IsUserError(err) || !strings.Contains(err.Error(), "Network tier Standard is not supported for IPv6 External Load Balancer") {
		t.Fatalf("Standard IPv6: %v", err)
	}
}

// The target pool load balancer's static IP (#2516, cloud-provider's
// ensureExternalLoadBalancer): its ephemeral address is promoted under
// the load balancer's name and released once the rule holds it; a
// requested loadBalancerIP must be the user's static address, which is
// never released, in the Service's tier, or the rule's own; the network
// tier annotation sets the rule's tier, and an unknown value is an error.
func TestTargetPoolStaticIP2516(t *testing.T) {
	s, _ := fixture(t)
	api := &counting{API: s}
	r := &gkelb.Reconciler{API: api}
	if _, err := s.Call(http.MethodPost, cluster.Project, "regions/us-central1/addresses", nil, map[string]any{"name": "tp-ip"}); err != nil {
		t.Fatal(err)
	}
	userIP := addresses(t, s)["tp-ip"]
	eph := svc2516("eph", "1e", 80)
	user := svc2516("user", "2e", 81)
	user.IP = userIP
	stray := svc2516("stray", "3e", 82)
	stray.IP = "203.0.113.9"
	std := svc2516("std", "4e", 83)
	std.NetworkTier, std.NetworkTierSet = "Standard", true
	odd := svc2516("odd", "5e", 84)
	odd.NetworkTier, odd.NetworkTierSet = "Gold", true
	all := []gkelb.Service{eph, user, stray, std, odd}
	res, made, _ := r.Sync(cluster, nodeList, all, nil)
	for _, k := range []string{"default/eph", "default/user", "default/std"} {
		if res[k].Err != nil || res[k].Mode != gkelb.ModeNetLBTargetPool {
			t.Fatalf("%s: %+v", k, res[k])
		}
	}
	if res["default/user"].IP != userIP {
		t.Fatalf("user: %s, want %s", res["default/user"].IP, userIP)
	}
	if fr := get(t, s, res["default/std"].Rule); fr["networkTier"] != "STANDARD" {
		t.Fatalf("std rule %v", fr)
	}
	if err := res["default/stray"].Err; err == nil || err.Error() != `requested ip "203.0.113.9" is neither static nor assigned to the LB` {
		t.Fatalf("stray: %v", err)
	}
	if err := res["default/odd"].Err; err == nil || err.Error() != `unsupported network tier: "Gold"` {
		t.Fatalf("odd: %v", err)
	}
	if a := addresses(t, s); len(a) != 1 || a["tp-ip"] != userIP {
		t.Fatalf("addresses %v, want tp-ip alone", a)
	}
	ephName := gkelb.LegacyName(eph.UID)
	promoted := false
	for _, w := range api.writes {
		if strings.Contains(w, "/addresses/tp-ip") {
			t.Fatalf("the user's address was written: %s", w)
		}
		promoted = promoted || w == "DELETE regions/us-central1/addresses/"+ephName
	}
	if !promoted {
		t.Fatalf("eph's address was not reserved and released: %v", api.writes)
	}
	// Steady: the same address over a second sync.
	// Each sync reserves the rule's address again and releases it, as
	// ensureStaticIP does, so it is there for a moment.
	ip := res["default/eph"].IP
	api.writes = nil
	res, _, _ = r.Sync(cluster, nodeList, all, made)
	reserved, released := false, false
	for _, w := range api.writes {
		reserved = reserved || w == "POST regions/us-central1/addresses"
		released = released || w == "DELETE regions/us-central1/addresses/"+ephName
	}
	if !reserved || !released {
		t.Fatalf("the second sync did not reserve and release eph's address: %v", api.writes)
	}
	if a := addresses(t, s); len(a) != 1 {
		t.Fatalf("addresses %v after the second sync, want tp-ip alone", a)
	}
	if res["default/eph"].IP != ip {
		t.Fatalf("eph's address moved: %s, then %s", ip, res["default/eph"].IP)
	}
	// A user's address in the other tier.
	user.NetworkTier, user.NetworkTierSet = "Standard", true
	res, _, _ = r.Sync(cluster, nodeList, []gkelb.Service{user}, nil)
	if err := res["default/user"].Err; err == nil || err.Error() != fmt.Sprintf("requested IP %q belongs to the Premium network tier; expected Standard", userIP) {
		t.Fatalf("user in Standard: %v", err)
	}
}
