package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	dnsv1 "google.golang.org/api/dns/v1"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
)

// Cloud DNS's DNS server policies and Response policies tabs (#2350,
// round 2), as dns/docs/policies and
// dns/docs/zones/manage-response-policies (read 2026-12-01) draw them:
// Create policy with its Name, Description, Inbound query forwarding,
// Logs, Alternative DNS servers and Networks, and a policy's In use by
// with each network's inbound query forwarding IPs; Create response
// policy with its Name, Description, Networks and clusters, and a policy's
// rules, Add rule with its Rule name, DNS name and Action (Local data or
// Passthru). The lists' columns are UNVERIFIED (re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/policies).

type cloudDNSPoliciesProvider struct{ computeScreen }

func (cloudDNSPoliciesProvider) ID() string    { return "netservices-dns-policies" }
func (cloudDNSPoliciesProvider) Title() string { return "DNS server policies" }

func (p cloudDNSPoliciesProvider) dns() *dns.Server {
	if p.svc == nil || p.svc.cloudDNS == nil {
		return nil
	}
	return p.svc.cloudDNS.api
}

const cloudDNSPolicyNote = "A policy's alternative DNS servers take every query of its networks' VMs, pods and Cloud Run services. " +
	"Inbound query forwarding reserves an address in each subnet (purpose DNS_RESOLVER), which the network's VMs with an external IP or Private Google Access query on port 53; " +
	"this machine, which no Cloud VPN tunnel or Interconnect attachment connects to the network, queries the network's local listener, shown under In use by. " +
	"Logs go to Cloud Logging's dns.googleapis.com/dns_queries."

func dnsPolicyColumns() []string {
	return []string{"Inbound query forwarding", "Logs", "Alternative DNS servers", "In use by"}
}

func onOff(b bool) string {
	if b {
		return "On"
	}
	return "Off"
}

// altServers are a policy's alternative DNS servers, one a line.
func altServers(pol *dnsv1.Policy) string {
	if pol.AlternativeNameServerConfig == nil {
		return ""
	}
	var out []string
	for _, t := range pol.AlternativeNameServerConfig.TargetNameServers {
		a := t.Ipv4Address + t.Ipv6Address
		if t.ForwardingPath == "private" {
			a += " (private)"
		}
		out = append(out, a)
	}
	return strings.Join(out, "\n")
}

func dnsPolicyRow(pol *dnsv1.Policy) console.Resource {
	var nets []string
	for _, n := range pol.Networks {
		nets = append(nets, vpcLast(n.NetworkUrl))
	}
	return console.Resource{Name: pol.Name, Opens: []string{pol.Name}, Target: []string{pol.Name},
		Fields: map[string]string{"Inbound query forwarding": onOff(pol.EnableInboundForwarding), "Logs": onOff(pol.EnableLogging),
			"Alternative DNS servers": vpcDash(altServers(pol)), "In use by": vpcDash(strings.Join(nets, ", "))},
		Actions: []console.Action{dnsPolicyDelete(pol.Name)}}
}

func dnsPolicyDelete(name string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete policy " + name + "? A policy still bound to a network cannot be deleted: edit it to remove its networks first."}
}

func (p cloudDNSPoliciesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: dnsPolicyColumns(), Noun: "policies", Note: cloudDNSPolicyNote}
	if p.dns() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Policies are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	for tok := ""; ; {
		page, err := p.dns().ListPolicies(project, 500, tok)
		if err != nil {
			return listing, err
		}
		for _, pol := range page.Policies {
			listing.Items = append(listing.Items, dnsPolicyRow(pol))
		}
		if tok = page.NextPageToken; tok == "" {
			break
		}
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (cloudDNSPoliciesProvider) CreateOnPage() bool  { return true }
func (cloudDNSPoliciesProvider) CreateTitle() string { return "Create a DNS server policy" }

func (p cloudDNSPoliciesProvider) CreateForm() (string, []console.Field) {
	return "Create a DNS server policy", dnsPolicyFields(nil, nil, true)
}

func (p cloudDNSPoliciesProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	if p.api() == nil || project == "" {
		return dnsPolicyFields(nil, nil, true)
	}
	return dnsPolicyFields(nil, p.networkNames(ctx, project), true)
}

// policyFields are Create policy's, drawn from pol when editing it.
func dnsPolicyFields(pol *dnsv1.Policy, networks []string, create bool) []console.Field {
	inbound, logs, alt, desc, nets, dns64, eps := "false", "false", "", "", "", "false", ""
	if pol != nil {
		inbound, logs, desc = strconv.FormatBool(pol.EnableInboundForwarding), strconv.FormatBool(pol.EnableLogging), pol.Description
		alt = altServers(pol)
		dns64 = strconv.FormatBool(pol.Dns64Config != nil && pol.Dns64Config.Scope != nil && pol.Dns64Config.Scope.AllQueries)
		if c := pol.AlternativeNameServerConfig; c != nil {
			var names []string
			for _, e := range c.OutboundEndpoints {
				names = append(names, e.Name)
			}
			eps = strings.Join(names, "\n")
		}
		var ns []string
		for _, n := range pol.Networks {
			ns = append(ns, vpcLast(n.NetworkUrl))
		}
		nets = strings.Join(ns, "\n")
	}
	netField := console.Field{Name: "networks", Label: "Networks", Type: "multiselect", Options: networks, Default: nets,
		Help: "The VPC networks the policy applies to. A network has one policy at most."}
	if networks == nil {
		netField.Type = "textarea"
		netField.Help = "The VPC networks the policy applies to, one per line. A network has one policy at most."
	}
	var fields []console.Field
	if create {
		fields = append(fields, console.Field{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: `^[a-z][a-z0-9\-]{0,61}[a-z0-9]?$`,
			Help: "Lowercase letters, numbers and hyphens, starting with a letter; at most 63 characters."})
	}
	return append(fields,
		console.Field{Name: "description", Label: "Description", Type: "text", Default: desc},
		console.Field{Name: "inbound", Label: "Inbound query forwarding", Type: "checkbox", Default: inbound,
			Help: "Gives each network an entry point that answers queries sent from outside it as the network resolves them."},
		console.Field{Name: "logging", Label: "Logs", Type: "checkbox", Default: logs,
			Help: "Log the networks' queries to Cloud Logging."},
		console.Field{Name: "alternative", Label: "Alternative DNS servers", Type: "textarea", Default: alt,
			Help: "One IPv4 or IPv6 address per line; add \" (private)\" to send its queries through the VPC network. They take every query of the networks."},
		console.Field{Name: "outboundEndpoints", Label: "Outbound endpoints", Type: "textarea", Default: eps,
			Help: "Optional, one per line in order: projects/P/locations/REGION/outboundEndpoints/NAME. The alternative servers' queries leave from the first one's address."},
		console.Field{Name: "dns64", Label: "DNS64", Type: "checkbox", Default: dns64,
			Help: "Answer the networks' IPv6-only VMs' AAAA queries for names with only A records with addresses of 64:ff9b::/96. Not with inbound query forwarding."},
		netField)
}

// policyFromForm is the policy a form describes.
func dnsPolicyFromForm(project string, values map[string]string) (*dnsv1.Policy, error) {
	pol := &dnsv1.Policy{Name: strings.TrimSpace(values["name"]), Description: strings.TrimSpace(values["description"]),
		EnableInboundForwarding: values["inbound"] == "true", EnableLogging: values["logging"] == "true",
		ForceSendFields: []string{"EnableInboundForwarding", "EnableLogging", "Description", "Networks"}}
	for _, n := range splitLines(values["networks"]) {
		pol.Networks = append(pol.Networks, &dnsv1.PolicyNetwork{NetworkUrl: peerURL(project, n)})
	}
	for _, l := range splitLines(values["alternative"]) {
		path := ""
		if a, ok := strings.CutSuffix(l, "(private)"); ok {
			l, path = strings.TrimSpace(a), "private"
		}
		ip := net.ParseIP(l)
		if ip == nil {
			return nil, fmt.Errorf("alternative DNS server %q is not an IP address", l)
		}
		t := &dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{ForwardingPath: path}
		if ip.To4() != nil {
			t.Ipv4Address = l
		} else {
			t.Ipv6Address = l
		}
		if pol.AlternativeNameServerConfig == nil {
			pol.AlternativeNameServerConfig = &dnsv1.PolicyAlternativeNameServerConfig{}
		}
		pol.AlternativeNameServerConfig.TargetNameServers = append(pol.AlternativeNameServerConfig.TargetNameServers, t)
	}
	for _, e := range splitLines(values["outboundEndpoints"]) {
		if pol.AlternativeNameServerConfig == nil {
			pol.AlternativeNameServerConfig = &dnsv1.PolicyAlternativeNameServerConfig{}
		}
		pol.AlternativeNameServerConfig.OutboundEndpoints = append(pol.AlternativeNameServerConfig.OutboundEndpoints,
			&dnsv1.PolicyAlternativeNameServerConfigOutboundEndpoint{Name: e})
	}
	if values["dns64"] == "true" {
		pol.Dns64Config = &dnsv1.PolicyDns64Config{Scope: &dnsv1.PolicyDns64ConfigScope{AllQueries: true}}
	} else {
		pol.Dns64Config = &dnsv1.PolicyDns64Config{Scope: &dnsv1.PolicyDns64ConfigScope{AllQueries: false, ForceSendFields: []string{"AllQueries"}}}
	}
	return pol, nil
}

func (p cloudDNSPoliciesProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if p.dns() == nil {
		return "", errors.New(computeNotStarted)
	}
	pol, err := dnsPolicyFromForm(project, values)
	if err != nil {
		return "", err
	}
	out, err := p.dns().CreatePolicy(project, pol)
	if err != nil {
		return "", err
	}
	return out.Name, nil
}

func (p cloudDNSPoliciesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.dns() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	if len(path) != 1 {
		return console.Detail{Unavailable: fmt.Sprintf("a policy is addressed by its name, not %v", path)}, nil
	}
	pol, err := p.dns().GetPolicy(project, path[0])
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	row := dnsPolicyRow(pol)
	props := []console.Property{{Label: "Name", Value: pol.Name}, {Label: "Description", Value: vpcDash(pol.Description)}}
	for _, c := range dnsPolicyColumns()[:3] {
		props = append(props, console.Property{Label: c, Value: row.Fields[c]})
	}
	// In use by: each network, its inbound query forwarding IPs and, here,
	// the listener that answers for them.
	use := console.Listing{Columns: []string{"Inbound query forwarding IP", "Region", "Subnetwork", "Local address"}, Noun: "networks"}
	var eps []string
	var listeners map[string]string
	if p.svc != nil && p.svc.cloudDNS != nil {
		all, l := p.svc.cloudDNS.EntryPoints()
		listeners = l
		for _, e := range all {
			eps = append(eps, e.Network+"\x00"+e.Address+"\x00"+e.Region+"\x00"+vpcLast(e.Subnetwork))
		}
		sort.Strings(eps)
	}
	for _, n := range pol.Networks {
		rel := strings.TrimPrefix(n.NetworkUrl, "https://www.googleapis.com/compute/v1/")
		var ips, regions, subs []string
		for _, e := range eps {
			f := strings.Split(e, "\x00")
			if f[0] == rel {
				ips, regions, subs = append(ips, f[1]), append(regions, f[2]), append(subs, f[3])
			}
		}
		local := listeners[rel]
		if !pol.EnableInboundForwarding {
			ips, regions, subs, local = nil, nil, nil, ""
		}
		use.Items = append(use.Items, console.Resource{Name: vpcLast(n.NetworkUrl), Fields: map[string]string{
			"Inbound query forwarding IP": vpcDash(strings.Join(ips, "\n")), "Region": vpcDash(strings.Join(regions, "\n")),
			"Subnetwork": vpcDash(strings.Join(subs, "\n")), "Local address": vpcDash(local)}})
	}
	use.Total = len(use.Items)
	return console.Detail{Title: pol.Name, Heading: "Policy details", Sections: []console.Section{
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
		{ID: "inuseby", Label: "In use by", Listing: use, Note: cloudDNSPolicyNote},
	}}, nil
}

func (p cloudDNSPoliciesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.dns() == nil || len(path) != 1 {
		return nil
	}
	pol, err := p.dns().GetPolicy(project, path[0])
	if err != nil {
		return nil
	}
	del := dnsPolicyDelete(pol.Name)
	del.Leaves = true
	return []console.Action{{ID: "edit", Label: "Edit", Submit: "Save", Title: "Edit policy " + pol.Name,
		Fields: dnsPolicyFields(pol, p.networkNames(ctx, project), false)}, del}
}

func (p cloudDNSPoliciesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if p.dns() == nil {
		return errors.New(computeNotStarted)
	}
	if len(path) != 1 {
		return fmt.Errorf("a policy is addressed by its name, not %v", path)
	}
	switch action {
	case "delete":
		return p.dns().DeletePolicy(project, path[0])
	case "edit":
		pol, err := dnsPolicyFromForm(project, values)
		if err != nil {
			return err
		}
		pol.Name = ""
		_, err = p.dns().UpdatePolicy(project, path[0], pol, map[string]bool{"description": true, "enableInboundForwarding": true,
			"enableLogging": true, "networks": true, "alternativeNameServerConfig": true, "dns64Config": true}, false)
		return err
	}
	return fmt.Errorf("%s is not available here", action)
}

// The Response policies tab.

type cloudDNSResponsePoliciesProvider struct{ computeScreen }

func (cloudDNSResponsePoliciesProvider) ID() string    { return "netservices-dns-response-policies" }
func (cloudDNSResponsePoliciesProvider) Title() string { return "Response policies" }

func (p cloudDNSResponsePoliciesProvider) dns() *dns.Server {
	if p.svc == nil || p.svc.cloudDNS == nil {
		return nil
	}
	return p.svc.cloudDNS.api
}

const cloudDNSRPNote = "A response policy's rules answer their names for its networks' and clusters' VMs, pods and Cloud Run services " +
	"before their private zones: with local data, or by passing the name through (Passthru)."

func rpUsers(rp *dnsv1.ResponsePolicy) string {
	var out []string
	for _, n := range rp.Networks {
		out = append(out, vpcLast(n.NetworkUrl))
	}
	for _, c := range rp.GkeClusters {
		out = append(out, vpcLast(c.GkeClusterName)+" (cluster)")
	}
	return strings.Join(out, ", ")
}

func rpDelete(name string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete response policy " + name + "? Its rules must be deleted and its networks and clusters removed first."}
}

func (p cloudDNSResponsePoliciesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Description", "In use by"}, Noun: "response policies", Note: cloudDNSRPNote}
	if p.dns() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Response policies are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	for tok := ""; ; {
		page, err := p.dns().ListResponsePolicies(project, 500, tok)
		if err != nil {
			return listing, err
		}
		for _, rp := range page.ResponsePolicies {
			listing.Items = append(listing.Items, console.Resource{Name: rp.ResponsePolicyName, Opens: []string{rp.ResponsePolicyName},
				Target: []string{rp.ResponsePolicyName}, Fields: map[string]string{"Description": vpcDash(rp.Description), "In use by": vpcDash(rpUsers(rp))},
				Actions: []console.Action{rpDelete(rp.ResponsePolicyName)}})
		}
		if tok = page.NextPageToken; tok == "" {
			break
		}
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (cloudDNSResponsePoliciesProvider) CreateOnPage() bool  { return true }
func (cloudDNSResponsePoliciesProvider) CreateTitle() string { return "Create a response policy" }

func (p cloudDNSResponsePoliciesProvider) CreateForm() (string, []console.Field) {
	return "Create a response policy", rpFields(nil, nil, nil, true)
}

func (p cloudDNSResponsePoliciesProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	if p.api() == nil || project == "" {
		return rpFields(nil, nil, nil, true)
	}
	return rpFields(nil, p.networkNames(ctx, project), cloudDNSProvider(p).clusterNames(project), true)
}

func rpFields(rp *dnsv1.ResponsePolicy, networks, clusters []string, create bool) []console.Field {
	desc, nets, clus := "", "", ""
	if rp != nil {
		desc = rp.Description
		var ns, cs []string
		for _, n := range rp.Networks {
			ns = append(ns, vpcLast(n.NetworkUrl))
		}
		for _, c := range rp.GkeClusters {
			cs = append(cs, c.GkeClusterName)
		}
		nets, clus = strings.Join(ns, "\n"), strings.Join(cs, "\n")
	}
	var fields []console.Field
	if create {
		fields = append(fields, console.Field{Name: "name", Label: "Response policy name", Type: "text", Required: true, Pattern: `^[a-z][a-z0-9\-]{0,61}[a-z0-9]?$`,
			Help: "Lowercase letters, numbers and hyphens, starting with a letter; at most 63 characters."})
	}
	nf := console.Field{Name: "networks", Label: "Networks", Type: "multiselect", Options: networks, Default: nets,
		Help: "The VPC networks the policy applies to. A network has one response policy at most."}
	if networks == nil {
		nf.Type = "textarea"
	}
	fields = append(fields, console.Field{Name: "description", Label: "Description", Type: "text", Default: desc}, nf)
	if len(clusters) > 0 || clus != "" {
		fields = append(fields, console.Field{Name: "gkeClusters", Label: "Google Kubernetes Engine clusters", Type: "multiselect",
			Options: clusters, OptionLabels: clusterLabels(clusters), Default: clus})
	}
	return fields
}

func rpFromForm(project string, values map[string]string) *dnsv1.ResponsePolicy {
	rp := &dnsv1.ResponsePolicy{ResponsePolicyName: strings.TrimSpace(values["name"]), Description: strings.TrimSpace(values["description"]),
		ForceSendFields: []string{"Description", "Networks", "GkeClusters"}}
	for _, n := range splitLines(values["networks"]) {
		rp.Networks = append(rp.Networks, &dnsv1.ResponsePolicyNetwork{NetworkUrl: peerURL(project, n)})
	}
	for _, c := range splitLines(values["gkeClusters"]) {
		rp.GkeClusters = append(rp.GkeClusters, &dnsv1.ResponsePolicyGKECluster{GkeClusterName: c})
	}
	return rp
}

func (p cloudDNSResponsePoliciesProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if p.dns() == nil {
		return "", errors.New(computeNotStarted)
	}
	out, err := p.dns().CreateResponsePolicy(project, rpFromForm(project, values))
	if err != nil {
		return "", err
	}
	return out.ResponsePolicyName, nil
}

// ruleFields are Add rule's: a rule's name, DNS name and action, and
// local data's type, TTL and data.
func ruleFields(r *dnsv1.ResponsePolicyRule) []console.Field {
	types := []string{}
	for _, t := range dns.RecordTypes() {
		if t != "SOA" && t != "NS" {
			types = append(types, t)
		}
	}
	sort.Strings(types)
	name, dnsName, action, typ, ttl, data := "", "", "local", "A", "300", ""
	if r != nil {
		name, dnsName = r.RuleName, r.DnsName
		if r.Behavior == "bypassResponsePolicy" {
			action = "passthru"
		} else if r.LocalData != nil && len(r.LocalData.LocalDatas) > 0 {
			l := r.LocalData.LocalDatas[0]
			typ, ttl, data = l.Type, strconv.FormatInt(l.Ttl, 10), strings.Join(l.Rrdatas, "\n")
		}
	}
	return []console.Field{
		{Name: "ruleName", Label: "Rule name", Type: "text", Required: true, Default: name, Immutable: r != nil, Pattern: `^[a-z][a-z0-9\-]{0,61}[a-z0-9]?$`},
		{Name: "dnsName", Label: "DNS name", Type: "text", Required: true, Default: dnsName,
			Help: "The name the rule applies to, such as www.example.com, or a wildcard such as *.example.com."},
		{Name: "action", Label: "Action", Type: "radio", Options: []string{"local", "passthru"}, Default: action,
			OptionLabels: map[string]string{"local": "Local data", "passthru": "Passthru"}},
		{Name: "type", Label: "Resource record type", Type: "select", Options: types, Default: typ, ShowWhen: "action=local"},
		{Name: "ttl", Label: "TTL (seconds)", Type: "text", Default: ttl, Pattern: `^[0-9]+$`, ShowWhen: "action=local"},
		{Name: "rrdatas", Label: "Resource record data", Type: "textarea", Default: data, ShowWhen: "action=local",
			Help: "One record per line, in DNS presentation format."},
	}
}

func ruleFromForm(values map[string]string) (*dnsv1.ResponsePolicyRule, error) {
	name := absoluteName(values["dnsName"])
	r := &dnsv1.ResponsePolicyRule{RuleName: strings.TrimSpace(values["ruleName"]), DnsName: name}
	if values["action"] == "passthru" {
		r.Behavior = "bypassResponsePolicy"
		return r, nil
	}
	ttl, err := strconv.ParseInt(strings.TrimSpace(values["ttl"]), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("TTL: %q is not a number", values["ttl"])
	}
	var data []string
	for _, l := range strings.Split(values["rrdatas"], "\n") {
		if l = strings.TrimSpace(l); l != "" {
			data = append(data, l)
		}
	}
	r.LocalData = &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{Name: name,
		Type: strings.ToUpper(strings.TrimSpace(values["type"])), Ttl: ttl, Rrdatas: data}}}
	return r, nil
}

func ruleRow(rp string, r *dnsv1.ResponsePolicyRule) console.Resource {
	action, data := "Local data", ""
	if r.Behavior == "bypassResponsePolicy" {
		action = "Passthru"
	} else if r.LocalData != nil {
		var ls []string
		for _, l := range r.LocalData.LocalDatas {
			ls = append(ls, l.Type+" "+strconv.FormatInt(l.Ttl, 10)+" "+strings.Join(l.Rrdatas, ", "))
		}
		data = strings.Join(ls, "\n")
	}
	return console.Resource{Name: r.RuleName, Target: []string{rp, r.RuleName},
		Fields: map[string]string{"DNS name": r.DnsName, "Action": action, "Local data": vpcDash(data)},
		Actions: []console.Action{
			{ID: "editrule", Label: "Edit", Submit: "Save", Title: "Edit rule " + r.RuleName, Fields: ruleFields(r)},
			{ID: "deleterule", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick, Confirm: "Delete rule " + r.RuleName + "?"}}}
}

func (p cloudDNSResponsePoliciesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.dns() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	if len(path) != 1 {
		return console.Detail{Unavailable: fmt.Sprintf("a response policy is addressed by its name, not %v", path)}, nil
	}
	rp, err := p.dns().GetResponsePolicy(project, path[0])
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	rules := console.Listing{Columns: []string{"DNS name", "Action", "Local data"}, Noun: "rules"}
	for tok := ""; ; {
		page, err := p.dns().ListRules(project, rp.ResponsePolicyName, 500, tok)
		if err != nil {
			return console.Detail{Unavailable: err.Error()}, nil
		}
		for _, r := range page.ResponsePolicyRules {
			rules.Items = append(rules.Items, ruleRow(rp.ResponsePolicyName, r))
		}
		if tok = page.NextPageToken; tok == "" {
			break
		}
	}
	rules.Total = len(rules.Items)
	props := []console.Property{{Label: "Response policy name", Value: rp.ResponsePolicyName}, {Label: "Description", Value: vpcDash(rp.Description)},
		{Label: "In use by", Value: vpcDash(rpUsers(rp))}}
	return console.Detail{Title: rp.ResponsePolicyName, Heading: "Response policy details", Sections: []console.Section{
		{ID: "rules", Label: "Rules", Listing: rules, Note: cloudDNSRPNote, Actions: []console.Action{addRuleAction()}},
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
	}}, nil
}

func addRuleAction() console.Action {
	return console.Action{ID: "addrule", Label: "Add rule", Submit: "Create", Title: "Add a rule", Fields: ruleFields(nil)}
}

func (p cloudDNSResponsePoliciesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.dns() == nil || (len(path) != 1 && len(path) != 2) {
		return nil
	}
	rp, err := p.dns().GetResponsePolicy(project, path[0])
	if err != nil {
		return nil
	}
	if len(path) == 2 {
		r, err := p.dns().GetRule(project, rp.ResponsePolicyName, path[1])
		if err != nil {
			return nil
		}
		return ruleRow(rp.ResponsePolicyName, r).Actions
	}
	del := rpDelete(rp.ResponsePolicyName)
	del.Leaves = true
	return []console.Action{addRuleAction(), {ID: "edit", Label: "Edit", Submit: "Save", Title: "Edit response policy " + rp.ResponsePolicyName,
		Fields: rpFields(rp, p.networkNames(ctx, project), cloudDNSProvider(p).clusterNames(project), false)}, del}
}

func (p cloudDNSResponsePoliciesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if p.dns() == nil {
		return errors.New(computeNotStarted)
	}
	switch {
	case len(path) == 1 && action == "delete":
		return p.dns().DeleteResponsePolicy(project, path[0])
	case len(path) == 1 && action == "edit":
		rp := rpFromForm(project, values)
		rp.ResponsePolicyName = ""
		_, err := p.dns().UpdateResponsePolicy(project, path[0], rp, map[string]bool{"description": true, "networks": true, "gkeClusters": true}, false)
		return err
	case len(path) == 1 && action == "addrule":
		r, err := ruleFromForm(values)
		if err != nil {
			return err
		}
		_, err = p.dns().CreateRule(project, path[0], r)
		return err
	case len(path) == 2 && action == "editrule":
		values["ruleName"] = path[1]
		r, err := ruleFromForm(values)
		if err != nil {
			return err
		}
		r.RuleName = ""
		_, err = p.dns().UpdateRule(project, path[0], path[1], r, map[string]bool{"dnsName": true, "localData": true, "behavior": true}, false)
		return err
	case len(path) == 2 && action == "deleterule":
		return p.dns().DeleteRule(project, path[0], path[1])
	}
	return fmt.Errorf("%s is not available here", action)
}
