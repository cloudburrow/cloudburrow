package compute

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
)

// fqdnFake is a Cloud DNS stand-in: names' answers by name, and the
// (network, region) each was asked from.
type fqdnFake struct {
	mu    sync.Mutex
	ans   map[string]FQDNAnswer
	asked []string
}

func (f *fqdnFake) resolve(_ context.Context, network, region, name string) (FQDNAnswer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, network+"|"+region+"|"+name)
	a, ok := f.ans[name]
	if !ok {
		return FQDNAnswer{}, errors.New("NXDOMAIN")
	}
	return a, nil
}

func (f *fqdnFake) set(name string, a FQDNAnswer) {
	f.mu.Lock()
	f.ans[name] = a
	f.mu.Unlock()
}

// TestFirewallPolicyFQDNValidation checks srcFqdns and destFqdns as
// fqdn-objects-overview and quotas state them: the format, equivalent
// names, the direction, 100 a rule, 64 attributes each, and the network's
// limit of 1,000.
func TestFirewallPolicyFQDNValidation(t *testing.T) {
	s, call := fp2359Server(t)
	l4 := []any{obj{"ipProtocol": "tcp", "ports": []any{"80"}}}
	add := func(prio float64, dir string, m obj) (obj, error) {
		m["layer4Configs"] = l4
		return call("POST", "global/firewallPolicies/pol/addRule", obj{"priority": prio, "direction": dir, "action": "allow", "match": m})
	}
	for _, c := range []struct {
		dir   string
		names []any
		key   string
		want  string
	}{
		{"INGRESS", []any{"*.example.com"}, "srcFqdns", "wildcard"},
		{"INGRESS", []any{"org"}, "srcFqdns", "two labels"},
		{"INGRESS", []any{".org"}, "srcFqdns", "label"},
		{"EGRESS", []any{"a_b.example.com"}, "destFqdns", "label"},
		{"EGRESS", []any{strings.Repeat("a", 64) + ".com"}, "destFqdns", "label"},
		{"EGRESS", []any{strings.Repeat(strings.Repeat("a", 60)+".", 5) + "com"}, "destFqdns", "255 bytes"},
		{"EGRESS", []any{"1st.example.com"}, "destFqdns", "label"},
		{"EGRESS", []any{"example.com", "example.com."}, "destFqdns", "equivalent"},
		{"INGRESS", []any{"bücher.example", "xn--bcher-kva.example"}, "srcFqdns", "equivalent"},
		{"INGRESS", []any{"example.com"}, "destFqdns", "cannot be set in a rule of direction INGRESS"},
		{"EGRESS", []any{"example.com"}, "srcFqdns", "cannot be set in a rule of direction EGRESS"},
	} {
		_, err := add(5, c.dir, obj{c.key: c.names, "srcIpRanges": nil})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %v: %v, want 400 naming %q", c.key, c.names, err, c.want)
		}
	}
	var many []any
	for i := 0; i <= fpMaxFQDNsPerRule; i++ {
		many = append(many, fmt.Sprintf("h%d.example.com", i))
	}
	if _, err := add(6, "EGRESS", obj{"destFqdns": many}); err == nil || !strings.Contains(err.Error(), "at most 100") {
		t.Errorf("101 names: %v", err)
	}
	// A name is a source on its own; the rule keeps its names as given and
	// counts 64 attributes each.
	if _, err := add(7, "INGRESS", obj{"srcFqdns": []any{"db.corp.internal", "Bücher.example."}}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Call("GET", "proj", "global/firewallPolicies/pol/getRule", map[string][]string{"priority": {"7"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strsAny(objOf(r["match"])["srcFqdns"]); len(got) != 2 || got[1] != "Bücher.example." {
		t.Errorf("srcFqdns kept: %v", got)
	}
	if n, _ := r["ruleTupleCount"].(float64); n != 2+2*fpFQDNAttributes {
		t.Errorf("ruleTupleCount %v, want %d", r["ruleTupleCount"], 2+2*fpFQDNAttributes)
	}
	if _, err := add(8, "EGRESS", obj{"destFqdns": []any{"api.corp.internal"}}); err != nil {
		t.Fatal(err)
	}
	// The network's limit: 1,000 names across the policies that apply
	// (64,000 rule attributes: the policy's quota is raised).
	quotalimit.Use(fpQuotaSource{FPQuotaGlobalRuleAttributes: 100000, FPQuotaRegionRuleAttributes: 100000})
	t.Cleanup(func() { quotalimit.Use(nil) })
	if _, err := call("POST", "global/firewallPolicies", obj{"name": "big"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		var names []any
		for j := 0; j < 100; j++ {
			names = append(names, fmt.Sprintf("h%d-%d.example.com", i, j))
		}
		if _, err := call("POST", "global/firewallPolicies/big/addRule", obj{"priority": float64(100 + i), "direction": "EGRESS", "action": "deny",
			"match": obj{"layer4Configs": l4, "destFqdns": names}}); err != nil {
			t.Fatalf("big rule %d: %v", i, err)
		}
	}
	_, err = s.Call("POST", "proj", "global/firewallPolicies/big/addAssociation", map[string][]string{"replaceExistingAssociation": {"true"}}, obj{"name": "b", "attachmentTarget": "projects/proj/global/networks/vpc"})
	if err != nil {
		// 1,000 names replace pol's 3: within the limit.
		t.Fatalf("association within the limit: %v", err)
	}
	// The policy's FQDN quota.
	quotalimit.Use(fpQuotaSource{FPQuotaGlobalRuleAttributes: 100000, FPQuotaRegionRuleAttributes: 100000, FPQuotaGlobalFQDNs: 1000})
	if _, err := call("POST", "global/firewallPolicies/big/addRule", obj{"priority": 999.0, "direction": "EGRESS", "action": "deny",
		"match": obj{"layer4Configs": l4, "destFqdns": []any{"over.example.com"}}}); err == nil || !strings.Contains(err.Error(), "FQDNS_PER_GLOBAL_NETWORK_FIREWALL_POLICY") {
		t.Errorf("past the policy's FQDN quota: %v", err)
	}
	// A regional policy's names add to the network's 1,000.
	if _, err := call("POST", "regions/us-central1/firewallPolicies", obj{"name": "reg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call("POST", "regions/us-central1/firewallPolicies/reg/addRule", obj{"priority": 1.0, "direction": "EGRESS", "action": "deny",
		"match": obj{"layer4Configs": l4, "destFqdns": []any{"one.example.com"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := call("POST", "regions/us-central1/firewallPolicies/reg/addAssociation", obj{"name": "r", "attachmentTarget": "projects/proj/global/networks/vpc"}); err == nil ||
		!strings.Contains(err.Error(), "at most 1000 are allowed per network") {
		t.Errorf("association past the network's limit: %v", err)
	}
}

// TestFirewallPolicyFQDNEnforcement checks that a rule's names are
// resolved for the target's network and region, programmed as their
// first 32 addresses of each family, refreshed when their TTL ends (an
// address no longer returned leaves the rule), and ignored when they do
// not resolve, the rest of the rule still programmed; and the log fields.
func TestFirewallPolicyFQDNEnforcement(t *testing.T) {
	s, call := fp2359Server(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var clock sync.Mutex
	s.opts.Now = func() time.Time { clock.Lock(); defer clock.Unlock(); return now }
	advance := func(d time.Duration) { clock.Lock(); now = now.Add(d); clock.Unlock() }
	f := &fqdnFake{ans: map[string]FQDNAnswer{"db.corp.internal": {V4: []string{"10.67.0.2"}, TTL: 30 * time.Second}}}
	s.UseFQDNResolver(f.resolve)
	l4 := []any{obj{"ipProtocol": "tcp", "ports": []any{"5432"}}}
	must := func(prio float64, dir, action string, m obj, logs bool) {
		t.Helper()
		m["layer4Configs"] = l4
		if _, err := call("POST", "global/firewallPolicies/pol/addRule", obj{"priority": prio, "direction": dir, "action": action, "match": m, "enableLogging": logs}); err != nil {
			t.Fatal(err)
		}
	}
	must(10, "INGRESS", "allow", obj{"srcFqdns": []any{"db.corp.internal"}}, true)
	must(11, "EGRESS", "deny", obj{"destFqdns": []any{"blocked.corp.internal", "missing.corp.internal"}, "destIpRanges": []any{"192.0.2.7/32"}}, false)
	ctx := context.Background()
	// Not resolved yet: the name holds no address.
	if d := fp2359Decide(s, fp2359B, "INGRESS", "10.67.0.2", fp2359B.ip, 5432); d.allow {
		t.Fatalf("before resolution: %v", d)
	}
	s.fqdnRefresh(ctx)
	if d := fp2359Decide(s, fp2359B, "INGRESS", "10.67.0.2", fp2359B.ip, 5432); !d.allow || d.policy == nil {
		t.Fatalf("resolved source: %v", d)
	}
	if d := fp2359Decide(s, fp2359B, "INGRESS", "10.67.0.9", fp2359B.ip, 5432); d.allow {
		t.Fatalf("another source: %v", d)
	}
	f.mu.Lock()
	asked := strings.Join(f.asked, ",")
	f.mu.Unlock()
	if !strings.Contains(asked, "projects/proj/global/networks/vpc|us-central1|db.corp.internal") {
		t.Errorf("asked %s", asked)
	}
	// Neither egress name resolves: the destination range still is denied.
	if d := fp2359Decide(s, fp2359B, "EGRESS", fp2359B.ip, "192.0.2.7", 5432); d.allow {
		t.Errorf("egress to the range: %v", d)
	}
	if d := fp2359Decide(s, fp2359B, "EGRESS", fp2359B.ip, "10.67.0.50", 5432); !d.allow {
		t.Errorf("egress to an unnamed address: %v", d)
	}
	// The record changes: the old address holds until the TTL ends.
	f.set("db.corp.internal", FQDNAnswer{V4: []string{"10.67.0.9"}, TTL: 30 * time.Second})
	s.fqdnRefresh(ctx)
	if d := fp2359Decide(s, fp2359B, "INGRESS", "10.67.0.2", fp2359B.ip, 5432); !d.allow {
		t.Errorf("before the TTL ends: %v", d)
	}
	advance(31 * time.Second)
	s.fqdnRefresh(ctx)
	if d := fp2359Decide(s, fp2359B, "INGRESS", "10.67.0.2", fp2359B.ip, 5432); d.allow {
		t.Errorf("the address no longer returned: %v", d)
	}
	if d := fp2359Decide(s, fp2359B, "INGRESS", "10.67.0.9", fp2359B.ip, 5432); !d.allow {
		t.Errorf("the new address: %v", d)
	}
	// blocked.corp.internal was ignored (no answer) and is tried again
	// after fqdnRetry.
	f.set("blocked.corp.internal", FQDNAnswer{V4: []string{"10.67.0.50"}, V6: []string{"fd20::5"}, TTL: 60 * time.Second})
	if d := fp2359Decide(s, fp2359B, "EGRESS", fp2359B.ip, "10.67.0.50", 5432); !d.allow {
		t.Errorf("before the retry: %v", d)
	}
	advance(fqdnRetry)
	s.fqdnRefresh(ctx)
	if d := fp2359Decide(s, fp2359B, "EGRESS", fp2359B.ip, "10.67.0.50", 5432); d.allow {
		t.Errorf("after the retry: %v", d)
	}
	// The guest's table.
	s.mu.Lock()
	table := firewallStagesNFT(fp2359B, nil, s.fwStagesLocked(fp2359B, "INGRESS", nil), s.fwStagesLocked(fp2359B, "EGRESS", nil), nil)
	pol := s.res["projects/proj/global/firewallPolicies/pol"]
	var r10 obj
	for _, r := range listOf(pol["rules"]) {
		if objOf(r)["priority"] == 10.0 {
			r10 = objOf(r)
		}
	}
	details := s.fpRuleDetailsLocked(pol, r10, fp2359B.network)
	s.mu.Unlock()
	for _, want := range []string{
		`ip saddr { 10.67.0.9 } meta l4proto tcp th dport { 5432 }`,
		`ct original ip daddr { 10.67.0.50, 192.0.2.7/32 } meta l4proto tcp th dport { 5432 } drop`,
	} {
		if !strings.Contains(table, want) {
			t.Errorf("%q missing from:\n%s", want, table)
		}
	}
	if got := fmt.Sprint(details["source_fqdn"]); got != "[db.corp.internal]" {
		t.Errorf("rule_details.source_fqdn %s (%v)", got, details)
	}
	if got := s.FirewallFQDNs(); len(got) != 3 {
		t.Errorf("FirewallFQDNs %v", got)
	}
}

// TestFQDNProgrammed checks the 32-address limit of each family.
func TestFQDNProgrammed(t *testing.T) {
	var a FQDNAnswer
	for i := 0; i < 40; i++ {
		a.V4 = append(a.V4, fmt.Sprintf("10.0.0.%d", i))
		a.V6 = append(a.V6, fmt.Sprintf("fd00::%x", i))
	}
	a.V4 = append([]string{"10.0.0.0", "bad"}, a.V4...)
	got := fqdnProgrammed(a)
	if len(got) != 64 || got[0] != "10.0.0.0" || got[31] != "10.0.0.31" || got[32] != "fd00::" || got[63] != "fd00::1f" {
		t.Fatalf("programmed %d: %v", len(got), got)
	}
}

// fpDimsSource is a quota source that records the dimensions each quota
// is read with.
type fpDimsSource struct {
	mu   sync.Mutex
	vals map[string]int64
	dims map[string]map[string]string
}

func (q *fpDimsSource) Value(_, _, id string, dims map[string]string) (int64, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dims[id] = dims
	v, ok := q.vals[id]
	return v, ok
}

// TestFirewallPolicyFQDNRegionNetworkQuota checks "Firewall rule FQDNs per
// region per VPC network" (firewall/docs/quotas): the names of every
// regional policy associated with a network in one region, counted per
// network and region, when rules change and when a policy is associated.
func TestFirewallPolicyFQDNRegionNetworkQuota(t *testing.T) {
	s, call := fp2359Server(t)
	q := &fpDimsSource{vals: map[string]int64{FPQuotaRegionNetworkFQDNs: 3}, dims: map[string]map[string]string{}}
	quotalimit.Use(q)
	t.Cleanup(func() { quotalimit.Use(nil) })
	l4 := []any{obj{"ipProtocol": "tcp", "ports": []any{"443"}}}
	names := func(prefix string, n int) []any {
		var out []any
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("%s%d.example.com", prefix, i))
		}
		return out
	}
	rule := func(region, pol string, prio float64, ns []any) error {
		_, err := call("POST", "regions/"+region+"/firewallPolicies/"+pol+"/addRule", obj{"priority": prio, "direction": "EGRESS", "action": "deny",
			"match": obj{"layer4Configs": l4, "destFqdns": ns}})
		return err
	}
	const vpc = "projects/proj/global/networks/vpc"
	for _, p := range []struct{ region, name string }{{"us-central1", "r1"}, {"us-central1", "r2"}, {"us-central1", "r4"}, {"us-east1", "r3"}} {
		if _, err := call("POST", "regions/"+p.region+"/firewallPolicies", obj{"name": p.name}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []struct{ region, name string }{{"us-central1", "r1"}, {"us-central1", "r2"}, {"us-east1", "r3"}} {
		if _, err := call("POST", "regions/"+p.region+"/firewallPolicies/"+p.name+"/addAssociation", obj{"name": "a-" + p.name, "attachmentTarget": vpc, "priority": 10.0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := rule("us-central1", "r1", 1, names("a", 2)); err != nil {
		t.Fatal(err)
	}
	if err := rule("us-central1", "r2", 1, names("b", 1)); err != nil {
		t.Fatalf("3 names in the region: %v", err)
	}
	err := rule("us-central1", "r2", 2, names("c", 1))
	if err == nil || !strings.Contains(err.Error(), "Quota 'FIREWALL_RULE_FQDNS_PER_REGION_PER_VPC_NETWORK' exceeded. Limit: 3.0 in region us-central1.") {
		t.Errorf("4 names in the region: %v", err)
	}
	if d := q.dims[FPQuotaRegionNetworkFQDNs]; d["region"] != "us-central1" || d["network_id"] == "" {
		t.Errorf("quota dimensions %v", d)
	}
	// Another region counts on its own.
	if err := rule("us-east1", "r3", 1, names("d", 3)); err != nil {
		t.Errorf("3 names in us-east1: %v", err)
	}
	// An unassociated policy counts nothing until it is associated.
	if err := rule("us-central1", "r4", 1, names("e", 2)); err != nil {
		t.Fatalf("unassociated: %v", err)
	}
	if _, err := call("POST", "regions/us-central1/firewallPolicies/r4/addAssociation", obj{"name": "a-r4", "attachmentTarget": vpc}); err == nil ||
		!strings.Contains(err.Error(), "FIREWALL_RULE_FQDNS_PER_REGION_PER_VPC_NETWORK") {
		t.Errorf("association past the region's quota: %v", err)
	}
	// Replacing r1 (2 names) with r4 (2 names) keeps 3 names: within.
	replace := func(old string) error {
		_, err := s.Call("POST", "proj", "regions/us-central1/firewallPolicies/r4/addAssociation",
			map[string][]string{"associatedPolicyToBeReplaced": {old}}, obj{"name": "a-r4", "attachmentTarget": vpc})
		return err
	}
	if err := replace("r1"); err != nil {
		t.Errorf("replacing r1: %v", err)
	}
	// Now r2 and r4 hold 3 names: r4's next name is refused.
	if err := rule("us-central1", "r4", 2, names("f", 1)); err == nil || !strings.Contains(err.Error(), "FIREWALL_RULE_FQDNS_PER_REGION_PER_VPC_NETWORK") {
		t.Errorf("a rule past the region's quota: %v", err)
	}
}

// TestFirewallPolicyFQDNHierarchicalAssociation checks that associating a
// hierarchical policy with a folder or an organization counts its names
// against the 1,000-name limit of every network under that node, with a
// replaced association's names left out.
func TestFirewallPolicyFQDNHierarchicalAssociation(t *testing.T) {
	s, call := fp2359Server(t)
	quotalimit.Use(fpQuotaSource{FPQuotaGlobalRuleAttributes: 1000000, FPQuotaOrgRuleAttributes: 1000000})
	t.Cleanup(func() { quotalimit.Use(nil) })
	l4 := []any{obj{"ipProtocol": "tcp", "ports": []any{"443"}}}
	names := func(prefix string, n int) []any {
		var out []any
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("%s%d.example.com", prefix, i))
		}
		return out
	}
	// vpc's global policy names 990.
	for i := 0; i < 10; i++ {
		if _, err := call("POST", "global/firewallPolicies/pol/addRule", obj{"priority": float64(100 + i), "direction": "EGRESS", "action": "deny",
			"match": obj{"layer4Configs": l4, "destFqdns": names(fmt.Sprintf("g%d-", i), 99)}}); err != nil {
			t.Fatal(err)
		}
	}
	org := func(method, path string, q map[string][]string, body obj) (obj, error) {
		return s.DoOrg(method, strings.Split(path, "/"), q, body)
	}
	hier := func(parent string, n int, prefix string) string {
		t.Helper()
		op, err := org("POST", "firewallPolicies", map[string][]string{"parentId": {parent}}, obj{"shortName": prefix})
		if err != nil {
			t.Fatal(err)
		}
		id := str(op, "targetId")
		if _, err := org("POST", "firewallPolicies/"+id+"/addRule", nil, obj{"priority": 1.0, "direction": "EGRESS", "action": "deny",
			"match": obj{"layer4Configs": l4, "destFqdns": names(prefix, n)}}); err != nil {
			t.Fatalf("an unassociated policy's rule: %v", err)
		}
		return id
	}
	assoc := func(id, node string, replace bool) error {
		q := map[string][]string{}
		if replace {
			q["replaceExistingAssociation"] = []string{"true"}
		}
		_, err := org("POST", "firewallPolicies/"+id+"/addAssociation", q, obj{"attachmentTarget": node})
		return err
	}
	h11 := hier("folders/200", 11, "h")
	if err := assoc(h11, "folders/200", false); err == nil || !strings.Contains(err.Error(), "'projects/proj/global/networks/vpc' would name 1001 domain names") {
		t.Errorf("a folder association past vpc's limit: %v", err)
	}
	// folders/300 has no project under it.
	if err := assoc(h11, "folders/300", false); err != nil {
		t.Errorf("a folder with no network: %v", err)
	}
	h10 := hier("organizations/100000000001", 10, "o")
	if err := assoc(h10, "organizations/100000000001", false); err != nil {
		t.Fatalf("1,000 names: %v", err)
	}
	h1 := hier("folders/200", 1, "x")
	if err := assoc(h1, "folders/200", false); err == nil || !strings.Contains(err.Error(), "at most 1000 are allowed per network") {
		t.Errorf("an organization association then a folder's: %v", err)
	}
	// Replacing the organization's 10 names with 1 leaves 991.
	if err := assoc(h1, "organizations/100000000001", true); err != nil {
		t.Errorf("replacing the organization's association: %v", err)
	}
	// The organization's 1 and a folder's 10 would make 1,001.
	if err := assoc(h10, "folders/200", false); err == nil || !strings.Contains(err.Error(), "would name 1001 domain names") {
		t.Errorf("a folder association after the replacement: %v", err)
	}
}
