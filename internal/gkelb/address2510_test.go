package gkelb_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
)

// addresses are the region's addresses: name -> address.
func addresses(t *testing.T, api gkelb.API) map[string]string {
	t.Helper()
	out, err := api.Call(http.MethodGet, cluster.Project, "regions/us-central1/addresses", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	l, _ := out["items"].([]any)
	for _, e := range l {
		a, _ := e.(map[string]any)
		m[fmt.Sprint(a["name"])] = fmt.Sprint(a["address"])
	}
	return m
}

// The address manager (#2510, ingress-gce's address.Manager): an
// internal Service's loadBalancerIP may be any free address of the
// subnet, reserved for the sync and released after it, the rule keeping
// it; one outside the subnet cannot be reserved, is no address of the
// user's, and is the user's IPConfigurationError "address not found";
// the user's own address is used and never released; a Service without
// loadBalancerIP keeps its rule's address.
func TestAddressManagerHoldsAndReleases2510(t *testing.T) {
	s, _ := fixture(t)
	api := &counting{API: s}
	r := &gkelb.Reconciler{API: api}
	mk := func(name, uid string, port int, ip string, rbs, internal bool) gkelb.Service {
		return gkelb.Service{Namespace: "default", Name: name, UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f" + uid, RBS: rbs, Internal: internal, IP: ip,
			Ports: []gkelb.Port{{Protocol: "TCP", Port: port, NodePort: 30000 + port}}}
	}
	if _, err := s.Call(http.MethodPost, cluster.Project, "regions/us-central1/addresses", nil, map[string]any{"name": "user-vip"}); err != nil {
		t.Fatal(err)
	}
	userIP := addresses(t, s)["user-vip"]
	svcs := []gkelb.Service{
		mk("in", "a1", 80, "10.0.0.77", false, true), // unreserved, in sub's 10.0.0.0/24
		mk("out", "a2", 81, "10.9.0.5", false, true), // outside the subnet
		mk("eph", "a3", 82, "", false, true),         // ephemeral
		mk("user", "a4", 83, userIP, true, false),    // the user's external address
		mk("rbs", "a5", 84, "", true, false),         // ephemeral external
	}
	res, _, _ := r.Sync(cluster, nodeList, svcs, nil)
	for _, k := range []string{"default/in", "default/eph", "default/user", "default/rbs"} {
		if res[k].Err != nil {
			t.Fatalf("%s: %v", k, res[k].Err)
		}
	}
	if got := res["default/in"].IP; got != "10.0.0.77" {
		t.Errorf("in: address %s, want 10.0.0.77", got)
	}
	if got := res["default/user"].IP; got != userIP {
		t.Errorf("user: address %s, want %s", got, userIP)
	}
	err := res["default/out"].Err
	var ipc *gkelb.IPConfigurationError
	want := `EnsureInternalLoadBalancer error: addrMgr.HoldAddress() returned error IP configuration error: "10.9.0.5" address not found. Check if the IP is valid and is reserved in your VPC.`
	if err == nil || err.Error() != want || !errors.As(err, &ipc) || !gkelb.IsUserError(err) {
		t.Errorf("out: %v (user error %v), want %q", err, gkelb.IsUserError(err), want)
	}
	// Only the user's address is left reserved: every hold was released.
	if a := addresses(t, s); len(a) != 1 || a["user-vip"] != userIP {
		t.Errorf("addresses after the sync: %v, want only user-vip", a)
	}
	// The user's address is never deleted; the others are reserved again
	// at their rules' addresses and released.
	for _, w := range api.writes {
		if strings.Contains(w, "/addresses/user-vip") {
			t.Errorf("the user's address was written: %s", w)
		}
	}
	first := map[string]string{}
	for k, v := range res {
		first[k] = v.IP
	}
	res, _, _ = r.Sync(cluster, nodeList, svcs, nil)
	for _, k := range []string{"default/in", "default/eph", "default/user", "default/rbs"} {
		if res[k].Err != nil || res[k].IP != first[k] {
			t.Errorf("%s again: %s, %v; want %s", k, res[k].IP, res[k].Err, first[k])
		}
	}
	if a := addresses(t, s); len(a) != 1 {
		t.Errorf("addresses after the second sync: %v", a)
	}
}

// Compute Engine's side (#2510): an internal forwarding rule takes an
// unreserved address of its subnet, refuses one outside it with Google's
// 400 (IsIPOutOfRangeError) and one in use with 409; a rule's ephemeral
// address is promoted by an address insert naming it, internal or
// external, and an address already reserved is a 400.
func TestInternalRuleAddressAndPromotion2510(t *testing.T) {
	s, _ := fixture(t)
	call := func(method, path string, body map[string]any) (map[string]any, error) {
		return s.Call(method, cluster.Project, path, nil, body)
	}
	if _, err := call("POST", "regions/us-central1/backendServices", map[string]any{"name": "bs", "loadBalancingScheme": "INTERNAL",
		"protocol": "TCP", "network": nw}); err != nil {
		t.Fatal(err)
	}
	rule := func(name, ip string) error {
		_, err := call("POST", "regions/us-central1/forwardingRules", map[string]any{"name": name, "loadBalancingScheme": "INTERNAL",
			"backendService": "projects/proj/regions/us-central1/backendServices/bs", "network": nw, "subnetwork": sub, "IPAddress": ip,
			"ports": []any{"80"}, "IPProtocol": "TCP"})
		return err
	}
	if err := rule("in", "10.0.0.40"); err != nil {
		t.Fatalf("an unreserved address of the subnet: %v", err)
	}
	if o, _ := call("GET", "regions/us-central1/forwardingRules/in", nil); fmt.Sprint(o["IPAddress"]) != "10.0.0.40" {
		t.Errorf("rule in: %v", o["IPAddress"])
	}
	err := rule("out", "10.24.120.53")
	if code(err) != 400 {
		t.Errorf("outside the subnet: status %d, want 400", code(err))
	}
	if want := "Invalid value for field 'resource.ipAddress': '10.24.120.53'. Requested internal IP address is outside the network/subnetwork range."; err == nil ||
		!strings.Contains(err.Error(), want) || !gkelb.IsIPOutOfRangeError(err) {
		t.Errorf("outside the subnet: %v, want 400 %q", err, want)
	}
	if err := rule("again", "10.0.0.40"); code(err) != 409 || !strings.HasPrefix(err.Error(), "IP_IN_USE_BY_ANOTHER_RESOURCE") {
		t.Errorf("an address in use: %v, want 409 IP_IN_USE_BY_ANOTHER_RESOURCE", err)
	}
	// Promotion of the rule's ephemeral address, then its release: the
	// rule keeps it.
	if _, err := call("POST", "regions/us-central1/addresses", map[string]any{"name": "p", "addressType": "INTERNAL", "subnetwork": sub,
		"address": "10.0.0.40"}); err != nil {
		t.Fatalf("promote: %v", err)
	}
	if a, _ := call("GET", "regions/us-central1/addresses/p", nil); fmt.Sprint(a["status"]) != "IN_USE" ||
		fmt.Sprint(a["users"]) != "[projects/proj/regions/us-central1/forwardingRules/in]" {
		t.Errorf("promoted address: %v %v", a["status"], a["users"])
	}
	if _, err := call("DELETE", "regions/us-central1/addresses/p", nil); err != nil {
		t.Fatalf("release: %v", err)
	}
	if o, _ := call("GET", "regions/us-central1/forwardingRules/in", nil); fmt.Sprint(o["IPAddress"]) != "10.0.0.40" {
		t.Errorf("rule in after the release: %v", o["IPAddress"])
	}
	// External: a reserved address cannot be reserved again.
	if _, err := call("POST", "regions/us-central1/addresses", map[string]any{"name": "x"}); err != nil {
		t.Fatal(err)
	}
	a, _ := call("GET", "regions/us-central1/addresses/x", nil)
	if _, err := call("POST", "regions/us-central1/addresses", map[string]any{"name": "y", "address": a["address"]}); code(err) != 400 {
		t.Errorf("an external address reserved twice: %v, want 400", err)
	}
}

// code is an API error's HTTP status.
func code(err error) int {
	var s interface{ Status() (int, string) }
	if errors.As(err, &s) {
		c, _ := s.Status()
		return c
	}
	return 0
}
