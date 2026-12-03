package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"

	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// TestConsoleFirewallPolicies is the Firewall policies page's network and
// hierarchical tables (#2359): create, a policy's rules and associations,
// the network's and instance's Effective firewalls, the network's
// enforcement order, and delete, over this instance's resource hierarchy
// and secure tags (the registry wiring: ancestry, parents and tags).
func TestConsoleFirewallPolicies(t *testing.T) {
	ctx := context.Background()
	screen := computeConsoleFixture(t)
	reg := resourcemanager.New(store.NewMemory())
	folder, err := reg.CreateFolder(resourcemanager.OrganizationName, "eng")
	if err != nil {
		t.Fatal(err)
	}
	const project = "fwp-console"
	if _, err := reg.Create(resourcemanager.Project{ProjectID: project, Parent: folder.Name}); err != nil {
		t.Fatal(err)
	}
	screen.svc.registry = func() *resourcemanager.Registry { return reg }
	key, err := reg.CreateTagKey(&rmpb.TagKey{Parent: "projects/" + project, ShortName: "role", Purpose: rmpb.Purpose_GCE_FIREWALL,
		PurposeData: map[string]string{"network": project + "/default"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	web, err := reg.CreateTagValue(&rmpb.TagValue{Parent: key.GetName(), ShortName: "web"}, false)
	if err != nil {
		t.Fatal(err)
	}

	nfp := computeNetworkFirewallPoliciesProvider{screen}
	if _, err := nfp.Create(ctx, project, map[string]string{"name": "pol", "description": "d", "scope": "Global"}); err != nil {
		t.Fatal(err)
	}
	if _, err := nfp.Create(ctx, project, map[string]string{"name": "rpol", "scope": "Regional", "region": "us-east1"}); err != nil {
		t.Fatal(err)
	}
	l, err := nfp.List(ctx, project)
	if r := vpcRow(l, "rpol"); err != nil || r == nil || r.Fields["Deployment scope"] != "Regional" || r.Fields["Region"] != "us-east1" || r.Fields["Rules"] != "4" {
		t.Fatalf("rpol row = %+v, %v", r, err)
	}
	if got := vpcActionIDs(nfp.DetailActions(ctx, project, []string{"global", "pol"})); got != "edit,addRule,editRule,removeRule,cloneRules,addAssociation,removeAssociation,delete" {
		t.Fatalf("policy actions = %s", got)
	}
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "addRule", map[string]string{"priority": "100", "direction": "Ingress",
		"action": "Deny", "src": "10.0.0.0/8", "l4": "tcp:80,tcp:8080-8081,udp"}); err != nil {
		t.Fatal(err)
	}
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "addRule", map[string]string{"priority": "100", "direction": "Ingress",
		"action": "Allow", "src": "10.0.0.0/8"}); err == nil || !strings.Contains(err.Error(), "same priorities") {
		t.Fatalf("duplicate priority: %v", err)
	}
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "addAssociation", map[string]string{"network": "default"}); err != nil {
		t.Fatal(err)
	}
	// Edit, Edit rule, Clone rules and a regional policy's Edit association.
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "edit", map[string]string{"description": "edited"}); err != nil {
		t.Fatal(err)
	}
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "editRule", map[string]string{"priority": "100", "direction": "Ingress",
		"action": "Deny", "src": "10.0.0.0/8", "l4": "tcp:80,tcp:8080-8081,udp"}); err != nil {
		t.Fatal(err)
	}
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "editRule", map[string]string{"priority": "101", "action": "Deny", "src": "10.0.0.0/8"}); err == nil {
		t.Fatal("Edit rule changed a rule that is not there")
	}
	if got := vpcActionIDs(nfp.DetailActions(ctx, project, []string{"us-east1", "rpol"})); got != "edit,addRule,editRule,removeRule,cloneRules,addAssociation,editAssociation,removeAssociation,delete" {
		t.Fatalf("regional policy actions = %s", got)
	}
	if err := nfp.ActAt(ctx, project, []string{"us-east1", "rpol"}, "addAssociation", map[string]string{"network": "default", "priority": "9"}); err != nil {
		t.Fatal(err)
	}
	if err := nfp.ActAt(ctx, project, []string{"us-east1", "rpol"}, "editAssociation", map[string]string{"name": "network-default", "priority": "7"}); err != nil {
		t.Fatal(err)
	}
	if a, _ := screen.call("GET", project, "regions/us-east1/firewallPolicies/rpol/getAssociation", url.Values{"name": {"network-default"}}, nil); vpcStr(a, "priority") != "7" {
		t.Fatalf("edited association = %v", a)
	}
	if sec := screen.networkEffectiveFirewalls(project, "default"); !strings.Contains(fmt.Sprint(sec.Listing.Items), "NETWORK_REGIONAL") ||
		!strings.Contains(fmt.Sprint(sec.Listing.Items), "Region:us-east1") {
		t.Fatalf("the network's effective firewalls lack the regional policy: %+v", sec.Listing.Items)
	}
	// The policy's Permissions tab.
	pol, err := nfp.GetPolicy(ctx, project, []string{"us-east1", "rpol"})
	if err != nil {
		t.Fatal(err)
	}
	pol.Bindings = append(pol.Bindings, console.Binding{Role: "roles/compute.securityAdmin", Members: []string{"user:a@example.com"}})
	if err := nfp.SetPolicy(ctx, project, []string{"us-east1", "rpol"}, pol); err != nil {
		t.Fatal(err)
	}
	if got, _ := nfp.GetPolicy(ctx, project, []string{"us-east1", "rpol"}); len(got.Bindings) != 1 || got.Bindings[0].Members[0] != "user:a@example.com" {
		t.Fatalf("the policy's allow policy = %+v", got)
	}
	if _, err := nfp.TestPermissions(ctx, project, []string{"global", "pol"}, []string{"compute.firewallPolicies.get"}); err != nil {
		t.Fatal(err)
	}
	if err := nfp.ActAt(ctx, project, []string{"us-east1", "rpol"}, "removeAssociation", map[string]string{"name": "network-default"}); err != nil {
		t.Fatal(err)
	}
	if _, err := nfp.Create(ctx, project, map[string]string{"name": "pol2", "scope": "Global"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nfp.Delete(ctx, project, "pol2") })
	for _, a := range nfp.DetailActions(ctx, project, []string{"global", "pol2"}) {
		if a.ID == "cloneRules" && (a.Unavailable != "" || len(a.Fields) != 1 || strings.Join(a.Fields[0].Options, ",") != "pol") {
			t.Fatalf("Clone rules = %+v", a)
		}
	}
	if err := nfp.ActAt(ctx, project, []string{"global", "pol2"}, "cloneRules", map[string]string{"source": "pol"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := screen.call("GET", project, "global/firewallPolicies/pol2/getRule", url.Values{"priority": {"100"}}, nil); vpcStr(c, "action") != "deny" {
		t.Fatalf("cloned rule = %v", c)
	}
	// A secure tag of the network, through the API (the form offers none).
	if _, err := screen.call("POST", project, "global/firewallPolicies/pol/addRule", nil, map[string]any{"priority": 200.0, "direction": "INGRESS",
		"action": "allow", "match": map[string]any{"srcIpRanges": []any{"10.0.0.0/8"}, "layer4Configs": []any{map[string]any{"ipProtocol": "tcp"}}},
		"targetSecureTags": []any{map[string]any{"name": web.GetName()}}}); err != nil {
		t.Fatal(err)
	}
	d, err := nfp.Detail(ctx, project, []string{"global", "pol"})
	if err != nil || len(d.Sections) != 2 || len(d.Sections[0].Listing.Items) != 6 || len(d.Sections[1].Listing.Items) != 1 {
		t.Fatalf("policy page = %+v, %v", d, err)
	}
	rule := vpcRow(d.Sections[0].Listing, "100")
	if rule == nil || rule.Fields["Protocols and ports"] != "tcp:80,8080-8081, udp" || rule.Fields["Action"] != "deny" {
		t.Fatalf("rule row = %+v", rule)
	}
	if tagged := vpcRow(d.Sections[0].Listing, "200"); tagged == nil || !strings.Contains(tagged.Fields["Targets"], "(EFFECTIVE)") {
		t.Fatalf("tagged rule = %+v", tagged)
	}
	if a := vpcRow(d.Sections[1].Listing, "network-default"); a == nil || a.Fields["Target"] != "default" {
		t.Fatalf("association = %+v", d.Sections[1].Listing.Items)
	}

	hfp := computeHierarchicalFirewallPoliciesProvider{screen}
	var parents []string
	for _, f := range hfp.CreateFormFor(ctx, project) {
		if f.Name == "parent" {
			parents = f.Options
		}
	}
	if strings.Join(parents, ",") != resourcemanager.OrganizationName+","+folder.Name {
		t.Fatalf("parents = %v", parents)
	}
	id, err := hfp.Create(ctx, project, map[string]string{"shortName": "eng-pol", "parent": folder.Name})
	if err != nil {
		t.Fatal(err)
	}
	if err := hfp.ActAt(ctx, project, []string{id}, "addRule", map[string]string{"priority": "10", "direction": "Egress", "action": "Go to next",
		"dst": "0.0.0.0/0", "l4": "all"}); err != nil {
		t.Fatal(err)
	}
	if err := hfp.ActAt(ctx, project, []string{id}, "addAssociation", map[string]string{"target": folder.Name}); err != nil {
		t.Fatal(err)
	}
	hl, _ := hfp.List(ctx, project)
	if r := vpcRow(hl, "eng-pol"); r == nil || r.Fields["Parent"] != folder.Name || r.Fields["Associated with"] != folder.Name || r.Fields["Policy ID"] != id {
		t.Fatalf("hierarchical row = %+v", r)
	}
	if err := hfp.ActAt(ctx, project, []string{id}, "edit", map[string]string{"description": "eng"}); err != nil {
		t.Fatal(err)
	}
	if err := hfp.ActAt(ctx, project, []string{id}, "editRule", map[string]string{"priority": "10", "direction": "Egress", "action": "Deny",
		"dst": "0.0.0.0/0", "l4": "tcp:25"}); err != nil {
		t.Fatal(err)
	}
	id2, err := hfp.Create(ctx, project, map[string]string{"shortName": "org-pol", "parent": resourcemanager.OrganizationName})
	if err != nil {
		t.Fatal(err)
	}
	if err := hfp.ActAt(ctx, project, []string{id2}, "cloneRules", map[string]string{"source": id}); err != nil {
		t.Fatal(err)
	}
	if err := hfp.ActAt(ctx, project, []string{id2}, "move", map[string]string{"parent": folder.Name}); err != nil {
		t.Fatal(err)
	}
	o2, _ := screen.api().CallOrg("GET", "firewallPolicies/"+id2, url.Values{}, nil)
	if vpcStr(o2, "parent") != folder.Name || len(fpList(o2["rules"])) != 5 {
		t.Fatalf("cloned and moved policy = %v", o2)
	}
	// A hierarchical policy's Permissions tab (#2359).
	if hfp.PolicyOn(ctx, []string{id2}) == nil {
		t.Fatal("no Permissions tab on a hierarchical policy")
	}
	hp, err := hfp.GetPolicy(ctx, project, []string{id2})
	if err != nil {
		t.Fatal(err)
	}
	hp.Bindings = append(hp.Bindings, console.Binding{Role: "roles/compute.orgFirewallPolicyUser", Members: []string{"user:fw@example.com"}})
	if err := hfp.SetPolicy(ctx, project, []string{id2}, hp); err != nil {
		t.Fatal(err)
	}
	if hp, err = hfp.GetPolicy(ctx, project, []string{id2}); err != nil || len(hp.Bindings) != 1 || hp.Bindings[0].Members[0] != "user:fw@example.com" {
		t.Fatalf("hierarchical policy's IAM = %+v, %v", hp, err)
	}
	if got, err := hfp.TestPermissions(ctx, project, []string{id2}, []string{"compute.firewallPolicies.get"}); err != nil || len(got) != 1 {
		t.Fatalf("testIamPermissions = %v, %v", got, err)
	}
	if err := hfp.Delete(ctx, project, id2); err != nil {
		t.Fatal(err)
	}
	// A network context and an internal managed load balancer target
	// (#2359), stated and shown.
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "addRule", map[string]string{"priority": "300", "direction": "Ingress",
		"action": "Allow", "src": "10.0.0.0/8", "srcNetworkContext": "VPC networks", "srcNetworks": "projects/" + project + "/global/networks/default", "l4": "tcp:22"}); err != nil {
		t.Fatal(err)
	}
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "addRule", map[string]string{"priority": "301", "direction": "Ingress",
		"action": "Deny", "src": "10.1.0.0/16", "l4": "tcp", "targetType": "Internal managed load balancers"}); err != nil {
		t.Fatal(err)
	}
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "addRule", map[string]string{"priority": "302", "direction": "Egress",
		"action": "Deny", "destNetworkContext": "Internet", "l4": "tcp:25"}); err != nil {
		t.Fatal(err)
	}
	d, err = nfp.Detail(ctx, project, []string{"global", "pol"})
	if err != nil {
		t.Fatal(err)
	}
	if r := vpcRow(d.Sections[0].Listing, "300"); r == nil || !strings.Contains(r.Fields["Source"], "Network context: VPC networks (default)") {
		t.Fatalf("context rule row = %+v", r)
	}
	if r := vpcRow(d.Sections[0].Listing, "301"); r == nil || r.Fields["Targets"] != "Internal managed load balancers" {
		t.Fatalf("LB rule row = %+v", r)
	}
	if r := vpcRow(d.Sections[0].Listing, "302"); r == nil || r.Fields["Destination"] != "Network context: Internet" {
		t.Fatalf("egress context row = %+v", r)
	}

	// The network page: the effective firewalls (the folder's policy
	// through the project's ancestry, then the network policy) and the
	// enforcement order.
	nets := computeNetworksProvider{screen}
	nd, err := nets.Detail(ctx, project, []string{"default"})
	if err != nil {
		t.Fatal(err)
	}
	eff := nd.Sections[len(nd.Sections)-1]
	var types []string
	for _, it := range eff.Listing.Items {
		types = append(types, it.Fields["Type"])
	}
	if eff.ID != "effectiveFirewalls" || !strings.HasPrefix(strings.Join(types, ","), "HIERARCHY,HIERARCHY,HIERARCHY,HIERARCHY,HIERARCHY,NETWORK") ||
		!strings.Contains(strings.Join(types, ","), "VPC firewall rule") {
		t.Fatalf("effective firewalls = %v", types)
	}
	if err := nets.Edit(ctx, project, []string{"default"}, map[string]string{"routingMode": "Regional", "enforcementOrder": "Before classic firewall rules"}); err != nil {
		t.Fatal(err)
	}
	n, _ := screen.call("GET", project, "global/networks/default", nil, nil)
	if vpcStr(n, "networkFirewallPolicyEnforcementOrder") != "BEFORE_CLASSIC_FIREWALL" {
		t.Fatalf("enforcement order = %v", n["networkFirewallPolicyEnforcementOrder"])
	}

	// Delete: refused while associated, as Google's.
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "delete", nil); err == nil {
		t.Fatal("an associated policy was deleted")
	}
	if err := nfp.ActAt(ctx, project, []string{"global", "pol"}, "removeAssociation", map[string]string{"name": "network-default"}); err != nil {
		t.Fatal(err)
	}
	if err := nfp.Delete(ctx, project, "pol"); err != nil {
		t.Fatal(err)
	}
	if err := hfp.ActAt(ctx, project, []string{id}, "removeAssociation", map[string]string{"name": "folder-" + strings.TrimPrefix(folder.Name, "folders/")}); err != nil {
		t.Fatal(err)
	}
	if err := hfp.Delete(ctx, project, "eng-pol"); err != nil {
		t.Fatal(err)
	}
	if _, err := screen.api().CallOrg("GET", "firewallPolicies/"+id, url.Values{}, nil); err == nil {
		t.Fatal("the hierarchical policy is still there")
	}
}
