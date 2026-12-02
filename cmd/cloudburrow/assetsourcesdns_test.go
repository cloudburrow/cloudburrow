package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestDNSAssetSources (#2350, round 5): Cloud DNS's REST source lists a
// zone's record sets under the zone's ID, and the response policies and
// their rules, named under locations/global with the project's number.
func TestDNSAssetSources(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var body any
		switch r.URL.Path {
		case "/dns/v1/projects/p1/managedZones":
			body = map[string]any{"managedZones": []any{map[string]any{"name": "z", "id": "77", "dnsName": "example.com."}}}
		case "/dns/v1/projects/p1/managedZones/77/rrsets":
			body = map[string]any{"rrsets": []any{map[string]any{"name": "www.example.com.", "type": "A", "ttl": 60, "rrdatas": []any{"192.0.2.1"}}}}
		case "/dns/v1/projects/p1/policies":
			body = map[string]any{}
		case "/dns/v1/projects/p1/responsePolicies":
			body = map[string]any{"responsePolicies": []any{map[string]any{"responsePolicyName": "rp", "id": "5"}}}
		case "/dns/v1/projects/p1/responsePolicies/rp/rules":
			body = map[string]any{"responsePolicyRules": []any{map[string]any{"ruleName": "r1", "dnsName": "x.example.com."}}}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	d := assetDeps{out: &assetOutputs{}, local: func(api string) string { return srv.URL }}
	var src restSource
	for _, s := range restAssetSources3 {
		if s.API == "dns" {
			src = s
		}
	}
	rs, err := d.restAssets(src)(context.Background(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rs {
		got[r.Name] = r.AssetType + " " + r.Location + " " + r.Parent
	}
	num := projectNumberName("p1")
	g := "//dns.googleapis.com/" + num + "/locations/global/"
	want := map[string]string{
		"//dns.googleapis.com/projects/p1/managedZones/77": "dns.googleapis.com/ManagedZone global ",
		g + "managedZones/77/rrsets/www.example.com./A":    "dns.googleapis.com/ResourceRecordSet global //dns.googleapis.com/projects/p1/managedZones/77",
		g + "responsePolicies/rp":                          "dns.googleapis.com/ResponsePolicy global ",
		g + "responsePolicies/rp/rules/r1":                 "dns.googleapis.com/ResponsePolicyRule global " + g + "responsePolicies/rp",
	}
	for n, w := range want {
		if got[n] != w {
			t.Errorf("%s = %q, want %q", n, got[n], w)
		}
	}
	if t.Failed() || len(got) != len(want) {
		t.Errorf("listed %v (paths %v)", got, paths)
	}
}
