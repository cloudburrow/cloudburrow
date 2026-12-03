package compute

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/servicedirectory"
)

// TestForwardingRuleSDChecks (#2357 round 3): with an authorizer set,
// each registering insert and delete over the JSON API asks it for the
// Service Directory and Cloud DNS permissions Google's pages list, on
// the resources the Service Directory API checks them on; a denial stops
// the call before anything is made or deleted.
func TestForwardingRuleSDChecks(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	sd, _ := servicedirectory.New(servicedirectory.Options{})
	fake := &testSD{sd: sd, zones: map[string]string{}}
	s.UseServiceDirectory(fake)
	const p, region = "p", "us-central1"
	var asked [][]SDCheck
	deny := ""
	s.UseSDAuthorizer(func(w http.ResponseWriter, r *http.Request, checks []SDCheck) bool {
		asked = append(asked, checks)
		for _, c := range checks {
			if c.Permission == deny {
				w.WriteHeader(http.StatusForbidden)
				return false
			}
		}
		return true
	})
	do := func(method, path string, body obj) int {
		t.Helper()
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		r := httptest.NewRequest(method, Prefix+"projects/"+p+"/"+path, bytes.NewReader(b))
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	must := func(method, path string, body obj) {
		t.Helper()
		if code := do(method, path, body); code != 200 {
			t.Fatalf("%s %s: %d", method, path, code)
		}
	}
	last := func() []SDCheck {
		if len(asked) == 0 {
			return nil
		}
		out := asked[len(asked)-1]
		asked = nil
		return out
	}
	must("POST", "global/networks", obj{"name": "net", "autoCreateSubnetworks": true})
	if len(asked) != 0 {
		t.Fatalf("a network asked %v", asked)
	}
	if _, err := sd.CreateNamespace("projects/p/locations/"+region, "ns", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sd.CreateService("projects/p/locations/"+region+"/namespaces/ns", "web", nil); err != nil {
		t.Fatal(err)
	}
	must("POST", "regions/"+region+"/backendServices", obj{"name": "bs", "protocol": "TCP", "loadBalancingScheme": "INTERNAL", "network": "global/networks/net"})
	svc := "projects/p/locations/" + region + "/namespaces/ns/services/web"
	ilb := obj{"name": "ilb", "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP", "ports": []any{"80"},
		"network": "global/networks/net", "backendService": "projects/p/regions/" + region + "/backendServices/bs",
		"serviceDirectoryRegistrations": []any{obj{"namespace": "ns", "service": "web"}}}

	// A load balancer's rule: endpoints.create on its service.
	deny = "servicedirectory.endpoints.create"
	if code := do("POST", "regions/"+region+"/forwardingRules", ilb); code != 403 {
		t.Fatalf("denied endpoints.create: %d", code)
	}
	if got := last(); !reflect.DeepEqual(got, []SDCheck{{"servicedirectory.endpoints.create", svc}}) {
		t.Fatalf("an internal rule's checks = %v", got)
	}
	if _, eps, _ := sd.Resolve(svc); len(eps) != 0 {
		t.Fatalf("a denied rule registered %v", eps)
	}
	deny = ""
	must("POST", "regions/"+region+"/forwardingRules", ilb)
	asked = nil
	deny = "servicedirectory.endpoints.delete"
	if code := do("DELETE", "regions/"+region+"/forwardingRules/ilb", nil); code != 403 {
		t.Fatalf("denied endpoints.delete: %d", code)
	}
	if got := last(); !reflect.DeepEqual(got, []SDCheck{{"servicedirectory.endpoints.delete", svc}}) {
		t.Fatalf("an internal rule's deletion's checks = %v", got)
	}
	deny = ""
	must("DELETE", "regions/"+region+"/forwardingRules/ilb", nil)
	// A rule without a registration asks nothing.
	plain := obj{"name": "plain", "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP", "ports": []any{"80"},
		"network": "global/networks/net", "backendService": "projects/p/regions/" + region + "/backendServices/bs"}
	asked = nil
	must("POST", "regions/"+region+"/forwardingRules", plain)
	if len(asked) != 0 {
		t.Fatalf("an unregistered rule asked %v", asked)
	}

	// Endpoints for Google APIs: the network's first makes the namespace
	// and the zone, its second only services.
	netID := str(s.res["projects/p/global/networks/net"], "id")
	for _, a := range []obj{{"name": "a1", "address": "10.250.0.5"}, {"name": "a2", "address": "10.250.0.6"}} {
		a["addressType"], a["purpose"], a["network"] = "INTERNAL", "PRIVATE_SERVICE_CONNECT", "global/networks/net"
		must("POST", "global/addresses", a)
	}
	ns := "projects/p/locations/us-central1/namespaces/goog-psc-net-" + netID
	network := "projects/p/global/networks/net"
	asked = nil
	deny = "dns.networks.bindPrivateDNSZone"
	first := obj{"name": "xyz", "target": "all-apis", "network": "global/networks/net", "IPAddress": "global/addresses/a1"}
	if code := do("POST", "global/forwardingRules", first); code != 403 {
		t.Fatalf("denied bindPrivateDNSZone: %d", code)
	}
	want := []SDCheck{{"servicedirectory.namespaces.create", "projects/p/locations/us-central1"},
		{"servicedirectory.services.create", ns},
		{"servicedirectory.namespaces.associatePrivateZone", ns},
		{"dns.managedZones.create", "projects/p"},
		{"dns.networks.bindPrivateDNSZone", network}}
	if got := last(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the first endpoint for Google APIs' checks = %v", got)
	}
	if _, err := sd.GetNamespace(ns); err == nil || len(fake.zones) != 0 {
		t.Fatalf("a denied endpoint made its namespace or zone: %v", fake.zones)
	}
	deny = ""
	must("POST", "global/forwardingRules", first)
	asked = nil
	must("POST", "global/forwardingRules", obj{"name": "abc", "target": "all-apis", "network": "global/networks/net", "IPAddress": "global/addresses/a2"})
	if got := last(); !reflect.DeepEqual(got, []SDCheck{{"servicedirectory.services.create", ns}}) {
		t.Fatalf("the second endpoint for Google APIs' checks = %v", got)
	}
	must("DELETE", "global/forwardingRules/xyz", nil)
	got := last()
	if len(got) != len(pscGoogleAPIs) || got[0].Permission != "servicedirectory.services.delete" {
		t.Fatalf("a non-last endpoint's deletion's checks = %v", got)
	}
	deny = "dns.managedZones.delete"
	if code := do("DELETE", "global/forwardingRules/abc", nil); code != 403 {
		t.Fatalf("denied managedZones.delete: %d", code)
	}
	got = last()
	if n := len(got); n != len(pscGoogleAPIs)+2 || got[n-2] != (SDCheck{"servicedirectory.namespaces.delete", ns}) ||
		got[n-1] != (SDCheck{"dns.managedZones.delete", "projects/p"}) {
		t.Fatalf("the last endpoint's deletion's checks = %v", got)
	}
	deny = ""
	must("DELETE", "global/forwardingRules/abc", nil)

	// An endpoint for a published service with a domain name.
	must("POST", "regions/"+region+"/subnetworks", obj{"name": "nat", "network": "global/networks/net", "ipCidrRange": "192.168.77.0/24",
		"purpose": "PRIVATE_SERVICE_CONNECT"})
	must("POST", "regions/"+region+"/serviceAttachments", obj{"name": "att", "connectionPreference": "ACCEPT_AUTOMATIC",
		"natSubnets": []any{"nat"}, "targetService": "regions/" + region + "/forwardingRules/plain", "domainNames": []any{"svc.example.com."}})
	def := "projects/p/locations/" + region + "/namespaces/goog-psc-default"
	asked = nil
	must("POST", "regions/"+region+"/forwardingRules", obj{"name": "ep1", "target": "regions/" + region + "/serviceAttachments/att", "network": "global/networks/net"})
	want = []SDCheck{{"servicedirectory.namespaces.create", "projects/p/locations/" + region},
		{"servicedirectory.services.create", def},
		{"servicedirectory.namespaces.associatePrivateZone", def},
		{"dns.managedZones.create", "projects/p"},
		{"dns.networks.bindPrivateDNSZone", network}}
	if got := last(); !reflect.DeepEqual(got, want) {
		t.Fatalf("a published service's endpoint's checks = %v", got)
	}
	// The namespace and zone exist now: a second endpoint makes a service.
	must("POST", "regions/"+region+"/forwardingRules", obj{"name": "ep2", "target": "regions/" + region + "/serviceAttachments/att", "network": "global/networks/net"})
	if got := last(); !reflect.DeepEqual(got, []SDCheck{{"servicedirectory.services.create", def}}) {
		t.Fatalf("a second endpoint's checks = %v", got)
	}
	must("DELETE", "regions/"+region+"/forwardingRules/ep1", nil)
	if got := last(); !reflect.DeepEqual(got, []SDCheck{{"servicedirectory.services.delete", def + "/services/ep1"}}) {
		t.Fatalf("an endpoint's deletion's checks = %v", got)
	}
}
