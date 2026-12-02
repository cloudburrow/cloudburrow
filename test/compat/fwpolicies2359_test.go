//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// fwpRule is a firewall policy rule on TCP ports from or to ranges.
func fwpRule(prio int32, dir, action string, ranges []string, ports ...string) *computepb.FirewallPolicyRule {
	m := &computepb.FirewallPolicyRuleMatcher{Layer4Configs: []*computepb.FirewallPolicyRuleMatcherLayer4Config{{IpProtocol: proto.String("tcp"), Ports: ports}}}
	if dir == "EGRESS" {
		m.DestIpRanges = ranges
	} else {
		m.SrcIpRanges = ranges
	}
	return &computepb.FirewallPolicyRule{Priority: proto.Int32(prio), Direction: proto.String(dir), Action: proto.String(action), Match: m}
}

// TestFirewallPoliciesThroughTheGoClient2359 drives the three kinds of
// firewall policy (#2359) with the official Go client: a global and a
// regional network firewall policy in the test's project (the four
// predefined rules, rules with Google's errors for a duplicate priority, a
// reserved priority and apply_security_profile_group, associations, one
// global policy a network, cloneRules, patchAssociation, the fingerprint),
// a hierarchical policy under a folder of the local organization (its
// org-NUM operations, listAssociations, move), and getEffectiveFirewalls
// on the network, in the region and on nothing more.
//
// covers: compute.networkFirewallPolicies.insert, compute.networkFirewallPolicies.get, compute.networkFirewallPolicies.list, compute.networkFirewallPolicies.patch, compute.networkFirewallPolicies.delete, compute.networkFirewallPolicies.addRule, compute.networkFirewallPolicies.getRule, compute.networkFirewallPolicies.patchRule, compute.networkFirewallPolicies.removeRule, compute.networkFirewallPolicies.addAssociation, compute.networkFirewallPolicies.getAssociation, compute.networkFirewallPolicies.removeAssociation, compute.networkFirewallPolicies.cloneRules, compute.networkFirewallPolicies.aggregatedList, compute.networkFirewallPolicies.getIamPolicy, compute.networkFirewallPolicies.setIamPolicy, compute.networkFirewallPolicies.testIamPermissions, compute.regionNetworkFirewallPolicies.insert, compute.regionNetworkFirewallPolicies.get, compute.regionNetworkFirewallPolicies.list, compute.regionNetworkFirewallPolicies.patch, compute.regionNetworkFirewallPolicies.delete, compute.regionNetworkFirewallPolicies.addRule, compute.regionNetworkFirewallPolicies.getRule, compute.regionNetworkFirewallPolicies.patchRule, compute.regionNetworkFirewallPolicies.removeRule, compute.regionNetworkFirewallPolicies.addAssociation, compute.regionNetworkFirewallPolicies.getAssociation, compute.regionNetworkFirewallPolicies.patchAssociation, compute.regionNetworkFirewallPolicies.removeAssociation, compute.regionNetworkFirewallPolicies.cloneRules, compute.regionNetworkFirewallPolicies.getEffectiveFirewalls, compute.regionNetworkFirewallPolicies.getIamPolicy, compute.regionNetworkFirewallPolicies.setIamPolicy, compute.regionNetworkFirewallPolicies.testIamPermissions, compute.firewallPolicies.insert, compute.firewallPolicies.get, compute.firewallPolicies.list, compute.firewallPolicies.patch, compute.firewallPolicies.delete, compute.firewallPolicies.addRule, compute.firewallPolicies.getRule, compute.firewallPolicies.patchRule, compute.firewallPolicies.removeRule, compute.firewallPolicies.addAssociation, compute.firewallPolicies.getAssociation, compute.firewallPolicies.removeAssociation, compute.firewallPolicies.listAssociations, compute.firewallPolicies.move, compute.firewallPolicies.cloneRules, compute.networks.getEffectiveFirewalls, compute.networks.patch
func TestFirewallPoliciesThroughTheGoClient2359(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	rmEndpoint := h.Endpoint(EnvResourceManager)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("fwp-%s-%d", s, sfx) }
	const region = "us-central1"
	wait := func(what string) func(*computeapi.Operation, error) *computeapi.Operation {
		return func(op *computeapi.Operation, err error) *computeapi.Operation {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if err := op.Wait(ctx); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			return op
		}
	}
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close() })
	gfp, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = gfp.Close() })
	rfp, _ := computeapi.NewRegionNetworkFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = rfp.Close() })
	ofp, _ := computeapi.NewFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = ofp.Close() })

	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	netRel := "projects/" + p + "/global/networks/" + n("net")

	// A global network firewall policy.
	wait("the policy")(gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{
		Name: proto.String(n("g")), Description: proto.String("global")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.Delete(c, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g")})
	})
	g, err := gfp.Get(ctx, &computepb.GetNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g")})
	if err != nil || len(g.GetRules()) != 4 || g.GetRuleTupleCount() != 8 || g.GetRules()[3].GetPriority() != 2147483647 || g.GetRules()[3].GetAction() != "goto_next" {
		t.Fatalf("the new policy: %v, %v", g, err)
	}
	wait("addRule")(gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"),
		FirewallPolicyRuleResource: fwpRule(1000, "INGRESS", "deny", []string{"10.100.0.1/32"}, "22")}))
	if _, err := gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"),
		FirewallPolicyRuleResource: fwpRule(1000, "INGRESS", "allow", []string{"10.0.0.0/8"})}); err == nil || !strings.Contains(err.Error(), "same priorities") {
		t.Errorf("a duplicate priority: %v", err)
	}
	if _, err := gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"),
		FirewallPolicyRuleResource: fwpRule(2147483600, "INGRESS", "allow", []string{"10.0.0.0/8"})}); err == nil {
		t.Error("a reserved priority was accepted")
	}
	if _, err := gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"),
		FirewallPolicyRuleResource: fwpRule(7, "INGRESS", "apply_security_profile_group", []string{"10.0.0.0/8"})}); computeCode(err) != 501 {
		t.Errorf("apply_security_profile_group: %v", err)
	}
	r, err := gfp.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), Priority: proto.Int32(1000)})
	if err != nil || r.GetAction() != "deny" || r.GetRuleTupleCount() != 3 || r.GetKind() != "compute#firewallPolicyRule" {
		t.Fatalf("getRule: %v, %v", r, err)
	}
	wait("patchRule")(gfp.PatchRule(ctx, &computepb.PatchRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), Priority: proto.Int32(1000),
		FirewallPolicyRuleResource: fwpRule(1000, "INGRESS", "allow", []string{"10.100.0.0/16"}, "22", "443")}))
	if r, _ := gfp.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), Priority: proto.Int32(1000)}); r.GetAction() != "allow" ||
		len(r.GetMatch().GetLayer4Configs()[0].GetPorts()) != 2 {
		t.Errorf("the patched rule: %v", r)
	}
	if _, err := gfp.Patch(ctx, &computepb.PatchNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"),
		FirewallPolicyResource: &computepb.FirewallPolicy{Fingerprint: g.Fingerprint, Description: proto.String("stale")}}); computeCode(err) != 412 {
		t.Errorf("a stale fingerprint: %v", err)
	}
	wait("addAssociation")(gfp.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"),
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("a"), AttachmentTarget: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.RemoveAssociation(c, &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), Name: proto.String("a")})
	})
	wait("the second policy")(gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n("g2"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.Delete(c, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g2")})
	})
	if _, err := gfp.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g2"),
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("b"), AttachmentTarget: proto.String(netRel)}}); err == nil ||
		!strings.Contains(err.Error(), "already has an association") {
		t.Errorf("a second global policy on the network: %v", err)
	}
	wait("cloneRules")(gfp.CloneRules(ctx, &computepb.CloneRulesNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g2"), SourceFirewallPolicy: proto.String(n("g"))}))
	if c, _ := gfp.Get(ctx, &computepb.GetNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g2")}); len(c.GetRules()) != 5 {
		t.Errorf("the cloned rules: %v", c.GetRules())
	}
	if _, err := gfp.Delete(ctx, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g")}); err == nil {
		t.Error("a policy with an association was deleted")
	}
	if pol, err := gfp.GetIamPolicy(ctx, &computepb.GetIamPolicyNetworkFirewallPolicyRequest{Project: p, Resource: n("g")}); err != nil {
		t.Errorf("getIamPolicy: %v %v", pol, err)
	}
	if pol, err := gfp.SetIamPolicy(ctx, &computepb.SetIamPolicyNetworkFirewallPolicyRequest{Project: p, Resource: n("g"),
		GlobalSetPolicyRequestResource: &computepb.GlobalSetPolicyRequest{Policy: &computepb.Policy{}}}); err != nil {
		t.Errorf("setIamPolicy: %v %v", pol, err)
	}
	if tp, err := gfp.TestIamPermissions(ctx, &computepb.TestIamPermissionsNetworkFirewallPolicyRequest{Project: p, Resource: n("g"),
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.firewallPolicies.get"}}}); err != nil {
		t.Errorf("testIamPermissions: %v %v", tp, err)
	}
	lp := gfp.List(ctx, &computepb.ListNetworkFirewallPoliciesRequest{Project: p})
	listed := 0
	for {
		f, err := lp.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if f.GetName() == n("g") || f.GetName() == n("g2") {
			listed++
		}
	}
	if listed != 2 {
		t.Errorf("list: %d of the 2 global policies", listed)
	}
	if a, err := gfp.GetAssociation(ctx, &computepb.GetAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), Name: proto.String("a")}); err != nil ||
		a.GetAttachmentTarget() == "" || !strings.HasSuffix(a.GetAttachmentTarget(), netRel) {
		t.Errorf("getAssociation: %v, %v", a, err)
	}
	wait("removeRule")(gfp.RemoveRule(ctx, &computepb.RemoveRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g2"), Priority: proto.Int32(1000)}))
	if _, err := gfp.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g2"), Priority: proto.Int32(1000)}); err == nil {
		t.Error("the removed rule is still there")
	}
	if _, err := gfp.RemoveRule(ctx, &computepb.RemoveRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g2"), Priority: proto.Int32(2147483647)}); err == nil {
		t.Error("a predefined rule was removed")
	}

	// A regional one, two on the network by association priority.
	for _, x := range []string{"r1", "r2"} {
		x := x
		wait("the regional policy")(rfp.Insert(ctx, &computepb.InsertRegionNetworkFirewallPolicyRequest{Project: p, Region: region,
			FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n(x))}}))
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return rfp.Delete(c, &computepb.DeleteRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n(x)})
		})
	}
	for i, x := range []string{"r1", "r2"} {
		x := x
		wait("the regional association")(rfp.AddAssociation(ctx, &computepb.AddAssociationRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n(x),
			FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String(x), AttachmentTarget: proto.String(netRel), Priority: proto.Int32(int32(2000 - i))}}))
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return rfp.RemoveAssociation(c, &computepb.RemoveAssociationRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n(x), Name: proto.String(x)})
		})
	}
	wait("a regional rule")(rfp.AddRule(ctx, &computepb.AddRuleRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r1"),
		FirewallPolicyRuleResource: fwpRule(500, "EGRESS", "deny", []string{"192.0.2.0/24"}, "25")}))
	eff, err := rfp.GetEffectiveFirewalls(ctx, &computepb.GetEffectiveFirewallsRegionNetworkFirewallPolicyRequest{Project: p, Region: region, Network: n("net")})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, f := range eff.GetFirewallPolicys() {
		order = append(order, f.GetType()+":"+f.GetName())
	}
	if want := "NETWORK:" + n("g") + ",NETWORK_REGIONAL:" + n("r2") + ",NETWORK_REGIONAL:" + n("r1"); strings.Join(order, ",") != want {
		t.Errorf("regional effective firewalls = %v, want %s", order, want)
	}
	wait("patchAssociation")(rfp.PatchAssociation(ctx, &computepb.PatchAssociationRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r1"),
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("r1"), Priority: proto.Int32(5)}}))
	eff, _ = rfp.GetEffectiveFirewalls(ctx, &computepb.GetEffectiveFirewallsRegionNetworkFirewallPolicyRequest{Project: p, Region: region, Network: n("net")})
	if fp := eff.GetFirewallPolicys(); len(fp) != 3 || fp[1].GetName() != n("r1") || fp[1].GetPriority() != 5 {
		t.Errorf("after patchAssociation: %v", fp)
	}
	rp, err := rfp.Get(ctx, &computepb.GetRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r1")})
	if err != nil || !strings.HasSuffix(rp.GetRegion(), "/regions/"+region) || len(rp.GetRules()) != 5 {
		t.Fatalf("the regional policy: %v, %v", rp, err)
	}
	wait("the regional patch")(rfp.Patch(ctx, &computepb.PatchRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r1"),
		FirewallPolicyResource: &computepb.FirewallPolicy{Fingerprint: rp.Fingerprint, Description: proto.String("regional")}}))
	rl := rfp.List(ctx, &computepb.ListRegionNetworkFirewallPoliciesRequest{Project: p, Region: region})
	described := false
	for {
		f, err := rl.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		described = described || (f.GetName() == n("r1") && f.GetDescription() == "regional")
	}
	if !described {
		t.Error("the regional list does not hold the patched policy")
	}
	wait("the regional patchRule")(rfp.PatchRule(ctx, &computepb.PatchRuleRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r1"),
		Priority: proto.Int32(500), FirewallPolicyRuleResource: fwpRule(500, "EGRESS", "deny", []string{"192.0.2.0/24"}, "25", "587")}))
	if r, err := rfp.GetRule(ctx, &computepb.GetRuleRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r1"), Priority: proto.Int32(500)}); err != nil ||
		len(r.GetMatch().GetLayer4Configs()[0].GetPorts()) != 2 {
		t.Errorf("the regional getRule: %v, %v", r, err)
	}
	wait("the regional cloneRules")(rfp.CloneRules(ctx, &computepb.CloneRulesRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r2"),
		SourceFirewallPolicy: proto.String(n("r1"))}))
	wait("the regional removeRule")(rfp.RemoveRule(ctx, &computepb.RemoveRuleRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r2"), Priority: proto.Int32(500)}))
	if r2, _ := rfp.Get(ctx, &computepb.GetRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r2")}); len(r2.GetRules()) != 4 {
		t.Errorf("the cloned and removed regional rules: %v", r2.GetRules())
	}
	if a, err := rfp.GetAssociation(ctx, &computepb.GetAssociationRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r1"), Name: proto.String("r1")}); err != nil ||
		a.GetPriority() != 5 {
		t.Errorf("the regional getAssociation: %v, %v", a, err)
	}
	if _, err := rfp.GetIamPolicy(ctx, &computepb.GetIamPolicyRegionNetworkFirewallPolicyRequest{Project: p, Region: region, Resource: n("r1")}); err != nil {
		t.Errorf("the regional getIamPolicy: %v", err)
	}
	if _, err := rfp.SetIamPolicy(ctx, &computepb.SetIamPolicyRegionNetworkFirewallPolicyRequest{Project: p, Region: region, Resource: n("r1"),
		RegionSetPolicyRequestResource: &computepb.RegionSetPolicyRequest{Policy: &computepb.Policy{}}}); err != nil {
		t.Errorf("the regional setIamPolicy: %v", err)
	}
	if _, err := rfp.TestIamPermissions(ctx, &computepb.TestIamPermissionsRegionNetworkFirewallPolicyRequest{Project: p, Region: region, Resource: n("r1"),
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.regionFirewallPolicies.get"}}}); err != nil {
		t.Errorf("the regional testIamPermissions: %v", err)
	}
	it := gfp.AggregatedList(ctx, &computepb.AggregatedListNetworkFirewallPoliciesRequest{Project: p})
	seen := 0
	for {
		pair, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range pair.Value.GetFirewallPolicies() {
			if strings.HasSuffix(f.GetName(), fmt.Sprint(sfx)) {
				seen++
			}
		}
	}
	if seen != 4 {
		t.Errorf("aggregatedList: %d of the test's 4 policies", seen)
	}

	// A hierarchical policy under a folder of the local organization.
	fc, _, _ := foldersClientsAt(t, h, rmOptionsAt(rmEndpoint))
	folders := make([]string, 2)
	for i := range folders {
		fop, err := fc.CreateFolder(ctx, &rmpb.CreateFolderRequest{Folder: &rmpb.Folder{Parent: localOrg, DisplayName: folderLabel(h, fmt.Sprintf("fwp%d-", i))}})
		if err != nil {
			t.Fatal(err)
		}
		f, err := fop.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		folders[i] = f.GetName()
		t.Cleanup(func() { _, _ = fc.DeleteFolder(context.Background(), &rmpb.DeleteFolderRequest{Name: f.GetName()}) })
	}
	if _, err := ofp.Insert(ctx, &computepb.InsertFirewallPolicyRequest{ParentId: proto.String(folders[0]),
		FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String("x"), ShortName: proto.String(n("h"))}}); err == nil ||
		!strings.Contains(err.Error(), "may not specify a name") {
		t.Errorf("a named hierarchical policy: %v", err)
	}
	op := wait("the hierarchical policy")(ofp.Insert(ctx, &computepb.InsertFirewallPolicyRequest{ParentId: proto.String(folders[0]),
		FirewallPolicyResource: &computepb.FirewallPolicy{ShortName: proto.String(n("h"))}}))
	if !strings.HasPrefix(op.Name(), "org-100000000001-") {
		t.Errorf("the operation's name %q", op.Name())
	}
	lit := ofp.List(ctx, &computepb.ListFirewallPoliciesRequest{ParentId: proto.String(folders[0])})
	hp, err := lit.Next()
	if err != nil || hp.GetShortName() != n("h") || hp.GetParent() != folders[0] {
		t.Fatalf("the hierarchical policy: %v, %v", hp, err)
	}
	id := hp.GetName()
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return ofp.Delete(c, &computepb.DeleteFirewallPolicyRequest{FirewallPolicy: id})
	})
	rule := fwpRule(10, "INGRESS", "deny", []string{"0.0.0.0/0"}, "23")
	rule.TargetResources = []string{netRel}
	wait("the hierarchical rule")(ofp.AddRule(ctx, &computepb.AddRuleFirewallPolicyRequest{FirewallPolicy: id, FirewallPolicyRuleResource: rule}))
	if r, err := ofp.GetRule(ctx, &computepb.GetRuleFirewallPolicyRequest{FirewallPolicy: id, Priority: proto.Int32(10)}); err != nil || len(r.GetTargetResources()) != 1 {
		t.Errorf("the hierarchical rule: %v, %v", r, err)
	}
	wait("the folder association")(ofp.AddAssociation(ctx, &computepb.AddAssociationFirewallPolicyRequest{FirewallPolicy: id,
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{AttachmentTarget: proto.String(folders[0])}}))
	assoc := "folder-" + strings.TrimPrefix(folders[0], "folders/")
	la, err := ofp.ListAssociations(ctx, &computepb.ListAssociationsFirewallPolicyRequest{TargetResource: proto.String(folders[0])})
	if err != nil || len(la.GetAssociations()) != 1 || la.GetAssociations()[0].GetName() != assoc {
		t.Errorf("listAssociations: %v, %v", la, err)
	}
	if a, err := ofp.GetAssociation(ctx, &computepb.GetAssociationFirewallPolicyRequest{FirewallPolicy: id, Name: proto.String(assoc)}); err != nil || a.GetShortName() != n("h") {
		t.Errorf("getAssociation: %v, %v", a, err)
	}
	if _, err := ofp.Delete(ctx, &computepb.DeleteFirewallPolicyRequest{FirewallPolicy: id}); err == nil {
		t.Error("an associated hierarchical policy was deleted")
	}
	wait("removeAssociation")(ofp.RemoveAssociation(ctx, &computepb.RemoveAssociationFirewallPolicyRequest{FirewallPolicy: id, Name: proto.String(assoc)}))
	wait("move")(ofp.Move(ctx, &computepb.MoveFirewallPolicyRequest{FirewallPolicy: id, ParentId: proto.String(folders[1])}))
	if got, _ := ofp.Get(ctx, &computepb.GetFirewallPolicyRequest{FirewallPolicy: id}); got.GetParent() != folders[1] {
		t.Errorf("the moved policy's parent: %v", got.GetParent())
	}
	hp, _ = ofp.Get(ctx, &computepb.GetFirewallPolicyRequest{FirewallPolicy: id})
	wait("the hierarchical patch")(ofp.Patch(ctx, &computepb.PatchFirewallPolicyRequest{FirewallPolicy: id,
		FirewallPolicyResource: &computepb.FirewallPolicy{Fingerprint: hp.Fingerprint, Description: proto.String("moved")}}))
	wait("the hierarchical patchRule")(ofp.PatchRule(ctx, &computepb.PatchRuleFirewallPolicyRequest{FirewallPolicy: id, Priority: proto.Int32(10),
		FirewallPolicyRuleResource: fwpRule(10, "INGRESS", "goto_next", []string{"0.0.0.0/0"}, "23")}))
	if r, err := ofp.GetRule(ctx, &computepb.GetRuleFirewallPolicyRequest{FirewallPolicy: id, Priority: proto.Int32(10)}); err != nil || r.GetAction() != "goto_next" {
		t.Errorf("the patched hierarchical rule: %v, %v", r, err)
	}
	wait("the second hierarchical policy")(ofp.Insert(ctx, &computepb.InsertFirewallPolicyRequest{ParentId: proto.String(folders[1]),
		FirewallPolicyResource: &computepb.FirewallPolicy{ShortName: proto.String(n("h2"))}}))
	var id2 string
	for lit := ofp.List(ctx, &computepb.ListFirewallPoliciesRequest{ParentId: proto.String(folders[1])}); ; {
		f, err := lit.Next()
		if err != nil {
			break
		}
		if f.GetShortName() == n("h2") {
			id2 = f.GetName()
		}
	}
	if id2 == "" {
		t.Fatal("the second hierarchical policy is not listed")
	}
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return ofp.Delete(c, &computepb.DeleteFirewallPolicyRequest{FirewallPolicy: id2})
	})
	wait("the hierarchical cloneRules")(ofp.CloneRules(ctx, &computepb.CloneRulesFirewallPolicyRequest{FirewallPolicy: id2, SourceFirewallPolicy: proto.String(id)}))
	wait("the hierarchical removeRule")(ofp.RemoveRule(ctx, &computepb.RemoveRuleFirewallPolicyRequest{FirewallPolicy: id2, Priority: proto.Int32(10)}))
	if got, _ := ofp.Get(ctx, &computepb.GetFirewallPolicyRequest{FirewallPolicy: id2}); len(got.GetRules()) != 4 {
		t.Errorf("the cloned and removed hierarchical rules: %v", got.GetRules())
	}

	// The network's effective firewalls, and its enforcement order.
	ne, err := nets.GetEffectiveFirewalls(ctx, &computepb.GetEffectiveFirewallsNetworkRequest{Project: p, Network: n("net")})
	if err != nil || len(ne.GetFirewallPolicys()) != 1 || ne.GetFirewallPolicys()[0].GetType() != "NETWORK" {
		t.Errorf("the network's effective firewalls: %v, %v", ne, err)
	}
	wait("the enforcement order")(nets.Patch(ctx, &computepb.PatchNetworkRequest{Project: p, Network: n("net"), NetworkResource: &computepb.Network{
		NetworkFirewallPolicyEnforcementOrder: proto.String("BEFORE_CLASSIC_FIREWALL")}}))
	if nw, _ := nets.Get(ctx, &computepb.GetNetworkRequest{Project: p, Network: n("net")}); nw.GetNetworkFirewallPolicyEnforcementOrder() != "BEFORE_CLASSIC_FIREWALL" {
		t.Errorf("the enforcement order: %v", nw.GetNetworkFirewallPolicyEnforcementOrder())
	}
	wait("removeAssociation")(gfp.RemoveAssociation(ctx, &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), Name: proto.String("a")}))
	if ne, _ := nets.GetEffectiveFirewalls(ctx, &computepb.GetEffectiveFirewallsNetworkRequest{Project: p, Network: n("net")}); len(ne.GetFirewallPolicys()) != 0 {
		t.Errorf("after removeAssociation: %v", ne.GetFirewallPolicys())
	}
}

// TestFirewallPoliciesEnforcedOnVMs2359 runs two VMs (srv and cli) in a
// project of its own under a folder of the local organization, on a
// network whose VPC firewall rule allows TCP 8080 to 8084 and 8088 from
// the subnet, and checks each VM's guest firewall enforces the firewall
// policies in Google's order (#2359):
//   - the folder's hierarchical policy denies 8081, which beats the VPC
//     allow; its goto_next on 8082 falls through to the VPC allow; its
//     egress deny of 8088 stops cli's connection before it leaves;
//   - the network's global policy denies 8083, which the VPC allow beats
//     while the enforcement order is AFTER_CLASSIC_FIREWALL and which wins
//     once it is BEFORE_CLASSIC_FIREWALL; it allows 8085, which no VPC rule
//     does;
//   - a regional policy allows 8086 to the VM with the secure tag srv, and
//     8087 from the VM with the secure tag cli (tag bindings on the
//     instances), and neither the other way;
//   - instances.getEffectiveFirewalls lists the three kinds, srv's with the
//     regional rule that targets its tag and cli's without.
//
// covers: compute.instances.getEffectiveFirewalls, google.cloud.resourcemanager.v3.TagBindings/CreateTagBinding
func TestFirewallPoliciesEnforcedOnVMs2359(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute) // skips without it
	rmEndpoint := h.Endpoint(EnvResourceManager)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("fwe-%s-%d", s, sfx) }
	wait := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if err := op.Wait(ctx); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}

	// The folder and the project under it.
	fc, _, pc := foldersClientsAt(t, h, rmOptionsAt(rmEndpoint))
	fop, err := fc.CreateFolder(ctx, &rmpb.CreateFolderRequest{Folder: &rmpb.Folder{Parent: localOrg, DisplayName: folderLabel(h, "fwe-")}})
	if err != nil {
		t.Fatal(err)
	}
	folder, err := fop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := v1ID(h, "fwe-")
	pop, err := pc.CreateProject(ctx, &rmpb.CreateProjectRequest{Project: &rmpb.Project{ProjectId: p, Parent: folder.GetName()}})
	if err == nil {
		_, err = waitLRO(ctx, pop)
	}
	if err != nil {
		t.Fatalf("CreateProject %s: %v", p, err)
	}
	t.Cleanup(func() {
		_, _ = pc.DeleteProject(context.Background(), &rmpb.DeleteProjectRequest{Name: "projects/" + p})
		_, _ = fc.DeleteFolder(context.Background(), &rmpb.DeleteFolderRequest{Name: folder.GetName()})
	})

	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = fws.Close() })
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = insts.Close() })
	gfp, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = gfp.Close() })
	rfp, _ := computeapi.NewRegionNetworkFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = rfp.Close() })
	ofp, _ := computeapi.NewFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = ofp.Close() })

	const cidr = "10.67.0.0/24"
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	netRel := "projects/" + p + "/global/networks/" + n("net")
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(n("sub")), IpCidrRange: proto.String(cidr), Network: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	})
	wait("the VPC firewall rule")(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
		Name: proto.String(n("allow")), Network: proto.String(netRel), SourceRanges: []string{cidr},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"8080-8084", "8088"}}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: n("allow")})
	})

	// The secure tags: srv and cli, GCE_FIREWALL tags of the network.
	keys, err := resourcemanager.NewTagKeysClient(ctx, rmOptionsAt(rmEndpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = keys.Close() })
	values, _ := resourcemanager.NewTagValuesClient(ctx, rmOptionsAt(rmEndpoint)...)
	t.Cleanup(func() { _ = values.Close() })
	bindings, _ := resourcemanager.NewTagBindingsClient(ctx, rmOptionsAt(rmEndpoint)...)
	t.Cleanup(func() { _ = bindings.Close() })
	kop, err := keys.CreateTagKey(ctx, &rmpb.CreateTagKeyRequest{TagKey: &rmpb.TagKey{Parent: "projects/" + p, ShortName: "role",
		Purpose: rmpb.Purpose_GCE_FIREWALL, PurposeData: map[string]string{"network": p + "/" + n("net")}}})
	if err != nil {
		t.Fatal(err)
	}
	key, err := kop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tag := map[string]string{}
	for _, v := range []string{"srv", "cli"} {
		vop, err := values.CreateTagValue(ctx, &rmpb.CreateTagValueRequest{TagValue: &rmpb.TagValue{Parent: key.GetName(), ShortName: v}})
		if err != nil {
			t.Fatal(err)
		}
		tv, err := vop.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tag[v] = tv.GetName()
	}

	// The folder's hierarchical policy.
	wait("the hierarchical policy")(ofp.Insert(ctx, &computepb.InsertFirewallPolicyRequest{ParentId: proto.String(folder.GetName()),
		FirewallPolicyResource: &computepb.FirewallPolicy{ShortName: proto.String(n("h"))}}))
	lit := ofp.List(ctx, &computepb.ListFirewallPoliciesRequest{ParentId: proto.String(folder.GetName())})
	hp, err := lit.Next()
	if err != nil {
		t.Fatal(err)
	}
	hid := hp.GetName()
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return ofp.Delete(c, &computepb.DeleteFirewallPolicyRequest{FirewallPolicy: hid})
	})
	for _, r := range []*computepb.FirewallPolicyRule{
		fwpRule(10, "INGRESS", "deny", []string{cidr}, "8081"),
		fwpRule(11, "INGRESS", "goto_next", []string{cidr}, "8082"),
		fwpRule(12, "EGRESS", "deny", []string{cidr}, "8088"),
	} {
		wait("a hierarchical rule")(ofp.AddRule(ctx, &computepb.AddRuleFirewallPolicyRequest{FirewallPolicy: hid, FirewallPolicyRuleResource: r}))
	}
	wait("the folder association")(ofp.AddAssociation(ctx, &computepb.AddAssociationFirewallPolicyRequest{FirewallPolicy: hid,
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{AttachmentTarget: proto.String(folder.GetName())}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return ofp.RemoveAssociation(c, &computepb.RemoveAssociationFirewallPolicyRequest{FirewallPolicy: hid,
			Name: proto.String("folder-" + strings.TrimPrefix(folder.GetName(), "folders/"))})
	})

	// The network's global policy.
	wait("the global policy")(gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n("g"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.Delete(c, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g")})
	})
	for _, r := range []*computepb.FirewallPolicyRule{
		fwpRule(100, "INGRESS", "deny", []string{cidr}, "8083"),
		fwpRule(101, "INGRESS", "allow", []string{cidr}, "8085"),
	} {
		wait("a global rule")(gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), FirewallPolicyRuleResource: r}))
	}
	wait("the global association")(gfp.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"),
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("g"), AttachmentTarget: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.RemoveAssociation(c, &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), Name: proto.String("g")})
	})

	// The regional policy, by secure tags.
	wait("the regional policy")(rfp.Insert(ctx, &computepb.InsertRegionNetworkFirewallPolicyRequest{Project: p, Region: region,
		FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n("r"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return rfp.Delete(c, &computepb.DeleteRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r")})
	})
	toSrv := fwpRule(200, "INGRESS", "allow", []string{cidr}, "8086")
	toSrv.TargetSecureTags = []*computepb.FirewallPolicyRuleSecureTag{{Name: proto.String(tag["srv"])}}
	fromCli := fwpRule(201, "INGRESS", "allow", nil, "8087")
	fromCli.Match.SrcSecureTags = []*computepb.FirewallPolicyRuleSecureTag{{Name: proto.String(tag["cli"])}}
	for _, r := range []*computepb.FirewallPolicyRule{toSrv, fromCli} {
		wait("a regional rule")(rfp.AddRule(ctx, &computepb.AddRuleRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r"), FirewallPolicyRuleResource: r}))
	}
	wait("the regional association")(rfp.AddAssociation(ctx, &computepb.AddAssociationRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r"),
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("r"), AttachmentTarget: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return rfp.RemoveAssociation(c, &computepb.RemoveAssociationRegionNetworkFirewallPolicyRequest{Project: p, Region: region, FirewallPolicy: n("r"), Name: proto.String("r")})
	})

	// The VMs, each listening on every probed port.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	ports := []string{"8080", "8081", "8082", "8083", "8085", "8086", "8087", "8088"}
	script := "#!/bin/bash\nfor p in " + strings.Join(ports, " ") + "; do systemd-run --unit=listen-$p nc -lk $p; done\n"
	vms := []string{n("srv"), n("cli")}
	t.Cleanup(func() {
		var wg sync.WaitGroup
		for _, v := range vms {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: v}); err == nil {
					_ = op.Wait(context.Background())
				}
			}()
		}
		wg.Wait()
	})
	var wg sync.WaitGroup
	for _, v := range vms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
				Name:        proto.String(v),
				MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
				Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
					InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
				NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String("projects/" + p + "/regions/" + region + "/subnetworks/" + n("sub"))}},
				Metadata: &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String(script)},
					{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
			}})
			if err == nil {
				err = o.Wait(ctx)
			}
			if err != nil {
				t.Errorf("the instance %s: %v", v, err)
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	ip := map[string]string{}
	for i, v := range vms {
		in, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: v})
		if err != nil {
			t.Fatal(err)
		}
		ip[v] = in.GetNetworkInterfaces()[0].GetNetworkIP()
		bop, err := bindings.CreateTagBinding(ctx, &rmpb.CreateTagBindingRequest{TagBinding: &rmpb.TagBinding{
			Parent: "//compute.googleapis.com/projects/" + p + "/zones/" + zone + "/instances/" + strconv.FormatUint(in.GetId(), 10), TagValue: tag[[]string{"srv", "cli"}[i]]}})
		if err != nil {
			t.Fatal(err)
		}
		b, err := bop.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if o, err := bindings.DeleteTagBinding(context.Background(), &rmpb.DeleteTagBindingRequest{Name: b.GetName()}); err == nil {
				_ = o.Wait(context.Background())
			}
		})
	}
	srv, cli := vms[0], vms[1]

	run := func(vm, cmd string) string {
		t.Helper()
		sshAddr := vmSSHAddress(t, addr, p, zone, vm)
		var out string
		deadline := time.Now().Add(3 * time.Minute)
		for {
			c, err := ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
			if err == nil {
				s, err2 := c.NewSession()
				if err2 == nil {
					b, err3 := s.CombinedOutput(cmd)
					out, err = string(b), err3
				} else {
					err = err2
				}
				c.Close()
				if err == nil {
					return out
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("ssh %s %q: %v: %s", vm, cmd, err, out)
			}
			time.Sleep(2 * time.Second)
		}
	}
	for _, vm := range vms {
		deadline := time.Now().Add(3 * time.Minute)
		for {
			out := run(vm, "ss -ltn")
			missing := ""
			for _, port := range ports {
				if !strings.Contains(out, ":"+port+" ") {
					missing += " " + port
				}
			}
			if missing == "" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never listened on%s: %s", vm, missing, out)
			}
			time.Sleep(3 * time.Second)
		}
	}
	probe := func(from, to, port string) bool {
		t.Helper()
		return strings.Contains(run(from, "nc -z -w 3 "+ip[to]+" "+port+" && echo OPEN || echo CLOSED"), "OPEN")
	}
	// eventually waits for the guests to apply what the API holds (they
	// read their network every 2 seconds).
	eventually := func(what, from, to, port string, want bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for probe(from, to, port) != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s -> %s:%s open=%v, want %v\n%s:\n%s", what, from, to, port, !want, want, to, run(to, "sudo nft list ruleset"))
			}
			time.Sleep(3 * time.Second)
		}
	}
	eventually("the VPC allow", cli, srv, "8080", true)
	eventually("a secure tag's rule (the guests read tag bindings as they are made)", cli, srv, "8086", true)
	for _, c := range []struct {
		what     string
		from, to string
		port     string
		open     bool
	}{
		{"the hierarchical deny beats the VPC allow", cli, srv, "8081", false},
		{"goto_next passes to the VPC allow", cli, srv, "8082", true},
		{"AFTER_CLASSIC_FIREWALL: the VPC allow before the network policy's deny", cli, srv, "8083", true},
		{"the network policy's allow where no VPC rule allows", cli, srv, "8085", true},
		{"the regional rule targets srv's tag, not cli", srv, cli, "8086", false},
		{"the regional rule admits cli's tag as a source", cli, srv, "8087", true},
		{"srv has not cli's tag", srv, cli, "8087", false},
		{"the hierarchical egress deny", cli, srv, "8088", false},
	} {
		if got := probe(c.from, c.to, c.port); got != c.open {
			t.Errorf("%s: %s -> %s:%s open=%v, want %v", c.what, c.from, c.to, c.port, got, c.open)
		}
	}
	if t.Failed() {
		t.Logf("%s:\n%s", srv, run(srv, "sudo nft list ruleset"))
	}

	// The effective firewalls of each VM.
	effOf := func(vm string) map[string]int {
		e, err := insts.GetEffectiveFirewalls(ctx, &computepb.GetEffectiveFirewallsInstanceRequest{Project: p, Zone: zone, Instance: vm, NetworkInterface: "nic0"})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{"VPC": len(e.GetFirewalls())}
		for _, f := range e.GetFirewallPolicys() {
			out[f.GetType()] = len(f.GetRules())
		}
		return out
	}
	if s, c := effOf(srv), effOf(cli); s["HIERARCHY"] != 7 || s["NETWORK"] != 6 || s["NETWORK_REGIONAL"] != 6 || s["VPC"] != 1 || c["NETWORK_REGIONAL"] != 5 {
		t.Errorf("effective firewalls: srv %v, cli %v", s, c)
	}

	// BEFORE_CLASSIC_FIREWALL: the network policy's deny now comes first.
	wait("the enforcement order")(nets.Patch(ctx, &computepb.PatchNetworkRequest{Project: p, Network: n("net"), NetworkResource: &computepb.Network{
		NetworkFirewallPolicyEnforcementOrder: proto.String("BEFORE_CLASSIC_FIREWALL")}}))
	eventually("BEFORE_CLASSIC_FIREWALL: the network policy's deny before the VPC allow", cli, srv, "8083", false)
	if !probe(cli, srv, "8080") {
		t.Error("the VPC allow of 8080 stopped holding")
	}
}

// TestGcloudFirewallPolicies2359 drives gcloud's firewall policy commands
// (#2359): network-firewall-policies (global and regional) with their
// rules and associations, firewall-policies under the local organization,
// networks get-effective-firewalls and networks update's enforcement
// order.
//
// covers: compute.networkFirewallPolicies.insert, compute.networkFirewallPolicies.addRule, compute.networkFirewallPolicies.addAssociation, compute.regionNetworkFirewallPolicies.insert, compute.regionNetworkFirewallPolicies.addRule, compute.firewallPolicies.insert, compute.firewallPolicies.addRule, compute.firewallPolicies.list, compute.networks.getEffectiveFirewalls
func TestGcloudFirewallPolicies2359(t *testing.T) {
	h := New(t)
	computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	h.Endpoint(EnvResourceManager)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	p := h.Project()
	pr := "--project=" + p
	sfx := time.Now().UnixNano() % 1e6
	net, pol, rpol, hpol := fmt.Sprintf("gfp-net-%d", sfx), fmt.Sprintf("gfp-g-%d", sfx), fmt.Sprintf("gfp-r-%d", sfx), fmt.Sprintf("gfp-h-%d", sfx)
	const region = "us-east1"
	org := strings.TrimPrefix(localOrg, "organizations/")
	t.Cleanup(func() {
		_, _ = run("compute", "network-firewall-policies", "associations", "delete", "--name=a", "--firewall-policy="+pol, "--global-firewall-policy", pr)
		_, _ = run("compute", "network-firewall-policies", "associations", "delete", "--name=ra", "--firewall-policy="+rpol, "--firewall-policy-region="+region, pr)
		_, _ = run("compute", "network-firewall-policies", "delete", pol, "--global", pr)
		_, _ = run("compute", "network-firewall-policies", "delete", rpol, "--region="+region, pr)
		_, _ = run("compute", "firewall-policies", "delete", hpol, "--organization="+org)
		_, _ = run("compute", "networks", "delete", net, pr)
	})
	gc("compute", "networks", "create", net, "--subnet-mode=custom", pr)

	gc("compute", "network-firewall-policies", "create", pol, "--global", "--description=g", pr)
	gc("compute", "network-firewall-policies", "rules", "create", "1000", "--firewall-policy="+pol, "--global-firewall-policy",
		"--action=deny", "--direction=INGRESS", "--src-ip-ranges=10.0.0.0/8", "--layer4-configs=tcp:22,udp:53", pr)
	if out, err := run("compute", "network-firewall-policies", "rules", "create", "1000", "--firewall-policy="+pol, "--global-firewall-policy",
		"--action=allow", "--direction=INGRESS", "--src-ip-ranges=10.0.0.0/8", "--layer4-configs=tcp:80", pr); err == nil || !strings.Contains(out, "same priorities") {
		t.Errorf("a duplicate priority: %v\n%s", err, out)
	}
	if got := gc("compute", "network-firewall-policies", "rules", "describe", "1000", "--firewall-policy="+pol, "--global-firewall-policy",
		"--format=value(action,direction,match.srcIpRanges)", pr); !strings.Contains(got, "deny") || !strings.Contains(got, "10.0.0.0/8") {
		t.Errorf("rules describe: %q", got)
	}
	gc("compute", "network-firewall-policies", "rules", "update", "1000", "--firewall-policy="+pol, "--global-firewall-policy", "--action=allow", pr)
	gc("compute", "network-firewall-policies", "associations", "create", "--name=a", "--firewall-policy="+pol, "--network="+net, "--global-firewall-policy", pr)
	if got := gc("compute", "network-firewall-policies", "describe", pol, "--global", "--format=value(associations[0].name,rules.len())", pr); !strings.Contains(got, "a") {
		t.Errorf("describe: %q", got)
	}
	if got := gc("compute", "network-firewall-policies", "list", "--format=value(name)", pr); !strings.Contains(got, pol) {
		t.Errorf("list:\n%s", got)
	}

	// Network contexts, logging and an internal managed load balancer
	// target (#2359).
	gc("compute", "network-firewall-policies", "rules", "create", "1001", "--firewall-policy="+pol, "--global-firewall-policy",
		"--action=allow", "--direction=INGRESS", "--src-ip-ranges=10.0.0.0/8", "--src-network-context=VPC_NETWORKS", "--src-networks=projects/"+p+"/global/networks/"+net,
		"--enable-logging", "--layer4-configs=tcp:22", pr)
	if got := gc("compute", "network-firewall-policies", "rules", "describe", "1001", "--firewall-policy="+pol, "--global-firewall-policy",
		"--format=value(match.srcNetworkContext,match.srcNetworks,enableLogging)", pr); !strings.Contains(got, "VPC_NETWORKS") || !strings.Contains(got, net) ||
		!strings.Contains(got, "True") {
		t.Errorf("a network context rule: %q", got)
	}
	gc("compute", "network-firewall-policies", "rules", "create", "1002", "--firewall-policy="+pol, "--global-firewall-policy",
		"--action=deny", "--direction=EGRESS", "--dest-network-context=INTERNET", "--layer4-configs=tcp:25", pr)
	if out, err := run("compute", "network-firewall-policies", "rules", "create", "1003", "--firewall-policy="+pol, "--global-firewall-policy",
		"--action=allow", "--direction=INGRESS", "--src-network-context=INTRA_VPC", "--layer4-configs=tcp:22", pr); err == nil {
		t.Errorf("INTRA_VPC with no other source was accepted:\n%s", out)
	}
	gc("compute", "network-firewall-policies", "rules", "create", "1004", "--firewall-policy="+pol, "--global-firewall-policy",
		"--action=deny", "--direction=INGRESS", "--src-ip-ranges=10.9.0.0/16", "--target-type=INTERNAL_MANAGED_LB", "--layer4-configs=tcp", pr)
	if got := gc("compute", "network-firewall-policies", "rules", "describe", "1004", "--firewall-policy="+pol, "--global-firewall-policy",
		"--format=value(targetType)", pr); strings.TrimSpace(got) != "INTERNAL_MANAGED_LB" {
		t.Errorf("an INTERNAL_MANAGED_LB rule: %q", got)
	}

	gc("compute", "network-firewall-policies", "create", rpol, "--region="+region, pr)
	gc("compute", "network-firewall-policies", "rules", "create", "500", "--firewall-policy="+rpol, "--firewall-policy-region="+region,
		"--action=goto_next", "--direction=EGRESS", "--dest-ip-ranges=192.0.2.0/24", "--layer4-configs=all", pr)
	gc("compute", "network-firewall-policies", "associations", "create", "--name=ra", "--firewall-policy="+rpol, "--network="+net,
		"--firewall-policy-region="+region, pr)

	gc("compute", "firewall-policies", "create", "--short-name="+hpol, "--organization="+org, "--description=h")
	gc("compute", "firewall-policies", "rules", "create", "10", "--firewall-policy="+hpol, "--organization="+org,
		"--action=deny", "--direction=INGRESS", "--src-ip-ranges=0.0.0.0/0", "--layer4-configs=tcp:23")
	if got := gc("compute", "firewall-policies", "list", "--organization="+org, "--format=value(shortName)"); !strings.Contains(got, hpol) {
		t.Errorf("firewall-policies list:\n%s", got)
	}
	if got := gc("compute", "firewall-policies", "rules", "describe", "10", "--firewall-policy="+hpol, "--organization="+org,
		"--format=value(action)"); strings.TrimSpace(got) != "deny" {
		t.Errorf("firewall-policies rules describe: %q", got)
	}

	if got := gc("compute", "networks", "get-effective-firewalls", net, "--format=json", pr); !strings.Contains(got, `"NETWORK"`) || !strings.Contains(got, pol) {
		t.Errorf("get-effective-firewalls:\n%s", got)
	}
	gc("compute", "networks", "update", net, "--network-firewall-policy-enforcement-order=BEFORE_CLASSIC_FIREWALL", pr)
	if got := gc("compute", "networks", "describe", net, "--format=value(networkFirewallPolicyEnforcementOrder)", pr); strings.TrimSpace(got) != "BEFORE_CLASSIC_FIREWALL" {
		t.Errorf("the enforcement order: %q", got)
	}
}

// TestTerraformFirewallPolicies2359 applies hashicorp/google's firewall
// policy resources (#2359): google_compute_network_firewall_policy with a
// rule and an association, the region_ ones, google_compute_firewall_policy
// under a folder with its rule and association, and
// google_compute_network_firewall_policy_with_rules, then plans clean and
// destroys.
//
// covers: compute.networkFirewallPolicies.insert, compute.networkFirewallPolicies.get, compute.networkFirewallPolicies.patch, compute.networkFirewallPolicies.delete, compute.networkFirewallPolicies.addRule, compute.networkFirewallPolicies.getRule, compute.networkFirewallPolicies.removeRule, compute.networkFirewallPolicies.addAssociation, compute.networkFirewallPolicies.getAssociation, compute.networkFirewallPolicies.removeAssociation, compute.regionNetworkFirewallPolicies.insert, compute.regionNetworkFirewallPolicies.addRule, compute.regionNetworkFirewallPolicies.addAssociation, compute.firewallPolicies.insert, compute.firewallPolicies.get, compute.firewallPolicies.addRule, compute.firewallPolicies.getRule, compute.firewallPolicies.addAssociation, compute.firewallPolicies.delete
func TestTerraformFirewallPolicies2359(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	rmEndpoint := h.Endpoint(EnvResourceManager)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	gfp, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = gfp.Close() })
	fc, _, _ := foldersClientsAt(t, h, rmOptionsAt(rmEndpoint))
	fop, err := fc.CreateFolder(ctx, &rmpb.CreateFolderRequest{Folder: &rmpb.Folder{Parent: localOrg, DisplayName: folderLabel(h, "tfp-")}})
	if err != nil {
		t.Fatal(err)
	}
	folder, err := fop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = fc.DeleteFolder(context.Background(), &rmpb.DeleteFolderRequest{Name: folder.GetName()})
	})
	m := newTFModule(t)
	name := fmt.Sprintf("tfp-%d", time.Now().UnixNano()%1e6)
	module := func(action string) string {
		return fmt.Sprintf(`
resource "google_compute_network" "n" {
  project                 = %[1]q
  name                    = %[2]q
  auto_create_subnetworks = false
}
resource "google_compute_network_firewall_policy" "g" {
  project     = %[1]q
  name        = "%[2]s-g"
  description = "global"
}
resource "google_compute_network_firewall_policy_rule" "g" {
  project         = %[1]q
  firewall_policy = google_compute_network_firewall_policy.g.name
  priority        = 1000
  action          = %[4]q
  direction       = "INGRESS"
  enable_logging  = false
  match {
    src_ip_ranges = ["10.0.0.0/8"]
    layer4_configs {
      ip_protocol = "tcp"
      ports       = ["22", "443"]
    }
  }
}
resource "google_compute_network_firewall_policy_rule" "ctx" {
  project         = %[1]q
  firewall_policy = google_compute_network_firewall_policy.g.name
  priority        = 1001
  action          = "allow"
  direction       = "INGRESS"
  enable_logging  = true
  match {
    src_ip_ranges       = ["10.0.0.0/8"]
    src_network_context = "VPC_NETWORKS"
    src_networks        = [google_compute_network.n.id]
    layer4_configs {
      ip_protocol = "tcp"
      ports       = ["22"]
    }
  }
}
resource "google_compute_network_firewall_policy_rule" "egress" {
  project         = %[1]q
  firewall_policy = google_compute_network_firewall_policy.g.name
  priority        = 1002
  action          = "deny"
  direction       = "EGRESS"
  match {
    dest_network_context = "INTERNET"
    layer4_configs {
      ip_protocol = "tcp"
      ports       = ["25"]
    }
  }
}
resource "google_compute_network_firewall_policy_association" "g" {
  project           = %[1]q
  name              = "%[2]s-ga"
  firewall_policy   = google_compute_network_firewall_policy.g.name
  attachment_target = google_compute_network.n.id
}
resource "google_compute_region_network_firewall_policy" "r" {
  project = %[1]q
  region  = "us-central1"
  name    = "%[2]s-r"
}
resource "google_compute_region_network_firewall_policy_rule" "r" {
  project         = %[1]q
  region          = "us-central1"
  firewall_policy = google_compute_region_network_firewall_policy.r.name
  priority        = 500
  action          = "deny"
  direction       = "EGRESS"
  match {
    dest_ip_ranges = ["192.0.2.0/24"]
    layer4_configs {
      ip_protocol = "all"
    }
  }
}
resource "google_compute_region_network_firewall_policy_association" "r" {
  project           = %[1]q
  region            = "us-central1"
  name              = "%[2]s-ra"
  firewall_policy   = google_compute_region_network_firewall_policy.r.name
  attachment_target = google_compute_network.n.id
}
resource "google_compute_firewall_policy" "h" {
  parent      = %[3]q
  short_name  = "%[2]s-h"
  description = "hierarchical"
}
resource "google_compute_firewall_policy_rule" "h" {
  firewall_policy = google_compute_firewall_policy.h.name
  priority        = 10
  action          = "deny"
  direction       = "INGRESS"
  match {
    src_ip_ranges = ["0.0.0.0/0"]
    layer4_configs {
      ip_protocol = "tcp"
      ports       = ["23"]
    }
  }
}
resource "google_compute_firewall_policy_association" "h" {
  name              = "%[2]s-ha"
  firewall_policy   = google_compute_firewall_policy.h.id
  attachment_target = %[3]q
}
resource "google_compute_network_firewall_policy_with_rules" "w" {
  project = %[1]q
  name    = "%[2]s-w"
  rule {
    priority  = 1000
    action    = "allow"
    direction = "INGRESS"
    match {
      src_ip_ranges = ["10.1.0.0/16"]
      layer4_config {
        ip_protocol = "tcp"
        ports       = ["8080"]
      }
    }
  }
}
`, m.project, name, folder.GetName(), action)
	}
	m.write(module("deny"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	r, err := gfp.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: m.project, FirewallPolicy: name + "-g", Priority: proto.Int32(1000)})
	if err != nil || r.GetAction() != "deny" {
		t.Fatalf("the rule Terraform made: %v, %v", r, err)
	}
	if r, err := gfp.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: m.project, FirewallPolicy: name + "-g", Priority: proto.Int32(1001)}); err != nil ||
		r.GetMatch().GetSrcNetworkContext() != "VPC_NETWORKS" || len(r.GetMatch().GetSrcNetworks()) != 1 || !r.GetEnableLogging() {
		t.Errorf("the network context rule Terraform made: %v, %v", r, err)
	}
	if r, err := gfp.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: m.project, FirewallPolicy: name + "-g", Priority: proto.Int32(1002)}); err != nil ||
		r.GetMatch().GetDestNetworkContext() != "INTERNET" {
		t.Errorf("the destination context rule Terraform made: %v, %v", r, err)
	}
	if w, err := gfp.Get(ctx, &computepb.GetNetworkFirewallPolicyRequest{Project: m.project, FirewallPolicy: name + "-w"}); err != nil || len(w.GetRules()) != 5 {
		t.Errorf("the policy with rules: %v, %v", w, err)
	}
	m.planClean()
	m.write(module("allow"))
	m.apply()
	if r, _ := gfp.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: m.project, FirewallPolicy: name + "-g", Priority: proto.Int32(1000)}); r.GetAction() != "allow" {
		t.Errorf("the updated rule: %v", r)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := gfp.Get(ctx, &computepb.GetNetworkFirewallPolicyRequest{Project: m.project, FirewallPolicy: name + "-g"}); computeCode(err) != 404 {
		t.Errorf("after destroy: %v", err)
	}
}
