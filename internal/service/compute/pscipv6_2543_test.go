package compute

import (
	"errors"
	"net"
	"strings"
	"testing"
)

// TestPSCIPv6Endpoints2543: Private Service Connect endpoints for a
// published service by IP version (#2543). forwardingRules.insert with
// ipVersion IPV6 (or a reserved IPv6 address) takes a /96 of a dual-stack
// or IPv6-only subnetwork's internal range, answered as IPAddress
// ADDRESS/96 and ipVersion IPV6; an EXTERNAL or IPv4-only subnetwork is
// refused, and an IPv4 endpoint on an IPv6-only subnetwork. Automation
// (CreateAutoEndpoint) takes a policy's subnetworks that support the
// endpoint's version, failing ErrNoCompatibleSubnet when none does;
// CompatibleSubnetworks answers them. A dual-stack VM reaches an IPv6
// endpoint through relay6 to the producer's IPv4 target, an IPv4-only VM
// does not, and the IPv4 endpoint stays in the nftables rewrite.
func TestPSCIPv6Endpoints2543(t *testing.T) {
	const p, region, zone = "v6psc", "us-central1", "us-central1-a"
	const attach = "projects/prod/regions/us-central1/serviceAttachments/vk-0"
	s, _ := newTestServer(t, Options{VMs: fakeVMs{}, ServiceAttachment: func(link, consumer string) (PrivateService, bool, bool) {
		if link != attach {
			return PrivateService{}, false, false
		}
		return PrivateService{Name: "memorystore", Port: 6379, TargetIP: "10.96.3.3", TargetPort: 6379}, true, true
	}})
	must := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, p, path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	fails := func(path string, body obj) {
		t.Helper()
		if _, err := s.Call("POST", p, path, nil, body); ErrorStatus(err) != 400 {
			t.Fatalf("POST %s %v: %v, want 400", path, body, err)
		}
	}
	r := "regions/" + region + "/"
	nw := "projects/" + p + "/global/networks/v6"
	must("POST", "global/networks", obj{"name": "v6", "autoCreateSubnetworks": false, "enableUlaInternalIpv6": true})
	must("POST", r+"subnetworks", obj{"name": "v4only", "network": "global/networks/v6", "ipCidrRange": "10.5.0.0/24"})
	must("POST", r+"subnetworks", obj{"name": "dual", "network": "global/networks/v6", "ipCidrRange": "10.6.0.0/24", "stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"})
	must("POST", r+"subnetworks", obj{"name": "only6", "network": "global/networks/v6", "stackType": "IPV6_ONLY", "ipv6AccessType": "INTERNAL"})
	must("POST", r+"subnetworks", obj{"name": "ext6", "network": "global/networks/v6", "ipCidrRange": "10.7.0.0/24", "stackType": "IPV4_IPV6", "ipv6AccessType": "EXTERNAL"})
	ep := func(name, sub, version string) obj {
		b := obj{"name": name, "network": "global/networks/v6", "target": attach, "subnetwork": r + "subnetworks/" + sub}
		if version != "" {
			b["ipVersion"] = version
		}
		return b
	}
	fails(r+"forwardingRules", ep("bad", "v4only", "IPV6"))
	fails(r+"forwardingRules", ep("bad", "ext6", "IPV6"))
	fails(r+"forwardingRules", ep("bad", "only6", ""))
	fails(r+"forwardingRules", ep("bad", "dual", "IPV5"))
	must("POST", r+"forwardingRules", ep("ep6", "only6", "IPV6"))
	fr := must("GET", r+"forwardingRules/ep6", nil)
	only6 := must("GET", r+"subnetworks/only6", nil)
	_, base, _ := net.ParseCIDR(str(only6, "ipv6CidrRange"))
	a6, ok := strings.CutSuffix(str(fr, "IPAddress"), "/96")
	if !ok || !base.Contains(net.ParseIP(a6)) || fr["ipVersion"] != "IPV6" || !strings.HasSuffix(str(fr, "subnetwork"), "/subnetworks/only6") ||
		fr["pscConnectionStatus"] != "ACCEPTED" {
		t.Fatalf("the IPv6 endpoint: %v", fr)
	}
	// A reserved internal IPv6 address names the version itself.
	must("POST", r+"addresses", obj{"name": "a6", "addressType": "INTERNAL", "ipVersion": "IPV6", "subnetwork": r + "subnetworks/dual"})
	b := ep("ep6b", "", "")
	delete(b, "subnetwork")
	b["IPAddress"] = "a6"
	must("POST", r+"forwardingRules", b)
	if frb, a := must("GET", r+"forwardingRules/ep6b", nil), must("GET", r+"addresses/a6", nil); frb["IPAddress"] != str(a, "address")+"/96" ||
		frb["ipVersion"] != "IPV6" || a["status"] != "IN_USE" {
		t.Fatalf("the reserved IPv6 endpoint %v, address %v", frb, a)
	}
	must("POST", r+"forwardingRules", ep("ep4", "dual", ""))
	fr4 := must("GET", r+"forwardingRules/ep4", nil)
	if ip := net.ParseIP(str(fr4, "IPAddress")); ip == nil || ip.To4() == nil || fr4["ipVersion"] != nil {
		t.Fatalf("the IPv4 endpoint: %v", fr4)
	}

	// Automation: the policy's subnetworks that support the version.
	subs := []string{"projects/" + p + "/" + r + "subnetworks/v4only", "projects/" + p + "/" + r + "subnetworks/dual", "projects/" + p + "/" + r + "subnetworks/only6"}
	if got := s.CompatibleSubnetworks(subs, p, region, "IPV6"); strings.Join(got, ",") != subs[1]+","+subs[2] {
		t.Fatalf("IPv6 subnetworks %v", got)
	}
	if got := s.CompatibleSubnetworks(subs, p, region, "IPV4"); strings.Join(got, ",") != subs[0]+","+subs[1] {
		t.Fatalf("IPv4 subnetworks %v", got)
	}
	if _, err := s.CreateAutoEndpoint(AutoEndpoint{Project: p, Region: region, Name: "auto6x", Network: nw, Subnetworks: subs[:1],
		Target: attach, IPVersion: "IPV6"}); !errors.Is(err, ErrNoCompatibleSubnet) {
		t.Fatalf("IPv6 on an IPv4-only policy: %v", err)
	}
	if _, err := s.CreateAutoEndpoint(AutoEndpoint{Project: p, Region: region, Name: "auto4x", Network: nw, Subnetworks: subs[2:],
		Target: attach, IPVersion: "IPV4"}); !errors.Is(err, ErrNoCompatibleSubnet) {
		t.Fatalf("IPv4 on an IPv6-only policy: %v", err)
	}
	auto6, err := s.CreateAutoEndpoint(AutoEndpoint{Project: p, Region: region, Name: "auto6", Network: nw, Subnetworks: subs,
		Target: attach, IPVersion: "IPV6"})
	if err != nil || strings.Contains(auto6.IP, "/") || net.ParseIP(auto6.IP).To4() != nil || auto6.Subnetwork != subs[1] {
		t.Fatalf("automated IPv6 endpoint %+v, %v", auto6, err)
	}
	if o := must("GET", r+"forwardingRules/auto6", nil); o["IPAddress"] != auto6.IP+"/96" || o["ipVersion"] != "IPV6" {
		t.Fatalf("automated IPv6 forwarding rule %v", o)
	}

	// The VMs' data plane.
	vm := func(name, stack string) obj {
		must("POST", "zones/"+zone+"/instances", obj{"name": name, "machineType": "zones/" + zone + "/machineTypes/e2-small",
			"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
			"networkInterfaces": []any{obj{"subnetwork": r + "subnetworks/dual", "stackType": stack}}})
		return s.res["projects/"+p+"/zones/"+zone+"/instances/"+name]
	}
	conf := func(inst obj) string {
		s.mu.Lock()
		defer s.mu.Unlock()
		c, _ := s.vpcConfigLocked(inst, "10.244.0.9")
		return c
	}
	dual, v4 := vm("dual", "IPV4_IPV6"), vm("v4", "IPV4_ONLY")
	c := conf(dual)
	for _, want := range []string{"relay6 " + a6 + " 6379 10.96.3.3:6379\n", "relay6 " + auto6.IP + " 6379 10.96.3.3:6379\n",
		"ip daddr " + str(fr4, "IPAddress") + " tcp dport 6379 dnat ip to 10.96.3.3:6379"} {
		if !strings.Contains(c, want) {
			t.Fatalf("the dual-stack VM lacks %q:\n%s", want, c)
		}
	}
	if !strings.Contains(c, `oifname "lo" ip6 daddr != `) || strings.Contains(c, "ip daddr "+a6) {
		t.Fatalf("the IPv6 endpoints are not relayed on lo alone:\n%s", c)
	}
	if c := conf(v4); strings.Contains(c, "relay6 ") || !strings.Contains(c, "ip daddr "+str(fr4, "IPAddress")+" tcp dport 6379") {
		t.Fatalf("the IPv4-only VM:\n%s", c)
	}
}
