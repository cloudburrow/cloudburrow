package compute

import (
	"net"
	"strings"
	"testing"
)

// TestExternalIPv6SubnetHalves2557 (#2557): on an EXTERNAL IPv6 subnet
// VMs' interfaces, GKE nodes' and pods' /96s and VM-type addresses take
// the first /65 of the /64, NETLB-type addresses and external IPv6
// forwarding rules' ephemeral /96s the second (vpc/docs/subnets,
// vpc/docs/reserve-static-external-ip-address); a /96 given in the wrong
// half is the user's 400; an INTERNAL subnet has no halves, its first and
// last /96 not to be given; what holds a /96 from before #2557, in either
// half, keeps it (a VM-type address in the second half on a VM, a rule's
// first-half /96 promoted).
func TestExternalIPv6SubnetHalves2557(t *testing.T) {
	s, _, call := parityFixture(t)
	const r = "regions/us-central1/"
	call("POST", "global/networks", nil, obj{"name": "v6", "autoCreateSubnetworks": false, "enableUlaInternalIpv6": true})
	call("POST", r+"subnetworks", nil, obj{"name": "ex6", "network": "global/networks/v6", "ipCidrRange": "10.7.0.0/24",
		"stackType": "IPV4_IPV6", "ipv6AccessType": "EXTERNAL"})
	call("POST", r+"subnetworks", nil, obj{"name": "in6", "network": "global/networks/v6", "ipCidrRange": "10.6.0.0/24",
		"stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"})
	call("POST", r+"healthChecks", nil, obj{"name": "hc", "type": "TCP", "tcpHealthCheck": obj{"port": 80}})
	call("POST", r+"backendServices", nil, obj{"name": "xlb", "protocol": "TCP", "loadBalancingScheme": "EXTERNAL",
		"healthChecks": []any{r + "healthChecks/hc"}})
	call("POST", r+"backendServices", nil, obj{"name": "ilb", "protocol": "TCP", "loadBalancingScheme": "INTERNAL", "network": "global/networks/v6",
		"healthChecks": []any{r + "healthChecks/hc"}})
	ex := call("GET", r+"subnetworks/ex6", nil, nil)
	_, base, err := net.ParseCIDR(str(ex, "ipv6CidrRange"))
	if err != nil {
		t.Fatal(err)
	}
	first, second := v6Block(base, 0, 65), v6Block(base, 1, 65)
	at := func(i uint64) string { return v6Add(base.IP, i, 32).String() }
	inHalf := func(what, addr string, half *net.IPNet) {
		t.Helper()
		if ip := net.ParseIP(strings.TrimSuffix(addr, "/96")); ip == nil || !half.Contains(ip) {
			t.Fatalf("%s: %q, want an address of %s", what, addr, half)
		}
	}

	// Chosen: VM addresses and interfaces first, load balancers second.
	call("POST", r+"addresses", nil, obj{"name": "vm6", "addressType": "EXTERNAL", "ipVersion": "IPV6", "subnetwork": r + "subnetworks/ex6"})
	call("POST", r+"addresses", nil, obj{"name": "lb6", "addressType": "EXTERNAL", "ipVersion": "IPV6", "ipv6EndpointType": "NETLB",
		"subnetwork": r + "subnetworks/ex6"})
	inHalf("a VM address", str(call("GET", r+"addresses/vm6", nil, nil), "address"), first)
	lb6 := str(call("GET", r+"addresses/lb6", nil, nil), "address")
	inHalf("a NETLB address", lb6, second)
	if lb6 != at(1<<31) {
		t.Errorf("the first NETLB address %s, want the second half's first /96 %s", lb6, at(1<<31))
	}
	nic := func(ac obj) obj {
		e := obj{"subnetwork": r + "subnetworks/ex6", "stackType": "IPV4_IPV6"}
		if ac != nil {
			e["ipv6AccessConfigs"] = []any{ac}
		}
		return obj{"networkInterfaces": []any{e}}
	}
	call("POST", "zones/us-central1-a/instances", nil, vmBody("vm", nic(nil)))
	vm := call("GET", "zones/us-central1-a/instances/vm", nil, nil)
	acs := listOf(listOf(vm["networkInterfaces"])[0].(map[string]any)["ipv6AccessConfigs"])
	inHalf("a VM's interface", str(acs[0].(map[string]any), "externalIpv6"), first)
	xlb := func(name, port string, ip any) obj {
		b := obj{"name": name, "loadBalancingScheme": "EXTERNAL", "IPProtocol": "TCP", "ports": []any{port}, "ipVersion": "IPV6",
			"networkTier": "PREMIUM", "subnetwork": r + "subnetworks/ex6", "backendService": r + "backendServices/xlb"}
		if ip != nil {
			b["IPAddress"] = ip
		}
		return b
	}
	call("POST", r+"forwardingRules", nil, xlb("eph", "80", nil))
	eph := str(call("GET", r+"forwardingRules/eph", nil, nil), "IPAddress")
	inHalf("an external rule's ephemeral /96", eph, second)

	// Given: each half for its own.
	call("POST", r+"addresses", nil, obj{"name": "vmgiven", "addressType": "EXTERNAL", "ipVersion": "IPV6", "address": at(77),
		"subnetwork": r + "subnetworks/ex6"})
	call("POST", r+"addresses", nil, obj{"name": "lbgiven", "addressType": "EXTERNAL", "ipVersion": "IPV6", "ipv6EndpointType": "NETLB",
		"address": at(1<<31 + 77), "subnetwork": r + "subnetworks/ex6"})
	refused := func(what, want string, err error) {
		t.Helper()
		if ErrorStatus(err) != 400 || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v, want 400 %q", what, err, want)
		}
	}
	_, err = s.Call("POST", "p2139", r+"addresses", nil, obj{"name": "vmwrong", "addressType": "EXTERNAL", "ipVersion": "IPV6",
		"address": at(1<<31 + 78), "subnetwork": r + "subnetworks/ex6"})
	refused("a VM address of the second half", "first half ("+first.String()+")", err)
	_, err = s.Call("POST", "p2139", r+"addresses", nil, obj{"name": "lbwrong", "addressType": "EXTERNAL", "ipVersion": "IPV6",
		"ipv6EndpointType": "NETLB", "address": at(78), "subnetwork": r + "subnetworks/ex6"})
	refused("a NETLB address of the first half", "second half ("+second.String()+")", err)
	_, err = s.Call("POST", "p2139", "zones/us-central1-a/instances", nil, vmBody("vmwrong", nic(obj{"type": "DIRECT_IPV6", "externalIpv6": at(1<<31 + 79)})))
	refused("a VM's interface given a second-half /96", "first half", err)
	call("POST", "zones/us-central1-a/instances", nil, vmBody("vmgiven", nic(obj{"type": "DIRECT_IPV6", "externalIpv6": at(79)})))
	_, err = s.Call("POST", "p2139", r+"forwardingRules", nil, xlb("rulewrong", "81", at(80)))
	refused("an external rule given a first-half /96", "second half", err)
	call("POST", r+"forwardingRules", nil, xlb("rulegiven", "81", at(1<<31+80)))

	// Internal: no halves; the first and last /96 not given.
	in := call("GET", r+"subnetworks/in6", nil, nil)
	_, ibase, _ := net.ParseCIDR(str(in, "ipv6CidrRange"))
	iat := func(i uint64) string { return v6Add(ibase.IP, i, 32).String() }
	call("POST", r+"addresses", nil, obj{"name": "inhigh", "addressType": "INTERNAL", "ipVersion": "IPV6", "address": iat(1<<31 + 5),
		"subnetwork": r + "subnetworks/in6"})
	ilb := func(name, port, ip string) obj {
		return obj{"name": name, "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP", "ports": []any{port}, "ipVersion": "IPV6",
			"network": "global/networks/v6", "subnetwork": r + "subnetworks/in6", "backendService": r + "backendServices/ilb", "IPAddress": ip}
	}
	call("POST", r+"forwardingRules", nil, ilb("inlow", "80", iat(6)))
	for _, i := range []uint64{0, 1<<32 - 1} {
		_, err = s.Call("POST", "p2139", r+"addresses", nil, obj{"name": "inres", "addressType": "INTERNAL", "ipVersion": "IPV6", "address": iat(i),
			"subnetwork": r + "subnetworks/in6"})
		refused("an internal address of a reserved /96", "reserved for system use", err)
		_, err = s.Call("POST", "p2139", r+"forwardingRules", nil, ilb("inres", "81", iat(i)))
		refused("an internal rule on a reserved /96", "reserved for system use", err)
	}

	// Allocations from before #2557 keep their /96s: a VM-type address in
	// the second half given to a VM, and an external rule's ephemeral /96
	// in the first half promoted.
	s.mu.Lock()
	s.res["projects/p2139/"+r+"addresses/vmgiven"]["address"] = at(1<<31 + 90)
	s.res["projects/p2139/"+r+"forwardingRules/eph"]["IPAddress"] = at(91) + "/96"
	s.mu.Unlock()
	call("POST", "zones/us-central1-a/instances", nil, vmBody("vmold", nic(obj{"type": "DIRECT_IPV6", "externalIpv6": at(1<<31 + 90)})))
	call("POST", r+"addresses", nil, obj{"name": "eph", "addressType": "EXTERNAL", "address": at(91), "prefixLength": 96})
	if a := call("GET", r+"addresses/eph", nil, nil); a["status"] != "IN_USE" || a["address"] != at(91) {
		t.Fatalf("a first-half rule /96 promoted: %v", a)
	}
}

// TestGKENodeAndPodIPv6FirstHalf2557 (#2557): on an EXTERNAL subnet a
// dual-stack cluster's pod /96 and its nodes' /96s are VMs' addresses,
// of the first /65.
func TestGKENodeAndPodIPv6FirstHalf2557(t *testing.T) {
	s, _, call := parityFixture(t)
	call("POST", "global/networks", nil, obj{"name": "v6", "autoCreateSubnetworks": false})
	call("POST", "regions/us-central1/subnetworks", nil, obj{"name": "ex6", "network": "global/networks/v6", "ipCidrRange": "10.7.0.0/24",
		"stackType": "IPV4_IPV6", "ipv6AccessType": "EXTERNAL"})
	const sub, c = "projects/p2139/regions/us-central1/subnetworks/ex6", "projects/p2139/locations/us-central1-a/clusters/c"
	_, base, err := net.ParseCIDR(str(call("GET", "regions/us-central1/subnetworks/ex6", nil, nil), "ipv6CidrRange"))
	if err != nil {
		t.Fatal(err)
	}
	first := v6Block(base, 0, 65)
	pods, err := s.ReservePodIPv6Range(c, sub)
	if err != nil {
		t.Fatal(err)
	}
	node, err := s.ReserveNodeIPv6Range(c, "c-node-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{pods, node} {
		if ip, _, err := net.ParseCIDR(p); err != nil || !first.Contains(ip) {
			t.Errorf("%s: want a /96 of %s", p, first)
		}
	}
}
