package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// VPC network's Packet mirroring page (#2562), over the Compute Engine
// API's packetMirrorings, as vpc/docs/using-packet-mirroring (read
// 2026-12-13) describes the console's Create policy: Policy name, Region,
// Policy enforcement (Enabled or Disabled), the VPC network, the
// mirrored source (subnetworks, network tags, instances), the collector
// destination (a forwarding rule configured for Packet Mirroring) and the
// mirrored traffic (all, or filtered by protocols, IP ranges and
// direction). A policy's page shows them, Edit changes the enforcement,
// the sources, the collector and the filter, and Delete removes it. The
// list's columns are not named in the docs (UNVERIFIED, re-read 2026-12-13:
// https://docs.cloud.google.com/vpc/docs/using-packet-mirroring).
type computePacketMirroringProvider struct{ computeScreen }

func (computePacketMirroringProvider) ID() string    { return "vpc-packet-mirroring" }
func (computePacketMirroringProvider) Title() string { return "Packet mirroring" }

func pmColumns() []string {
	return []string{"Region", "Network", "Mirrored sources", "Collector destination", "Filter", "Policy enforcement"}
}

func pmURLs(m map[string]any, k string) []string {
	var out []string
	for _, e := range vmMaps(m, k) {
		out = append(out, vpcLast(vpcStr(e, "url")))
	}
	return out
}

func pmSources(p map[string]any) string {
	mr, _ := p["mirroredResources"].(map[string]any)
	var parts []string
	if l := pmURLs(mr, "subnetworks"); len(l) > 0 {
		parts = append(parts, "Subnets: "+strings.Join(l, ", "))
	}
	if l := vpcStrs(mr, "tags"); len(l) > 0 {
		parts = append(parts, "Tags: "+strings.Join(l, ", "))
	}
	if l := pmURLs(mr, "instances"); len(l) > 0 {
		parts = append(parts, "Instances: "+strings.Join(l, ", "))
	}
	return vpcDash(strings.Join(parts, "; "))
}

func pmFilterText(p map[string]any) string {
	f, _ := p["filter"].(map[string]any)
	protos, ranges := vpcStrs(f, "IPProtocols"), vpcStrs(f, "cidrRanges")
	dir := map[string]string{"INGRESS": "Ingress only", "EGRESS": "Egress only"}[vpcStr(f, "direction")]
	if dir == "" {
		dir = "Ingress and egress"
	}
	if len(protos) == 0 && len(ranges) == 0 {
		return "Mirror all traffic, " + strings.ToLower(dir)
	}
	return fmt.Sprintf("Protocols: %s; IP ranges: %s; %s", vpcOr(strings.Join(protos, ", "), "all"), vpcOr(strings.Join(ranges, ", "), "all IPv4"), strings.ToLower(dir))
}

func pmRow(p map[string]any) console.Resource {
	region := vpcLast(vpcStr(p, "region"))
	target := []string{region, vpcStr(p, "name")}
	nw, _ := p["network"].(map[string]any)
	col, _ := p["collectorIlb"].(map[string]any)
	enf := "Enabled"
	if vpcStr(p, "enable") == "FALSE" {
		enf = "Disabled"
	}
	return console.Resource{Name: vpcStr(p, "name"), Opens: target, Target: target,
		Fields: map[string]string{"Region": region, "Network": vpcLast(vpcStr(nw, "url")), "Mirrored sources": pmSources(p),
			"Collector destination": vpcLast(vpcStr(col, "url")), "Filter": pmFilterText(p), "Policy enforcement": enf},
		Actions: []console.Action{{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick, Confirm: "Delete packet mirroring policy " + target[1] + "?"}}}
}

func (p computePacketMirroringProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: pmColumns(), NameColumn: "Name", Noun: "packet mirroring policies",
		Note: "Packet Mirroring copies the traffic of the mirrored VMs to the collector's backends, an internal passthrough Network Load Balancer configured for Packet Mirroring."}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Packet mirroring policies are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	m, err := p.call("GET", project, "aggregated/packetMirrorings", nil, nil)
	if err != nil {
		return listing, err
	}
	pols := aggregatedItems(m, "packetMirrorings")
	sort.Slice(pols, func(i, j int) bool { return vpcStr(pols[i], "name") < vpcStr(pols[j], "name") })
	for _, pol := range pols {
		listing.Items = append(listing.Items, pmRow(pol))
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (computePacketMirroringProvider) CreateOnPage() bool   { return true }
func (computePacketMirroringProvider) CreateTitle() string  { return "Create policy" }
func (computePacketMirroringProvider) CreateSubmit() string { return "Submit" }

func (computePacketMirroringProvider) CreateForm() (string, []console.Field) {
	return "Create policy", pmFields(nil)
}

func (p computePacketMirroringProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	out := []string{}
	if p.api() != nil && project != "" {
		if m, err := p.call("GET", project, "aggregated/forwardingRules", nil, nil); err == nil {
			for _, r := range aggregatedItems(m, "forwardingRules") {
				if r["isMirroringCollector"] == true {
					out = append(out, vpcLast(vpcStr(r, "region"))+"/"+vpcStr(r, "name"))
				}
			}
		}
	}
	if len(out) == 0 {
		// None yet: the collector is typed (REGION/FORWARDING_RULE).
		return pmFields(nil)
	}
	sort.Strings(out)
	return pmFields(out)
}

// pmFields are Create policy's fields; collectors are REGION/NAME of the
// project's forwarding rules configured for Packet Mirroring.
func pmFields(collectors []string) []console.Field {
	col := console.Field{Name: "collector", Label: "Collector destination", Type: "select", Required: true, Options: collectors,
		Help: "A forwarding rule of an internal passthrough Network Load Balancer configured for Packet Mirroring, in the policy's region."}
	if collectors == nil {
		col.Type, col.Help = "text", "REGION/FORWARDING_RULE"
	}
	filtered := map[string]string{"traffic": "filtered"}
	return []console.Field{
		{Name: "name", Label: "Policy name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "enable", Label: "Policy enforcement", Type: "radio", Default: "TRUE", Options: []string{"TRUE", "FALSE"},
			OptionLabels: map[string]string{"TRUE": "Enabled", "FALSE": "Disabled"}},
		{Name: "network", Label: "Network", Type: "text", Required: true, Default: "default", Help: "The VPC network of the mirrored sources."},
		{Name: "subnets", Label: "Mirrored subnets", Type: "text", Help: "Subnet names in the collector's region, separated by commas (at most 5)."},
		{Name: "tags", Label: "Mirrored network tags", Type: "text", Help: "Network tags, separated by commas (at most 5)."},
		{Name: "instances", Label: "Mirrored instances", Type: "text", Help: "ZONE/INSTANCE, separated by commas (at most 50)."},
		col,
		{Name: "traffic", Label: "Mirrored traffic", Type: "radio", Default: "all", Options: []string{"all", "filtered"},
			OptionLabels: map[string]string{"all": "Mirror all traffic", "filtered": "Mirror filtered traffic"}},
		{Name: "protocols", Label: "Protocols", Type: "text", VisibleWhen: filtered, Help: "tcp, udp, icmp, esp, ah, ipip, sctp or numbers, separated by commas; empty for all."},
		{Name: "ranges", Label: "IP ranges", Type: "text", VisibleWhen: filtered, Help: "CIDR ranges, separated by commas; empty for all IPv4 traffic."},
		{Name: "direction", Label: "Traffic direction", Type: "radio", Default: "BOTH", VisibleWhen: filtered, Options: []string{"BOTH", "INGRESS", "EGRESS"},
			OptionLabels: map[string]string{"BOTH": "Ingress and egress", "INGRESS": "Ingress only", "EGRESS": "Egress only"}},
	}
}

func pmBodyFrom(project, region string, values map[string]string) map[string]any {
	body := map[string]any{"description": strings.TrimSpace(values["description"]), "enable": vpcOr(values["enable"], "TRUE")}
	mr := map[string]any{}
	var l []any
	for _, s := range netAttachList(values["subnets"]) {
		l = append(l, map[string]any{"url": "projects/" + project + "/regions/" + region + "/subnetworks/" + vpcLast(s.(string))})
	}
	if len(l) > 0 {
		mr["subnetworks"] = l
	}
	if t := netAttachList(values["tags"]); len(t) > 0 {
		mr["tags"] = t
	}
	l = nil
	for _, s := range netAttachList(values["instances"]) {
		zi := strings.SplitN(s.(string), "/", 2)
		if len(zi) == 2 {
			l = append(l, map[string]any{"url": "projects/" + project + "/zones/" + zi[0] + "/instances/" + zi[1]})
		}
	}
	if len(l) > 0 {
		mr["instances"] = l
	}
	body["mirroredResources"] = mr
	f := map[string]any{"direction": "BOTH"}
	if values["traffic"] == "filtered" {
		f["IPProtocols"], f["cidrRanges"], f["direction"] = netAttachList(values["protocols"]), netAttachList(values["ranges"]), vpcOr(values["direction"], "BOTH")
	}
	body["filter"] = f
	return body
}

func (p computePacketMirroringProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if p.api() == nil {
		return "", errors.New(computeNotStarted)
	}
	parts := strings.Split(strings.TrimSpace(values["collector"]), "/")
	if len(parts) != 2 {
		return "", errors.New("Collector destination: choose a forwarding rule (region/name)")
	}
	region := parts[0]
	body := pmBodyFrom(project, region, values)
	body["name"] = strings.TrimSpace(values["name"])
	body["network"] = map[string]any{"url": "projects/" + project + "/global/networks/" + vpcLast(vpcOr(strings.TrimSpace(values["network"]), "default"))}
	body["collectorIlb"] = map[string]any{"url": "projects/" + project + "/regions/" + region + "/forwardingRules/" + parts[1]}
	if _, err := p.call("POST", project, "regions/"+region+"/packetMirrorings", nil, body); err != nil {
		return "", err
	}
	return vpcStr(body, "name"), nil
}

func (p computePacketMirroringProvider) policy(project string, path []string) (map[string]any, error) {
	if len(path) != 2 {
		return nil, fmt.Errorf("a packet mirroring policy is addressed by its region and name, not %v", path)
	}
	return p.call("GET", project, "regions/"+path[0]+"/packetMirrorings/"+path[1], nil, nil)
}

func (p computePacketMirroringProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.api() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	pol, err := p.policy(project, path)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	row := pmRow(pol)
	props := []console.Property{}
	for _, c := range pmColumns() {
		props = append(props, console.Property{Label: c, Value: row.Fields[c]})
	}
	props = append(props, console.Property{Label: "Description", Value: vpcDash(vpcStr(pol, "description"))},
		console.Property{Label: "Priority", Value: fmt.Sprint(pol["priority"])})
	mr, _ := pol["mirroredResources"].(map[string]any)
	f, _ := pol["filter"].(map[string]any)
	col, _ := pol["collectorIlb"].(map[string]any)
	traffic := "all"
	if len(vpcStrs(f, "IPProtocols")) > 0 || len(vpcStrs(f, "cidrRanges")) > 0 || vpcStr(f, "direction") != "BOTH" {
		traffic = "filtered"
	}
	var insts []string
	for _, e := range vmMaps(mr, "instances") {
		u := strings.Split(vpcStr(e, "url"), "/")
		if len(u) >= 2 {
			insts = append(insts, u[len(u)-3]+"/"+u[len(u)-1])
		}
	}
	return console.Detail{Title: path[1], Heading: "Packet mirroring policy details",
		Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}}},
		Edit: &console.EditForm{Label: "Edit", Fields: []console.Field{
			{Name: "description", Label: "Description", Type: "text", Default: vpcStr(pol, "description")},
			{Name: "enable", Label: "Policy enforcement", Type: "radio", Default: vpcOr(vpcStr(pol, "enable"), "TRUE"), Options: []string{"TRUE", "FALSE"},
				OptionLabels: map[string]string{"TRUE": "Enabled", "FALSE": "Disabled"}},
			{Name: "subnets", Label: "Mirrored subnets", Type: "text", Default: strings.Join(pmURLs(mr, "subnetworks"), ",")},
			{Name: "tags", Label: "Mirrored network tags", Type: "text", Default: strings.Join(vpcStrs(mr, "tags"), ",")},
			{Name: "instances", Label: "Mirrored instances", Type: "text", Default: strings.Join(insts, ","), Help: "ZONE/INSTANCE, separated by commas."},
			{Name: "collector", Label: "Collector destination", Type: "text", Default: path[0] + "/" + vpcLast(vpcStr(col, "url"))},
			{Name: "traffic", Label: "Mirrored traffic", Type: "radio", Default: traffic, Options: []string{"all", "filtered"},
				OptionLabels: map[string]string{"all": "Mirror all traffic", "filtered": "Mirror filtered traffic"}},
			{Name: "protocols", Label: "Protocols", Type: "text", Default: strings.Join(vpcStrs(f, "IPProtocols"), ","), VisibleWhen: map[string]string{"traffic": "filtered"}},
			{Name: "ranges", Label: "IP ranges", Type: "text", Default: strings.Join(vpcStrs(f, "cidrRanges"), ","), VisibleWhen: map[string]string{"traffic": "filtered"}},
			{Name: "direction", Label: "Traffic direction", Type: "radio", Default: vpcOr(vpcStr(f, "direction"), "BOTH"), Options: []string{"BOTH", "INGRESS", "EGRESS"},
				OptionLabels: map[string]string{"BOTH": "Ingress and egress", "INGRESS": "Ingress only", "EGRESS": "Egress only"}, VisibleWhen: map[string]string{"traffic": "filtered"}},
		}}}, nil
}

func (p computePacketMirroringProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.api() == nil || len(path) != 2 {
		return nil
	}
	if _, err := p.policy(project, path); err != nil {
		return nil
	}
	return []console.Action{{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick, Confirm: "Delete packet mirroring policy " + path[1] + "?", Leaves: true}}
}

func (p computePacketMirroringProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 2 || action != "delete" {
		return fmt.Errorf("%s is not available here", action)
	}
	_, err := p.call("DELETE", project, "regions/"+path[0]+"/packetMirrorings/"+path[1], nil, nil)
	return err
}

func (p computePacketMirroringProvider) Edit(ctx context.Context, project string, path []string, values map[string]string) error {
	if _, err := p.policy(project, path); err != nil {
		return err
	}
	body := pmBodyFrom(project, path[0], values)
	if c := strings.Split(strings.TrimSpace(values["collector"]), "/"); len(c) == 2 {
		body["collectorIlb"] = map[string]any{"url": "projects/" + project + "/regions/" + c[0] + "/forwardingRules/" + c[1]}
	}
	_, err := p.call("PATCH", project, "regions/"+path[0]+"/packetMirrorings/"+path[1], nil, body)
	return err
}
