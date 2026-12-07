package compute

import (
	"fmt"
	"testing"
)

// TestBackendSecurityPolicyTypesAndSchemes2623: a regional EXTERNAL
// backend service (a passthrough Network Load Balancer's) takes a network
// edge policy (CLOUD_ARMOR_NETWORK), not a backend one; a global
// EXTERNAL_MANAGED one the reverse; an INTERNAL one none, on insert, patch
// and setSecurityPolicy alike; a policy has at most 8 user-defined fields.
func TestBackendSecurityPolicyTypesAndSchemes2623(t *testing.T) {
	s, err := New(Options{VMs: fakeVMs{}})
	if err != nil {
		t.Fatal(err)
	}
	const r = "regions/us-central1/"
	lbCall(t, s, "POST", r+"securityPolicies", obj{"name": "net", "type": "CLOUD_ARMOR_NETWORK"})
	lbCall(t, s, "POST", r+"securityPolicies", obj{"name": "armor", "type": "CLOUD_ARMOR"})
	lbCall(t, s, "POST", "global/securityPolicies", obj{"name": "garmor", "type": "CLOUD_ARMOR"})
	net, armor := "projects/p/"+r+"securityPolicies/net", "projects/p/"+r+"securityPolicies/armor"

	lbCall(t, s, "POST", r+"backendServices", obj{"name": "nlb", "protocol": "TCP", "loadBalancingScheme": "EXTERNAL"})
	if _, err := vmCall(t, s, "POST", r+"backendServices/nlb/setSecurityPolicy", obj{"securityPolicy": armor}); ErrorStatus(err) != 400 {
		t.Errorf("a CLOUD_ARMOR policy on a regional EXTERNAL backend service: %v; want 400", err)
	}
	if _, err := vmCall(t, s, "POST", r+"backendServices/nlb/setSecurityPolicy", obj{"securityPolicy": net}); err != nil {
		t.Errorf("a CLOUD_ARMOR_NETWORK policy on a regional EXTERNAL backend service: %v", err)
	}
	if _, err := vmCall(t, s, "POST", r+"backendServices", obj{"name": "nlb2", "protocol": "TCP", "loadBalancingScheme": "EXTERNAL",
		"securityPolicy": net}); err != nil {
		t.Errorf("inserting a regional EXTERNAL backend service with a network policy: %v", err)
	}
	lbCall(t, s, "POST", r+"backendServices", obj{"name": "rxlb", "protocol": "HTTP", "loadBalancingScheme": "EXTERNAL_MANAGED"})
	if _, err := vmCall(t, s, "POST", r+"backendServices/rxlb/setSecurityPolicy", obj{"securityPolicy": net}); ErrorStatus(err) != 400 {
		t.Errorf("a CLOUD_ARMOR_NETWORK policy on a regional EXTERNAL_MANAGED backend service: %v; want 400", err)
	}
	if _, err := vmCall(t, s, "POST", r+"backendServices/rxlb/setSecurityPolicy", obj{"securityPolicy": armor}); err != nil {
		t.Errorf("a CLOUD_ARMOR policy on a regional EXTERNAL_MANAGED backend service: %v", err)
	}

	// INTERNAL: refused on insert (the request's scheme is checked) and on
	// setSecurityPolicy.
	if _, err := vmCall(t, s, "POST", r+"backendServices", obj{"name": "ilb", "protocol": "TCP", "loadBalancingScheme": "INTERNAL",
		"network": "global/networks/default", "securityPolicy": armor}); ErrorStatus(err) != 400 {
		t.Errorf("inserting an INTERNAL backend service with a policy: %v; want 400", err)
	}
	lbCall(t, s, "POST", r+"backendServices", obj{"name": "ilb", "protocol": "TCP", "loadBalancingScheme": "INTERNAL",
		"network": "global/networks/default"})
	if _, err := vmCall(t, s, "POST", r+"backendServices/ilb/setSecurityPolicy", obj{"securityPolicy": armor}); ErrorStatus(err) != 400 {
		t.Errorf("setSecurityPolicy on an INTERNAL backend service: %v; want 400", err)
	}
	if _, err := vmCall(t, s, "POST", "global/backendServices", obj{"name": "gilb", "protocol": "HTTP", "loadBalancingScheme": "INTERNAL_SELF_MANAGED",
		"securityPolicy": "global/securityPolicies/garmor"}); ErrorStatus(err) != 400 {
		t.Errorf("inserting an INTERNAL_SELF_MANAGED backend service with a policy: %v; want 400", err)
	}
	if _, err := vmCall(t, s, "POST", "global/backendServices", obj{"name": "gxlb", "protocol": "HTTP", "loadBalancingScheme": "EXTERNAL_MANAGED",
		"securityPolicy": "global/securityPolicies/garmor"}); err != nil {
		t.Errorf("inserting a global EXTERNAL_MANAGED backend service with a policy: %v", err)
	}

	// Eight user-defined fields at most.
	udf := func(n int) []any {
		var out []any
		for i := 0; i < n; i++ {
			out = append(out, obj{"name": fmt.Sprintf("f%d", i), "base": "IPV4", "offset": i, "size": 1})
		}
		return out
	}
	if _, err := vmCall(t, s, "POST", r+"securityPolicies", obj{"name": "nine", "type": "CLOUD_ARMOR_NETWORK", "userDefinedFields": udf(9)}); ErrorStatus(err) != 400 {
		t.Errorf("9 user-defined fields: %v; want 400", err)
	}
	if _, err := vmCall(t, s, "POST", r+"securityPolicies", obj{"name": "eight", "type": "CLOUD_ARMOR_NETWORK", "userDefinedFields": udf(8)}); err != nil {
		t.Errorf("8 user-defined fields: %v", err)
	}
}

// TestDiskTypeDefaults2623: each disk type's defaultDiskSizeGb and
// description as Google's, and a disk made without a size gets its type's
// default (a pd-extreme disk is no longer refused under its 500 GB floor).
func TestDiskTypeDefaults2623(t *testing.T) {
	s, err := New(Options{VMs: fakeVMs{}})
	if err != nil {
		t.Fatal(err)
	}
	const z = "zones/us-central1-a/"
	for typ, want := range map[string][2]string{
		"pd-standard": {"500", "Standard Persistent Disk"}, "pd-balanced": {"100", "Balanced Persistent Disk"},
		"pd-ssd": {"100", "SSD Persistent Disk"}, "pd-extreme": {"1000", "Extreme Persistent Disk"},
	} {
		d := lbCall(t, s, "GET", z+"diskTypes/"+typ, nil)
		if str(d, "defaultDiskSizeGb") != want[0] || str(d, "description") != want[1] {
			t.Errorf("diskTypes/%s: default %v, description %v; want %v", typ, d["defaultDiskSizeGb"], d["description"], want)
		}
		if _, err := vmCall(t, s, "POST", z+"disks", obj{"name": "d-" + typ, "type": z + "diskTypes/" + typ}); err != nil {
			t.Errorf("a %s disk without a size: %v", typ, err)
			continue
		}
		if g := lbCall(t, s, "GET", z+"disks/d-"+typ, nil); str(g, "sizeGb") != want[0] {
			t.Errorf("a %s disk without a size has %v GB; want %s", typ, g["sizeGb"], want[0])
		}
	}
}
