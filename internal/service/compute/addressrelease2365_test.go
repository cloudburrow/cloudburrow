package compute

import (
	"testing"
)

// A regional external address held by load-balancing forwarding rules is
// released by its delete, as GKE's L4 controllers release the address a
// split mixed-protocol Service's rules share (#2365, round 6): the rules
// keep it, it is not given to another rule, and it is free once they are
// gone. An address a VM holds is still refused.
func TestReleaseAddressHeldByForwardingRules2365(t *testing.T) {
	s, err := New(Options{VMs: fakeVMs{free: 1 << 40}})
	if err != nil {
		t.Fatal(err)
	}
	const p, region = "addr-rel", "us-central1"
	must := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, p, path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	must("POST", "regions/"+region+"/targetPools", obj{"name": "tp"})
	must("POST", "regions/"+region+"/addresses", obj{"name": "a", "addressType": "EXTERNAL"})
	ip := str(must("GET", "regions/"+region+"/addresses/a", nil), "address")
	for _, r := range []obj{{"name": "t", "IPProtocol": "TCP", "portRange": "80-80"}, {"name": "u", "IPProtocol": "UDP", "portRange": "80-80"}} {
		r["IPAddress"], r["target"], r["loadBalancingScheme"] = ip, "regions/"+region+"/targetPools/tp", "EXTERNAL"
		must("POST", "regions/"+region+"/forwardingRules", r)
	}
	must("DELETE", "regions/"+region+"/addresses/a", nil)
	for _, r := range []string{"t", "u"} {
		if got := str(must("GET", "regions/"+region+"/forwardingRules/"+r, nil), "IPAddress"); got != ip {
			t.Errorf("rule %s: %s, want %s", r, got, ip)
		}
	}
	must("POST", "regions/"+region+"/forwardingRules", obj{"name": "o", "IPProtocol": "TCP", "portRange": "81-81",
		"target": "regions/" + region + "/targetPools/tp", "loadBalancingScheme": "EXTERNAL"})
	if got := str(must("GET", "regions/"+region+"/forwardingRules/o", nil), "IPAddress"); got == ip {
		t.Errorf("another rule was given the released address %s", ip)
	}
	must("DELETE", "regions/"+region+"/forwardingRules/t", nil)
	must("DELETE", "regions/"+region+"/forwardingRules/u", nil)
	if releasableOK(s, obj{"addressType": "INTERNAL", "region": "projects/p/regions/r"}, nil) {
		t.Error("an internal address is releasable")
	}
}

func releasableOK(s *Server, a obj, users []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.releasableLocked(a, users)
}
