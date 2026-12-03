package compute

import (
	"strings"
	"testing"
)

// TestNCCDataPlane (#2400): VPC spokes of one hub share a segment; each
// VM routes the ranges its network imports on-link and has the other
// spokes' running VMs as peers; the firewall policies' VPC_NETWORKS
// context counts the hub's other spokes; internal ranges reserve subnet
// ranges; policy-based routes become pbr lines.
func TestNCCDataPlane(t *testing.T) {
	s, _ := newTestServer(t, Options{VMs: fakeVMs{}})
	const project, region, zone = "ncc-p", "us-central1", "us-central1-a"
	must := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, project, path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	netA, netB := "projects/"+project+"/global/networks/a", "projects/"+project+"/global/networks/b"
	for _, n := range []struct{ name, cidr string }{{"a", "10.1.0.0/24"}, {"b", "10.2.0.0/24"}} {
		must("POST", "global/networks", obj{"name": n.name, "autoCreateSubnetworks": false})
		must("POST", "regions/"+region+"/subnetworks", obj{"name": n.name + "1", "network": "global/networks/" + n.name, "ipCidrRange": n.cidr})
	}
	vm := func(name, network string, tags ...string) obj {
		body := obj{"name": name, "machineType": "zones/" + zone + "/machineTypes/e2-small",
			"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
			"networkInterfaces": []any{obj{"network": "global/networks/" + network, "subnetwork": "regions/" + region + "/subnetworks/" + network + "1"}}}
		if len(tags) > 0 {
			l := []any{}
			for _, t := range tags {
				l = append(l, t)
			}
			body["tags"] = obj{"items": l}
		}
		must("POST", "zones/"+zone+"/instances", body)
		rel := "projects/" + project + "/zones/" + zone + "/instances/" + name
		waitFor(t, name+" RUNNING", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return str(s.res[rel], "status") == "RUNNING"
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pods == nil {
			s.pods = map[string]podSeen{}
		}
		s.pods[rel] = podSeen{ip: "10.244.0." + string(rune('1'+len(s.pods))), seen: s.opts.Now()}
		return s.res[rel]
	}
	va, vb := vm("va", "a", "pbr"), vm("vb", "b")
	ipOf := func(o obj) string { return str(sliceOf(o["networkInterfaces"])[0].(obj), "networkIP") }
	conf := func(o obj) string {
		s.mu.Lock()
		defer s.mu.Unlock()
		c, _ := s.vpcConfigLocked(o, "10.244.0.200")
		return c
	}
	vni := func(c string) string { return strings.SplitN(c, "\n", 2)[0] }
	if c := conf(va); strings.Contains(c, "route 10.2.0.0/24") || strings.Contains(c, "peer "+ipOf(vb)) || vni(c) == vni(conf(vb)) {
		t.Fatalf("before the hub, a reaches b:\n%s", c)
	}
	s.SetNCC(NCCState{Imports: map[string][]NCCImport{netA: {{Network: netB, Ranges: []string{"10.2.0.0/24"}}},
		netB: {{Network: netA, Ranges: []string{"10.1.0.0/24"}}}}, Hub: map[string]string{netA: "h", netB: "h"}})
	ca, cb := conf(va), conf(vb)
	if !strings.Contains(ca, "route 10.2.0.0/24\n") || !strings.Contains(ca, "peer "+ipOf(vb)+" ") || vni(ca) != vni(cb) {
		t.Fatalf("a's configuration in the hub:\n%s", ca)
	}
	if !strings.Contains(cb, "route 10.1.0.0/24\n") || !strings.Contains(cb, "peer "+ipOf(va)+" ") {
		t.Fatalf("b's configuration in the hub:\n%s", cb)
	}
	// One-way import (a star's edge sees the center, not the reverse
	// edge): b without a's ranges does not route them.
	s.SetNCC(NCCState{Imports: map[string][]NCCImport{netA: {{Network: netB, Ranges: []string{"10.2.0.0/24"}}}}})
	if cb := conf(vb); strings.Contains(cb, "route 10.1.0.0/24") {
		t.Fatalf("b routes a's range without importing it:\n%s", cb)
	}

	// VPC_NETWORKS: the hub's spokes count.
	s.mu.Lock()
	peers := s.nccImportedNetworksLocked(netA)
	s.mu.Unlock()
	if len(peers) != 1 || peers[0] != netB {
		t.Fatalf("a's NCC networks: %v", peers)
	}

	// Internal ranges: a subnet in a reserved range must name it; naming
	// it gives the subnet its range.
	s.SetInternalRanges([]InternalRange{{Name: "projects/" + project + "/locations/global/internalRanges/r", Network: netA, CIDR: "10.50.0.0/24",
		Usage: "FOR_VPC", Peering: "FOR_SELF"}})
	if _, err := s.Call("POST", project, "regions/"+region+"/subnetworks", nil, obj{"name": "in", "network": "global/networks/a", "ipCidrRange": "10.50.0.0/25"}); err == nil {
		t.Fatal("a subnet in a reserved internal range without naming it was made")
	}
	sn := must("POST", "regions/"+region+"/subnetworks", obj{"name": "named", "network": "global/networks/a",
		"reservedInternalRange": "https://networkconnectivity.googleapis.com/v1/projects/" + project + "/locations/global/internalRanges/r"})
	_ = sn
	got := must("GET", "regions/"+region+"/subnetworks/named", nil)
	if got["ipCidrRange"] != "10.50.0.0/24" || !strings.HasSuffix(str(got, "reservedInternalRange"), "/internalRanges/r") {
		t.Fatalf("named subnet: %v", got)
	}
	if _, err := s.Call("POST", project, "regions/"+region+"/subnetworks", nil, obj{"name": "outside", "network": "global/networks/a",
		"ipCidrRange": "10.60.0.0/24", "reservedInternalRange": "projects/" + project + "/locations/global/internalRanges/r"}); err == nil {
		t.Fatal("a subnet outside its named internal range was made")
	}

	// Policy-based routes: the tagged VM routes to the ILB's backend; a
	// DEFAULT_ROUTING route comes first at its priority.
	s.SetPolicyRoutes([]PolicyRoute{
		{Name: "skip", Network: netA, Priority: 10, Protocol: "tcp", Src: "0.0.0.0/0", Dst: "10.2.0.5/32", AllVMs: true, DefaultRouting: true},
		{Name: "ilb", Network: netA, Priority: 1000, Protocol: "all", Src: "10.1.0.0/24", Dst: "0.0.0.0/0", Tags: []string{"pbr"}, NextHopILB: "10.1.0.100"},
	})
	ca = conf(va)
	if !strings.Contains(ca, "pbr 20000 tcp all 10.2.0.5/32 default\n") || strings.Contains(ca, "pbr 20001") {
		// The ILB has no forwarding rule: its route is not applied.
		t.Fatalf("a's policy-based routes:\n%s", ca)
	}
	if !strings.Contains(ca, "pbrkeep 169.254.169.254/32\n") {
		t.Fatalf("a's pbr keeps:\n%s", ca)
	}
	if cb := conf(vb); strings.Contains(cb, "pbr ") {
		t.Fatalf("b has a's policy-based routes:\n%s", cb)
	}
}
