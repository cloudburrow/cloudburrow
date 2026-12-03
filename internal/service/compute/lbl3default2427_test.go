package compute

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// waitAddrs polls the rule's listener addresses until want holds them.
func waitAddrs(t *testing.T, s *Server, rel string, ok func([]string) bool) []string {
	t.Helper()
	var got []string
	for i := 0; i < 100; i++ {
		s.lbChangedLockedNudge()
		if got = s.RuleAddresses(rel); ok(got) {
			return got
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s listens on %v", rel, got)
	return nil
}

func (s *Server) lbChangedLockedNudge() {
	s.mu.Lock()
	s.lbChangedLocked()
	s.mu.Unlock()
}

// portsOf are the rule ports of "PORT=HOST:HOSTPORT" entries.
func portsOf(addrs []string) []string {
	var out []string
	for _, a := range addrs {
		out = append(out, a[:strings.Index(a, "=")])
	}
	sort.Strings(out)
	return out
}

// An L3_DEFAULT rule no Kubernetes Engine Service made (#2427) listens on
// the TCP and UDP ports its network's enabled ingress allow rules name,
// within their destinationRanges, and follows them as they change.
func TestL3DefaultRulePortsFromFirewall2427(t *testing.T) {
	s, err := New(Options{VMs: fakeVMs{free: 1 << 40}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	const p, region = "l3d", "us-central1"
	must := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, p, path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	r := "regions/" + region + "/"
	must("POST", r+"healthChecks", obj{"name": "hc", "type": "TCP", "tcpHealthCheck": obj{"port": 80}})
	must("POST", r+"backendServices", obj{"name": "l3", "protocol": "UNSPECIFIED", "loadBalancingScheme": "EXTERNAL",
		"healthChecks": []any{"projects/" + p + "/" + r + "healthChecks/hc"}})
	must("POST", r+"forwardingRules", obj{"name": "all", "IPProtocol": "L3_DEFAULT", "allPorts": true, "loadBalancingScheme": "EXTERNAL",
		"backendService": "projects/" + p + "/" + r + "backendServices/l3"})
	rel := "projects/" + p + "/" + r + "forwardingRules/all"
	ip := str(must("GET", r+"forwardingRules/all", nil), "IPAddress")
	// The default network's default-allow-ssh and default-allow-rdp;
	// default-allow-internal's 0-65535 is every port, which is not
	// listened on.
	waitAddrs(t, s, rel, func(a []string) bool { return reflect.DeepEqual(portsOf(a), []string{"22", "3389"}) })
	must("POST", "global/firewalls", obj{"name": "web", "network": "global/networks/default",
		"allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"80", "8000-8002"}}, obj{"IPProtocol": "udp", "ports": []any{"53"}}}})
	// Not the rule's: another address, disabled, egress, every port.
	must("POST", "global/firewalls", obj{"name": "other", "network": "global/networks/default", "destinationRanges": []any{"192.0.2.9/32"},
		"allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"9000"}}}})
	must("POST", "global/firewalls", obj{"name": "off", "network": "global/networks/default", "disabled": true,
		"allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"9001"}}}})
	must("POST", "global/firewalls", obj{"name": "out", "network": "global/networks/default", "direction": "EGRESS",
		"allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"9002"}}}})
	must("POST", "global/firewalls", obj{"name": "any", "network": "global/networks/default",
		"allowed": []any{obj{"IPProtocol": "all"}}})
	must("POST", "global/firewalls", obj{"name": "wide", "network": "global/networks/default",
		"allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"1-65535"}}, obj{"IPProtocol": "udp", "ports": []any{"100-200"}}}})
	must("POST", "global/firewalls", obj{"name": "mine", "network": "global/networks/default", "destinationRanges": []any{ip + "/32"},
		"allowed": []any{obj{"IPProtocol": "udp", "ports": []any{"5000"}}}})
	want := []string{"22", "3389", "5000", "53", "80", "8000", "8001", "8002"}
	waitAddrs(t, s, rel, func(a []string) bool { return reflect.DeepEqual(portsOf(a), want) })
	// Each port is listened on in its protocols.
	s.mu.Lock()
	ports := s.lbRulePortsLocked(rel, s.res[rel])
	s.mu.Unlock()
	if want := []rulePort{{22, false}, {53, true}, {80, false}, {3389, false}, {5000, true}, {8000, false}, {8001, false}, {8002, false}}; !reflect.DeepEqual(ports, want) {
		t.Errorf("ports %v, want %v", ports, want)
	}
	must("DELETE", "global/firewalls/web", nil)
	waitAddrs(t, s, rel, func(a []string) bool { return reflect.DeepEqual(portsOf(a), []string{"22", "3389", "5000"}) })
}

// A TCP and a UDP rule at one address (a split mixed-protocol Service's,
// or a user's two rules at one reserved address) listen on one host port
// for a port they share, as one address takes both on Google (#2427).
func TestRulesAtOneAddressShareHostPorts2427(t *testing.T) {
	s, err := New(Options{VMs: fakeVMs{free: 1 << 40}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	const p, region = "share", "us-central1"
	must := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, p, path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	r := "regions/" + region + "/"
	must("POST", r+"targetPools", obj{"name": "tp"})
	must("POST", r+"addresses", obj{"name": "a", "addressType": "EXTERNAL"})
	ip := str(must("GET", r+"addresses/a", nil), "address")
	for _, x := range []obj{{"name": "t", "IPProtocol": "TCP", "portRange": "53-53"}, {"name": "u", "IPProtocol": "UDP", "portRange": "53-53"}} {
		x["IPAddress"], x["target"], x["loadBalancingScheme"] = ip, "projects/"+p+"/"+r+"targetPools/tp", "EXTERNAL"
		must("POST", r+"forwardingRules", x)
	}
	one := func(a []string) bool { return len(a) == 1 }
	tcp := waitAddrs(t, s, "projects/"+p+"/"+r+"forwardingRules/t", one)
	udp := waitAddrs(t, s, "projects/"+p+"/"+r+"forwardingRules/u", one)
	if tcp[0] != udp[0] {
		t.Errorf("the TCP rule listens on %s, the UDP rule on %s: want one host port", tcp[0], udp[0])
	}
}
