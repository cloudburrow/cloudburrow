package gkelb_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
)

// apiErr is an API error with an HTTP status, as googleapi.Error is.
type apiErr struct {
	code         int
	reason, text string
}

func (e *apiErr) Error() string         { return e.text }
func (e *apiErr) Status() (int, string) { return e.code, e.reason }

// The cases of ingress-gce's pkg/l4/resources/user_error_test.go
// (kubernetes/ingress-gce master, read 2026-12-03), with Google's texts.
func TestIsUserError2503(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"network tier", &gkelb.NetworkTierError{Resource: "Forwarding rule (a)", Desired: "PREMIUM", Received: "STANDARD"}, true},
		{"unsupported network tier", &gkelb.UnsupportedNetworkTierError{Resource: "IPv6", Tier: "STANDARD"}, true},
		{"IP configuration", &gkelb.IPConfigurationError{IP: "1.2.3.4", Reason: "is in use"}, true},
		{"conflicting ports", &gkelb.ConflictingPortsConfigurationError{Ports: "80-80", Reason: "conflict"}, true},
		{"invalid subnet", &gkelb.InvalidSubnetConfigurationError{Project: "p", Subnet: "s"}, true},
		{"unsupported scheme", &gkelb.UnsupportedLoadBalancingSchemeError{Rule: "a", Scheme: "INTERNAL_MANAGED"}, true},
		{"unsupported protocol", &gkelb.UnsupportedProtocolError{Rule: "a", Protocol: "SCTP"}, true},
		{"firewall XPN", &gkelb.FirewallXPNError{Internal: errors.New("internal err"), Message: "message"}, true},
		{"spec check", gkelb.UserError{Err: errors.New("the Service has no ports")}, true},
		{"wrapped", fmt.Errorf("sync: %w", &gkelb.IPConfigurationError{IP: "1.2.3.4"}), true},
		{"constraint violation", &apiErr{http.StatusPreconditionFailed, "conditionNotMet",
			"Constraint constraints/compute.restrictLoadBalancerCreationForTypes violated for projects/..."}, true},
		{"org policy", &apiErr{http.StatusPreconditionFailed, "conditionNotMet", "Operation denied by org policy: [customConstraints/x]"}, true},
		{"constraint text with another status", &apiErr{http.StatusBadRequest, "invalid", "Constraint x violated"}, false},
		{"internal forwarding rule quota", &apiErr{http.StatusForbidden, "quotaExceeded",
			"QUOTA_EXCEEDED - Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded.  Limit: 500.0 globally."}, true},
		{"another quota", &apiErr{http.StatusForbidden, "quotaExceeded", "QUOTA_EXCEEDED - Quota 'STATIC_ADDRESSES' exceeded."}, false},
		{"IP out of range", &apiErr{http.StatusBadRequest, "invalid", "Requested internal IP address is outside the network/subnetwork range"}, true},
		{"IP space exhausted", &apiErr{http.StatusBadRequest, "ipSpaceExhausted",
			"IP_SPACE_EXHAUSTED_WITH_DETAILS - IP space of 'projects/...' is exhausted. Insufficient free IP addresses in the IP range '10.0.0.0/24'."}, true},
		{"firewall ports limit", &apiErr{http.StatusRequestEntityTooLarge, "invalid",
			"Value for field 'resource.allowed[0].ports' is too large: maximum size 100 element(s); actual size 120."}, true},
		{"server error", &apiErr{http.StatusServiceUnavailable, "backendError", "backend unavailable"}, false},
		{"plain", errors.New("IP_SPACE_EXHAUSTED"), false},
		{"nil", nil, false},
	} {
		if got := gkelb.IsUserError(c.err); got != c.want {
			t.Errorf("%s: IsUserError = %v, want %v", c.name, got, c.want)
		}
	}
}

// A forwarding rule refused because its address is in use is the
// user's IPConfigurationError for ingress-gce's L4 controllers
// (ensureIPv4ForwardingRule), with the text each one writes, and stays
// the API's error for the service controller's legacy load balancers.
func TestAddressInUseIsAUserError2503(t *testing.T) {
	s, _ := fixture(t)
	r := &gkelb.Reconciler{API: s}
	// A static external address, and an internal one.
	if _, err := s.Call(http.MethodPost, cluster.Project, "regions/us-central1/addresses", nil, map[string]any{"name": "vip"}); err != nil {
		t.Fatal(err)
	}
	a, err := s.Call(http.MethodGet, cluster.Project, "regions/us-central1/addresses/vip", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ext := fmt.Sprint(a["address"])
	if _, err := s.Call(http.MethodPost, cluster.Project, "regions/us-central1/addresses", nil,
		map[string]any{"name": "ivip", "addressType": "INTERNAL", "subnetwork": sub}); err != nil {
		t.Fatal(err)
	}
	a, err = s.Call(http.MethodGet, cluster.Project, "regions/us-central1/addresses/ivip", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	in := fmt.Sprint(a["address"])
	mk := func(name, uid string, port int, ip string, rbs, internal bool) gkelb.Service {
		return gkelb.Service{Namespace: "default", Name: name, UID: "6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f" + uid, RBS: rbs, Internal: internal, IP: ip,
			Ports: []gkelb.Port{{Protocol: "TCP", Port: port, NodePort: 30000 + port}}}
	}
	svcs := []gkelb.Service{
		mk("e1", "a1", 80, ext, true, false), mk("e2", "a2", 80, ext, true, false), // external: the second on the same port
		mk("i1", "b1", 81, in, false, true), mk("i2", "b2", 82, in, false, true), // internal: any second rule
	}
	res, _, _ := r.Sync(cluster, nodeList, svcs, nil)
	if res["default/e1"].Err != nil || res["default/i1"].Err != nil {
		t.Fatalf("first Services: %v, %v", res["default/e1"].Err, res["default/i1"].Err)
	}
	e2 := res["default/e2"].Err
	if want := `IP configuration error: "` + ext + `" Specified IP address is in-use and would result in a conflict.`; e2 == nil || e2.Error() != want || !gkelb.IsUserError(e2) {
		t.Errorf("external: %v (user error %v), want %q", e2, gkelb.IsUserError(e2), want)
	}
	i2 := res["default/i2"].Err
	if want := `IP configuration error: "` + in + `" googleapi: Error 409: IP_IN_USE_BY_ANOTHER_RESOURCE - IP '` + in +
		`' is already being used by another resource., resourceInUseByAnotherResource`; i2 == nil || i2.Error() != want || !gkelb.IsUserError(i2) {
		t.Errorf("internal: %v (user error %v), want %q", i2, gkelb.IsUserError(i2), want)
	}
	// A legacy (target pool) Service on the external address's port:
	// the service controller has no user errors, and its text is the API's.
	tp := mk("tp", "c1", 80, ext, false, false)
	res, _, _ = r.Sync(cluster, nodeList, append(svcs, tp), nil)
	if e := res["default/tp"].Err; e == nil || gkelb.IsUserError(e) || !strings.HasPrefix(e.Error(), "create projects/") ||
		!strings.Contains(e.Error(), "Specified IP address is in-use and would result in a conflict.") {
		t.Errorf("legacy: %v (user error %v)", e, gkelb.IsUserError(e))
	}
}
