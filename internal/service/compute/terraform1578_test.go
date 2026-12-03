package compute

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRouterPatchSkipsNullKeys1578: hashicorp/google's
// google_compute_router_peer patches its router with the router's MD5
// keys and a null one appended when the peer has none; the null is no
// key, and a router left with no keys returns none.
func TestRouterPatchSkipsNullKeys1578(t *testing.T) {
	s, _ := newTestServer(t, Options{})
	const project, region = "keys-p", "us-central1"
	call := func(method, path string, body obj) (obj, error) {
		return s.Call(method, project, path, nil, jsonBody(body))
	}
	if _, err := call("POST", "regions/"+region+"/routers", obj{"name": "r", "network": "global/networks/default",
		"bgp":        obj{"asn": 64514},
		"interfaces": []any{obj{"name": "if0", "ipRange": "169.254.30.1/30"}},
		"bgpPeers":   []any{obj{"name": "p0", "interfaceName": "if0", "peerIpAddress": "169.254.30.2", "peerAsn": 65030}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := call("PATCH", "regions/"+region+"/routers/r", obj{
		"bgpPeers": []any{obj{"name": "p0", "interfaceName": "if0", "peerIpAddress": "169.254.30.2", "peerAsn": 65030,
			"advertisedRoutePriority": 200}},
		"md5AuthenticationKeys": []any{nil}}); err != nil {
		t.Fatalf("a patch with a null key: %v", err)
	}
	r, err := call("GET", "regions/"+region+"/routers/r", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r["md5AuthenticationKeys"]; ok {
		t.Errorf("md5AuthenticationKeys = %v; want none", r["md5AuthenticationKeys"])
	}
	if p := objOf(sliceOf(r["bgpPeers"])[0]); numOr(p, "advertisedRoutePriority", 0) != 200 {
		t.Errorf("peer = %v; want priority 200", p)
	}
	// A real key beside the null one is kept.
	if _, err := call("PATCH", "regions/"+region+"/routers/r", obj{"md5AuthenticationKeys": []any{nil, obj{"name": "k", "key": "s3cret"}}}); err != nil {
		t.Fatal(err)
	}
	r, _ = call("GET", "regions/"+region+"/routers/r", nil)
	if l := sliceOf(r["md5AuthenticationKeys"]); len(l) != 1 || str(objOf(l[0]), "name") != "k" {
		t.Errorf("md5AuthenticationKeys = %v; want k", r["md5AuthenticationKeys"])
	}
}

// TestServiceLinksUnderGoogleBase1578: a URL map's service links, a
// regional URL map's weighted backend, a forwarding rule's backend service
// and every link to a backend bucket are returned under
// https://www.googleapis.com/compute/v1/, as Google returns them;
// hashicorp/google takes any other form for a global backend service's
// name. Other links stay under the endpoint that was called.
func TestServiceLinksUnderGoogleBase1578(t *testing.T) {
	s, _ := newTestServer(t, Options{})
	const project, region = "links-p", "us-central1"
	must := func(method, path string, body obj) {
		t.Helper()
		if _, err := s.Call(method, project, path, nil, jsonBody(body)); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	get := func(path string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:9999/compute/v1/projects/"+project+"/"+path, nil))
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		return out
	}
	must("POST", "global/healthChecks", obj{"name": "hc", "type": "HTTP", "httpHealthCheck": obj{"port": 80}})
	must("POST", "global/backendServices", obj{"name": "web", "loadBalancingScheme": "EXTERNAL_MANAGED", "protocol": "HTTP",
		"healthChecks": []any{"global/healthChecks/hc"}})
	must("POST", "global/backendBuckets", obj{"name": "static", "bucketName": "static-bucket"})
	must("POST", "global/urlMaps", obj{"name": "um", "defaultService": "global/backendServices/web",
		"hostRules": []any{obj{"hosts": []any{"static.example.com"}, "pathMatcher": "static"}},
		"pathMatchers": []any{obj{"name": "static", "defaultService": "global/backendBuckets/static",
			"pathRules": []any{obj{"paths": []any{"/img/*"}, "service": "global/backendBuckets/static"}}}}})
	const g = googleBase + "projects/" + project + "/"
	um := get("global/urlMaps/um")
	pm := um["pathMatchers"].([]any)[0].(map[string]any)
	pr := pm["pathRules"].([]any)[0].(map[string]any)
	for k, v := range map[string]any{"defaultService": um["defaultService"], "pathMatchers[0].defaultService": pm["defaultService"],
		"pathRules[0].service": pr["service"]} {
		if s, _ := v.(string); !strings.HasPrefix(s, g+"global/") {
			t.Errorf("url map %s = %v; want under %s", k, v, g)
		}
	}
	if sl, _ := um["selfLink"].(string); !strings.HasPrefix(sl, "http://127.0.0.1:9999/compute/v1/projects/"+project+"/global/urlMaps/um") {
		t.Errorf("url map selfLink = %v; want under the endpoint called", um["selfLink"])
	}
	bb := get("global/backendBuckets/static")
	if sl, _ := bb["selfLink"].(string); sl != g+"global/backendBuckets/static" {
		t.Errorf("backend bucket selfLink = %v; want %sglobal/backendBuckets/static", bb["selfLink"], g)
	}

	// A regional URL map's weighted backend service.
	must("POST", "regions/"+region+"/healthChecks", obj{"name": "rhc", "type": "HTTP", "httpHealthCheck": obj{"port": 80}})
	must("POST", "regions/"+region+"/backendServices", obj{"name": "rweb", "loadBalancingScheme": "INTERNAL_MANAGED", "protocol": "HTTP",
		"healthChecks": []any{"regions/" + region + "/healthChecks/rhc"}})
	must("POST", "regions/"+region+"/urlMaps", obj{"name": "rum", "defaultRouteAction": obj{
		"weightedBackendServices": []any{obj{"backendService": "regions/" + region + "/backendServices/rweb", "weight": 100}}}})
	rum := get("regions/" + region + "/urlMaps/rum")
	w := rum["defaultRouteAction"].(map[string]any)["weightedBackendServices"].([]any)[0].(map[string]any)
	if s, _ := w["backendService"].(string); s != g+"regions/"+region+"/backendServices/rweb" {
		t.Errorf("weighted backendService = %v; want %sregions/%s/backendServices/rweb", w["backendService"], g, region)
	}
	if n, _ := get("regions/" + region + "/backendServices/rweb")["region"].(string); !strings.HasPrefix(n, "http://127.0.0.1:9999/") {
		t.Errorf("backend service region = %v; want under the endpoint called", n)
	}
}

// TestRegionalFieldsAsTheProviderReadsThem1578: a regional target TCP
// proxy returns no loadBalancingScheme it was not given, a regional
// backend security policy no advancedOptionsConfig it was not given (a
// global one has its default), a regional internet NEG the default network
// when none is given, and a Cloud NAT gateway its natIps as full URLs, as
// Google does; hashicorp/google 8.12.0's
// regional resources would otherwise plan a change or a replacement after
// every apply.
func TestRegionalFieldsAsTheProviderReadsThem1578(t *testing.T) {
	s, _ := newTestServer(t, Options{})
	const project, region = "regional-p", "us-central1"
	must := func(method, path string, body obj) {
		t.Helper()
		if _, err := s.Call(method, project, path, nil, jsonBody(body)); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	get := func(path string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:9999/compute/v1/projects/"+project+"/"+path, nil))
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		return out
	}
	r := "regions/" + region + "/"
	must("POST", r+"healthChecks", obj{"name": "hc", "type": "TCP", "tcpHealthCheck": obj{"port": 80}})
	must("POST", r+"backendServices", obj{"name": "tcp", "loadBalancingScheme": "INTERNAL_MANAGED", "protocol": "TCP",
		"healthChecks": []any{r + "healthChecks/hc"}})
	must("POST", r+"targetTcpProxies", obj{"name": "p", "service": r + "backendServices/tcp"})
	if v, ok := get(r + "targetTcpProxies/p")["loadBalancingScheme"]; ok {
		t.Errorf("regional target TCP proxy loadBalancingScheme = %v; want none", v)
	}
	must("POST", r+"targetTcpProxies", obj{"name": "q", "service": r + "backendServices/tcp", "loadBalancingScheme": "INTERNAL_MANAGED"})
	if v := get(r + "targetTcpProxies/q")["loadBalancingScheme"]; v != "INTERNAL_MANAGED" {
		t.Errorf("given loadBalancingScheme = %v; want INTERNAL_MANAGED", v)
	}

	must("POST", r+"securityPolicies", obj{"name": "rsp", "type": "CLOUD_ARMOR"})
	if v, ok := get(r + "securityPolicies/rsp")["advancedOptionsConfig"]; ok {
		t.Errorf("regional security policy advancedOptionsConfig = %v; want none", v)
	}
	must("POST", "global/securityPolicies", obj{"name": "gsp", "type": "CLOUD_ARMOR"})
	if v, _ := get("global/securityPolicies/gsp")["advancedOptionsConfig"].(map[string]any); v["jsonParsing"] != "DISABLED" {
		t.Errorf("global security policy advancedOptionsConfig = %v; want the default", v)
	}

	must("POST", r+"networkEndpointGroups", obj{"name": "fqdn", "networkEndpointType": "INTERNET_FQDN_PORT"})
	if n, _ := get(r + "networkEndpointGroups/fqdn")["network"].(string); !strings.HasSuffix(n, "/global/networks/default") {
		t.Errorf("regional internet NEG network = %q; want the default network", n)
	}
	must("POST", "global/networkEndpointGroups", obj{"name": "gfqdn", "networkEndpointType": "INTERNET_FQDN_PORT"})
	if v, ok := get("global/networkEndpointGroups/gfqdn")["network"]; ok {
		t.Errorf("global internet NEG network = %v; want none", v)
	}

	must("POST", r+"addresses", obj{"name": "nat-ip"})
	must("POST", r+"routers", obj{"name": "rt", "network": "global/networks/default",
		"nats": []any{obj{"name": "nat", "natIpAllocateOption": "MANUAL_ONLY", "natIps": []any{r + "addresses/nat-ip"},
			"sourceSubnetworkIpRangesToNat": "ALL_SUBNETWORKS_ALL_IP_RANGES"}}})
	nat := get(r + "routers/rt")["nats"].([]any)[0].(map[string]any)
	if ips := nat["natIps"].([]any); len(ips) != 1 || ips[0] != "http://127.0.0.1:9999/compute/v1/projects/"+project+"/"+r+"addresses/nat-ip" {
		t.Errorf("natIps = %v; want the address's full URL", ips)
	}
}

// TestRouterNatAddressDeleteKeepsTheFirstIP1578: hashicorp/google's
// google_compute_router_nat_address destroy patches the router with the
// NAT's natIps cut to the first (natIps[:1]), in the order the resource
// sent them. The address it drops is RESERVED and deletable once that
// patch's operation is DONE; the one it keeps stays IN_USE, and deleting
// it is refused, until the NAT itself is removed.
func TestRouterNatAddressDeleteKeepsTheFirstIP1578(t *testing.T) {
	s, _ := newTestServer(t, Options{})
	const project, region = "natips-p", "europe-west1"
	r := "regions/" + region + "/"
	call := func(method, path string, body obj) (obj, error) {
		return s.Call(method, project, path, nil, jsonBody(body))
	}
	must := func(method, path string, body obj) obj {
		t.Helper()
		o, err := call(method, path, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return o
	}
	for _, order := range [][2]string{{"a2", "a1"}, {"a1", "a2"}} {
		kept, dropped := order[0], order[1]
		must("POST", r+"addresses", obj{"name": "a1"})
		must("POST", r+"addresses", obj{"name": "a2"})
		nat := obj{"name": "nat", "natIpAllocateOption": "MANUAL_ONLY",
			"natIps":                        []any{r + "addresses/" + kept, r + "addresses/" + dropped},
			"sourceSubnetworkIpRangesToNat": "ALL_SUBNETWORKS_ALL_IP_RANGES"}
		must("POST", r+"routers", obj{"name": "rt", "network": "global/networks/default", "nats": []any{nat}})
		for _, a := range []string{"a1", "a2"} {
			if ao := must("GET", r+"addresses/"+a, nil); ao["status"] != "IN_USE" || len(sliceOf(ao["users"])) != 1 {
				t.Fatalf("%s = %v; want IN_USE by the router", a, ao)
			}
		}

		// The NAT address resource's destroy.
		got := must("GET", r+"routers/rt", nil)
		n := objOf(sliceOf(got["nats"])[0])
		n["natIps"] = sliceOf(n["natIps"])[:1]
		if op := must("PATCH", r+"routers/rt", obj{"nats": []any{n}, "fingerprint": got["fingerprint"]}); op["status"] != "DONE" {
			t.Fatalf("patch operation = %v; want DONE", op)
		}
		if ao := must("GET", r+"addresses/"+dropped, nil); ao["status"] != "RESERVED" || ao["users"] != nil {
			t.Errorf("%s after the patch = %v; want RESERVED, no users", dropped, ao)
		}
		if _, err := call("DELETE", r+"addresses/"+kept, nil); err == nil || !strings.Contains(err.Error(), "resourceInUseByAnotherResource") && !strings.Contains(err.Error(), "already being used by") {
			t.Errorf("deleting %s, still the NAT's: %v; want resourceInUseByAnotherResource", kept, err)
		}
		must("DELETE", r+"addresses/"+dropped, nil)

		// The NAT's destroy.
		got = must("GET", r+"routers/rt", nil)
		must("PATCH", r+"routers/rt", obj{"nats": []any{}, "fingerprint": got["fingerprint"]})
		must("DELETE", r+"addresses/"+kept, nil)
		must("DELETE", r+"routers/rt", nil)
	}
}
