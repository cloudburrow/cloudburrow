//go:build compat

package compat

import (
	"context"
	"errors"
	"testing"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// covers: compute.firewallPolicies.get, compute.firewallPolicies.list, compute.firewallPolicies.addRule, compute.firewallPolicies.addAssociation, compute.firewallPolicies.setIamPolicy, compute.firewallPolicies.testIamPermissions, compute.networkFirewallPolicies.addAssociation
//
// TestIAMEnforcementFirewallPolicies2359 (#2359), with the official
// Compute Engine REST clients and an instance that enforces IAM: a
// hierarchical firewall policy under a folder is refused to a principal
// with no role (get on the policy, list on the folder), and its own allow
// policy granting Compute Organization Firewall Policy User lets the
// principal read it and not change it (update), nor associate it with the
// folder (compute.organizations.setFirewallPolicy on the folder);
// testIamPermissions answers what the principal holds there. A network
// firewall policy's association needs compute.firewallPolicies.use on the
// policy and compute.networks.setFirewallPolicy on the network, which
// Compute Network Admin adds.
func TestIAMEnforcementFirewallPolicies2359(t *testing.T) {
	h := New(t)
	endpoint := h.Endpoint(EnvCompute)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	requireIAMEnforcement(t)
	ctx := h.Context()
	project := iamProject(t, h, "iefp-")
	pr := "projects/" + project
	p := newIAMPrincipal(t, h, project, "iefp")
	owner := computeAs(endpoint, "")
	as := computeAs(endpoint, p.token)
	oofp, err := computeapi.NewFirewallPoliciesRESTClient(ctx, owner...)
	if err != nil {
		t.Fatal(err)
	}
	ogfp, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, owner...)
	onets, _ := computeapi.NewNetworksRESTClient(ctx, owner...)
	pofp, _ := computeapi.NewFirewallPoliciesRESTClient(ctx, as...)
	pgfp, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, as...)
	t.Cleanup(func() { _ = oofp.Close(); _ = ogfp.Close(); _ = onets.Close(); _ = pofp.Close(); _ = pgfp.Close() })
	wait := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("%s as the instance's account: %v", what, err)
		}
	}
	opErr := func(op *computeapi.Operation, err error) error {
		if err == nil && op.Proto().GetError() != nil {
			err = errors.New(op.Proto().GetError().String())
		}
		return err
	}

	fc, _, _ := foldersClientsAt(t, h, rmOptionsAt(rmEndpoint))
	fop, err := fc.CreateFolder(ctx, &rmpb.CreateFolderRequest{Folder: &rmpb.Folder{Parent: localOrg, DisplayName: folderLabel(h, "iefp-")}})
	if err != nil {
		t.Fatal(err)
	}
	f, err := fop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	folder := f.GetName()
	t.Cleanup(func() { _, _ = fc.DeleteFolder(context.Background(), &rmpb.DeleteFolderRequest{Name: folder}) })
	op, err := oofp.Insert(ctx, &computepb.InsertFirewallPolicyRequest{ParentId: proto.String(folder),
		FirewallPolicyResource: &computepb.FirewallPolicy{ShortName: proto.String("iefp")}})
	wait("firewallPolicies.insert", op, err)
	hp, err := oofp.List(ctx, &computepb.ListFirewallPoliciesRequest{ParentId: proto.String(folder)}).Next()
	if err != nil {
		t.Fatal(err)
	}
	id := hp.GetName()
	pol := "locations/global/firewallPolicies/" + id
	t.Cleanup(func() {
		if op, err := oofp.Delete(context.Background(), &computepb.DeleteFirewallPolicyRequest{FirewallPolicy: id}); err == nil {
			_ = op.Wait(context.Background())
		}
	})

	get := func() error {
		_, err := pofp.Get(ctx, &computepb.GetFirewallPolicyRequest{FirewallPolicy: id})
		return err
	}
	list := func() error {
		_, err := pofp.List(ctx, &computepb.ListFirewallPoliciesRequest{ParentId: proto.String(folder)}).Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		return err
	}
	wantHTTPDenied(t, "a hierarchical policy's get without a role", get(), "Required 'compute.firewallPolicies.get' permission for '"+pol+"'")
	wantHTTPDenied(t, "the folder's list without a role", list(), "Required 'compute.firewallPolicies.list' permission for '"+folder+"'")

	// The policy's own allow policy.
	cur, err := oofp.GetIamPolicy(ctx, &computepb.GetIamPolicyFirewallPolicyRequest{Resource: id})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oofp.SetIamPolicy(ctx, &computepb.SetIamPolicyFirewallPolicyRequest{Resource: id,
		GlobalOrganizationSetPolicyRequestResource: &computepb.GlobalOrganizationSetPolicyRequest{Policy: &computepb.Policy{Etag: cur.Etag,
			Bindings: []*computepb.Binding{{Role: proto.String("roles/compute.orgFirewallPolicyUser"), Members: []string{"serviceAccount:" + p.email}}}}}}); err != nil {
		t.Fatalf("setIamPolicy: %v", err)
	}
	waitHTTPGranted(t, "a hierarchical policy's get under its own policy's grant", get)
	if err := get(); err != nil {
		t.Errorf("get under the policy's grant: %v", err)
	}
	wantHTTPDenied(t, "the folder's list (the grant is on the policy)", list(), "Required 'compute.firewallPolicies.list' permission for '"+folder+"'")
	wantHTTPDenied(t, "addRule as a policy user", opErr(pofp.AddRule(ctx, &computepb.AddRuleFirewallPolicyRequest{FirewallPolicy: id,
		FirewallPolicyRuleResource: fwpRule(10, "INGRESS", "deny", []string{"10.0.0.0/8"}, "22")})),
		"Required 'compute.firewallPolicies.update' permission for '"+pol+"'")
	wantHTTPDenied(t, "addAssociation without setFirewallPolicy on the folder", opErr(pofp.AddAssociation(ctx, &computepb.AddAssociationFirewallPolicyRequest{FirewallPolicy: id,
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{AttachmentTarget: proto.String(folder)}})),
		"Required 'compute.organizations.setFirewallPolicy' permission for '"+folder+"'")
	tp, err := pofp.TestIamPermissions(ctx, &computepb.TestIamPermissionsFirewallPolicyRequest{Resource: id,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.firewallPolicies.get", "compute.firewallPolicies.update", "compute.firewallPolicies.use"}}})
	if err != nil || len(tp.GetPermissions()) != 2 || tp.GetPermissions()[0] != "compute.firewallPolicies.get" || tp.GetPermissions()[1] != "compute.firewallPolicies.use" {
		t.Errorf("testIamPermissions = %v, %v; want get and use", tp, err)
	}

	// A network policy's association.
	op, err = onets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
		Name: proto.String("netfp"), AutoCreateSubnetworks: proto.Bool(false)}})
	wait("networks.insert", op, err)
	network := pr + "/global/networks/netfp"
	op, err = ogfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: project, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String("gfp")}})
	wait("networkFirewallPolicies.insert", op, err)
	assoc := func() error {
		return opErr(pgfp.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: project, FirewallPolicy: "gfp",
			FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("a"), AttachmentTarget: proto.String(network)}}))
	}
	wantHTTPDenied(t, "a network association without a role", assoc(), "Required 'compute.firewallPolicies.use' permission for '"+pr+"/global/firewallPolicies/gfp'")
	p.grant("roles/compute.orgFirewallPolicyUser")
	t.Cleanup(func() { p.revoke("roles/compute.orgFirewallPolicyUser") })
	waitHTTPGranted(t, "the network policy's get as a policy user", func() error {
		_, err := pgfp.Get(ctx, &computepb.GetNetworkFirewallPolicyRequest{Project: project, FirewallPolicy: "gfp"})
		return err
	})
	wantHTTPDenied(t, "a network association without setFirewallPolicy", assoc(), "Required 'compute.networks.setFirewallPolicy' permission for '"+network+"'")
	p.grant("roles/compute.networkAdmin")
	t.Cleanup(func() { p.revoke("roles/compute.networkAdmin") })
	waitHTTPGranted(t, "a network association as a Network Admin and policy user", assoc)
	t.Cleanup(func() {
		if op, err := ogfp.RemoveAssociation(context.Background(), &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: project, FirewallPolicy: "gfp", Name: proto.String("a")}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
}
