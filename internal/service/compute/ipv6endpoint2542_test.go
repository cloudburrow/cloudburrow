package compute

import (
	"strings"
	"testing"
)

// TestIPv6EndpointTypeAndInternalPromotion2542 (#2542): an external IPv6
// address of endpoint type NETLB is refused on a VM's interface and one
// of type VM (the default) on a forwarding rule, each as the user's 400;
// an internal IPv6 address records no endpoint type; an internal IPv6
// forwarding rule's ephemeral /96 is promoted (address and prefixLength
// 96 on its subnet) IN_USE by the rule, which keeps the address when it
// is deleted; promoting an external rule's /96 as a VM address is
// refused.
func TestIPv6EndpointTypeAndInternalPromotion2542(t *testing.T) {
	s, _, call := parityFixture(t)
	const r = "regions/us-central1/"
	call("POST", "global/networks", nil, obj{"name": "v6", "autoCreateSubnetworks": false, "enableUlaInternalIpv6": true})
	call("POST", r+"subnetworks", nil, obj{"name": "in6", "network": "global/networks/v6", "ipCidrRange": "10.6.0.0/24",
		"stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"})
	call("POST", r+"subnetworks", nil, obj{"name": "ex6", "network": "global/networks/v6", "ipCidrRange": "10.7.0.0/24",
		"stackType": "IPV4_IPV6", "ipv6AccessType": "EXTERNAL"})
	call("POST", r+"healthChecks", nil, obj{"name": "hc", "type": "TCP", "tcpHealthCheck": obj{"port": 80}})
	call("POST", r+"backendServices", nil, obj{"name": "ilb", "protocol": "TCP", "loadBalancingScheme": "INTERNAL", "network": "global/networks/v6",
		"healthChecks": []any{r + "healthChecks/hc"}})
	call("POST", r+"backendServices", nil, obj{"name": "xlb", "protocol": "TCP", "loadBalancingScheme": "EXTERNAL",
		"healthChecks": []any{r + "healthChecks/hc"}})

	// Endpoint types.
	call("POST", r+"addresses", nil, obj{"name": "vm6", "addressType": "EXTERNAL", "ipVersion": "IPV6", "subnetwork": r + "subnetworks/ex6"})
	call("POST", r+"addresses", nil, obj{"name": "lb6", "addressType": "EXTERNAL", "ipVersion": "IPV6", "ipv6EndpointType": "NETLB",
		"subnetwork": r + "subnetworks/ex6"})
	call("POST", r+"addresses", nil, obj{"name": "in6a", "addressType": "INTERNAL", "ipVersion": "IPV6", "subnetwork": r + "subnetworks/in6"})
	vm6 := call("GET", r+"addresses/vm6", nil, nil)
	lb6 := call("GET", r+"addresses/lb6", nil, nil)
	if vm6["ipv6EndpointType"] != "VM" || lb6["ipv6EndpointType"] != "NETLB" {
		t.Fatalf("vm6 %v, lb6 %v", vm6, lb6)
	}
	if in6a := call("GET", r+"addresses/in6a", nil, nil); in6a["ipv6EndpointType"] != nil {
		t.Fatalf("an internal IPv6 address has ipv6EndpointType: %v", in6a)
	}
	_, err := s.Call("POST", "p2139", "zones/us-central1-a/instances", nil, vmBody("netlbvm", obj{"networkInterfaces": []any{map[string]any{
		"subnetwork": r + "subnetworks/ex6", "stackType": "IPV4_IPV6",
		"ipv6AccessConfigs": []any{map[string]any{"type": "DIRECT_IPV6", "externalIpv6": lb6["address"]}}}}}))
	if ErrorStatus(err) != 400 || !strings.Contains(err.Error(), "endpoint type is NETLB") {
		t.Fatalf("a NETLB address on a VM: %v", err)
	}
	xlbBody := func(name string, ip any) obj {
		return obj{"name": name, "loadBalancingScheme": "EXTERNAL", "IPProtocol": "TCP", "ports": []any{"80"}, "ipVersion": "IPV6",
			"networkTier": "PREMIUM", "subnetwork": r + "subnetworks/ex6", "backendService": r + "backendServices/xlb", "IPAddress": ip}
	}
	_, err = s.Call("POST", "p2139", r+"forwardingRules", nil, xlbBody("vmrule", r+"addresses/vm6"))
	if ErrorStatus(err) != 400 || !strings.Contains(err.Error(), "endpoint type is VM") {
		t.Fatalf("a VM address on a forwarding rule: %v", err)
	}
	callErr(t, s, 400, "POST", r+"forwardingRules", xlbBody("vmrule", vm6["address"]))
	call("POST", r+"forwardingRules", nil, xlbBody("lbrule", r+"addresses/lb6"))
	call("POST", "zones/us-central1-a/instances", nil, vmBody("vm", obj{"networkInterfaces": []any{map[string]any{
		"subnetwork": r + "subnetworks/ex6", "stackType": "IPV4_IPV6",
		"ipv6AccessConfigs": []any{map[string]any{"type": "DIRECT_IPV6", "externalIpv6": vm6["address"]}}}}}))

	// An external rule's ephemeral /96 promoted as a VM address.
	call("POST", r+"forwardingRules", nil, obj{"name": "eph6", "loadBalancingScheme": "EXTERNAL", "IPProtocol": "TCP", "ports": []any{"81"},
		"ipVersion": "IPV6", "networkTier": "PREMIUM", "subnetwork": r + "subnetworks/ex6", "backendService": r + "backendServices/xlb"})
	eph := strings.TrimSuffix(str(call("GET", r+"forwardingRules/eph6", nil, nil), "IPAddress"), "/96")
	callErr(t, s, 400, "POST", r+"addresses", obj{"name": "eph6", "addressType": "EXTERNAL", "address": eph, "prefixLength": 96,
		"ipv6EndpointType": "VM"})

	// An internal rule's ephemeral /96 promoted.
	call("POST", r+"forwardingRules", nil, obj{"name": "ilb6", "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP", "ports": []any{"80"},
		"ipVersion": "IPV6", "network": "global/networks/v6", "subnetwork": r + "subnetworks/in6", "backendService": r + "backendServices/ilb"})
	fr := call("GET", r+"forwardingRules/ilb6", nil, nil)
	ip := strings.TrimSuffix(str(fr, "IPAddress"), "/96")
	callErr(t, s, 400, "POST", r+"addresses", obj{"name": "ilb6", "addressType": "INTERNAL", "address": ip, "prefixLength": 96,
		"subnetwork": r + "subnetworks/ex6"})
	call("POST", r+"addresses", nil, obj{"name": "ilb6", "addressType": "INTERNAL", "address": ip, "prefixLength": 96,
		"subnetwork": r + "subnetworks/in6"})
	a := call("GET", r+"addresses/ilb6", nil, nil)
	if a["status"] != "IN_USE" || a["address"] != ip || a["ipVersion"] != "IPV6" || a["prefixLength"] != 96.0 || a["purpose"] != "GCE_ENDPOINT" ||
		a["ipv6EndpointType"] != nil || len(strs(a, "users")) != 1 || !strings.HasSuffix(strs(a, "users")[0], "/forwardingRules/ilb6") {
		t.Fatalf("the promoted internal address %v", a)
	}
	callErr(t, s, 400, "POST", r+"addresses", obj{"name": "again", "addressType": "INTERNAL", "address": ip, "prefixLength": 96,
		"subnetwork": r + "subnetworks/in6"})
	call("DELETE", r+"addresses/ilb6", nil, nil)
	if fr := call("GET", r+"forwardingRules/ilb6", nil, nil); fr["IPAddress"] != ip+"/96" {
		t.Fatalf("the rule after its address went: %v", fr)
	}
}
