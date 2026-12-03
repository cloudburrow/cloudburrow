package main

// The Backup and DR page's own actions (#1536), on no vault: Find protected
// resources (resourceBackupConfigs.fetch with gcloud's filter and order, of
// the project, or of a folder or the organization: every project under it),
// Show trial, Subscribe to trial and End trial (getTrial, trial.subscribe,
// trial.end), and Check Assured Workloads (managementServers.msComplianceMetadata).

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
)

var bdrTrialLocations = []string{"us", "eu", "asia"}

// overviewActions are the Overview page's own actions (#1844), which were
// the Backup and DR page's (#1536).
func (backupDRProvider) overviewActions(project string) []console.Action {
	if project == "" {
		return nil
	}
	trialLoc := console.Field{Name: "location", Label: "Location", Type: "select", Required: true, Options: bdrTrialLocations,
		Help: "A Backup and DR trial is per multi-region: us, eu or asia."}
	return []console.Action{
		{ID: "protected", Label: "Find protected resources", Fields: []console.Field{
			{Name: "location", Label: "Region", Type: "text", Required: true, Default: "us-central1", Help: "A region, or - for every region."},
			{Name: "filter", Label: "Filter", Type: "text",
				Help: `As gcloud backup-dr resource-backup-config list takes it: target_resource_display_name="db" AND vaulted=true; ` +
					"the keys are target_resource_display_name, target_resource_type, backup_configured, vaulted, " +
					"backup_configs_details.backup_config_source_display_name and backup_configs_details.type."},
			{Name: "order", Label: "Order by name", Type: "select", Options: []string{"ascending", "descending"}, Default: "ascending"},
			{Name: "scope", Label: "Folder or organization", Type: "text",
				Help: "Blank for this project; folders/{number} for every project under that folder and its subfolders, or " +
					resourcemanager.OrganizationName + " for every project under the organization."}}},
		{ID: "trial", Label: "Show trial", Fields: []console.Field{trialLoc}},
		{ID: "subscribetrial", Label: "Subscribe to trial", Confirm: "A project subscribes to a Backup and DR trial once; it lasts 30 days.",
			Fields: []console.Field{trialLoc}},
		{ID: "endtrial", Label: "End trial", Confirm: "An ended trial cannot be subscribed to again.", Fields: []console.Field{trialLoc,
			{Name: "reason", Label: "Reason", Type: "select", Required: true, Options: []string{"MOVE_TO_PAID", "DISCONTINUED"}}}},
		{ID: "compliance", Label: "Check Assured Workloads", Fields: []console.Field{
			{Name: "location", Label: "Region", Type: "text", Required: true, Default: "us-central1"}}},
		// The management server (#1524): Google's "Set up the management
		// console" step; CloudBurrow keeps the record and runs no console.
		{ID: "msshow", Label: "Show management server", Fields: []console.Field{
			{Name: "location", Label: "Region", Type: "text", Required: true, Default: "-", Help: "A region, or - for every region."}}},
		{ID: "mscreate", Label: "Set up management server", Fields: []console.Field{
			{Name: "id", Label: "Name", Type: "text", Required: true, Help: "Lowercase letters, digits and hyphens; it can't be changed later."},
			{Name: "location", Label: "Region", Type: "text", Required: true, Default: "us-central1"},
			{Name: "network", Label: "Network", Type: "text", Default: "default",
				Help: "A VPC network of this project, peered by private services access: it needs a private services access connection (VPC network > Private services access); blank for none."}}},
		{ID: "msdelete", Label: "Delete management server", Confirm: "The management server's record is deleted.", Fields: []console.Field{
			{Name: "id", Label: "Name", Type: "text", Required: true},
			{Name: "location", Label: "Region", Type: "text", Required: true, Default: "us-central1"}}},
		// Google's default backup plan of a resource type (#1524),
		// serviceConfig.initialize.
		{ID: "defaultplan", Label: "Apply default backup plan", Fields: []console.Field{
			{Name: "type", Label: "Resource type", Type: "select", Required: true, Options: []string{"compute.googleapis.com/Instance",
				"sqladmin.googleapis.com/Instance", "alloydb.googleapis.com/Cluster", "file.googleapis.com/Instance"}},
			{Name: "location", Label: "Backup vault location", Type: "text", Required: true, Default: "us-central1",
				Help: "A region, or for Cloud SQL the multi-region us, eu or asia."},
			{Name: "planlocation", Label: "Backup plan region", Type: "text",
				Help: "Required for a multi-region vault: the region the plan protects."},
			{Name: "edition", Label: "Cloud SQL edition", Type: "select", Options: []string{"", "ENTERPRISE", "ENTERPRISE_PLUS"},
				Help: "Required for Cloud SQL instances, ignored otherwise."}}},
	}
}

// ActAtResult implements console.ResultActor: the list screen's actions
// answer with rows; a vault's and a data source's go to ActAt.
func (p backupDRProvider) ActAtResult(ctx context.Context, project string, path []string, action string, v map[string]string) (*console.Listing, error) {
	if len(path) > 0 {
		return nil, p.ActAt(ctx, project, path, action, v)
	}
	if project == "" {
		return nil, errors.New("choose a project first")
	}
	loc := "/v1/projects/" + project + "/locations/" + url.PathEscape(v["location"])
	switch action {
	case "protected":
		q := url.Values{}
		if f := strings.TrimSpace(v["filter"]); f != "" {
			q.Set("filter", f)
		}
		if v["order"] == "descending" {
			q.Set("orderBy", "target_resource_display_name desc")
		}
		l := &console.Listing{Columns: []string{"Project", "Type", "Backup configured", "Vaulted", "Backup configs"}, NameColumn: "Resource",
			Noun: "protected resources", Note: "resourceBackupConfigs.fetch: each Cloud SQL instance of the region and how it is backed up."}
		parent := loc
		if scope := strings.Trim(strings.TrimSpace(v["scope"]), "/"); scope != "" {
			kind, id, _ := strings.Cut(scope, "/")
			if (kind != "folders" && kind != "organizations") || id == "" || strings.Contains(id, "/") {
				return nil, errors.New("the folder or organization is folders/{number} or organizations/{number}")
			}
			parent = "/v1/" + kind + "/" + url.PathEscape(id) + "/locations/" + url.PathEscape(v["location"])
			l.Note = "resourceBackupConfigs.fetch of " + scope + ": each Cloud SQL instance of the region, in every project under it, and how it is backed up."
		}
		for token := ""; ; {
			if token != "" {
				q.Set("pageToken", token)
			}
			out, err := p.call(ctx, p.bdr, http.MethodGet, parent+"/resourceBackupConfigs:fetch?"+q.Encode(), nil)
			if err != nil {
				return nil, err
			}
			for _, x := range bdrItems(out, "resourceBackupConfigs") {
				var cfgs []string
				for _, d := range bdrItems(x, "backupConfigsDetails") {
					cfgs = append(cfgs, str(d, "type")+" "+str(d, "backupConfigSourceDisplayName"))
				}
				proj, _, _ := strings.Cut(strings.TrimPrefix(str(x, "name"), "projects/"), "/")
				l.Items = append(l.Items, console.Resource{Name: str(x, "targetResourceDisplayName"), Fields: map[string]string{
					"Project": proj, "Type": str(x, "targetResourceType"), "Backup configured": boolText(x["backupConfigured"]),
					"Vaulted": boolText(x["vaulted"]), "Backup configs": strings.Join(cfgs, "; ")}})
			}
			if token = str(out, "nextPageToken"); token == "" {
				break
			}
		}
		l.Total = len(l.Items)
		return l, nil
	case "trial", "subscribetrial", "endtrial":
		var out map[string]any
		var err error
		switch action {
		case "trial":
			out, err = p.get(ctx, strings.TrimPrefix(loc, "/v1/")+"/trial")
		case "subscribetrial":
			out, err = p.call(ctx, p.bdr, http.MethodPost, loc+"/trial:subscribe", map[string]any{})
		default:
			out, err = p.call(ctx, p.bdr, http.MethodPost, loc+"/trial:end", map[string]any{"endReason": v["reason"]})
		}
		if err != nil {
			return nil, err
		}
		// The state is a column too: an action's result table shows the
		// columns, not a row's status (#1592).
		return &console.Listing{Columns: []string{"State", "Started", "Ends", "End reason"}, NameColumn: "Trial", Noun: "trials", Total: 1,
			Items: []console.Resource{{Name: str(out, "name"), Status: str(out, "state"), Fields: map[string]string{
				"State": str(out, "state"), "Started": str(out, "startTime"), "Ends": str(out, "endTime"), "End reason": str(out, "endReason")}}}}, nil
	case "compliance":
		out, err := p.call(ctx, p.bdr, http.MethodPost, loc+"/managementServers:msComplianceMetadata", map[string]any{"projectId": project})
		if err != nil {
			return nil, err
		}
		return &console.Listing{Columns: []string{"Assured Workloads"}, NameColumn: "Project", Noun: "projects", Total: 1,
			Note:  "managementServers.msComplianceMetadata: whether the project is an Assured Workloads project; CloudBurrow runs no Assured Workloads.",
			Items: []console.Resource{{Name: project, Fields: map[string]string{"Assured Workloads": boolText(out["isAssuredWorkload"])}}}}, nil
	case "msshow", "mscreate", "msdelete":
		return p.managementServerAction(ctx, project, action, v)
	case "defaultplan":
		body := map[string]any{"resourceType": v["type"]}
		if pl := strings.TrimSpace(v["planlocation"]); pl != "" {
			body["backupPlanLocation"] = pl
		}
		if v["type"] == "sqladmin.googleapis.com/Instance" && v["edition"] != "" {
			body["cloudSqlInstanceInitializationConfig"] = map[string]any{"edition": v["edition"]}
		}
		op, err := p.call(ctx, p.bdr, http.MethodPost, loc+"/serviceConfig:initialize", body)
		if err != nil {
			return nil, err
		}
		if e, _ := op["error"].(map[string]any); e != nil {
			return nil, errors.New(str(e, "message"))
		}
		resp, _ := op["response"].(map[string]any)
		return &console.Listing{Columns: []string{"Backup vault"}, NameColumn: "Backup plan", Noun: "backup plans", Total: 1,
			Note:  "serviceConfig.initialize: Google's default backup plan of the resource type, daily between 00:00 and 06:00, and its vault.",
			Items: []console.Resource{{Name: str(resp, "backupPlanName"), Fields: map[string]string{"Backup vault": str(resp, "backupVaultName")}}}}, nil
	}
	return nil, errors.New("unknown action " + action)
}

// managementServerAction shows, sets up or deletes the project's
// management server (#1524).
func (p backupDRProvider) managementServerAction(ctx context.Context, project, action string, v map[string]string) (*console.Listing, error) {
	base := "/v1/projects/" + project + "/locations/"
	switch action {
	case "mscreate":
		body := map[string]any{"type": "BACKUP_RESTORE"}
		if n := strings.TrimSpace(v["network"]); n != "" {
			if !strings.Contains(n, "/") {
				n = "projects/" + project + "/global/networks/" + n
			}
			body["networks"] = []any{map[string]any{"network": n, "peeringMode": "PRIVATE_SERVICE_ACCESS"}}
		}
		op, err := p.call(ctx, p.bdr, http.MethodPost, base+url.PathEscape(v["location"])+"/managementServers?managementServerId="+
			url.QueryEscape(strings.TrimSpace(v["id"])), body)
		if err == nil {
			if e, _ := op["error"].(map[string]any); e != nil {
				err = errors.New(str(e, "message"))
			}
		}
		if err != nil {
			return nil, err
		}
	case "msdelete":
		if _, err := p.call(ctx, p.bdr, http.MethodDelete, base+url.PathEscape(v["location"])+"/managementServers/"+
			url.PathEscape(strings.TrimSpace(v["id"])), nil); err != nil {
			return nil, err
		}
	}
	listLoc := "-"
	if action == "msshow" && strings.TrimSpace(v["location"]) != "" {
		listLoc = strings.TrimSpace(v["location"])
	}
	out, err := p.call(ctx, p.bdr, http.MethodGet, base+url.PathEscape(listLoc)+"/managementServers", nil)
	if err != nil {
		return nil, err
	}
	l := &console.Listing{Columns: []string{"Region", "Type", "State", "Network", "Management console"}, NameColumn: "Management server",
		Noun: "management servers", Note: "The management server's record; its management console (Google's AGM) is not run locally."}
	for _, x := range bdrItems(out, "managementServers") {
		parts := strings.Split(str(x, "name"), "/")
		nets := []string{}
		for _, n := range bdrItems(x, "networks") {
			nets = append(nets, str(n, "network"))
		}
		uri, _ := x["managementUri"].(map[string]any)
		l.Items = append(l.Items, console.Resource{Name: parts[len(parts)-1], Status: str(x, "state"), Fields: map[string]string{
			"Region": parts[3], "Type": str(x, "type"), "State": str(x, "state"), "Network": strings.Join(nets, ", "),
			"Management console": str(uri, "webUi")}})
	}
	l.Total = len(l.Items)
	return l, nil
}

func boolText(v any) string {
	if b, _ := v.(bool); b {
		return "Yes"
	}
	return "No"
}
