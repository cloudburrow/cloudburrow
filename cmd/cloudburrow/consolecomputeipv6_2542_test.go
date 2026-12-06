package main

import (
	"context"
	"strings"
	"testing"
)

// TestConsolePromoteInternalIPv6RuleAddress2542 (#2542): the Internal IP
// addresses tab lists an internal IPv6 forwarding rule's ephemeral /96
// (Type Ephemeral, In use by the rule) with Promote to static IP address,
// which reserves it (prefixLength 96, the rule's subnet) IN_USE by the
// rule; the static address then replaces the ephemeral row.
func TestConsolePromoteInternalIPv6RuleAddress2542(t *testing.T) {
	ctx := context.Background()
	s := computeVMConsoleFixture(t)
	const project = "v6p"
	const r = "regions/us-central1/"
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"global/networks", map[string]any{"name": "n6", "autoCreateSubnetworks": false, "enableUlaInternalIpv6": true}},
		{r + "subnetworks", map[string]any{"name": "in6", "network": "global/networks/n6", "ipCidrRange": "10.89.0.0/24",
			"stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"}},
		{r + "healthChecks", map[string]any{"name": "hc", "type": "TCP", "tcpHealthCheck": map[string]any{"port": 80}}},
		{r + "backendServices", map[string]any{"name": "ilb", "protocol": "TCP", "loadBalancingScheme": "INTERNAL", "network": "global/networks/n6",
			"healthChecks": []any{r + "healthChecks/hc"}}},
		{r + "forwardingRules", map[string]any{"name": "ilb6", "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP", "ports": []any{"80"},
			"ipVersion": "IPV6", "network": "global/networks/n6", "subnetwork": r + "subnetworks/in6", "backendService": r + "backendServices/ilb"}},
	} {
		if _, err := s.call("POST", project, c.path, nil, c.body); err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		settle(t, s, project)
	}
	fr, err := s.call("GET", project, r+"forwardingRules/ilb6", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ip := strings.TrimSuffix(vpcStr(fr, "IPAddress"), "/96")
	tab := computeInternalAddressesProvider{computeAddressesProvider{s}}
	l, err := tab.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	var row []string
	for _, it := range l.Items {
		if it.Fields["IP address"] == ip+"/96" {
			if it.Fields["Type"] != "Ephemeral" || it.Fields["Version"] != "IPv6" || it.Fields["In use by"] != "Forwarding rule ilb6" ||
				it.Fields["Subnetwork"] != "in6" || len(it.Actions) != 1 || it.Actions[0].ID != "promote" {
				t.Fatalf("the rule's row %+v", it)
			}
			row = it.Target
		}
	}
	if row == nil {
		t.Fatalf("no row for the rule's %s/96: %+v", ip, l.Items)
	}
	addrs := computeAddressesProvider{s}
	if got := addrs.DetailActions(ctx, project, row); len(got) != 1 || got[0].ID != "promote" {
		t.Fatalf("the row's actions %+v", got)
	}
	if err := addrs.ActAt(ctx, project, row, "promote", map[string]string{"name": "keep6"}); err != nil {
		t.Fatal(err)
	}
	a, err := s.call("GET", project, r+"addresses/keep6", nil, nil)
	if err != nil || vpcStr(a, "status") != "IN_USE" || vpcStr(a, "address") != ip || vpcStr(a, "ipVersion") != "IPV6" ||
		vpcStr(a, "addressType") != "INTERNAL" || !strings.HasSuffix(vpcStr(a, "subnetwork"), "/subnetworks/in6") {
		t.Fatalf("keep6 = %v, %v", a, err)
	}
	l, _ = tab.List(ctx, project)
	for _, it := range l.Items {
		if it.Fields["Type"] == "Ephemeral" && strings.HasPrefix(it.Fields["IP address"], ip) {
			t.Fatalf("the promoted address is still listed as ephemeral: %+v", it)
		}
	}
}
