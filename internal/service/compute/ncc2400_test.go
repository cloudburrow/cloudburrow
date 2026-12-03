package compute

import (
	"strings"
	"testing"
)

// TestNCCDataPlane (#2400): VPC spokes of one hub share a segment; each
// VM routes the ranges its network imports on-link and has the other
// spokes' running VMs as peers; the firewall policies' VPC_NETWORKS
// context counts the hub's other spokes; internal ranges reserve subnet
// ranges; policy-based routes become pbr lines, to the load balancer's
// healthy backends by its session affinity's hash, on VMs and on the
// endpoints of VPN tunnels and VLAN attachments their scope names.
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
	if !strings.Contains(ca, "pbr 20000 tcp all 10.2.0.5/32 default any -\n") || strings.Contains(ca, "pbr 20001") {
		// The ILB has no forwarding rule: its route is not applied.
		t.Fatalf("a's policy-based routes:\n%s", ca)
	}
	if !strings.Contains(ca, "pbrkeep 169.254.169.254/32\n") {
		t.Fatalf("a's pbr keeps:\n%s", ca)
	}
	if cb := conf(vb); strings.Contains(cb, "pbr ") {
		t.Fatalf("b has a's policy-based routes:\n%s", cb)
	}
	// The next hop's load balancer: two backends in a group, behind an
	// INTERNAL backend service with a health check.
	be1, be2 := vm("be1", "a"), vm("be2", "a")
	ig := "projects/" + project + "/zones/" + zone + "/instanceGroups/ig"
	bsRel := "projects/" + project + "/regions/" + region + "/backendServices/bs"
	hcRel := "projects/" + project + "/regions/" + region + "/healthChecks/hc"
	s.mu.Lock()
	s.res[ig] = obj{"name": "ig", "zone": zone, "network": netA, "_members": []any{
		"projects/" + project + "/zones/" + zone + "/instances/be1", "projects/" + project + "/zones/" + zone + "/instances/be2"}}
	s.res[hcRel] = obj{"name": "hc", "type": "TCP", "tcpHealthCheck": obj{"port": float64(80)}}
	s.res[bsRel] = obj{"name": "bs", "loadBalancingScheme": "INTERNAL", "protocol": "TCP", "network": netA, "healthChecks": []any{hcRel},
		"backends": []any{obj{"group": ig}}}
	s.res["projects/"+project+"/regions/"+region+"/forwardingRules/ilb"] = obj{"name": "ilb", "loadBalancingScheme": "INTERNAL",
		"network": netA, "IPAddress": "10.1.0.100", "backendService": bsRel}
	s.mu.Unlock()
	ip1, ip2 := ipOf(be1), ipOf(be2)
	if ip2 < ip1 {
		ip1, ip2 = ip2, ip1
	}
	// No backend is healthy yet: all of them take the traffic.
	ca = conf(va)
	if !strings.Contains(ca, "pbr 20001 all all all "+ip1+","+ip2+" any 0x37\n") {
		t.Fatalf("a's route through the load balancer, no backend healthy:\n%s", ca)
	}
	// One healthy: only it.
	s.mu.Lock()
	set, _ := s.backendSetLocked(bsRel)
	healthyIP := ""
	for _, ep := range set.groups[0].endpoints {
		if strings.HasSuffix(ep.instance, "/be2") {
			s.lb.health.mu.Lock()
			if s.lb.health.states == nil {
				s.lb.health.states = map[string]*hcState{}
			}
			s.lb.health.states[probeKeyOf(set.hc, set.probe, ep, s.probePortLocked(set.probe, ep))] = &hcState{healthy: true}
			s.lb.health.mu.Unlock()
			healthyIP = ep.vmNet.ip
		}
	}
	s.res[bsRel]["sessionAffinity"] = "CLIENT_IP"
	s.mu.Unlock()
	ca = conf(va)
	if !strings.Contains(ca, "pbr 20001 all all all "+healthyIP+" any 0x3\n") {
		t.Fatalf("a's route through the load balancer, be2 healthy, CLIENT_IP:\n%s", ca)
	}
	// A backend never routes to itself: be2, the one healthy backend,
	// tagged, has no route through the load balancer.
	s.mu.Lock()
	s.res["projects/"+project+"/zones/"+zone+"/instances/be2"]["tags"] = obj{"items": []any{"pbr"}}
	s.mu.Unlock()
	if cb := conf(be2); strings.Contains(cb, "pbr 20001") {
		t.Fatalf("be2 routes to itself:\n%s", cb)
	}
	for aff, want := range map[string]string{"NONE": "0x37", "CLIENT_IP_PORT_PROTO": "0x37", "CLIENT_IP_PROTO": "0x7", "CLIENT_IP_NO_DESTINATION": "0x1", "CLIENT_IP": "0x3"} {
		if got := pbrHashFields(aff); got != want {
			t.Errorf("pbrHashFields(%s) = %s, want %s", aff, got, want)
		}
	}

	// Per route (#2425): a second load balancer, CLIENT_IP_NO_DESTINATION,
	// without a health check, its one group's two backends: each route
	// hashes on its own load balancer's fields, not the first route's.
	bs2 := "projects/" + project + "/regions/" + region + "/backendServices/bs2"
	s.mu.Lock()
	s.res[bs2] = obj{"name": "bs2", "loadBalancingScheme": "INTERNAL", "protocol": "TCP", "network": netA,
		"sessionAffinity": "CLIENT_IP_NO_DESTINATION", "backends": []any{obj{"group": ig}}}
	s.res["projects/"+project+"/regions/"+region+"/forwardingRules/ilb2"] = obj{"name": "ilb2", "loadBalancingScheme": "INTERNAL",
		"network": netA, "IPAddress": "10.1.0.101", "backendService": bs2}
	s.mu.Unlock()
	s.SetPolicyRoutes([]PolicyRoute{
		{Name: "one", Network: netA, Priority: 100, Protocol: "tcp", Src: "0.0.0.0/0", Dst: "10.8.0.0/16", AllVMs: true, NextHopILB: "10.1.0.100"},
		{Name: "two", Network: netA, Priority: 200, Protocol: "all", Src: "0.0.0.0/0", Dst: "10.7.0.0/16", AllVMs: true, NextHopILB: "10.1.0.101"},
	})
	ca = conf(va)
	if !strings.Contains(ca, "pbr 20000 tcp all 10.8.0.0/16 "+healthyIP+" any 0x3\n") ||
		!strings.Contains(ca, "pbr 20001 all all 10.7.0.0/16 "+ip1+","+ip2+" any 0x1\n") || strings.Contains(ca, "pbrhash") {
		t.Fatalf("two load balancers' routes:\n%s", ca)
	}
	// Failover backends (failover-overview): be1 primary, be2 failover,
	// each in a group of its own, under bs's health check (be2 healthy,
	// be1 not): the eligible backends are the healthy failover one.
	igP, igF := "projects/"+project+"/zones/"+zone+"/instanceGroups/igp", "projects/"+project+"/zones/"+zone+"/instanceGroups/igf"
	s.mu.Lock()
	s.res[igP] = obj{"name": "igp", "zone": zone, "network": netA, "_members": []any{"projects/" + project + "/zones/" + zone + "/instances/be1"}}
	s.res[igF] = obj{"name": "igf", "zone": zone, "network": netA, "_members": []any{"projects/" + project + "/zones/" + zone + "/instances/be2"}}
	s.res[bs2]["healthChecks"] = []any{hcRel}
	s.res[bs2]["backends"] = []any{obj{"group": igP}, obj{"group": igF, "failover": true}}
	s.mu.Unlock()
	if ca = conf(va); !strings.Contains(ca, "pbr 20001 all all 10.7.0.0/16 "+healthyIP+" any 0x1\n") {
		t.Fatalf("no healthy primary: the healthy failover backend:\n%s", ca)
	}
	// Neither healthy: the unhealthy primary ones; with
	// dropTrafficIfUnhealthy, a blackhole.
	s.mu.Lock()
	set2, _ := s.backendSetLocked(bs2)
	for _, g := range set2.groups {
		for _, ep := range g.endpoints {
			s.lb.health.mu.Lock()
			s.lb.health.states[probeKeyOf(set2.hc, set2.probe, ep, s.probePortLocked(set2.probe, ep))] = &hcState{healthy: false}
			s.lb.health.mu.Unlock()
		}
	}
	s.mu.Unlock()
	be1IP := ipOf(be1)
	if ca = conf(va); !strings.Contains(ca, "pbr 20001 all all 10.7.0.0/16 "+be1IP+" any 0x1\n") {
		t.Fatalf("none healthy: the unhealthy primary:\n%s", ca)
	}
	s.mu.Lock()
	s.res[bs2]["failoverPolicy"] = obj{"dropTrafficIfUnhealthy": true}
	s.mu.Unlock()
	if ca = conf(va); !strings.Contains(ca, "pbr 20001 all all 10.7.0.0/16 blackhole any -\n") {
		t.Fatalf("none healthy, dropTrafficIfUnhealthy: a blackhole:\n%s", ca)
	}
	// be2 healthy again for what follows (bs shares the health check).
	s.mu.Lock()
	for _, g := range set2.groups {
		for _, ep := range g.endpoints {
			if strings.HasSuffix(ep.instance, "/be2") {
				s.lb.health.mu.Lock()
				s.lb.health.states[probeKeyOf(set2.hc, set2.probe, ep, s.probePortLocked(set2.probe, ep))] = &hcState{healthy: true}
				s.lb.health.mu.Unlock()
			}
		}
	}
	s.mu.Unlock()

	// Scopes: a route of the whole network applies on its VPN tunnels'
	// and VLAN attachments' endpoints too, to what arrives over the link;
	// an attachment-scoped one on its region's attachments only (or every
	// region's, "all"), never on a VM or a tunnel.
	s.SetPolicyRoutes([]PolicyRoute{
		{Name: "net", Network: netA, Priority: 100, Protocol: "tcp", Src: "0.0.0.0/0", Dst: "10.9.0.0/16", AllVMs: true, Hybrid: true, DefaultRouting: true},
		{Name: "ic", Network: netA, Priority: 200, Protocol: "all", Src: "192.168.0.0/16", Dst: "0.0.0.0/0", AttachmentRegion: region, NextHopILB: "10.1.0.100"},
		{Name: "icall", Network: netA, Priority: 300, Protocol: "udp", Src: "0.0.0.0/0", Dst: "10.1.0.0/24", AttachmentRegion: "all", DefaultRouting: true},
	})
	ep := func(sp BGPSpeaker) string {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.pbrEndpointLinesLocked(sp)
	}
	att := ep(BGPSpeaker{Network: netA, Region: region, Attachment: true})
	for _, want := range []string{"pbr 20000 tcp all 10.9.0.0/16 default vpn0 -\n", "pbr 20001 all 192.168.0.0/16 all " + healthyIP + " vpn0 0x3\n",
		"pbr 20002 udp all 10.1.0.0/24 default vpn0 -\n", "pbrkeep 169.254.169.254/32\n"} {
		if !strings.Contains(att, want) {
			t.Fatalf("the attachment's endpoint lacks %q:\n%s", want, att)
		}
	}
	if other := ep(BGPSpeaker{Network: netA, Region: "us-east1", Attachment: true}); strings.Contains(other, "192.168.0.0/16") || !strings.Contains(other, "10.1.0.0/24 default vpn0 -") {
		t.Fatalf("another region's attachment:\n%s", other)
	}
	if tun := ep(BGPSpeaker{Network: netA, Region: region}); !strings.Contains(tun, "pbr 20000 tcp all 10.9.0.0/16 default vpn0 -\n") || strings.Contains(tun, "pbr 20001") {
		t.Fatalf("a VPN tunnel's endpoint:\n%s", tun)
	}
	if ca := conf(va); !strings.Contains(ca, "pbr 20000 tcp all 10.9.0.0/16 default any -\n") || strings.Contains(ca, "pbr 20001") {
		t.Fatalf("a VM has the attachments' routes:\n%s", ca)
	}
	if other := ep(BGPSpeaker{Network: netB, Region: region, Attachment: true}); other != "" {
		t.Fatalf("another network's attachment:\n%s", other)
	}
}

// TestPBREligible (#2425): failover-overview's eligible backends, rule
// by rule.
func TestPBREligible(t *testing.T) {
	p, f := []string{"p1", "p2", "p3", "p4"}, []string{"f1", "f2"}
	for _, c := range []struct {
		name     string
		ph, fh   []string
		failover []string
		ratio    float64
		drop     bool
		want     string
		dropped  bool
	}{
		{name: "no failover backends, some healthy", ph: []string{"p2"}, want: "p2"},
		{name: "no failover backends, none healthy", want: "p1,p2,p3,p4"},
		{name: "no healthy primary", failover: f, fh: []string{"f2"}, want: "f2"},
		{name: "no healthy failover", failover: f, ph: []string{"p1"}, ratio: 0.9, want: "p1"},
		{name: "ratio 0", failover: f, ph: []string{"p1"}, fh: f, want: "p1"},
		{name: "at the ratio", failover: f, ph: []string{"p1", "p2"}, fh: f, ratio: 0.5, want: "p1,p2"},
		{name: "below the ratio", failover: f, ph: []string{"p1"}, fh: f, ratio: 0.5, want: "f1,f2"},
		{name: "none healthy", failover: f, want: "p1,p2,p3,p4"},
		{name: "none healthy, drop", failover: f, drop: true, dropped: true},
	} {
		got, dropped := pbrEligible(p, c.ph, c.failover, c.fh, c.ratio, c.drop)
		if strings.Join(got, ",") != c.want || dropped != c.dropped {
			t.Errorf("%s: %v %v, want %s %v", c.name, got, dropped, c.want, c.dropped)
		}
	}
}
