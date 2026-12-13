package compute

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// fpTestOptions are Options with a resource hierarchy: the organization
// 100000000001, folder 200 under it, and every project under folder 200;
// tagValues/1 is an organization firewall tag, tagValues/2 a firewall tag
// of proj's network vpc.
func fpTestOptions() Options {
	return Options{
		CheckParent: func(p string) error {
			if p == "organizations/100000000001" || p == "folders/200" || p == "folders/300" {
				return nil
			}
			return errf(http.StatusNotFound, "notFound", "no %s", p)
		},
		NodeAncestry: func(n string) []string {
			switch {
			case strings.HasPrefix(n, "projects/"):
				return []string{"folders/200", "organizations/100000000001"}
			case n == "folders/200" || n == "folders/300":
				return []string{"organizations/100000000001"}
			}
			return nil
		},
		FirewallTag: func(v string) (string, bool, bool) {
			switch v {
			case "tagValues/1":
				return "", true, true
			case "tagValues/2":
				return "projects/proj/global/networks/vpc", true, true
			}
			return "", false, false
		},
	}
}

func fpRule(prio int32, dir, action, src string, port string) *computepb.FirewallPolicyRule {
	m := &computepb.FirewallPolicyRuleMatcher{Layer4Configs: []*computepb.FirewallPolicyRuleMatcherLayer4Config{{IpProtocol: proto.String("tcp"), Ports: []string{port}}}}
	if dir == "INGRESS" {
		m.SrcIpRanges = []string{src}
	} else {
		m.DestIpRanges = []string{src}
	}
	return &computepb.FirewallPolicyRule{Priority: proto.Int32(prio), Direction: proto.String(dir), Action: proto.String(action), Match: m}
}

func TestNetworkFirewallPoliciesThroughTheGoClient(t *testing.T) {
	ctx := context.Background()
	_, opts := newTestServer(t, fpTestOptions())
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	fps, err := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	const p = "proj"
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{Name: proto.String("vpc"), AutoCreateSubnetworks: proto.Bool(false)}}))
	wait(fps.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String("pol"), Description: proto.String("d")}}))
	got, err := fps.Get(ctx, &computepb.GetNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetRules()) != 4 || got.GetRuleTupleCount() != 8 || got.GetFingerprint() == "" || got.GetPolicyType() != "VPC_POLICY" {
		t.Fatalf("new policy: %v", got)
	}
	for i, r := range got.GetRules() {
		if r.GetPriority() != int32(2147483644+i) || r.GetAction() != "goto_next" || r.GetTargetType() != "INSTANCES" {
			t.Fatalf("predefined rule %d: %v", i, r)
		}
	}
	if !strings.HasSuffix(got.GetSelfLink(), "/compute/v1/projects/proj/global/firewallPolicies/pol") {
		t.Fatalf("selfLink %s", got.GetSelfLink())
	}
	// Rules.
	wait(fps.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol",
		FirewallPolicyRuleResource: fpRule(1000, "INGRESS", "deny", "10.0.0.0/8", "80")}))
	if _, err := fps.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol",
		FirewallPolicyRuleResource: fpRule(1000, "INGRESS", "allow", "10.0.0.0/8", "80")}); code(err) != 400 || !strings.Contains(err.Error(), "Can't have rules with the same priorities.") {
		t.Fatalf("duplicate priority: %v", err)
	}
	if _, err := fps.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol",
		FirewallPolicyRuleResource: fpRule(2147483600, "INGRESS", "allow", "10.0.0.0/8", "80")}); code(err) != 400 {
		t.Fatalf("reserved priority: %v", err)
	}
	noDir := fpRule(1, "INGRESS", "allow", "10.0.0.0/8", "80")
	noDir.Direction = nil
	if _, err := fps.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol", FirewallPolicyRuleResource: noDir}); code(err) != 400 ||
		!strings.Contains(err.Error(), "Direction must be specified") {
		t.Fatalf("no direction: %v", err)
	}
	if _, err := fps.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol",
		FirewallPolicyRuleResource: fpRule(2, "INGRESS", "apply_security_profile_group", "10.0.0.0/8", "80")}); code(err) != 501 {
		t.Fatalf("security profile group: %v", err)
	}
	fq := fpRule(3, "EGRESS", "deny", "10.0.0.0/8", "80")
	fq.Match.DestFqdns = []string{"example.com"}
	// FQDN objects are served (#2561, fwfqdn2561_test.go); a malformed
	// name is refused.
	fq.Match.DestFqdns = []string{"*.example.com"}
	if _, err := fps.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol", FirewallPolicyRuleResource: fq}); code(err) != 400 {
		t.Fatalf("FQDN: %v", err)
	}
	gn := fpRule(4, "INGRESS", "goto_next", "10.0.0.0/8", "80")
	gn.EnableLogging = proto.Bool(true)
	if _, err := fps.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol", FirewallPolicyRuleResource: gn}); code(err) != 400 ||
		!strings.Contains(err.Error(), "enable_logging") {
		t.Fatalf("goto_next logging: %v", err)
	}
	tagged := fpRule(5, "INGRESS", "allow", "10.0.0.0/8", "22")
	tagged.Match.SrcSecureTags = []*computepb.FirewallPolicyRuleSecureTag{{Name: proto.String("tagValues/2")}}
	tagged.TargetSecureTags = []*computepb.FirewallPolicyRuleSecureTag{{Name: proto.String("tagValues/2")}}
	wait(fps.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol", FirewallPolicyRuleResource: tagged}))
	r, err := fps.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol", Priority: proto.Int32(5)})
	if err != nil || r.GetTargetSecureTags()[0].GetState() != "EFFECTIVE" || r.GetRuleTupleCount() != 4 {
		t.Fatalf("tagged rule: %v %v", r, err)
	}
	if _, err := fps.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol", Priority: proto.Int32(9000)}); code(err) != 400 ||
		!strings.Contains(err.Error(), "does not contain a rule at priority 9000") {
		t.Fatalf("missing rule: %v", err)
	}
	wait(fps.PatchRule(ctx, &computepb.PatchRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol", Priority: proto.Int32(1000),
		FirewallPolicyRuleResource: fpRule(1000, "INGRESS", "allow", "10.1.0.0/16", "443")}))
	r, _ = fps.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol", Priority: proto.Int32(1000)})
	if r.GetAction() != "allow" || r.GetMatch().GetSrcIpRanges()[0] != "10.1.0.0/16" {
		t.Fatalf("patched rule: %v", r)
	}
	if _, err := fps.RemoveRule(ctx, &computepb.RemoveRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol", Priority: proto.Int32(2147483647)}); code(err) != 400 {
		t.Fatalf("remove predefined: %v", err)
	}
	wait(fps.RemoveRule(ctx, &computepb.RemoveRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol", Priority: proto.Int32(5)}))
	// A stale fingerprint.
	if _, err := fps.Patch(ctx, &computepb.PatchNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol",
		FirewallPolicyResource: &computepb.FirewallPolicy{Fingerprint: got.Fingerprint, Description: proto.String("x")}}); code(err) != 412 {
		t.Fatalf("stale fingerprint: %v", err)
	}
	// Associations: one global policy a network.
	wait(fps.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol",
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("a"), AttachmentTarget: proto.String("projects/proj/global/networks/vpc")}}))
	wait(fps.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String("pol2")}}))
	assoc2 := &computepb.FirewallPolicyAssociation{Name: proto.String("b"), AttachmentTarget: proto.String("global/networks/vpc")}
	if _, err := fps.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol2", FirewallPolicyAssociationResource: assoc2}); code(err) != 400 ||
		!strings.Contains(err.Error(), "already has an association") {
		t.Fatalf("second association: %v", err)
	}
	wait(fps.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol2", FirewallPolicyAssociationResource: assoc2,
		ReplaceExistingAssociation: proto.Bool(true)}))
	got, _ = fps.Get(ctx, &computepb.GetNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol"})
	if len(got.GetAssociations()) != 0 {
		t.Fatalf("replaced association kept: %v", got.GetAssociations())
	}
	a, err := fps.GetAssociation(ctx, &computepb.GetAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol2", Name: proto.String("b")})
	if err != nil || !strings.HasSuffix(a.GetAttachmentTarget(), "/projects/proj/global/networks/vpc") || a.GetShortName() != "pol2" {
		t.Fatalf("association: %v %v", a, err)
	}
	if _, err := fps.Delete(ctx, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol2"}); code(err) != 400 {
		t.Fatalf("delete an associated policy: %v", err)
	}
	if _, err := nets.Delete(ctx, &computepb.DeleteNetworkRequest{Project: p, Network: "vpc"}); code(err) != 400 {
		t.Fatalf("delete a network with a policy: %v", err)
	}
	// The effective firewalls and the enforcement order.
	wait(fps.CloneRules(ctx, &computepb.CloneRulesNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol2", SourceFirewallPolicy: proto.String("pol")}))
	eff, err := nets.GetEffectiveFirewalls(ctx, &computepb.GetEffectiveFirewallsNetworkRequest{Project: p, Network: "vpc"})
	if err != nil || len(eff.GetFirewallPolicys()) != 1 || eff.GetFirewallPolicys()[0].GetType() != "NETWORK" || len(eff.GetFirewallPolicys()[0].GetRules()) != 5 {
		t.Fatalf("effective firewalls: %v %v", eff, err)
	}
	if _, err := nets.Patch(ctx, &computepb.PatchNetworkRequest{Project: p, Network: "vpc", NetworkResource: &computepb.Network{
		NetworkFirewallPolicyEnforcementOrder: proto.String("SOMETIMES")}}); code(err) != 400 {
		t.Fatalf("bad enforcement order: %v", err)
	}
	wait(nets.Patch(ctx, &computepb.PatchNetworkRequest{Project: p, Network: "vpc", NetworkResource: &computepb.Network{
		NetworkFirewallPolicyEnforcementOrder: proto.String("BEFORE_CLASSIC_FIREWALL")}}))
	// IAM on a network policy.
	if _, err := fps.GetIamPolicy(ctx, &computepb.GetIamPolicyNetworkFirewallPolicyRequest{Project: p, Resource: "pol"}); err != nil {
		t.Fatalf("getIamPolicy: %v", err)
	}
	// Aggregated list and list.
	it := fps.AggregatedList(ctx, &computepb.AggregatedListNetworkFirewallPoliciesRequest{Project: p})
	n := 0
	for {
		pair, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n += len(pair.Value.GetFirewallPolicies())
	}
	if n != 2 {
		t.Fatalf("aggregated: %d policies", n)
	}
	wait(fps.RemoveAssociation(ctx, &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol2", Name: proto.String("b")}))
	wait(fps.Delete(ctx, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol2"}))
	if _, err := fps.Get(ctx, &computepb.GetNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: "pol2"}); code(err) != 404 {
		t.Fatalf("deleted: %v", err)
	}
}

func TestRegionNetworkFirewallPoliciesThroughTheGoClient(t *testing.T) {
	ctx := context.Background()
	_, opts := newTestServer(t, fpTestOptions())
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	fps, err := computeapi.NewRegionNetworkFirewallPoliciesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	const p, rg = "proj", "us-central1"
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{Name: proto.String("vpc"), AutoCreateSubnetworks: proto.Bool(false)}}))
	for _, n := range []string{"r1", "r2"} {
		wait(fps.Insert(ctx, &computepb.InsertRegionNetworkFirewallPolicyRequest{Project: p, Region: rg, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n)}}))
	}
	if _, err := fps.AddRule(ctx, &computepb.AddRuleRegionNetworkFirewallPolicyRequest{Project: p, Region: rg, FirewallPolicy: "r1",
		FirewallPolicyRuleResource: fpRule(10, "INGRESS", "apply_security_profile_group", "10.0.0.0/8", "80")}); code(err) != 400 {
		t.Fatalf("regional security profile group: %v", err)
	}
	// minPriority picks the first free priority.
	rule := fpRule(0, "EGRESS", "deny", "192.0.2.0/24", "443")
	rule.Priority = nil
	wait(fps.AddRule(ctx, &computepb.AddRuleRegionNetworkFirewallPolicyRequest{Project: p, Region: rg, FirewallPolicy: "r1", FirewallPolicyRuleResource: rule, MinPriority: proto.Int32(100)}))
	if r, err := fps.GetRule(ctx, &computepb.GetRuleRegionNetworkFirewallPolicyRequest{Project: p, Region: rg, FirewallPolicy: "r1", Priority: proto.Int32(100)}); err != nil || r.GetAction() != "deny" {
		t.Fatalf("auto priority: %v %v", r, err)
	}
	// Two regional policies on one network, by association priority.
	wait(fps.AddAssociation(ctx, &computepb.AddAssociationRegionNetworkFirewallPolicyRequest{Project: p, Region: rg, FirewallPolicy: "r1",
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("a1"), AttachmentTarget: proto.String("projects/proj/global/networks/vpc"), Priority: proto.Int32(2000)}}))
	wait(fps.AddAssociation(ctx, &computepb.AddAssociationRegionNetworkFirewallPolicyRequest{Project: p, Region: rg, FirewallPolicy: "r2",
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("a2"), AttachmentTarget: proto.String("projects/proj/global/networks/vpc")}}))
	eff, err := fps.GetEffectiveFirewalls(ctx, &computepb.GetEffectiveFirewallsRegionNetworkFirewallPolicyRequest{Project: p, Region: rg, Network: "vpc"})
	if err != nil || len(eff.GetFirewallPolicys()) != 2 || eff.GetFirewallPolicys()[0].GetName() != "r2" || eff.GetFirewallPolicys()[1].GetPriority() != 2000 {
		t.Fatalf("regional effective firewalls: %v %v", eff, err)
	}
	wait(fps.PatchAssociation(ctx, &computepb.PatchAssociationRegionNetworkFirewallPolicyRequest{Project: p, Region: rg, FirewallPolicy: "r1",
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("a1"), Priority: proto.Int32(10)}}))
	eff, _ = fps.GetEffectiveFirewalls(ctx, &computepb.GetEffectiveFirewallsRegionNetworkFirewallPolicyRequest{Project: p, Region: rg, Network: "vpc"})
	if eff.GetFirewallPolicys()[0].GetName() != "r1" {
		t.Fatalf("after patchAssociation: %v", eff)
	}
	if _, err := fps.Get(ctx, &computepb.GetRegionNetworkFirewallPolicyRequest{Project: p, Region: "europe-west1", FirewallPolicy: "r1"}); code(err) != 404 {
		t.Fatalf("other region: %v", err)
	}
}

func TestHierarchicalFirewallPoliciesThroughTheGoClient(t *testing.T) {
	ctx := context.Background()
	s, opts := newTestServer(t, fpTestOptions())
	if _, err := s.Call("GET", "proj", "global/networks/default", nil, nil); err != nil { // makes the project's default network
		t.Fatal(err)
	}
	fps, err := computeapi.NewFirewallPoliciesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	wait := func(op *computeapi.Operation, err error) *computeapi.Operation {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
		return op
	}
	org := "organizations/100000000001"
	if _, err := fps.Insert(ctx, &computepb.InsertFirewallPolicyRequest{ParentId: proto.String(org),
		FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String("x"), ShortName: proto.String("x")}}); code(err) != 400 ||
		!strings.Contains(err.Error(), "may not specify a name") {
		t.Fatalf("named: %v", err)
	}
	op := wait(fps.Insert(ctx, &computepb.InsertFirewallPolicyRequest{ParentId: proto.String(org),
		FirewallPolicyResource: &computepb.FirewallPolicy{ShortName: proto.String("org-pol")}}))
	if !strings.HasPrefix(op.Name(), "org-100000000001-") {
		t.Fatalf("operation %s", op.Name())
	}
	it := fps.List(ctx, &computepb.ListFirewallPoliciesRequest{ParentId: proto.String(org)})
	pol, err := it.Next()
	if err != nil || pol.GetShortName() != "org-pol" || pol.GetDisplayName() != "org-pol" || pol.GetParent() != org || len(pol.GetRules()) != 4 {
		t.Fatalf("list: %v %v", pol, err)
	}
	id := pol.GetName()
	if len(id) < 9 || strings.Trim(id, "0123456789") != "" {
		t.Fatalf("policy id %q", id)
	}
	if pol.GetRules()[0].GetDescription() != "default egress rule ipv6" || pol.GetRules()[0].TargetType != nil {
		t.Fatalf("predefined rule: %v", pol.GetRules()[0])
	}
	rule := fpRule(1000, "INGRESS", "deny", "0.0.0.0/0", "22")
	rule.TargetResources = []string{"projects/proj/global/networks/default"}
	wait(fps.AddRule(ctx, &computepb.AddRuleFirewallPolicyRequest{FirewallPolicy: id, FirewallPolicyRuleResource: rule}))
	r, err := fps.GetRule(ctx, &computepb.GetRuleFirewallPolicyRequest{FirewallPolicy: id, Priority: proto.Int32(1000)})
	if err != nil || len(r.GetTargetResources()) != 1 || !strings.Contains(r.GetTargetResources()[0], "/networks/default") {
		t.Fatalf("rule: %v %v", r, err)
	}
	tagged := fpRule(1001, "INGRESS", "allow", "10.0.0.0/8", "22")
	tagged.TargetSecureTags = []*computepb.FirewallPolicyRuleSecureTag{{Name: proto.String("tagValues/2")}}
	if _, err := fps.AddRule(ctx, &computepb.AddRuleFirewallPolicyRequest{FirewallPolicy: id, FirewallPolicyRuleResource: tagged}); code(err) != 400 {
		t.Fatalf("network-scoped tag in a hierarchical policy: %v", err)
	}
	wait(fps.AddAssociation(ctx, &computepb.AddAssociationFirewallPolicyRequest{FirewallPolicy: id,
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{AttachmentTarget: proto.String("folders/200")}}))
	la, err := fps.ListAssociations(ctx, &computepb.ListAssociationsFirewallPolicyRequest{TargetResource: proto.String("folders/200")})
	if err != nil || len(la.GetAssociations()) != 1 || la.GetAssociations()[0].GetName() != "folder-200" || la.GetAssociations()[0].GetShortName() != "org-pol" {
		t.Fatalf("listAssociations: %v %v", la, err)
	}
	// A second policy on the same folder needs replaceExistingAssociation.
	wait(fps.Insert(ctx, &computepb.InsertFirewallPolicyRequest{ParentId: proto.String("folders/200"),
		FirewallPolicyResource: &computepb.FirewallPolicy{ShortName: proto.String("folder-pol")}}))
	it = fps.List(ctx, &computepb.ListFirewallPoliciesRequest{ParentId: proto.String("folders/200")})
	fpol, err := it.Next()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fps.AddAssociation(ctx, &computepb.AddAssociationFirewallPolicyRequest{FirewallPolicy: fpol.GetName(),
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{AttachmentTarget: proto.String("folders/200")}}); code(err) != 400 {
		t.Fatalf("second association: %v", err)
	}
	if _, err := fps.Delete(ctx, &computepb.DeleteFirewallPolicyRequest{FirewallPolicy: id}); code(err) != 400 {
		t.Fatalf("delete with association: %v", err)
	}
	wait(fps.Move(ctx, &computepb.MoveFirewallPolicyRequest{FirewallPolicy: fpol.GetName(), ParentId: proto.String("folders/300")}))
	if got, _ := fps.Get(ctx, &computepb.GetFirewallPolicyRequest{FirewallPolicy: fpol.GetName()}); got.GetParent() != "folders/300" {
		t.Fatalf("moved: %v", got)
	}
	// A hierarchical policy keeps its own allow policy.
	ipol, err := fps.SetIamPolicy(ctx, &computepb.SetIamPolicyFirewallPolicyRequest{Resource: id,
		GlobalOrganizationSetPolicyRequestResource: &computepb.GlobalOrganizationSetPolicyRequest{Policy: &computepb.Policy{
			Bindings: []*computepb.Binding{{Role: proto.String("roles/compute.orgFirewallPolicyUser"), Members: []string{"user:a@example.com"}}}}}})
	if err != nil {
		t.Fatalf("org setIamPolicy: %v", err)
	}
	igot, err := fps.GetIamPolicy(ctx, &computepb.GetIamPolicyFirewallPolicyRequest{Resource: id})
	if err != nil || len(igot.GetBindings()) != 1 || igot.GetEtag() != ipol.GetEtag() {
		t.Fatalf("org getIamPolicy: %v %v", igot, err)
	}
	perms, err := fps.TestIamPermissions(ctx, &computepb.TestIamPermissionsFirewallPolicyRequest{Resource: id,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.firewallPolicies.get"}}})
	if err != nil || len(perms.GetPermissions()) != 1 {
		t.Fatalf("org testIamPermissions: %v %v", perms, err)
	}
	wait(fps.RemoveAssociation(ctx, &computepb.RemoveAssociationFirewallPolicyRequest{FirewallPolicy: id, Name: proto.String("folder-200")}))
	wait(fps.Delete(ctx, &computepb.DeleteFirewallPolicyRequest{FirewallPolicy: id}))
}

// TestFirewallPolicyEvaluationOrder checks fwDecide and the guest table
// against Google's order: hierarchical policies, then the VPC rules and
// the network policies in the network's enforcement order, goto_next
// passing to the next step.
func TestFirewallPolicyEvaluationOrder(t *testing.T) {
	s, _ := newTestServer(t, fpTestOptions())
	const nw = "projects/proj/global/networks/vpc"
	call := func(method, path string, q map[string][]string, body obj) {
		t.Helper()
		if _, err := s.Call(method, "proj", path, q, body); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	orgCall := func(method, path string, q map[string][]string, body obj) obj {
		t.Helper()
		out, err := s.DoOrg(method, strings.Split(path, "/"), q, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	rule := func(prio float64, action string, port string) obj {
		return obj{"priority": prio, "direction": "INGRESS", "action": action,
			"match": obj{"srcIpRanges": []any{"10.0.0.0/8"}, "layer4Configs": []any{obj{"ipProtocol": "tcp", "ports": []any{port}}}}}
	}
	call("POST", "global/networks", nil, obj{"name": "vpc", "autoCreateSubnetworks": false})
	call("POST", "global/firewalls", nil, obj{"name": "vpc-allow", "network": nw, "sourceRanges": []any{"10.0.0.0/8"},
		"allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"80", "81", "82", "83"}}}})
	call("POST", "global/firewallPolicies", nil, obj{"name": "net"})
	call("POST", "global/firewallPolicies/net/addRule", nil, rule(100, "deny", "80"))
	call("POST", "global/firewallPolicies/net/addRule", nil, rule(101, "allow", "84"))
	call("POST", "global/firewallPolicies/net/addAssociation", nil, obj{"name": "a", "attachmentTarget": nw})
	op := orgCall("POST", "firewallPolicies", map[string][]string{"parentId": {"folders/200"}}, obj{"shortName": "folder"})
	id := str(op, "targetId")
	orgCall("POST", "firewallPolicies/"+id+"/addRule", nil, rule(10, "deny", "81"))
	orgCall("POST", "firewallPolicies/"+id+"/addRule", nil, rule(11, "goto_next", "82"))
	orgCall("POST", "firewallPolicies/"+id+"/addAssociation", nil, obj{"attachmentTarget": "folders/200"})
	op = orgCall("POST", "firewallPolicies", map[string][]string{"parentId": {"organizations/100000000001"}}, obj{"shortName": "org"})
	oid := str(op, "targetId")
	orgCall("POST", "firewallPolicies/"+oid+"/addRule", nil, rule(10, "allow", "82"))
	orgCall("POST", "firewallPolicies/"+oid+"/addRule", nil, rule(11, "deny", "83"))
	orgCall("POST", "firewallPolicies/"+oid+"/addRule", nil, rule(12, "goto_next", "81"))
	orgCall("POST", "firewallPolicies/"+oid+"/addAssociation", nil, obj{"attachmentTarget": "organizations/100000000001"})

	v := vmNet{rel: "projects/proj/zones/us-central1-a/instances/vm", zone: "us-central1-a", network: nw, ip: "10.0.0.2"}
	decide := func(port int) fwDecision {
		s.mu.Lock()
		defer s.mu.Unlock()
		return fwDecide(s.fwStagesLocked(v, "INGRESS", nil), "INGRESS",
			fwConn{src: netip.MustParseAddr("10.1.2.3"), dst: netip.MustParseAddr(v.ip), proto: "tcp", port: port})
	}
	for _, c := range []struct {
		port   int
		allow  bool
		policy string // the deciding policy's label, "" for a VPC rule
	}{
		{82, true, "org"},     // the organization's allow comes first
		{83, false, "org"},    // the organization's deny beats the VPC allow
		{81, false, "folder"}, // org goto_next, then the folder's deny
		{80, true, ""},        // AFTER_CLASSIC: the VPC allow before the network policy's deny
		{84, true, "net"},     // no VPC rule: the network policy's allow
		{85, false, ""},       // nothing: the implied deny
	} {
		d := decide(c.port)
		label := ""
		if d.policy != nil {
			label = fpLabel(d.policy)
		}
		if d.allow != c.allow || label != c.policy {
			t.Errorf("port %d: allow %v by %q, want %v by %q", c.port, d.allow, label, c.allow, c.policy)
		}
	}
	call("PATCH", "global/networks/vpc", nil, obj{"networkFirewallPolicyEnforcementOrder": "BEFORE_CLASSIC_FIREWALL"})
	if d := decide(80); d.allow || fpLabel(d.policy) != "net" {
		t.Errorf("BEFORE_CLASSIC: port 80 %v by %v", d.allow, d.policy)
	}
	// The guest table: the policies' chains, jumped to in order.
	s.mu.Lock()
	table := firewallStagesNFT(v, nil, s.fwStagesLocked(v, "INGRESS", nil), s.fwStagesLocked(v, "EGRESS", nil), nil)
	s.mu.Unlock()
	idx := func(x string) int {
		i := strings.Index(table, x)
		if i < 0 {
			t.Fatalf("%q missing from:\n%s", x, table)
		}
		return i
	}
	idx(`ip saddr { 10.0.0.0/8 } meta l4proto tcp th dport { 83 } drop comment "org priority 11"`)
	idx(`ip saddr { 10.0.0.0/8 } meta l4proto tcp th dport { 81 } return comment "org priority 12"`)
	org, folder, net := idx("    jump fwp-in-0\n"), idx("    jump fwp-in-1\n"), idx("    jump fwp-in-2\n")
	vpc := idx(`"vpc-allow priority 1000"`)
	if !(org < folder && folder < net && net < vpc && vpc < idx("implied deny ingress")) {
		t.Fatalf("steps out of order:\n%s", table)
	}
	if chain := idx("chain fwp-in-0 {"); chain > idx("chain ingress {") {
		t.Fatalf("a policy chain after the base chain:\n%s", table)
	}
}

// TestFirewallPolicyPatchFlattensNestedRules: a patch whose rules hold a
// list of rules, as hashicorp/google's
// google_compute_network_firewall_policy_with_rules sends its predefined
// rules (provider 8.12.0), is read as the rules in it, as Google reads it.
func TestFirewallPolicyPatchFlattensNestedRules(t *testing.T) {
	s, _ := newTestServer(t, fpTestOptions())
	if _, err := s.Call("POST", "proj", "global/firewallPolicies", nil, obj{"name": "w"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Call("GET", "proj", "global/firewallPolicies/w", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	user := obj{"priority": 1000.0, "direction": "INGRESS", "action": "allow",
		"match": obj{"srcIpRanges": []any{"10.1.0.0/16"}, "layer4Configs": []any{obj{"ipProtocol": "tcp", "ports": []any{"8080"}}}}}
	if _, err := s.Call("PATCH", "proj", "global/firewallPolicies/w", nil, obj{"fingerprint": got["fingerprint"],
		"rules": []any{user, listOf(got["rules"])}}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Call("GET", "proj", "global/firewallPolicies/w", nil, nil)
	if rs := listOf(got["rules"]); len(rs) != 5 || objOf(rs[0])["priority"] != 1000.0 {
		t.Fatalf("rules = %v", rs)
	}
}
