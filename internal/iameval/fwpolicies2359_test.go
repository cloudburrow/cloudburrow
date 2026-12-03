package iameval

import (
	"reflect"
	"testing"
)

// TestComputeHierarchicalPolicyChecks checks the hierarchical firewall
// policy methods' permissions against the firewallPolicies reference
// (#2359).
func TestComputeHierarchicalPolicyChecks(t *testing.T) {
	const pol = "locations/global/firewallPolicies/123"
	q := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	type ck = ComputeHierarchicalPolicyCheck
	for _, c := range []struct {
		method, path string
		query        map[string]string
		target       string
		want         []ck
	}{
		{"POST", "/compute/v1/locations/global/firewallPolicies", map[string]string{"parentId": "folders/2"}, "", []ck{{"compute.firewallPolicies.create", "folders/2"}}},
		{"GET", "/compute/v1/locations/global/firewallPolicies", map[string]string{"parentId": "organizations/1"}, "", []ck{{"compute.firewallPolicies.list", "organizations/1"}}},
		{"GET", "/compute/v1/locations/global/firewallPolicies/listAssociations", map[string]string{"targetResource": "folders/2"}, "",
			[]ck{{"compute.organizations.listAssociations", "folders/2"}, {"compute.organizations.setFirewallPolicy", "folders/2"}}},
		{"GET", "/compute/v1/" + pol, nil, "", []ck{{"compute.firewallPolicies.get", pol}}},
		{"PATCH", "/compute/v1/" + pol, nil, "", []ck{{"compute.firewallPolicies.get", pol}, {"compute.firewallPolicies.update", pol}}},
		{"POST", "/compute/v1/" + pol + "/addRule", nil, "", []ck{{"compute.firewallPolicies.update", pol}}},
		{"POST", "/compute/v1/" + pol + "/addAssociation", nil, "folders/2", []ck{{"compute.firewallPolicies.use", pol}, {"compute.organizations.setFirewallPolicy", "folders/2"}}},
		{"POST", "/compute/v1/" + pol + "/move", map[string]string{"parentId": "folders/3"}, "", []ck{{"compute.firewallPolicies.move", pol}, {"compute.firewallPolicies.create", "folders/3"}}},
		{"POST", "/compute/v1/" + pol + "/cloneRules", map[string]string{"sourceFirewallPolicy": "456"}, "",
			[]ck{{"compute.firewallPolicies.copyRules", pol}, {"compute.firewallPolicies.get", "locations/global/firewallPolicies/456"}}},
		{"GET", "/compute/v1/" + pol + "/getIamPolicy", nil, "", []ck{{"compute.firewallPolicies.getIamPolicy", pol}}},
		{"POST", "/compute/v1/" + pol + "/setIamPolicy", nil, "", []ck{{"compute.firewallPolicies.setIamPolicy", pol}}},
	} {
		g := ComputeHierarchicalPolicyPath.FindStringSubmatch(c.path)
		if g == nil {
			t.Fatalf("%s: no match", c.path)
		}
		got, ok := ComputeHierarchicalPolicyChecks(c.method, g[1], g[2], q(c.query), c.target)
		if !ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s: %v %v, want %v", c.method, c.path, got, ok, c.want)
		}
	}
	if m := ComputeIAMTest.FindStringSubmatch("/compute/v1/" + pol + "/testIamPermissions"); m == nil || m[1] != pol {
		t.Errorf("testIamPermissions: %v", m)
	}
	if got := Compute.PolicyResources(pol); !reflect.DeepEqual(got, []string{pol}) {
		t.Errorf("own policies: %v", got)
	}
}
