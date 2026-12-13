package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
)

// Firewall policies' console pages (#2359): Cloud NGFW's Firewall policies
// page (firewall/docs/use-network-firewall-policies and
// manage-hierarchical-firewall-policies, read 2026-12-01) lists, beside
// the VPC firewall rules (vpc-firewalls), the project's network firewall
// policies, global and regional, and the hierarchical firewall policies
// of its organization and folders. A policy's page has its rules and its
// associations, with Create rule, Delete rule, Associate, Remove
// association and Delete. Google draws the three tables on one page; here
// they are the page's tabs (UNVERIFIED (re-read 2026-12-01) layout: docs/console-parity.md).

const fpNote = "Firewall policies are enforced on VMs' traffic with the VPC firewall rules, in Google's order: " +
	"hierarchical policies (organization, then folders), then the VPC firewall rules and the network firewall policies in the network's enforcement order. " +
	"FQDN objects are resolved through the network's Cloud DNS. " +
	"Geolocation and threat-intelligence objects, security profile groups and packet mirroring rules are not served."

// --- Network firewall policies -----------------------------------------------

type computeNetworkFirewallPoliciesProvider struct{ computeScreen }

func (computeNetworkFirewallPoliciesProvider) ID() string    { return "vpc-network-firewall-policies" }
func (computeNetworkFirewallPoliciesProvider) Title() string { return "Firewall policies" }

// fpScopePath is the API path of a network policy at [scope, name]: scope
// "global" or a region.
func fpScopePath(scope, name string) string {
	if scope == "global" || scope == "" {
		return "global/firewallPolicies/" + name
	}
	return "regions/" + scope + "/firewallPolicies/" + name
}

func (p computeNetworkFirewallPoliciesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Deployment scope", "Region", "Associated with", "Rules", "Description"},
		Noun: "network firewall policies", TableTitle: "Network firewall policies", Note: fpNote}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Network firewall policies are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	agg, err := p.call("GET", project, "aggregated/firewallPolicies", nil, nil)
	if err != nil {
		return listing, err
	}
	for _, o := range aggregatedItems(agg, "firewallPolicies") {
		scope, region := "global", "—"
		if r := vpcStr(o, "region"); r != "" {
			scope, region = vpcLast(r), vpcLast(r)
		}
		var assoc []string
		for _, a := range fpList(o["associations"]) {
			assoc = append(assoc, vpcLast(vpcStr(a, "attachmentTarget")))
		}
		target := []string{scope, vpcStr(o, "name")}
		listing.Items = append(listing.Items, console.Resource{Name: vpcStr(o, "name"), Target: target, Opens: target,
			Actions: []console.Action{fpDeleteAction(vpcStr(o, "name"))},
			Fields: map[string]string{"Deployment scope": map[bool]string{true: "Global", false: "Regional"}[scope == "global"], "Region": region,
				"Associated with": vpcDash(strings.Join(assoc, ", ")), "Rules": strconv.Itoa(len(fpList(o["rules"]))), "Description": vpcDash(vpcStr(o, "description"))}})
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func fpDeleteAction(name string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, Confirm: "The policy " + name + " and its rules are deleted. A policy with an association cannot be deleted."}
}

func fpList(v any) []map[string]any {
	l, _ := v.([]any)
	var out []map[string]any
	for _, e := range l {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func (computeNetworkFirewallPoliciesProvider) CreateOnPage() bool  { return true }
func (computeNetworkFirewallPoliciesProvider) CreateTitle() string { return "Create a firewall policy" }

func (computeNetworkFirewallPoliciesProvider) CreateForm() (string, []console.Field) {
	return "Create firewall policy", fpPolicyFields()
}

func fpPolicyFields() []console.Field {
	return []console.Field{
		{Name: "name", Label: "Policy name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "scope", Label: "Deployment scope", Type: "radio", Default: "Global", Options: []string{"Global", "Regional"}},
		{Name: "region", Label: "Region", Type: "select", Required: true, Default: "us-central1", Options: compute.Regions(),
			VisibleWhen: map[string]string{"scope": "Regional"}},
	}
}

func (p computeNetworkFirewallPoliciesProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	name := strings.TrimSpace(values["name"])
	b := map[string]any{"name": name}
	if d := strings.TrimSpace(values["description"]); d != "" {
		b["description"] = d
	}
	path := "global/firewallPolicies"
	if values["scope"] == "Regional" {
		path = "regions/" + vpcOr(values["region"], "us-central1") + "/firewallPolicies"
	}
	if _, err := p.call("POST", project, path, nil, b); err != nil {
		return "", err
	}
	return name, nil
}

// Delete deletes the policy name, global or else regional.
func (p computeNetworkFirewallPoliciesProvider) Delete(ctx context.Context, project, name string) error {
	agg, err := p.call("GET", project, "aggregated/firewallPolicies", nil, nil)
	if err != nil {
		return err
	}
	for _, o := range aggregatedItems(agg, "firewallPolicies") {
		if vpcStr(o, "name") == name {
			scope := "global"
			if r := vpcStr(o, "region"); r != "" {
				scope = vpcLast(r)
			}
			_, err := p.call("DELETE", project, fpScopePath(scope, name), nil, nil)
			return err
		}
	}
	return fmt.Errorf("no firewall policy %s", name)
}

func (p computeNetworkFirewallPoliciesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.api() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	if len(path) != 2 {
		return console.DeeperThan(2, path), nil
	}
	o, err := p.call("GET", project, fpScopePath(path[0], path[1]), nil, nil)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	scope := "Global"
	if path[0] != "global" {
		scope = "Regional (" + path[0] + ")"
	}
	summary := []console.Property{{Label: "Name", Value: vpcStr(o, "name")}, {Label: "Deployment scope", Value: scope},
		{Label: "Description", Value: vpcDash(vpcStr(o, "description"))}, {Label: "Rule tuple count", Value: vpcStr(o, "ruleTupleCount")}}
	return console.Detail{Summary: summary, Sections: fpSections(o, true)}, nil
}

// fpSections are a policy's Firewall rules and Associations tabs.
func fpSections(o map[string]any, network bool) []console.Section {
	rules := console.Listing{NameColumn: "Priority", Columns: []string{"Direction", "Action", "Source", "Destination", "Protocols and ports", "Targets", "Logs", "Enforcement", "Description"},
		Noun: "rules", Note: fpNote}
	for _, r := range fpList(o["rules"]) {
		m, _ := r["match"].(map[string]any)
		var l4 []string
		for _, c := range fpList(m["layer4Configs"]) {
			pr := vpcStr(c, "ipProtocol")
			if ports := vpcStrs(c, "ports"); len(ports) > 0 {
				pr += ":" + strings.Join(ports, ",")
			}
			l4 = append(l4, pr)
		}
		src := append(vpcStrs(m, "srcIpRanges"), vpcStrs(m, "srcAddressGroups")...)
		src = append(src, vpcStrs(m, "srcFqdns")...)
		for _, t := range fpList(m["srcSecureTags"]) {
			src = append(src, vpcStr(t, "name"))
		}
		dst := append(vpcStrs(m, "destIpRanges"), vpcStrs(m, "destAddressGroups")...)
		dst = append(dst, vpcStrs(m, "destFqdns")...)
		if c := fpContextLabel(m, "src"); c != "" {
			c = "Network context: " + c
			if nets := vpcStrs(m, "srcNetworks"); len(nets) > 0 {
				var ns []string
				for _, n := range nets {
					ns = append(ns, vpcLast(n))
				}
				c += " (" + strings.Join(ns, ", ") + ")"
			}
			src = append(src, c)
		}
		if c := fpContextLabel(m, "dest"); c != "" {
			dst = append(dst, "Network context: "+c)
		}
		targets := "Apply to all"
		switch {
		case vpcStr(r, "targetType") == "INTERNAL_MANAGED_LB":
			targets = "Internal managed load balancers"
			if frs := vpcStrs(r, "targetForwardingRules"); len(frs) > 0 {
				var ns []string
				for _, f := range frs {
					ns = append(ns, vpcLast(f))
				}
				targets += ": " + strings.Join(ns, ", ")
			}
		case len(vpcStrs(r, "targetServiceAccounts")) > 0:
			targets = "Service accounts: " + strings.Join(vpcStrs(r, "targetServiceAccounts"), ", ")
		case len(fpList(r["targetSecureTags"])) > 0:
			var tags []string
			for _, t := range fpList(r["targetSecureTags"]) {
				tags = append(tags, vpcStr(t, "name")+" ("+vpcStr(t, "state")+")")
			}
			targets = "Secure tags: " + strings.Join(tags, ", ")
		case len(vpcStrs(r, "targetResources")) > 0:
			var ns []string
			for _, n := range vpcStrs(r, "targetResources") {
				ns = append(ns, vpcLast(n))
			}
			targets = "Networks: " + strings.Join(ns, ", ")
		}
		rules.Items = append(rules.Items, console.Resource{Name: vpcStr(r, "priority"), Fields: map[string]string{
			"Direction": vpcTitle(vpcStr(r, "direction")), "Action": vpcStr(r, "action"), "Source": vpcDash(strings.Join(src, ", ")),
			"Destination":         vpcDash(strings.Join(dst, ", ")),
			"Protocols and ports": strings.Join(l4, ", "), "Targets": targets, "Logs": map[bool]string{true: "On", false: "Off"}[r["enableLogging"] == true],
			"Enforcement": map[bool]string{true: "Disabled", false: "Enabled"}[r["disabled"] == true], "Description": vpcDash(vpcStr(r, "description"))}})
	}
	rules.Total = len(rules.Items)
	assoc := console.Listing{Columns: []string{"Target", "Priority"}, Noun: "associations"}
	for _, a := range fpList(o["associations"]) {
		t := vpcStr(a, "attachmentTarget")
		if network {
			t = vpcLast(t)
		}
		assoc.Items = append(assoc.Items, console.Resource{Name: vpcStr(a, "name"), Fields: map[string]string{"Target": t, "Priority": vpcDash(vpcStr(a, "priority"))}})
	}
	assoc.Total = len(assoc.Items)
	return []console.Section{{ID: "rules", Label: "Firewall rules", Listing: rules}, {ID: "associations", Label: "Associations", Listing: assoc}}
}

// fpContextLabel is a rule's network context of side (src or dest) as the
// console names it, "" for none.
func fpContextLabel(m map[string]any, side string) string {
	for _, k := range []string{side + "NetworkContext", side + "NetworkType", side + "NetworkScope"} {
		switch vpcStr(m, k) {
		case "INTERNET":
			return "Internet"
		case "NON_INTERNET":
			return "Non-internet"
		case "VPC_NETWORKS":
			return "VPC networks"
		case "INTRA_VPC":
			return "Intra-VPC"
		}
	}
	return ""
}

// fpRuleFields are Create firewall rule's fields (Google's form, trimmed
// to what is served).
func fpRuleFields(hierarchical bool, networks []string) []console.Field {
	f := []console.Field{
		{Name: "priority", Label: "Priority", Type: "text", Required: true, Default: "1000", Pattern: `^[0-9]{1,10}$`,
			Help: "0 to 2147483547, unique in the policy; a lower number is evaluated first."},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "direction", Label: "Direction of traffic", Type: "radio", Default: "Ingress", Options: []string{"Ingress", "Egress"}},
		{Name: "action", Label: "Action on match", Type: "radio", Default: "Allow", Options: []string{"Allow", "Deny", "Go to next", "Apply security profile group"},
			DisabledOptions: []string{"Apply security profile group"}, Help: "Security profile groups (Cloud NGFW Enterprise) are not served."},
		{Name: "logs", Label: "Logs", Type: "radio", Default: "Off", Options: []string{"On", "Off"}},
		{Name: "src", Label: "Source IP ranges", Type: "text", VisibleWhen: map[string]string{"direction": "Ingress"},
			Help: "Comma-separated, all IPv4 or all IPv6; for example 10.0.0.0/8."},
		{Name: "dst", Label: "Destination IP ranges", Type: "text", VisibleWhen: map[string]string{"direction": "Egress"},
			Help: "Comma-separated, all IPv4 or all IPv6."},
		{Name: "srcFqdns", Label: "Source FQDNs", Type: "text", VisibleWhen: map[string]string{"direction": "Ingress"},
			Help: "Optional, comma-separated domain names (at most 100), resolved through the network's Cloud DNS; for example db.example.internal."},
		{Name: "destFqdns", Label: "Destination FQDNs", Type: "text", VisibleWhen: map[string]string{"direction": "Egress"},
			Help: "Optional, comma-separated domain names (at most 100), resolved through the network's Cloud DNS."},
		{Name: "l4", Label: "Protocols and ports", Type: "text", Default: "all",
			Help: "all, or comma-separated protocol[:port[-port]] entries, for example tcp:80,tcp:443,udp:53."},
		{Name: "srcNetworkContext", Label: "Source network context", Type: "select", Default: "None",
			Options: []string{"None", "Internet", "Non-internet", "VPC networks", "Intra-VPC"}, VisibleWhen: map[string]string{"direction": "Ingress"},
			Help: "Where the traffic comes from; VPC networks and Intra-VPC also need another source."},
		{Name: "srcNetworks", Label: "Source VPC networks", Type: "text", VisibleWhen: map[string]string{"srcNetworkContext": "VPC networks"},
			Help: "Comma-separated projects/P/global/networks/N: the network itself or networks peered with it."},
		{Name: "destNetworkContext", Label: "Destination network context", Type: "select", Default: "None",
			Options: []string{"None", "Internet", "Non-internet"}, VisibleWhen: map[string]string{"direction": "Egress"}},
		{Name: "targetServiceAccounts", Label: "Target service accounts", Type: "text", Help: "Optional, comma-separated: blank applies the rule to all instances."},
	}
	if !hierarchical {
		f = append(f,
			console.Field{Name: "targetType", Label: "Target type", Type: "radio", Default: "Instances",
				Options: []string{"Instances", "Internal managed load balancers"},
				Help:    "Internal managed load balancers: the proxies of internal Application and internal proxy Network Load Balancers (ingress, TCP, no ports)."},
			console.Field{Name: "targetForwardingRules", Label: "Target forwarding rules", Type: "text",
				VisibleWhen: map[string]string{"targetType": "Internal managed load balancers"},
				Help:        "Optional, comma-separated projects/P/regions/R/forwardingRules/N: blank applies the rule to every internal managed load balancer of the network."})
	}
	if hierarchical && len(networks) > 0 {
		f = append(f, console.Field{Name: "targetResources", Label: "Target networks", Type: "text",
			Help: "Optional, comma-separated projects/P/global/networks/N: blank applies the rule to every network under the policy's node."})
	}
	return f
}

// fpRuleBody is the rule a Create firewall rule form states.
func fpRuleBody(v map[string]string) (map[string]any, error) {
	prio, err := strconv.Atoi(strings.TrimSpace(v["priority"]))
	if err != nil {
		return nil, fmt.Errorf("priority: %q is not a number", v["priority"])
	}
	action := map[string]string{"Allow": "allow", "Deny": "deny", "Go to next": "goto_next"}[vpcOr(v["action"], "Allow")]
	if action == "" {
		return nil, fmt.Errorf("action %q is not served", v["action"])
	}
	m := map[string]any{}
	var l4 []any
	byProto := map[string][]any{}
	var order []string
	for _, e := range strings.Split(vpcOr(strings.TrimSpace(v["l4"]), "all"), ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		proto, port, hasPort := strings.Cut(e, ":")
		if _, seen := byProto[proto]; !seen {
			order = append(order, proto)
			byProto[proto] = nil
		}
		if hasPort {
			byProto[proto] = append(byProto[proto], port)
		}
	}
	for _, pr := range order {
		c := map[string]any{"ipProtocol": pr}
		if len(byProto[pr]) > 0 {
			c["ports"] = byProto[pr]
		}
		l4 = append(l4, c)
	}
	m["layer4Configs"] = l4
	dir := "INGRESS"
	if v["direction"] == "Egress" {
		dir = "EGRESS"
		if r := vpcList(v["dst"]); len(r) > 0 {
			m["destIpRanges"] = r
		}
		if f := vpcList(v["destFqdns"]); len(f) > 0 {
			m["destFqdns"] = f
		}
	} else {
		if r := vpcList(v["src"]); len(r) > 0 {
			m["srcIpRanges"] = r
		}
		if f := vpcList(v["srcFqdns"]); len(f) > 0 {
			m["srcFqdns"] = f
		}
	}
	b := map[string]any{"priority": float64(prio), "direction": dir, "action": action, "match": m, "enableLogging": v["logs"] == "On"}
	if d := strings.TrimSpace(v["description"]); d != "" {
		b["description"] = d
	}
	if sa := vpcList(v["targetServiceAccounts"]); len(sa) > 0 {
		b["targetServiceAccounts"] = sa
	}
	if tr := vpcList(v["targetResources"]); len(tr) > 0 {
		b["targetResources"] = tr
	}
	contexts := map[string]string{"Internet": "INTERNET", "Non-internet": "NON_INTERNET", "VPC networks": "VPC_NETWORKS", "Intra-VPC": "INTRA_VPC"}
	if c := contexts[v["srcNetworkContext"]]; c != "" && dir == "INGRESS" {
		m["srcNetworkContext"] = c
		if c == "VPC_NETWORKS" {
			m["srcNetworks"] = vpcList(v["srcNetworks"])
		}
	}
	if c := contexts[v["destNetworkContext"]]; c != "" && dir == "EGRESS" {
		m["destNetworkContext"] = c
	}
	if v["targetType"] == "Internal managed load balancers" {
		b["targetType"] = "INTERNAL_MANAGED_LB"
		if fr := vpcList(v["targetForwardingRules"]); len(fr) > 0 {
			b["targetForwardingRules"] = fr
		}
	}
	return b, nil
}

func (p computeNetworkFirewallPoliciesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 2 || p.api() == nil {
		return nil
	}
	assocFields := []console.Field{
		{Name: "network", Label: "Network", Type: "select", Required: true, Default: "default", Options: p.networkNames(ctx, project)},
		{Name: "name", Label: "Association name", Type: "text", Help: "Blank is network-NETWORK, as gcloud names it."},
	}
	if path[0] != "global" {
		assocFields = append(assocFields, console.Field{Name: "priority", Label: "Priority", Type: "text", Default: "1000", Pattern: `^[0-9]{1,10}$`,
			Help: "A network's regional policies are evaluated by their association's priority, the lowest first."})
	} else {
		assocFields = append(assocFields, console.Field{Name: "replace", Label: "Replace the network's current association", Type: "checkbox"})
	}
	acts := []console.Action{
		fpEditAction(),
		{ID: "addRule", Label: "Create firewall rule", Fields: fpRuleFields(false, nil)},
		fpEditRuleAction(fpRuleFields(false, nil)),
		{ID: "removeRule", Label: "Delete rule", Fields: []console.Field{{Name: "priority", Label: "Priority", Type: "text", Required: true}}},
		fpCloneAction(p.siblings(project, path)),
		{ID: "addAssociation", Label: "Associate", Title: "Associate policy with VPC networks", Fields: assocFields},
	}
	if path[0] != "global" {
		acts = append(acts, console.Action{ID: "editAssociation", Label: "Edit association", Title: "Change an association's priority", Fields: []console.Field{
			{Name: "name", Label: "Association name", Type: "text", Required: true},
			{Name: "priority", Label: "Priority", Type: "text", Required: true, Default: "1000", Pattern: `^[0-9]{1,10}$`,
				Help: "1 to 2147483647: a network's regional policies are evaluated by it, the lowest first."}}})
	}
	return append(acts,
		console.Action{ID: "removeAssociation", Label: "Remove association", Fields: []console.Field{{Name: "name", Label: "Association name", Type: "text", Required: true}}},
		fpDeleteAction(path[1]))
}

// siblings are the names of the other policies of the scope at path
// (regionNetworkFirewallPolicies.list or networkFirewallPolicies.list):
// the sources Clone rules offers.
func (p computeNetworkFirewallPoliciesProvider) siblings(project string, path []string) []string {
	l, err := p.call("GET", project, strings.TrimSuffix(fpScopePath(path[0], path[1]), "/"+path[1]), nil, nil)
	if err != nil {
		return nil
	}
	var out []string
	for _, o := range fpList(l["items"]) {
		if n := vpcStr(o, "name"); n != path[1] {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func fpEditAction() console.Action {
	return console.Action{ID: "edit", Label: "Edit", Title: "Edit firewall policy", Fields: []console.Field{
		{Name: "description", Label: "Description", Type: "text"}}}
}

func fpEditRuleAction(fields []console.Field) console.Action {
	return console.Action{ID: "editRule", Label: "Edit rule", Title: "Edit a firewall rule",
		Fields: append([]console.Field{}, fields...)}
}

func fpCloneAction(sources []string) console.Action {
	a := console.Action{ID: "cloneRules", Label: "Clone rules", Title: "Replace this policy's rules with another policy's",
		Confirm: "This policy's rules are replaced by the source policy's."}
	if len(sources) == 0 {
		a.Unavailable = "There is no other policy in this scope to clone rules from."
		a.Fields = []console.Field{{Name: "source", Label: "Source policy", Type: "text", Required: true}}
		return a
	}
	a.Fields = []console.Field{{Name: "source", Label: "Source policy", Type: "select", Required: true, Default: sources[0], Options: sources}}
	return a
}

// fpPriority is the rule priority a form names.
func fpPriority(values map[string]string) url.Values {
	return url.Values{"priority": {strings.TrimSpace(values["priority"])}}
}

func (p computeNetworkFirewallPoliciesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 2 {
		return errors.New("no firewall policy")
	}
	base := fpScopePath(path[0], path[1])
	var err error
	switch action {
	case "delete":
		_, err = p.call("DELETE", project, base, nil, nil)
	case "addRule":
		var b map[string]any
		if b, err = fpRuleBody(values); err == nil {
			_, err = p.call("POST", project, base+"/addRule", nil, b)
		}
	case "removeRule":
		_, err = p.call("POST", project, base+"/removeRule", fpPriority(values), nil)
	case "edit":
		var o map[string]any
		if o, err = p.call("GET", project, base, nil, nil); err == nil {
			_, err = p.call("PATCH", project, base, nil, map[string]any{"fingerprint": o["fingerprint"], "description": strings.TrimSpace(values["description"])})
		}
	case "editRule":
		var b map[string]any
		if _, err = p.call("GET", project, base+"/getRule", fpPriority(values), nil); err == nil {
			if b, err = fpRuleBody(values); err == nil {
				_, err = p.call("POST", project, base+"/patchRule", fpPriority(values), b)
			}
		}
	case "cloneRules":
		src := strings.TrimSpace(values["source"])
		if !strings.Contains(src, "/") {
			src = "projects/" + project + "/" + fpScopePath(path[0], src)
		}
		_, err = p.call("POST", project, base+"/cloneRules", url.Values{"sourceFirewallPolicy": {src}}, nil)
	case "editAssociation":
		pr, perr := strconv.Atoi(strings.TrimSpace(values["priority"]))
		if perr != nil {
			return fmt.Errorf("priority: %q is not a number", values["priority"])
		}
		_, err = p.call("POST", project, base+"/patchAssociation", nil, map[string]any{"name": strings.TrimSpace(values["name"]), "priority": float64(pr)})
	case "addAssociation":
		b := map[string]any{"attachmentTarget": "projects/" + project + "/global/networks/" + vpcOr(values["network"], "default")}
		if n := strings.TrimSpace(values["name"]); n != "" {
			b["name"] = n
		}
		q := url.Values{}
		if values["replace"] == "true" || values["replace"] == "on" {
			q.Set("replaceExistingAssociation", "true")
		}
		if pr := strings.TrimSpace(values["priority"]); pr != "" && path[0] != "global" {
			n, perr := strconv.Atoi(pr)
			if perr != nil {
				return fmt.Errorf("priority: %q is not a number", pr)
			}
			b["priority"] = float64(n)
		}
		_, err = p.call("POST", project, base+"/addAssociation", q, b)
	case "removeAssociation":
		q := url.Values{"name": {strings.TrimSpace(values["name"])}}
		if _, err = p.call("GET", project, base+"/getAssociation", q, nil); err == nil {
			_, err = p.call("POST", project, base+"/removeAssociation", q, nil)
		}
	default:
		return fmt.Errorf("unknown action %q", action)
	}
	return err
}

// --- Hierarchical firewall policies ------------------------------------------

type computeHierarchicalFirewallPoliciesProvider struct{ computeScreen }

func (computeHierarchicalFirewallPoliciesProvider) ID() string {
	return "vpc-hierarchical-firewall-policies"
}
func (computeHierarchicalFirewallPoliciesProvider) Title() string {
	return "Firewall policies"
}

// orgCall is one organization-level Compute call.
func (c computeScreen) orgCall(method, path string, q url.Values, body map[string]any) (map[string]any, error) {
	api := c.api()
	if api == nil {
		return nil, errors.New(computeNotStarted)
	}
	return api.CallOrg(method, path, q, body)
}

// fpNodes are the organization and its folders, the nodes a hierarchical
// policy is made under.
func (c computeScreen) fpNodes() []string {
	out := []string{resourcemanager.OrganizationName}
	if c.svc == nil {
		return out
	}
	reg := c.svc.reg()
	if reg == nil {
		return out
	}
	fs, err := reg.Folders()
	if err != nil {
		return out
	}
	var names []string
	for _, f := range fs {
		if f.State == resourcemanager.StateActive {
			names = append(names, f.Name)
		}
	}
	sort.Strings(names)
	return append(out, names...)
}

func (p computeHierarchicalFirewallPoliciesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Policy ID", "Parent", "Associated with", "Rules", "Description"},
		Noun: "hierarchical firewall policies", TableTitle: "Hierarchical firewall policies", Note: fpNote}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	// Associated with: each node's associations (listAssociations), as
	// Google's console reads them for the resource selector's node.
	assocOf := map[string][]string{}
	for _, node := range p.fpNodes() {
		la, err := p.orgCall("GET", "firewallPolicies/listAssociations", url.Values{"targetResource": {node}}, nil)
		if err != nil {
			return listing, err
		}
		for _, a := range fpList(la["associations"]) {
			id := vpcLast(vpcStr(a, "firewallPolicyId"))
			assocOf[id] = append(assocOf[id], vpcStr(a, "attachmentTarget"))
		}
	}
	for _, node := range p.fpNodes() {
		l, err := p.orgCall("GET", "firewallPolicies", url.Values{"parentId": {node}}, nil)
		if err != nil {
			return listing, err
		}
		for _, o := range fpList(l["items"]) {
			assoc := assocOf[vpcStr(o, "name")]
			target := []string{vpcStr(o, "name")}
			listing.Items = append(listing.Items, console.Resource{Name: vpcStr(o, "shortName"), Target: target, Opens: target,
				Actions: []console.Action{fpDeleteAction(vpcStr(o, "shortName"))},
				Fields: map[string]string{"Policy ID": vpcStr(o, "name"), "Parent": vpcStr(o, "parent"), "Associated with": vpcDash(strings.Join(assoc, ", ")),
					"Rules": strconv.Itoa(len(fpList(o["rules"]))), "Description": vpcDash(vpcStr(o, "description"))}})
		}
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (computeHierarchicalFirewallPoliciesProvider) CreateOnPage() bool { return true }
func (computeHierarchicalFirewallPoliciesProvider) CreateTitle() string {
	return "Create a hierarchical firewall policy"
}

func (p computeHierarchicalFirewallPoliciesProvider) CreateForm() (string, []console.Field) {
	return "Create hierarchical firewall policy", p.createFields()
}

func (p computeHierarchicalFirewallPoliciesProvider) createFields() []console.Field {
	return []console.Field{
		{Name: "shortName", Label: "Policy name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "parent", Label: "Organization or folder", Type: "select", Required: true, Default: resourcemanager.OrganizationName, Options: p.fpNodes()},
	}
}

func (p computeHierarchicalFirewallPoliciesProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	return p.createFields()
}

func (p computeHierarchicalFirewallPoliciesProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	b := map[string]any{"shortName": strings.TrimSpace(values["shortName"])}
	if d := strings.TrimSpace(values["description"]); d != "" {
		b["description"] = d
	}
	op, err := p.orgCall("POST", "firewallPolicies", url.Values{"parentId": {vpcOr(values["parent"], resourcemanager.OrganizationName)}}, b)
	if err != nil {
		return "", err
	}
	return vpcStr(op, "targetId"), nil
}

func (p computeHierarchicalFirewallPoliciesProvider) Delete(ctx context.Context, project, name string) error {
	id, err := p.idOf(name)
	if err != nil {
		return err
	}
	_, err = p.orgCall("DELETE", "firewallPolicies/"+id, nil, nil)
	return err
}

// idOf is the ID of the policy named by ID or short name.
func (p computeHierarchicalFirewallPoliciesProvider) idOf(name string) (string, error) {
	if _, err := p.orgCall("GET", "firewallPolicies/"+name, nil, nil); err == nil {
		return name, nil
	}
	for _, node := range p.fpNodes() {
		l, err := p.orgCall("GET", "firewallPolicies", url.Values{"parentId": {node}}, nil)
		if err != nil {
			return "", err
		}
		for _, o := range fpList(l["items"]) {
			if vpcStr(o, "shortName") == name {
				return vpcStr(o, "name"), nil
			}
		}
	}
	return "", fmt.Errorf("no hierarchical firewall policy %s", name)
}

func (p computeHierarchicalFirewallPoliciesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.api() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	o, err := p.orgCall("GET", "firewallPolicies/"+path[0], nil, nil)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	summary := []console.Property{{Label: "Name", Value: vpcStr(o, "shortName")}, {Label: "Policy ID", Value: vpcStr(o, "name")},
		{Label: "Parent", Value: vpcStr(o, "parent")}, {Label: "Description", Value: vpcDash(vpcStr(o, "description"))},
		{Label: "Rule tuple count", Value: vpcStr(o, "ruleTupleCount")}}
	return console.Detail{Summary: summary, Sections: fpSections(o, false)}, nil
}

func (p computeHierarchicalFirewallPoliciesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 || p.api() == nil {
		return nil
	}
	var others []string
	for _, node := range p.fpNodes() {
		l, err := p.orgCall("GET", "firewallPolicies", url.Values{"parentId": {node}}, nil)
		if err != nil {
			continue
		}
		for _, o := range fpList(l["items"]) {
			if id := vpcStr(o, "name"); id != path[0] {
				others = append(others, id)
			}
		}
	}
	sort.Strings(others)
	return []console.Action{
		fpEditAction(),
		{ID: "addRule", Label: "Create firewall rule", Fields: fpRuleFields(true, []string{"any"})},
		fpEditRuleAction(fpRuleFields(true, []string{"any"})),
		{ID: "removeRule", Label: "Delete rule", Fields: []console.Field{{Name: "priority", Label: "Priority", Type: "text", Required: true}}},
		fpCloneAction(others),
		{ID: "move", Label: "Move", Title: "Move the policy to another node of the organization", Fields: []console.Field{
			{Name: "parent", Label: "Organization or folder", Type: "select", Required: true, Default: resourcemanager.OrganizationName, Options: p.fpNodes()}}},
		{ID: "addAssociation", Label: "Associate", Title: "Associate policy with the organization or a folder", Fields: []console.Field{
			{Name: "target", Label: "Organization or folder", Type: "select", Required: true, Default: resourcemanager.OrganizationName, Options: p.fpNodes()},
			{Name: "replace", Label: "Replace the node's current association", Type: "checkbox"}}},
		{ID: "removeAssociation", Label: "Remove association", Fields: []console.Field{{Name: "name", Label: "Association name", Type: "text", Required: true}}},
		fpDeleteAction(path[0]),
	}
}

func (p computeHierarchicalFirewallPoliciesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 1 {
		return errors.New("no firewall policy")
	}
	base := "firewallPolicies/" + path[0]
	var err error
	switch action {
	case "delete":
		_, err = p.orgCall("DELETE", base, nil, nil)
	case "addRule":
		var b map[string]any
		if b, err = fpRuleBody(values); err == nil {
			_, err = p.orgCall("POST", base+"/addRule", nil, b)
		}
	case "removeRule":
		_, err = p.orgCall("POST", base+"/removeRule", fpPriority(values), nil)
	case "edit":
		var o map[string]any
		if o, err = p.orgCall("GET", base, nil, nil); err == nil {
			_, err = p.orgCall("PATCH", base, nil, map[string]any{"fingerprint": o["fingerprint"], "description": strings.TrimSpace(values["description"])})
		}
	case "editRule":
		var b map[string]any
		if _, err = p.orgCall("GET", base+"/getRule", fpPriority(values), nil); err == nil {
			if b, err = fpRuleBody(values); err == nil {
				_, err = p.orgCall("POST", base+"/patchRule", fpPriority(values), b)
			}
		}
	case "cloneRules":
		_, err = p.orgCall("POST", base+"/cloneRules", url.Values{"sourceFirewallPolicy": {strings.TrimSpace(values["source"])}}, nil)
	case "move":
		_, err = p.orgCall("POST", base+"/move", url.Values{"parentId": {vpcOr(values["parent"], resourcemanager.OrganizationName)}}, nil)
	case "addAssociation":
		q := url.Values{}
		if values["replace"] == "true" || values["replace"] == "on" {
			q.Set("replaceExistingAssociation", "true")
		}
		_, err = p.orgCall("POST", base+"/addAssociation", q, map[string]any{"attachmentTarget": vpcOr(values["target"], resourcemanager.OrganizationName)})
	case "removeAssociation":
		q := url.Values{"name": {strings.TrimSpace(values["name"])}}
		if _, err = p.orgCall("GET", base+"/getAssociation", q, nil); err == nil {
			_, err = p.orgCall("POST", base+"/removeAssociation", q, nil)
		}
	default:
		return fmt.Errorf("unknown action %q", action)
	}
	return err
}

// --- A network's effective firewalls ---------------------------------------

// networkEffectiveFirewalls is a network page's Effective firewalls tab:
// the policies' rules, in evaluation order, then the VPC firewall rules.
//
// networks.getEffectiveFirewalls has the hierarchical and global network
// policies; each region with a regional policy associated with the network
// adds its regional ones (regionNetworkFirewallPolicies.getEffectiveFirewalls),
// after them, as Google evaluates them.
func (c computeScreen) networkEffectiveFirewalls(project, network string) console.Section {
	eff, err := c.call("GET", project, "global/networks/"+network+"/getEffectiveFirewalls", nil, nil)
	if err == nil {
		rel := "projects/" + project + "/global/networks/" + network
		regions := map[string]bool{}
		if agg, aerr := c.call("GET", project, "aggregated/firewallPolicies", nil, nil); aerr == nil {
			for _, o := range aggregatedItems(agg, "firewallPolicies") {
				for _, a := range fpList(o["associations"]) {
					if r := vpcStr(o, "region"); r != "" && strings.HasSuffix(vpcStr(a, "attachmentTarget"), rel) {
						regions[vpcLast(r)] = true
					}
				}
			}
		}
		var names []string
		for r := range regions {
			names = append(names, r)
		}
		sort.Strings(names)
		policies, _ := eff["firewallPolicys"].([]any)
		for _, r := range names {
			re, rerr := c.call("GET", project, "regions/"+r+"/firewallPolicies/getEffectiveFirewalls", url.Values{"network": {network}}, nil)
			if rerr != nil {
				err = rerr
				break
			}
			for _, fp := range fpList(re["firewallPolicys"]) {
				if vpcStr(fp, "type") == "NETWORK_REGIONAL" {
					fp["region"] = r
					policies = append(policies, fp)
				}
			}
		}
		eff["firewallPolicys"] = policies
	}
	return effectiveSection(eff, err)
}

// instanceEffectiveFirewalls is an instance page's Effective firewalls
// tab, for its nic0: only the rules that target the instance.
func (c computeScreen) instanceEffectiveFirewalls(project, zone, name string) console.Section {
	eff, err := c.call("GET", project, "zones/"+zone+"/instances/"+name+"/getEffectiveFirewalls", url.Values{"networkInterface": {"nic0"}}, nil)
	return effectiveSection(eff, err)
}

func effectiveSection(eff map[string]any, err error) console.Section {
	l := console.Listing{NameColumn: "Name", Columns: []string{"Type", "Policy", "Region", "Priority", "Direction", "Action"}, Noun: "effective firewall rules", Note: fpNote}
	if err != nil {
		l.Unavailable = err.Error()
		return console.Section{ID: "effectiveFirewalls", Label: "Effective firewalls", Listing: l}
	}
	for _, fp := range fpList(eff["firewallPolicys"]) {
		for _, r := range fpList(fp["rules"]) {
			l.Items = append(l.Items, console.Resource{Name: vpcOr(vpcStr(r, "ruleName"), "—"), Fields: map[string]string{
				"Type": vpcStr(fp, "type"), "Policy": vpcOr(vpcStr(fp, "shortName"), vpcStr(fp, "name")), "Region": vpcDash(vpcStr(fp, "region")), "Priority": vpcStr(r, "priority"),
				"Direction": vpcTitle(vpcStr(r, "direction")), "Action": vpcStr(r, "action")}})
		}
	}
	for _, f := range fpList(eff["firewalls"]) {
		act := "allow"
		if len(fpList(f["denied"])) > 0 {
			act = "deny"
		}
		l.Items = append(l.Items, console.Resource{Name: vpcStr(f, "name"), Fields: map[string]string{"Type": "VPC firewall rule", "Policy": "—", "Region": "—",
			"Priority": vpcStr(f, "priority"), "Direction": vpcTitle(vpcStr(f, "direction")), "Action": act}})
	}
	l.Total = len(l.Items)
	return console.Section{ID: "effectiveFirewalls", Label: "Effective firewalls", Listing: l}
}

// A firewall policy's Permissions tab: its allow policy, through
// networkFirewallPolicies', regionNetworkFirewallPolicies' and (for a
// hierarchical policy, #2359) firewallPolicies' getIamPolicy, setIamPolicy
// and testIamPermissions.

func fpIAMBase(path []string) string {
	if len(path) != 2 || path[0] == "" || path[1] == "" {
		return ""
	}
	return fpScopePath(path[0], path[1])
}

func (p computeNetworkFirewallPoliciesProvider) PolicyOn(_ context.Context, path []string) *console.PolicyTarget {
	if fpIAMBase(path) == "" {
		return nil
	}
	return computePolicyTarget("roles/compute.securityAdmin")
}

func (p computeNetworkFirewallPoliciesProvider) GetPolicy(_ context.Context, project string, path []string) (console.Policy, error) {
	return p.policyGet(fpIAMBase, project, path)
}

func (p computeNetworkFirewallPoliciesProvider) SetPolicy(_ context.Context, project string, path []string, pol console.Policy) error {
	return p.policySet(fpIAMBase, project, path, pol)
}

func (p computeNetworkFirewallPoliciesProvider) TestPermissions(_ context.Context, project string, path []string, perms []string) ([]string, error) {
	return p.policyTest(fpIAMBase, project, path, perms)
}

var _ console.PolicyEditor = computeNetworkFirewallPoliciesProvider{}

func (p computeHierarchicalFirewallPoliciesProvider) PolicyOn(_ context.Context, path []string) *console.PolicyTarget {
	if len(path) != 1 || path[0] == "" {
		return nil
	}
	return computePolicyTarget("roles/compute.orgFirewallPolicyUser")
}

// orgIAMBase is a hierarchical policy page's IAM resource, under
// locations/global/.
func (p computeHierarchicalFirewallPoliciesProvider) orgIAMBase(path []string) (string, error) {
	if p.api() == nil {
		return "", errors.New(computeNotStarted)
	}
	if len(path) != 1 || path[0] == "" {
		return "", errors.New("this resource has no IAM policy")
	}
	return "firewallPolicies/" + path[0], nil
}

func (p computeHierarchicalFirewallPoliciesProvider) GetPolicy(_ context.Context, _ string, path []string) (console.Policy, error) {
	b, err := p.orgIAMBase(path)
	if err != nil {
		return console.Policy{}, err
	}
	return getComputePolicyVia(p.orgCall, b)
}

func (p computeHierarchicalFirewallPoliciesProvider) SetPolicy(_ context.Context, _ string, path []string, pol console.Policy) error {
	b, err := p.orgIAMBase(path)
	if err != nil {
		return err
	}
	return setComputePolicyVia(p.orgCall, b, pol)
}

func (p computeHierarchicalFirewallPoliciesProvider) TestPermissions(_ context.Context, _ string, path []string, perms []string) ([]string, error) {
	b, err := p.orgIAMBase(path)
	if err != nil {
		return nil, err
	}
	return testComputePermissionsVia(p.orgCall, b, perms)
}

var _ console.PolicyEditor = computeHierarchicalFirewallPoliciesProvider{}
