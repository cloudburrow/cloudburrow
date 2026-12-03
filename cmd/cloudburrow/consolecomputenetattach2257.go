package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// Private Service Connect's Network attachments tab (#2257 round 6), over
// the Compute Engine API's networkAttachments, as
// vpc/docs/create-manage-network-attachments (read 2026-12-02) describes
// it: Create network attachment (Name, Network, Region, Subnetwork, and
// Automatically accept connections for all projects or Accept connections
// for selected projects with accepted and rejected projects), an
// attachment's page with its connected projects and their interfaces'
// addresses, Edit of the subnetwork and the lists, and Delete. Accept
// connections for selected service classes is not offered: no producer
// here connects as a service class. The list's columns are not named in
// the docs (UNVERIFIED, re-read 2026-12-02).
type computeNetworkAttachmentsProvider struct{ computeScreen }

func (computeNetworkAttachmentsProvider) ID() string    { return "netservices-psc-attachments" }
func (computeNetworkAttachmentsProvider) Title() string { return "Private Service Connect" }

func netAttachColumns() []string {
	return []string{"Region", "Network", "Subnetwork", "Connection preference", "Connected projects"}
}

func netAttachPreferenceText(s string) string {
	if s == "ACCEPT_MANUAL" {
		return "Accept connections for selected projects"
	}
	return "Automatically accept connections for all projects"
}

func netAttachRow(a map[string]any) console.Resource {
	region := vpcLast(vpcStr(a, "region"))
	target := []string{region, vpcStr(a, "name")}
	var subs []string
	for _, s := range vpcStrs(a, "subnetworks") {
		subs = append(subs, vpcLast(s))
	}
	projects := map[string]bool{}
	for _, e := range vmMaps(a, "connectionEndpoints") {
		projects[vpcStr(e, "projectIdOrNum")] = true
	}
	return console.Resource{Name: vpcStr(a, "name"), Opens: target, Target: target,
		Fields: map[string]string{"Region": region, "Network": vpcLast(vpcStr(a, "network")), "Subnetwork": vpcDash(strings.Join(subs, ", ")),
			"Connection preference": netAttachPreferenceText(vpcStr(a, "connectionPreference")),
			"Connected projects":    fmt.Sprint(len(projects))},
		Actions: []console.Action{{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick, Confirm: "Delete network attachment " + target[1] + "?"}}}
}

func (p computeNetworkAttachmentsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: netAttachColumns(), NameColumn: "Network attachment", Noun: "network attachments",
		Note: "A network attachment lets a producer's Private Service Connect interface, such as a Database Migration Service private connectivity configuration's, take an address in its subnet."}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Network attachments are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	m, err := p.call("GET", project, "aggregated/networkAttachments", nil, nil)
	if err != nil {
		return listing, err
	}
	atts := aggregatedItems(m, "networkAttachments")
	sort.Slice(atts, func(i, j int) bool { return vpcStr(atts[i], "name") < vpcStr(atts[j], "name") })
	for _, a := range atts {
		listing.Items = append(listing.Items, netAttachRow(a))
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (computeNetworkAttachmentsProvider) CreateOnPage() bool   { return true }
func (computeNetworkAttachmentsProvider) CreateTitle() string  { return "Create network attachment" }
func (computeNetworkAttachmentsProvider) CreateSubmit() string { return "Create network attachment" }

func (computeNetworkAttachmentsProvider) CreateForm() (string, []console.Field) {
	return "Create network attachment", netAttachFields(nil)
}

func (p computeNetworkAttachmentsProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	return netAttachFields(p.regularSubnets(project))
}

// regularSubnets are the project's regular subnets, as network/region/name.
func (p computeNetworkAttachmentsProvider) regularSubnets(project string) []string {
	out := []string{}
	if p.api() == nil || project == "" {
		return out
	}
	m, err := p.call("GET", project, "aggregated/subnetworks", url.Values{}, nil)
	if err != nil {
		return out
	}
	for _, s := range aggregatedItems(m, "subnetworks") {
		if pur := vpcStr(s, "purpose"); pur != "" && pur != "PRIVATE" && pur != "PRIVATE_RFC_1918" {
			continue
		}
		out = append(out, vpcLast(vpcStr(s, "network"))+"/"+vpcLast(vpcStr(s, "region"))+"/"+vpcStr(s, "name"))
	}
	sort.Strings(out)
	return out
}

// netAttachFields are Create network attachment's: Name, the subnetwork
// (its network and region with it), the connection preference and the
// accepted and rejected projects.
func netAttachFields(subnets []string) []console.Field {
	sub := console.Field{Name: "subnetwork", Label: "Subnetwork", Type: "select", Required: true, Options: subnets,
		Help: "Network, region and subnetwork: a regular subnet, whose addresses the producers' interfaces take."}
	if subnets == nil {
		sub.Type, sub.Help = "text", "NETWORK/REGION/SUBNETWORK"
	}
	manual := map[string]string{"connectionPreference": "ACCEPT_MANUAL"}
	return []console.Field{
		{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		sub,
		{Name: "connectionPreference", Label: "Connection preference", Type: "radio", Default: "ACCEPT_AUTOMATIC",
			Options:      []string{"ACCEPT_AUTOMATIC", "ACCEPT_MANUAL"},
			OptionLabels: map[string]string{"ACCEPT_AUTOMATIC": "Automatically accept connections for all projects", "ACCEPT_MANUAL": "Accept connections for selected projects"}},
		{Name: "accepted", Label: "Accepted projects", Type: "text", VisibleWhen: manual, Help: "Add accepted project: project IDs, separated by commas."},
		{Name: "rejected", Label: "Rejected projects", Type: "text", VisibleWhen: manual, Help: "Add rejected project: project IDs, separated by commas."},
	}
}

func netAttachList(v string) []any {
	out := []any{}
	for _, e := range strings.Split(v, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

func (p computeNetworkAttachmentsProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if p.api() == nil {
		return "", errors.New(computeNotStarted)
	}
	parts := strings.Split(strings.TrimSpace(values["subnetwork"]), "/")
	if len(parts) != 3 {
		return "", errors.New("Subnetwork: choose a subnetwork (network/region/name)")
	}
	region := parts[1]
	body := map[string]any{"name": strings.TrimSpace(values["name"]), "description": strings.TrimSpace(values["description"]),
		"subnetworks":          []any{"projects/" + project + "/regions/" + region + "/subnetworks/" + parts[2]},
		"connectionPreference": vpcOr(values["connectionPreference"], "ACCEPT_AUTOMATIC"),
		"producerAcceptLists":  netAttachList(values["accepted"]), "producerRejectLists": netAttachList(values["rejected"])}
	if _, err := p.call("POST", project, "regions/"+region+"/networkAttachments", nil, body); err != nil {
		return "", err
	}
	return vpcStr(body, "name"), nil
}

func (p computeNetworkAttachmentsProvider) attachment(project string, path []string) (map[string]any, error) {
	if len(path) != 2 {
		return nil, fmt.Errorf("a network attachment is addressed by its region and name, not %v", path)
	}
	return p.call("GET", project, "regions/"+path[0]+"/networkAttachments/"+path[1], nil, nil)
}

func (p computeNetworkAttachmentsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.api() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	a, err := p.attachment(project, path)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	row := netAttachRow(a)
	var props []console.Property
	for _, c := range netAttachColumns() {
		props = append(props, console.Property{Label: c, Value: row.Fields[c]})
	}
	props = append(props, console.Property{Label: "Description", Value: vpcDash(vpcStr(a, "description"))},
		console.Property{Label: "Accepted projects", Value: vpcDash(strings.Join(vpcStrs(a, "producerAcceptLists"), ", "))},
		console.Property{Label: "Rejected projects", Value: vpcDash(strings.Join(vpcStrs(a, "producerRejectLists"), ", "))})
	conns := console.Listing{Columns: []string{"Project", "Status", "IP address", "Subnetwork"}, NameColumn: "Connection", Noun: "connected projects"}
	for _, e := range vmMaps(a, "connectionEndpoints") {
		conns.Items = append(conns.Items, console.Resource{Name: vpcStr(e, "projectIdOrNum") + " " + vpcStr(e, "ipAddress"),
			Fields: map[string]string{"Project": vpcStr(e, "projectIdOrNum"), "Status": pscStatusText(vpcStr(e, "status")),
				"IP address": vpcStr(e, "ipAddress"), "Subnetwork": vpcLast(vpcStr(e, "subnetwork"))}})
	}
	conns.Total = len(conns.Items)
	var subs []string
	for _, s := range vpcStrs(a, "subnetworks") {
		subs = append(subs, vpcLast(s))
	}
	return console.Detail{Title: path[1], Heading: "Network attachment details",
		Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
			{ID: "connections", Label: "Connected projects", Listing: conns}},
		Edit: &console.EditForm{Label: "Edit", Fields: []console.Field{
			{Name: "description", Label: "Description", Type: "text", Default: vpcStr(a, "description")},
			{Name: "subnetwork", Label: "Subnetwork", Type: "text", Default: strings.Join(subs, ","), Help: "A regular subnetwork of the attachment's network and region."},
			{Name: "accepted", Label: "Accepted projects", Type: "text", Default: strings.Join(vpcStrs(a, "producerAcceptLists"), ","), Help: "Project IDs, separated by commas."},
			{Name: "rejected", Label: "Rejected projects", Type: "text", Default: strings.Join(vpcStrs(a, "producerRejectLists"), ","), Help: "Project IDs, separated by commas."},
		}}}, nil
}

func (p computeNetworkAttachmentsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.api() == nil || len(path) != 2 {
		return nil
	}
	if _, err := p.attachment(project, path); err != nil {
		return nil
	}
	return []console.Action{{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick, Confirm: "Delete network attachment " + path[1] + "?", Leaves: true}}
}

func (p computeNetworkAttachmentsProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 2 || action != "delete" {
		return fmt.Errorf("%s is not available here", action)
	}
	_, err := p.call("DELETE", project, "regions/"+path[0]+"/networkAttachments/"+path[1], nil, nil)
	return err
}

func (p computeNetworkAttachmentsProvider) Edit(ctx context.Context, project string, path []string, values map[string]string) error {
	a, err := p.attachment(project, path)
	if err != nil {
		return err
	}
	body := map[string]any{"fingerprint": vpcStr(a, "fingerprint"), "description": strings.TrimSpace(values["description"]),
		"producerAcceptLists": netAttachList(values["accepted"]), "producerRejectLists": netAttachList(values["rejected"])}
	if sub := strings.TrimSpace(values["subnetwork"]); sub != "" {
		body["subnetworks"] = []any{"projects/" + project + "/regions/" + path[0] + "/subnetworks/" + vpcLast(sub)}
	}
	_, err = p.call("PATCH", project, "regions/"+path[0]+"/networkAttachments/"+path[1], nil, body)
	return err
}
