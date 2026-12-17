package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// computeReservationsProvider is Compute Engine > Reservations (#3053), as
// Google documents its console (compute/docs/instances/reservations-single-project,
// reservations-shared, reservations-modify, reservations-delete, read
// 2026-12-16): the On-demand reservations list; Create reservation (Name,
// Region and Zone, Share type Local or Shared with Add projects, Google
// Cloud services' Share reservation, Use with VM instance: Use reservation
// automatically or Select specific reservation, Number of VM instances,
// the VMs' machine type or instance template, Auto-delete); a
// reservation's page with Resize, Edit (the shared projects), Edit service
// sharing settings, Edit auto-delete time, the consumption type and
// Delete. Future reservations, commitments and group placement policies
// are not served (UNVERIFIED, re-read 2026-12-16: the list's columns
// besides Name, Assured count and Linked commitment are not published in
// docs.cloud.google.com/compute/docs/instances/reservations-view; these
// follow its gcloud list's NAME, IN_USE_COUNT, COUNT, ZONE, SHARE_TYPE).
type computeReservationsProvider struct{ computeScreen }

func (computeReservationsProvider) ID() string    { return "compute-reservations" }
func (computeReservationsProvider) Title() string { return "Reservations" }

// The choices of Google's Create reservation.
const (
	resUseAuto     = "Use reservation automatically"
	resUseSpecific = "Select specific reservation"
	resShareLocal  = "Local"
	resShareShared = "Shared"
	resSrcMachine  = "Specify machine type"
	resSrcTemplate = "Use instance template"
	resSvcShare    = "Share reservation"
	resSvcNoShare  = "Don't share reservation"
)

func (p computeReservationsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Zone", "Machine type", "In use", "Total VMs", "Share type", "Consumption", "Auto-delete time", "Creation time"},
		Noun: "reservations", AlwaysStatus: true,
		Note: "A reservation here is accounting: VMs that match it consume it while they run, and nothing is held back on this machine."}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Reservations are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	m, err := p.call("GET", project, "aggregated/reservations", nil, nil)
	if err != nil {
		return listing, err
	}
	for _, o := range aggregatedItems(m, "reservations") {
		t := []string{vpcLast(vpcStr(o, "zone")), vpcStr(o, "name")}
		sr := vmMap(o, "specificReservation")
		listing.Items = append(listing.Items, console.Resource{Name: vpcStr(o, "name"), Status: vpcStr(o, "status"), Opens: t, Target: t,
			Actions: reservationActions(o, false),
			Fields: map[string]string{"Zone": t[0], "Machine type": reservationMachine(o), "In use": vpcStr(sr, "inUseCount"),
				"Total VMs": vpcStr(sr, "count"), "Share type": reservationShareText(o), "Consumption": reservationConsumptionText(o),
				"Auto-delete time": vpcDash(vpcStr(o, "deleteAtTime")), "Creation time": vpcStr(o, "creationTimestamp")}})
	}
	sort.Slice(listing.Items, func(i, j int) bool { return listing.Items[i].Name < listing.Items[j].Name })
	listing.Total = len(listing.Items)
	return listing, nil
}

func reservationMachine(o map[string]any) string {
	sr := vmMap(o, "specificReservation")
	if t := vpcStr(sr, "sourceInstanceTemplate"); t != "" {
		return "Template " + vpcLast(t)
	}
	return vpcLast(vpcStr(vmMap(sr, "instanceProperties"), "machineType"))
}

func reservationShareText(o map[string]any) string {
	ss := vmMap(o, "shareSettings")
	switch vpcStr(ss, "shareType") {
	case "SPECIFIC_PROJECTS":
		return resShareShared
	case "ORGANIZATION":
		return "Organization"
	}
	return resShareLocal
}

func reservationProjects(o map[string]any) []string {
	var out []string
	for k := range vmMap(vmMap(o, "shareSettings"), "projectMap") {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func reservationConsumptionText(o map[string]any) string {
	if o["specificReservationRequired"] == true {
		return "Specific"
	}
	return "Automatic"
}

func reservationActions(o map[string]any, onPage bool) []console.Action {
	sr := vmMap(o, "specificReservation")
	svc := resSvcNoShare
	if vpcStr(vmMap(o, "reservationSharingPolicy"), "serviceShareType") == "ALLOW_ALL" {
		svc = resSvcShare
	}
	use := resUseAuto
	if o["specificReservationRequired"] == true {
		use = resUseSpecific
	}
	acts := []console.Action{
		{ID: "resize", Label: "Resize", Submit: "Resize", Fields: []console.Field{
			{Name: "count", Label: "Number of VM instances", Type: "text", Required: true, Pattern: `^[0-9]{1,4}$`, Default: vpcStr(sr, "count"),
				Help: "1 to 1000. A specifically targeted reservation can't be made smaller than the VMs consuming it."}}},
	}
	if vpcStr(vmMap(o, "shareSettings"), "shareType") == "SPECIFIC_PROJECTS" {
		acts = append(acts, console.Action{ID: "projects", Label: "Edit", Submit: "Save", Fields: []console.Field{
			{Name: "projects", Label: "Selected projects", Type: "text", Required: true, Default: strings.Join(reservationProjects(o), ", "),
				Help: "Comma-separated project IDs of the owner's organization, 1 to 100: a project taken out stops consuming the reservation."}}})
	}
	acts = append(acts,
		console.Action{ID: "servicesharing", Label: "Edit service sharing settings", Submit: "Save", Fields: []console.Field{
			{Name: "share", Label: "Reservation sharing", Type: "radio", Default: svc, Options: []string{resSvcShare, resSvcNoShare},
				Help: "Whether Google Cloud services such as Vertex AI may use the reservation."}}},
		console.Action{ID: "consumption", Label: "Edit use with VM instance", Submit: "Save", Fields: []console.Field{
			{Name: "use", Label: "Use with VM instance", Type: "radio", Default: use, Options: []string{resUseAuto, resUseSpecific},
				Help: "Stop, suspend or delete the VMs consuming the reservation first."}}},
		console.Action{ID: "autodelete", Label: "Edit auto-delete time", Submit: "Save", Fields: []console.Field{
			{Name: "enable", Label: "Enable auto-delete", Type: "checkbox", Default: fmt.Sprint(vpcStr(o, "deleteAtTime") != "")},
			{Name: "at", Label: "Auto-delete time", Type: "text", ShowWhen: "enable", Default: vpcStr(o, "deleteAtTime"),
				Help: "An RFC 3339 time in the future, such as 2027-01-31T00:00:00Z."}}},
		console.Action{ID: "delete", Label: "Delete", Destructive: true, Leaves: onPage, ConfirmStyle: console.DeleteConfirmClick,
			Confirm: "Delete reservation " + vpcStr(o, "name") + "? VMs consuming it keep running, on demand."})
	return acts
}

func (computeReservationsProvider) CreateOnPage() bool   { return true }
func (computeReservationsProvider) CreateTitle() string  { return "Create a reservation" }
func (computeReservationsProvider) CreateLayout() string { return console.CreateLayoutPage }

func (p computeReservationsProvider) CreateForm() (string, []console.Field) {
	return "Create reservation", p.reservationFields(nil)
}

func (p computeReservationsProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	if p.api() == nil || project == "" {
		return p.reservationFields(nil)
	}
	var tpls []string
	if l, err := p.list(project, "global/instanceTemplates"); err == nil {
		for _, o := range l {
			tpls = append(tpls, vpcStr(o, "name"))
		}
	}
	sort.Strings(tpls)
	return p.reservationFields(tpls)
}

func (p computeReservationsProvider) reservationFields(templates []string) []console.Field {
	return []console.Field{
		{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		vmZoneField("zone"),
		{Name: "shareType", Label: "Share type", Type: "radio", Default: resShareLocal, Options: []string{resShareLocal, resShareShared},
			Help: "A shared reservation's project must be allowed by the organization policy compute.sharedReservationsOwnerProjects."},
		{Name: "projects", Label: "Projects", Type: "text", ShowWhen: "shareType=" + resShareShared,
			Help: "Add projects: comma-separated project IDs of this project's organization, 1 to 100."},
		{Name: "serviceShare", Label: "Google Cloud services", Type: "radio", Default: resSvcNoShare, Options: []string{resSvcShare, resSvcNoShare}},
		{Name: "use", Label: "Use with VM instance", Type: "radio", Default: resUseAuto, Options: []string{resUseAuto, resUseSpecific},
			Help: "Automatically: matching VMs consume it. Specific: only VMs that name it do."},
		{Name: "count", Label: "Number of VM instances", Type: "text", Required: true, Default: "1", Pattern: `^[0-9]{1,4}$`, Help: "1 to 1000."},
		{Name: "source", Label: "Resource details", Type: "radio", Default: resSrcMachine, Options: []string{resSrcMachine, resSrcTemplate}},
		{Name: "machineType", Label: "Machine type", Type: "select", Default: "e2-medium", Options: machineTypeNames(),
			VisibleWhen: map[string]string{"source": resSrcMachine}},
		selectOrText(console.Field{Name: "template", Label: "Instance template", VisibleWhen: map[string]string{"source": resSrcTemplate}},
			templates, "A global instance template's name: none exists yet."),
		{Name: "autoDelete", Label: "Enable auto-delete", Type: "checkbox"},
		{Name: "deleteAt", Label: "Auto-delete time", Type: "text", ShowWhen: "autoDelete",
			Help: "An RFC 3339 time in the future, such as 2027-01-31T00:00:00Z."},
	}
}

func projectMapOf(list string) map[string]any {
	pm := map[string]any{}
	for _, e := range vpcList(list) {
		id := strings.TrimSpace(e.(string))
		if id != "" {
			pm[id] = map[string]any{"projectId": id}
		}
	}
	return pm
}

func (p computeReservationsProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	name := strings.TrimSpace(v["name"])
	zone := strings.TrimSpace(vpcOr(v["zone"], defaultZone))
	sr := map[string]any{"count": strings.TrimSpace(vpcOr(v["count"], "1"))}
	if v["source"] == resSrcTemplate {
		t := strings.TrimSpace(v["template"])
		if t == "" {
			return "", errors.New("choose an instance template")
		}
		sr["sourceInstanceTemplate"] = "global/instanceTemplates/" + t
	} else {
		sr["instanceProperties"] = map[string]any{"machineType": vpcOr(v["machineType"], "e2-medium")}
	}
	b := map[string]any{"name": name, "specificReservation": sr, "specificReservationRequired": v["use"] == resUseSpecific}
	if d := strings.TrimSpace(v["description"]); d != "" {
		b["description"] = d
	}
	if v["shareType"] == resShareShared {
		b["shareSettings"] = map[string]any{"shareType": "SPECIFIC_PROJECTS", "projectMap": projectMapOf(v["projects"])}
	}
	if v["serviceShare"] == resSvcShare {
		b["reservationSharingPolicy"] = map[string]any{"serviceShareType": "ALLOW_ALL"}
	}
	if v["autoDelete"] == "true" {
		b["deleteAtTime"] = strings.TrimSpace(v["deleteAt"])
	}
	if _, err := p.call("POST", project, "zones/"+zone+"/reservations", nil, b); err != nil {
		return "", err
	}
	return name, nil
}

func (p computeReservationsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.api() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	if len(path) != 2 {
		return console.DeeperThan(2, path), nil
	}
	o, err := p.call("GET", project, "zones/"+path[0]+"/reservations/"+path[1], nil, nil)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	sr := vmMap(o, "specificReservation")
	ip := vmMap(sr, "instanceProperties")
	svc := "Don't share"
	if vpcStr(vmMap(o, "reservationSharingPolicy"), "serviceShareType") == "ALLOW_ALL" {
		svc = "Share"
	}
	consumers := p.reservationConsumers(project, vpcStr(o, "selfLink"))
	return console.Detail{Title: path[1], Heading: "Reservation details",
		Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{
			{Heading: "Basic information", Properties: []console.Property{
				{Label: "Name", Value: path[1]}, {Label: "Description", Value: vpcDash(vpcStr(o, "description"))},
				{Label: "Status", Value: vpcStr(o, "status")}, {Label: "Zone", Value: path[0]},
				{Label: "Creation time", Value: vpcStr(o, "creationTimestamp")},
				{Label: "Use with VM instance", Value: map[bool]string{true: "Select specific reservation", false: "Use reservation automatically"}[o["specificReservationRequired"] == true]},
				{Label: "Auto-delete time", Value: vpcDash(vpcStr(o, "deleteAtTime"))}}},
			{Heading: "Sharing", Properties: []console.Property{
				{Label: "Share type", Value: reservationShareText(o)},
				{Label: "Selected projects", Value: vpcDash(strings.Join(reservationProjects(o), ", "))},
				{Label: "Share with other Google Cloud services", Value: svc}}},
			{Heading: "Resource details", Properties: []console.Property{
				{Label: "Number of VM instances", Value: vpcStr(sr, "count")}, {Label: "VMs in use", Value: vpcStr(sr, "inUseCount")},
				{Label: "Machine type", Value: vpcDash(vpcLast(vpcStr(ip, "machineType")))},
				{Label: "Instance template", Value: vpcDash(vpcLast(vpcStr(sr, "sourceInstanceTemplate")))},
				{Label: "Minimum CPU platform", Value: vpcDash(vpcStr(ip, "minCpuPlatform"))},
				{Label: "VMs consuming it", Value: vpcDash(strings.Join(consumers, ", "))}}},
		}}}}, nil
}

// reservationConsumers are the project's instances consuming rel.
func (p computeReservationsProvider) reservationConsumers(project, rel string) []string {
	m, err := p.call("GET", project, "aggregated/instances", nil, nil)
	if err != nil {
		return nil
	}
	var out []string
	for _, o := range aggregatedItems(m, "instances") {
		if r := vpcStr(vmMap(vmMap(o, "resourceStatus"), "reservationConsumptionInfo"), "consumedReservation"); r != "" && strings.HasSuffix(rel, r) {
			out = append(out, vpcStr(o, "name"))
		}
	}
	sort.Strings(out)
	return out
}

func (p computeReservationsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.api() == nil || len(path) != 2 {
		return nil
	}
	o, err := p.call("GET", project, "zones/"+path[0]+"/reservations/"+path[1], nil, nil)
	if err != nil {
		return nil
	}
	return reservationActions(o, true)
}

func (p computeReservationsProvider) ActAt(ctx context.Context, project string, path []string, action string, v map[string]string) error {
	if len(path) != 2 {
		return fmt.Errorf("%s is not available here", action)
	}
	base := "zones/" + path[0] + "/reservations/" + path[1]
	update := func(paths []string, body map[string]any) error {
		_, err := p.call("PATCH", project, base, map[string][]string{"paths": paths}, body)
		return err
	}
	switch action {
	case "delete":
		_, err := p.call("DELETE", project, base, nil, nil)
		return err
	case "resize":
		_, err := p.call("POST", project, base+"/resize", nil, map[string]any{"specificSkuCount": strings.TrimSpace(v["count"])})
		return err
	case "projects":
		o, err := p.call("GET", project, base, nil, nil)
		if err != nil {
			return err
		}
		want := projectMapOf(v["projects"])
		var paths []string
		for k := range want {
			paths = append(paths, "shareSettings.projectMap."+k)
		}
		for _, k := range reservationProjects(o) {
			if _, keep := want[k]; !keep {
				paths = append(paths, "shareSettings.projectMap."+k)
			}
		}
		sort.Strings(paths)
		if len(paths) == 0 {
			return nil
		}
		return update(paths, map[string]any{"shareSettings": map[string]any{"projectMap": want}})
	case "servicesharing":
		t := "DISALLOW_ALL"
		if v["share"] == resSvcShare {
			t = "ALLOW_ALL"
		}
		return update([]string{"reservationSharingPolicy.serviceShareType"}, map[string]any{"reservationSharingPolicy": map[string]any{"serviceShareType": t}})
	case "consumption":
		return update([]string{"specificReservationRequired"}, map[string]any{"specificReservationRequired": v["use"] == resUseSpecific})
	case "autodelete":
		if v["enable"] != "true" {
			return update([]string{"deleteAtTime", "deleteAfterDuration"}, map[string]any{})
		}
		return update([]string{"deleteAtTime"}, map[string]any{"deleteAtTime": strings.TrimSpace(v["at"])})
	}
	return fmt.Errorf("%s is not available here", action)
}
