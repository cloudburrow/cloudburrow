package compute

import (
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
)

// fp2359Server is a server with proj's network vpc (subnet 10.67.0.0/24),
// a network peer (10.68.0.0/24, ACTIVE both ways), and VMs a (10.67.0.2,
// tagged tagValues/2, vpc's network tag), b (10.67.0.3) and p (10.68.0.2,
// tagged tagValues/1, the organization's).
func fp2359Server(t *testing.T) (*Server, func(method, path string, body obj) (obj, error)) {
	t.Helper()
	opts := fpTestOptions()
	opts.SourceTags = func(full string) []int64 {
		switch {
		case strings.HasSuffix(full, "/instances/1"):
			return []int64{2}
		case strings.HasSuffix(full, "/instances/3"):
			return []int64{1}
		}
		return nil
	}
	s, _ := newTestServer(t, opts)
	call := func(method, path string, body obj) (obj, error) { return s.Call(method, "proj", path, nil, body) }
	must := func(method, path string, body obj) {
		t.Helper()
		if _, err := call(method, path, body); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	must("POST", "global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false})
	must("POST", "global/networks", obj{"name": "peer", "autoCreateSubnetworks": false})
	must("POST", "regions/us-central1/subnetworks", obj{"name": "s", "network": "global/networks/vpc", "ipCidrRange": "10.67.0.0/24"})
	must("POST", "regions/us-central1/subnetworks", obj{"name": "ps", "network": "global/networks/peer", "ipCidrRange": "10.68.0.0/24"})
	s.mu.Lock()
	const vpc, peer = "projects/proj/global/networks/vpc", "projects/proj/global/networks/peer"
	s.res[vpc]["peerings"] = []any{obj{"name": "to-peer", "network": peer, "state": "ACTIVE"}}
	s.res[peer]["peerings"] = []any{obj{"name": "to-vpc", "network": vpc, "state": "ACTIVE"}}
	vm := func(name, id, network, ip string) {
		s.res["projects/proj/zones/us-central1-a/instances/"+name] = obj{"name": name, "selfLink": "projects/proj/zones/us-central1-a/instances/" + name, "id": id, "zone": "us-central1-a", "status": stRunning,
			"networkInterfaces": []any{obj{"network": network, "networkIP": ip, "subnetwork": "projects/proj/regions/us-central1/subnetworks/s"}}}
	}
	vm("a", "1", vpc, "10.67.0.2")
	vm("b", "2", vpc, "10.67.0.3")
	vm("p", "3", peer, "10.68.0.2")
	s.mu.Unlock()
	must("POST", "global/firewallPolicies", obj{"name": "pol"})
	must("POST", "global/firewallPolicies/pol/addAssociation", obj{"name": "a", "attachmentTarget": vpc})
	return s, call
}

func fp2359Decide(s *Server, v vmNet, dir, src, dst string, port int) fwDecision {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fwDecide(s.fwStagesLocked(v, dir, nil), dir,
		fwConn{src: netip.MustParseAddr(src), dst: netip.MustParseAddr(dst), proto: "tcp", port: port})
}

var fp2359B = vmNet{rel: "projects/proj/zones/us-central1-a/instances/b", name: "b", project: "proj", zone: "us-central1-a",
	network: "projects/proj/global/networks/vpc", ip: "10.67.0.3"}

// TestFirewallPolicyNetworkContexts checks srcNetworkScope/Type/Context,
// destNetworkScope/Context and srcNetworks: their validation as Google's
// understand-network-contexts page states it, and their enforcement.
func TestFirewallPolicyNetworkContexts(t *testing.T) {
	s, call := fp2359Server(t)
	l4 := []any{obj{"ipProtocol": "tcp", "ports": []any{"22"}}}
	add := func(prio float64, dir, action string, m obj) error {
		m["layer4Configs"] = l4
		_, err := call("POST", "global/firewallPolicies/pol/addRule", obj{"priority": prio, "direction": dir, "action": action, "match": m})
		return err
	}
	for _, c := range []struct {
		dir  string
		m    obj
		want string
	}{
		{"INGRESS", obj{"srcNetworkScope": "VPC_NETWORKS"}, "srcNetworks"},
		{"INGRESS", obj{"srcNetworkContext": "INTRA_VPC"}, "other than the network context"},
		{"INGRESS", obj{"srcNetworkContext": "INTERNET", "srcSecureTags": []any{obj{"name": "tagValues/1"}}}, "internet network context"},
		{"EGRESS", obj{"destNetworkContext": "VPC_NETWORKS", "destIpRanges": []any{"0.0.0.0/0"}}, "destNetworkContext"},
		{"INGRESS", obj{"srcNetworkScope": "INTERNET", "srcNetworkContext": "NON_INTERNET"}, "another network context"},
		{"INGRESS", obj{"srcNetworkContext": "INTRA_VPC", "srcIpRanges": []any{"10.0.0.0/8"}, "srcNetworks": []any{"global/networks/vpc"}}, "srcNetworks"},
		{"EGRESS", obj{"srcNetworkContext": "INTERNET", "destIpRanges": []any{"0.0.0.0/0"}}, ""},
	} {
		err := add(5, c.dir, "deny", c.m)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want 400 naming %q", c.m, err, c.want)
		}
	}
	// INTRA_VPC: the network's own subnets.
	if err := add(10, "INGRESS", "deny", obj{"srcNetworkContext": "INTRA_VPC", "srcIpRanges": []any{"10.0.0.0/8"}}); err != nil {
		t.Fatal(err)
	}
	// VPC_NETWORKS: the peer's.
	if err := add(11, "INGRESS", "allow", obj{"srcNetworkScope": "VPC_NETWORKS", "srcNetworks": []any{"projects/proj/global/networks/peer"}, "srcIpRanges": []any{"0.0.0.0/0"}}); err != nil {
		t.Fatal(err)
	}
	// INTERNET alone is a source.
	if err := add(12, "INGRESS", "deny", obj{"srcNetworkType": "INTERNET"}); err != nil {
		t.Fatal(err)
	}
	// NON_INTERNET destination.
	if err := add(13, "EGRESS", "deny", obj{"destNetworkContext": "NON_INTERNET"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		src   string
		allow bool
	}{
		{"10.67.0.2", false}, // INTRA_VPC deny
		{"10.68.0.2", true},  // the peer, VPC_NETWORKS allow
		{"203.0.113.9", false},
		{"10.99.0.1", false}, // not internet, no rule: the implied deny
	} {
		if d := fp2359Decide(s, fp2359B, "INGRESS", c.src, fp2359B.ip, 22); d.allow != c.allow {
			t.Errorf("from %s: allow %v, want %v (%v)", c.src, d.allow, c.allow, d.rule)
		}
	}
	if d := fp2359Decide(s, fp2359B, "EGRESS", fp2359B.ip, "10.68.0.2", 22); d.allow || d.policy == nil {
		t.Errorf("egress to the peer (non-internet): %v", d)
	}
	if d := fp2359Decide(s, fp2359B, "EGRESS", fp2359B.ip, "198.51.100.1", 22); !d.allow {
		t.Errorf("egress to the internet: %v", d)
	}
	// The guest's table holds the contexts.
	s.mu.Lock()
	table := firewallStagesNFT(fp2359B, nil, s.fwStagesLocked(fp2359B, "INGRESS", nil), s.fwStagesLocked(fp2359B, "EGRESS", nil), nil)
	s.mu.Unlock()
	for _, want := range []string{
		`ip saddr { 10.0.0.0/8 } ip saddr { 10.67.0.0/24 } meta l4proto tcp th dport { 22 } drop`,
		`ip saddr { 0.0.0.0/0 } ip saddr { 10.68.0.0/24 } meta l4proto tcp th dport { 22 } accept`,
		`ip saddr != {`,
		`ct original ip daddr {`,
	} {
		if !strings.Contains(table, want) {
			t.Errorf("%q missing from:\n%s", want, table)
		}
	}
}

// TestFirewallPolicyPeeredSourceTags checks that srcSecureTags match the
// VMs of an ACTIVE-peered network, an organization tag on any network and
// a network's tag only on its own.
func TestFirewallPolicyPeeredSourceTags(t *testing.T) {
	s, call := fp2359Server(t)
	for _, r := range []obj{
		{"priority": 10.0, "direction": "INGRESS", "action": "allow", "match": obj{"srcSecureTags": []any{obj{"name": "tagValues/1"}},
			"layer4Configs": []any{obj{"ipProtocol": "tcp", "ports": []any{"22"}}}}},
		{"priority": 11.0, "direction": "INGRESS", "action": "allow", "match": obj{"srcSecureTags": []any{obj{"name": "tagValues/2"}},
			"layer4Configs": []any{obj{"ipProtocol": "tcp", "ports": []any{"23"}}}}},
	} {
		if _, err := call("POST", "global/firewallPolicies/pol/addRule", r); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		src   string
		port  int
		allow bool
	}{
		{"10.68.0.2", 22, true},  // p, on the peer, carries the organization's tag
		{"10.67.0.2", 22, false}, // a carries vpc's tag, not the organization's
		{"10.67.0.2", 23, true},  // a's own network's tag
		{"10.68.0.2", 23, false},
	} {
		if d := fp2359Decide(s, fp2359B, "INGRESS", c.src, fp2359B.ip, c.port); d.allow != c.allow {
			t.Errorf("%s:%d allow %v, want %v", c.src, c.port, d.allow, c.allow)
		}
	}
	// Without the peering, the peer's VM is no source.
	s.mu.Lock()
	s.res["projects/proj/global/networks/vpc"]["peerings"] = []any{}
	s.mu.Unlock()
	if d := fp2359Decide(s, fp2359B, "INGRESS", "10.68.0.2", fp2359B.ip, 22); d.allow {
		t.Errorf("unpeered: %v", d)
	}
}

// TestFirewallPolicyQuotas checks the rule attribute quota (an address
// group's capacity counts) and the policy count quota, with 413
// quotaExceeded, and a Cloud Quotas value changing them.
func TestFirewallPolicyQuotas(t *testing.T) {
	s, call := fp2359Server(t)
	quotalimit.Use(fpQuotaSource{FPQuotaGlobalRuleAttributes: 30, FPQuotaGlobalPolicies: 2})
	t.Cleanup(func() { quotalimit.Use(nil) })
	s.opts.NetSec = fpCapacities{"projects/proj/locations/global/addressGroups/big": 20}
	rule := func(prio float64, m obj) obj {
		m["layer4Configs"] = []any{obj{"ipProtocol": "tcp", "ports": []any{"22"}}}
		return obj{"priority": prio, "direction": "INGRESS", "action": "allow", "match": m}
	}
	// The two default rules of each kind (8 at 2 each) leave 14.
	if _, err := call("POST", "global/firewallPolicies/pol/addRule", rule(1, obj{"srcIpRanges": []any{"10.0.0.0/8"}})); err != nil {
		t.Fatal(err)
	}
	_, err := call("POST", "global/firewallPolicies/pol/addRule", rule(2, obj{"srcAddressGroups": []any{"projects/proj/locations/global/addressGroups/big"}}))
	if fpHTTPCode(err) != http.StatusRequestEntityTooLarge || !strings.Contains(err.Error(), "RULE_ATTRIBUTES_PER_GLOBAL_NETWORK_FIREWALL_POLICY") {
		t.Fatalf("capacity over the quota: %v", err)
	}
	if got := s.FirewallPolicyQuotaUsage("proj", FPQuotaGlobalPolicies, nil); got != 1 {
		t.Fatalf("policies in use: %d", got)
	}
	if _, err := call("POST", "global/firewallPolicies", obj{"name": "two"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call("POST", "global/firewallPolicies", obj{"name": "three"}); fpHTTPCode(err) != http.StatusRequestEntityTooLarge {
		t.Fatalf("third policy: %v", err)
	}
}

type fpQuotaSource map[string]int64

func (q fpQuotaSource) Value(_, _, id string, _ map[string]string) (int64, bool) {
	v, ok := q[id]
	return v, ok
}

// fpCapacities is a NetSec with address groups' capacities.
type fpCapacities map[string]int

func (c fpCapacities) PolicyExists(string) bool                 { return false }
func (c fpCapacities) ServerTLS(string) (ServerTLSPolicy, bool) { return ServerTLSPolicy{}, false }
func (c fpCapacities) Authorize(AuthzRequest) AuthzVerdict      { return AuthzVerdict{} }

// fpHTTPCode is an API error's HTTP status, 0 for none.
func fpHTTPCode(err error) int {
	if ae, ok := err.(*apiError); ok {
		return ae.code
	}
	return 0
}

func (c fpCapacities) FirewallAddressGroupItems(string) ([]string, bool) {
	return []string{"10.1.0.0/16"}, true
}
func (c fpCapacities) FirewallAddressGroupCapacity(name string) (int, bool) {
	v, ok := c[name]
	return v, ok
}

// TestFirewallPolicyLogs checks a logged rule's guest set and the entries
// its 5-tuples become, in the policy log format.
func TestFirewallPolicyLogs(t *testing.T) {
	s, call := fp2359Server(t)
	var got []FirewallLogEntry
	s.opts.FirewallLog = func(e FirewallLogEntry) { got = append(got, e) }
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	s.opts.Now = func() time.Time { return now }
	if _, err := call("POST", "global/firewallPolicies/pol/addRule", obj{"priority": 10.0, "direction": "INGRESS", "action": "deny", "enableLogging": true,
		"match": obj{"srcIpRanges": []any{"10.67.0.0/24"}, "layer4Configs": []any{obj{"ipProtocol": "tcp", "ports": []any{"22"}}}}}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	in := s.fwStagesLocked(fp2359B, "INGRESS", nil)
	table := firewallStagesNFT(fp2359B, nil, in, s.fwStagesLocked(fp2359B, "EGRESS", nil), nil)
	targets := s.fwLogTargetsLocked()
	s.mu.Unlock()
	var set string
	for _, st := range in {
		for _, r := range st.rules {
			if r.logSet != "" {
				set = r.logSet
			}
		}
	}
	if set == "" || !strings.Contains(table, "set "+set+"4 {") || !strings.Contains(table, "update @"+set+"4 { ip saddr . th sport . ip daddr . th dport . meta l4proto }") {
		t.Fatalf("log set %q missing:\n%s", set, table)
	}
	var tb fwLogTarget
	for _, x := range targets {
		if x.rel == fp2359B.rel {
			tb = x
		}
	}
	if tb.sets[set+"4"].rule == nil {
		t.Fatalf("targets: %+v", targets)
	}
	doc := `{"nftables": [{"metainfo": {"version": "1.0.6"}}, {"set": {"family": "inet", "name": "` + set + `4", "table": "cloudburrow", "type": ["ipv4_addr", "inet_service", "ipv4_addr", "inet_service", "inet_proto"], "timeout": 10,
	"elem": [{"elem": {"val": {"concat": ["10.67.0.2", 40000, "10.67.0.3", 22, "tcp"]}, "timeout": 10, "expires": 9}}]}}]}
nft: no such set
{"nftables": []}`
	elems := parseLogSets(doc)
	if len(elems) != 1 || elems[0].dst.Port() != 22 || elems[0].proto != "tcp" {
		t.Fatalf("elems: %+v", elems)
	}
	s.mu.Lock()
	first := s.fwLogElemsLocked(tb, elems)
	again := s.fwLogElemsLocked(tb, elems) // same packets, under 5 s: none
	now = now.Add(6 * time.Second)
	elems[0].expires = 10 // a new packet refreshed it
	later := s.fwLogElemsLocked(tb, elems)
	s.mu.Unlock()
	if len(first) != 1 || len(again) != 0 || len(later) != 1 {
		t.Fatalf("entries %d, %d, %d; want 1, 0, 1", len(first), len(again), len(later))
	}
	p := first[0].Payload
	d := p["rule_details"].(map[string]any)
	pol, _ := call("GET", "global/firewallPolicies/pol", nil)
	if p["disposition"] != "DENIED" || d["reference"] != "network:vpc/firewallPolicy:"+str(pol, "id") || d["action"] != "DENY" || d["direction"] != "INGRESS" ||
		d["priority"] != 10.0 {
		t.Fatalf("payload: %v", p)
	}
	if ri, _ := p["remote_instance"].(map[string]any); ri["vm_name"] != "a" {
		t.Fatalf("remote_instance: %v", p["remote_instance"])
	}
	if inst, _ := p["instance"].(map[string]any); inst["vm_name"] != "b" {
		t.Fatalf("instance: %v", p["instance"])
	}
	if first[0].Project != "proj" || first[0].Labels["subnetwork_name"] != "s" {
		t.Fatalf("entry: %+v", first[0])
	}
}

// TestFirewallPolicyInternalManagedLB checks INTERNAL_MANAGED_LB rules'
// validation and their decision on a connection to the load balancer.
func TestFirewallPolicyInternalManagedLB(t *testing.T) {
	s, call := fp2359Server(t)
	s.mu.Lock()
	const frRel = "projects/proj/regions/us-central1/forwardingRules/ilb"
	s.res[frRel] = obj{"name": "ilb", "id": "777", "region": "us-central1", "loadBalancingScheme": "INTERNAL_MANAGED",
		"network": "projects/proj/global/networks/vpc", "subnetwork": "projects/proj/regions/us-central1/subnetworks/s", "IPAddress": "10.67.0.50"}
	s.res["projects/proj/regions/us-central1/forwardingRules/ext"] = obj{"name": "ext", "id": "778", "region": "us-central1", "loadBalancingScheme": "EXTERNAL_MANAGED"}
	s.mu.Unlock()
	lb := func(prio float64, action string, m obj, extra obj) error {
		r := obj{"priority": prio, "direction": "INGRESS", "action": action, "targetType": "INTERNAL_MANAGED_LB", "match": m}
		for k, v := range extra {
			r[k] = v
		}
		_, err := call("POST", "global/firewallPolicies/pol/addRule", r)
		return err
	}
	tcp := []any{obj{"ipProtocol": "tcp"}}
	for _, c := range []struct {
		m, extra obj
		want     string
	}{
		{obj{"srcIpRanges": []any{"10.0.0.0/8"}, "layer4Configs": []any{obj{"ipProtocol": "tcp", "ports": []any{"80"}}}}, nil, "ports"},
		{obj{"srcIpRanges": []any{"10.0.0.0/8"}, "layer4Configs": []any{obj{"ipProtocol": "udp"}}}, nil, "TCP"},
		{obj{"srcIpRanges": []any{"10.0.0.0/8"}, "layer4Configs": tcp, "srcNetworkContext": "INTERNET"}, nil, "VPC_NETWORKS"},
		{obj{"srcIpRanges": []any{"10.0.0.0/8"}, "layer4Configs": tcp}, obj{"targetForwardingRules": []any{"projects/proj/regions/us-central1/forwardingRules/ext"}}, "INTERNAL_MANAGED"},
		{obj{"srcIpRanges": []any{"10.0.0.0/8"}, "layer4Configs": tcp}, obj{"targetSecureTags": []any{obj{"name": "tagValues/1"}}}, "target"},
	} {
		if err := lb(5, "deny", c.m, c.extra); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v %v: %v, want 400 naming %q", c.m, c.extra, err, c.want)
		}
	}
	if _, err := s.DoOrg("POST", []string{"firewallPolicies"}, map[string][]string{"parentId": {"folders/200"}}, obj{"shortName": "h"}); err != nil {
		t.Fatal(err)
	}
	if err := lb(20, "deny", obj{"srcIpRanges": []any{"10.67.0.2/32"}, "layer4Configs": tcp}, obj{"targetForwardingRules": []any{frRel}}); err != nil {
		t.Fatal(err)
	}
	if err := lb(21, "allow", obj{"srcIpRanges": []any{"10.67.0.0/24"}, "srcNetworkContext": "INTRA_VPC", "layer4Configs": tcp}, nil); err != nil {
		t.Fatal(err)
	}
	// The rules target the load balancer, not the VMs.
	if d := fp2359Decide(s, fp2359B, "INGRESS", "10.67.0.2", fp2359B.ip, 80); d.policy != nil {
		t.Fatalf("an LB rule decided a VM's ingress: %v", d.rule)
	}
	decide := func(src string) fpLBDecision {
		s.mu.Lock()
		defer s.mu.Unlock()
		client := s.res["projects/proj/zones/us-central1-a/instances/a"]
		self, _ := vmNetAny("projects/proj/zones/us-central1-a/instances/a", client)
		return s.fpLBDecideLocked(s.res[frRel], client, self, netip.MustParseAddrPort(src+":40000"), netip.MustParseAddrPort("10.67.0.50:80"))
	}
	if d := decide("10.67.0.2"); d.allow || str(d.rule, "action") != "deny" {
		t.Fatalf("a to the LB: %+v", d)
	}
	if d := decide("10.67.0.3"); !d.allow || d.rule == nil {
		t.Fatalf("b to the LB: %+v", d)
	}
	if d := decide("10.68.0.2"); !d.allow || d.rule != nil {
		t.Fatalf("the peer to the LB (implied allow): %+v", d)
	}
}
