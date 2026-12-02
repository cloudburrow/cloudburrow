package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// Round 2 of Cloud Asset Inventory's sources (#2366): the products served
// over a REST API of their own, each read through that API at the
// instance's own address for it (localAPIs, the bases gcloud-setup points
// gcloud at), so an asset's data is exactly what the product's REST API
// answers, as Google's resource.data is the resource's REST
// representation. The asset types and full resource name formats are
// Google's (https://docs.cloud.google.com/asset-inventory/docs/supported-asset-types
// and .../resource-name-format, read 2026-12-01). A product that is not
// served has no base, and contributes nothing.
//
// A collection under a location is listed at locations/- first, as most of
// Google's APIs accept; an API that refuses the wildcard is listed at each
// location its ListLocations answers, or, where it answers none, at each
// of Google's regions and global.

// restCollection is one collection a REST source lists.
type restCollection struct {
	// Type is the asset type, "secretmanager.googleapis.com/Secret".
	Type string
	// Path is the collection under its parent's name: "secrets",
	// "locations/{loc}/queues", "regions/{loc}/clusters".
	Path string
	// Items is the list response's key for the collection.
	Items string
	// Discovery is the REST schema's name.
	Discovery string
	// NameOf is an item's resource name where it has no "name" (a
	// Dataflow job, a Dataproc cluster); parent is the collection's
	// parent and loc its location.
	NameOf func(item map[string]any, parent, loc string) string
	// Policy is whether the type keeps an allow policy of its own, read
	// through the enforcer's or the in-cluster product's getter.
	Policy bool
	// Query is extra query parameters for the list ("view=FULL").
	Query string
	// Children are collections under each item.
	Children []restCollection
	// Global is the location of an item whose name has none.
	Global bool
	// NoWildcard lists at each location even where locations/- is
	// answered: Cloud Scheduler documents no wildcard, and the instance's
	// answers it with no jobs.
	NoWildcard bool
}

// restSource is one product's REST API.
type restSource struct {
	// API is the gcloud property localAPIs knows it by ("secretmanager").
	API string
	// Host is the full resource names' host, which is the asset type's
	// service except where Google's names differ (Bigtable's are
	// //bigtable.googleapis.com).
	Host string
	// PolicyHost is the host its policy getter is keyed by, "" for Host.
	PolicyHost string
	// Version is the REST version the data is in; DiscoveryAPI the
	// discovery document's API name ("" for API).
	Version, DiscoveryAPI string
	// Top are the collections under projects/{project}.
	Top []restCollection
}

// restAssetSources are the round 2 products.
var restAssetSources = []restSource{
	{API: "secretmanager", Host: "secretmanager.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "secretmanager.googleapis.com/Secret", Path: "secrets", Items: "secrets", Discovery: "Secret", Policy: true, Global: true,
			Children: []restCollection{{Type: "secretmanager.googleapis.com/SecretVersion", Path: "versions", Items: "versions", Discovery: "SecretVersion", Global: true}}},
	}},
	{API: "cloudtasks", Host: "cloudtasks.googleapis.com", Version: "v2", Top: []restCollection{
		{Type: "cloudtasks.googleapis.com/Queue", Path: "locations/{loc}/queues", Items: "queues", Discovery: "Queue", Policy: true},
	}},
	{API: "cloudscheduler", Host: "cloudscheduler.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "cloudscheduler.googleapis.com/Job", Path: "locations/{loc}/jobs", Items: "jobs", Discovery: "Job", NoWildcard: true},
	}},
	{API: "logging", Host: "logging.googleapis.com", Version: "v2", Top: []restCollection{
		{Type: "logging.googleapis.com/LogBucket", Path: "locations/{loc}/buckets", Items: "buckets", Discovery: "LogBucket",
			Children: []restCollection{{Type: "logging.googleapis.com/LogView", Path: "views", Items: "views", Discovery: "LogView", Policy: true}}},
		{Type: "logging.googleapis.com/LogSink", Path: "sinks", Items: "sinks", Discovery: "LogSink", Global: true,
			NameOf: func(item map[string]any, parent, _ string) string { return parent + "/sinks/" + astr(item["name"]) }},
		{Type: "logging.googleapis.com/LogMetric", Path: "metrics", Items: "metrics", Discovery: "LogMetric", Global: true,
			NameOf: func(item map[string]any, parent, _ string) string { return parent + "/metrics/" + astr(item["name"]) }},
	}},
	{API: "spanner", Host: "spanner.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "spanner.googleapis.com/Instance", Path: "instances", Items: "instances", Discovery: "Instance", Policy: true,
			Children: []restCollection{
				{Type: "spanner.googleapis.com/Database", Path: "databases", Items: "databases", Discovery: "Database", Policy: true},
				{Type: "spanner.googleapis.com/Backup", Path: "backups", Items: "backups", Discovery: "Backup", Policy: true},
			}},
	}},
	{API: "bigtableadmin", Host: "bigtable.googleapis.com", PolicyHost: "bigtableadmin.googleapis.com", Version: "v2", Top: []restCollection{
		{Type: "bigtableadmin.googleapis.com/Instance", Path: "instances", Items: "instances", Discovery: "Instance", Policy: true,
			Children: []restCollection{
				{Type: "bigtableadmin.googleapis.com/Cluster", Path: "clusters", Items: "clusters", Discovery: "Cluster",
					Children: []restCollection{{Type: "bigtableadmin.googleapis.com/Backup", Path: "backups", Items: "backups", Discovery: "Backup", Policy: true}}},
				{Type: "bigtableadmin.googleapis.com/Table", Path: "tables", Items: "tables", Discovery: "Table", Policy: true, Query: "view=FULL"},
				{Type: "bigtableadmin.googleapis.com/AppProfile", Path: "appProfiles", Items: "appProfiles", Discovery: "AppProfile"},
			}},
	}},
	{API: "firestore", Host: "firestore.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "firestore.googleapis.com/Database", Path: "databases", Items: "databases", Discovery: "GoogleFirestoreAdminV1Database"},
	}},
	{API: "redis", Host: "redis.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "redis.googleapis.com/Instance", Path: "locations/{loc}/instances", Items: "instances", Discovery: "Instance"},
		{Type: "redis.googleapis.com/Cluster", Path: "locations/{loc}/clusters", Items: "clusters", Discovery: "Cluster"},
	}},
	{API: "memorystore", Host: "memorystore.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "memorystore.googleapis.com/Instance", Path: "locations/{loc}/instances", Items: "instances", Discovery: "Instance"},
	}},
	{API: "dataflow", Host: "dataflow.googleapis.com", Version: "v1b3", Top: []restCollection{
		{Type: "dataflow.googleapis.com/Job", Path: "locations/{loc}/jobs", Items: "jobs", Discovery: "Job",
			NameOf: func(item map[string]any, parent, loc string) string {
				if l := astr(item["location"]); l != "" {
					loc = l
				}
				return parent + "/locations/" + loc + "/jobs/" + astr(item["id"])
			}},
	}},
	{API: "dataproc", Host: "dataproc.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "dataproc.googleapis.com/Cluster", Path: "regions/{loc}/clusters", Items: "clusters", Discovery: "Cluster",
			NameOf: func(item map[string]any, parent, loc string) string {
				return parent + "/regions/" + loc + "/clusters/" + astr(item["clusterName"])
			}},
		{Type: "dataproc.googleapis.com/Job", Path: "regions/{loc}/jobs", Items: "jobs", Discovery: "Job",
			NameOf: func(item map[string]any, parent, loc string) string {
				ref, _ := item["reference"].(map[string]any)
				return parent + "/regions/" + loc + "/jobs/" + astr(ref["jobId"])
			}},
		{Type: "dataproc.googleapis.com/AutoscalingPolicy", Path: "regions/{loc}/autoscalingPolicies", Items: "policies", Discovery: "AutoscalingPolicy"},
		{Type: "dataproc.googleapis.com/WorkflowTemplate", Path: "regions/{loc}/workflowTemplates", Items: "templates", Discovery: "WorkflowTemplate"},
		{Type: "dataproc.googleapis.com/Batch", Path: "locations/{loc}/batches", Items: "batches", Discovery: "Batch"},
	}},
	{API: "alloydb", Host: "alloydb.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "alloydb.googleapis.com/Cluster", Path: "locations/{loc}/clusters", Items: "clusters", Discovery: "Cluster",
			Children: []restCollection{{Type: "alloydb.googleapis.com/Instance", Path: "instances", Items: "instances", Discovery: "Instance"}}},
		{Type: "alloydb.googleapis.com/Backup", Path: "locations/{loc}/backups", Items: "backups", Discovery: "Backup"},
	}},
	{API: "file", Host: "file.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "file.googleapis.com/Instance", Path: "locations/{loc}/instances", Items: "instances", Discovery: "Instance",
			Children: []restCollection{{Type: "file.googleapis.com/Snapshot", Path: "snapshots", Items: "snapshots", Discovery: "Snapshot"}}},
		{Type: "file.googleapis.com/Backup", Path: "locations/{loc}/backups", Items: "backups", Discovery: "Backup"},
	}},
	{API: "artifactregistry", Host: "artifactregistry.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "artifactregistry.googleapis.com/Repository", Path: "locations/{loc}/repositories", Items: "repositories", Discovery: "Repository", Policy: true,
			Children: []restCollection{{Type: "artifactregistry.googleapis.com/DockerImage", Path: "dockerImages", Items: "dockerImages", Discovery: "DockerImage"}}},
	}},
	{API: "cloudfunctions", Host: "cloudfunctions.googleapis.com", Version: "v2", Top: []restCollection{
		{Type: "cloudfunctions.googleapis.com/Function", Path: "locations/{loc}/functions", Items: "functions", Discovery: "Function", Policy: true},
	}},
	{API: "cloudbuild", Host: "cloudbuild.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "cloudbuild.googleapis.com/BuildTrigger", Path: "locations/{loc}/triggers", Items: "triggers", Discovery: "BuildTrigger",
			NameOf: func(item map[string]any, parent, loc string) string {
				if n := astr(item["resourceName"]); n != "" {
					return n
				}
				return parent + "/locations/" + loc + "/triggers/" + astr(item["id"])
			}},
	}},
	{API: "monitoring", Host: "monitoring.googleapis.com", Version: "v3", Top: []restCollection{
		{Type: "monitoring.googleapis.com/AlertPolicy", Path: "alertPolicies", Items: "alertPolicies", Discovery: "AlertPolicy", Global: true},
	}},
	{API: "datamigration", Host: "datamigration.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "datamigration.googleapis.com/ConnectionProfile", Path: "locations/{loc}/connectionProfiles", Items: "connectionProfiles", Discovery: "ConnectionProfile"},
		{Type: "datamigration.googleapis.com/MigrationJob", Path: "locations/{loc}/migrationJobs", Items: "migrationJobs", Discovery: "MigrationJob"},
	}},
	{API: "securesourcemanager", Host: "securesourcemanager.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "securesourcemanager.googleapis.com/Instance", Path: "locations/{loc}/instances", Items: "instances", Discovery: "Instance", Policy: true},
		{Type: "securesourcemanager.googleapis.com/Repository", Path: "locations/{loc}/repositories", Items: "repositories", Discovery: "Repository", Policy: true},
	}},
	{API: "workflows", Host: "workflows.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "workflows.googleapis.com/Workflow", Path: "locations/{loc}/workflows", Items: "workflows", Discovery: "Workflow"},
	}},
	{API: "eventarc", Host: "eventarc.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "eventarc.googleapis.com/Trigger", Path: "locations/{loc}/triggers", Items: "triggers", Discovery: "Trigger"},
		{Type: "eventarc.googleapis.com/Channel", Path: "locations/{loc}/channels", Items: "channels", Discovery: "Channel"},
	}},
	{API: "privateca", Host: "privateca.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "privateca.googleapis.com/CaPool", Path: "locations/{loc}/caPools", Items: "caPools", Discovery: "CaPool", Policy: true,
			Children: []restCollection{
				{Type: "privateca.googleapis.com/CertificateAuthority", Path: "certificateAuthorities", Items: "certificateAuthorities", Discovery: "CertificateAuthority"},
				{Type: "privateca.googleapis.com/Certificate", Path: "certificates", Items: "certificates", Discovery: "Certificate"},
			}},
		{Type: "privateca.googleapis.com/CertificateTemplate", Path: "locations/{loc}/certificateTemplates", Items: "certificateTemplates", Discovery: "CertificateTemplate", Policy: true},
	}},
	{API: "apphub", Host: "apphub.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "apphub.googleapis.com/Application", Path: "locations/{loc}/applications", Items: "applications", Discovery: "Application",
			Children: []restCollection{
				{Type: "apphub.googleapis.com/Service", Path: "services", Items: "services", Discovery: "Service"},
				{Type: "apphub.googleapis.com/Workload", Path: "workloads", Items: "workloads", Discovery: "Workload"},
			}},
		{Type: "apphub.googleapis.com/ServiceProjectAttachment", Path: "locations/{loc}/serviceProjectAttachments", Items: "serviceProjectAttachments", Discovery: "ServiceProjectAttachment"},
	}},
	{API: "parametermanager", Host: "parametermanager.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "parametermanager.googleapis.com/Parameter", Path: "locations/{loc}/parameters", Items: "parameters", Discovery: "Parameter",
			Children: []restCollection{{Type: "parametermanager.googleapis.com/ParameterVersion", Path: "versions", Items: "parameterVersions", Discovery: "ParameterVersion"}}},
	}},
	{API: "run", Host: "run.googleapis.com", Version: "v2", Top: []restCollection{
		{Type: "run.googleapis.com/Job", Path: "locations/{loc}/jobs", Items: "jobs", Discovery: "GoogleCloudRunV2Job", Children: []restCollection{
			{Type: "run.googleapis.com/Execution", Path: "executions", Items: "executions", Discovery: "GoogleCloudRunV2Execution"}}},
	}},
	{API: "cloudkms", Host: "cloudkms.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "cloudkms.googleapis.com/KeyHandle", Path: "locations/{loc}/keyHandles", Items: "keyHandles", Discovery: "KeyHandle"},
	}},
}

// restTypes are the asset types a REST source lists, each collection's
// with its children's, but only those keep reports (the round 1 sources
// report Cloud Run's jobs, so this one keeps only their executions).
func (s restSource) types() []string {
	var out []string
	var walk func([]restCollection)
	walk = func(cs []restCollection) {
		for _, c := range cs {
			if !restOwned(c.Type) {
				walk(c.Children)
				continue
			}
			out = append(out, c.Type)
			walk(c.Children)
		}
	}
	walk(s.Top)
	return out
}

// restOwned is whether a REST source reports a type: Cloud Run's jobs
// are round 1's (assetsources.go), listed here only to reach their
// executions.
func restOwned(t string) bool { return t != "run.googleapis.com/Job" }

// restAssetsTimeout bounds one list request.
const restAssetsTimeout = 20 * time.Second

// restLister lists one source's assets of one project.
type restLister struct {
	d    assetDeps
	s    restSource
	base string
	// locs are the locations to list, read once, nil until needed.
	locs []string
}

func (d assetDeps) restAssets(s restSource) func(ctx context.Context, project string) []assetinv.Resource {
	return func(ctx context.Context, project string) []assetinv.Resource {
		if d.local == nil {
			return nil
		}
		base := strings.TrimSuffix(d.local(s.API), "/")
		if base == "" {
			return nil
		}
		l := &restLister{d: d, s: s, base: base}
		var out []assetinv.Resource
		parent := "projects/" + project
		for _, c := range s.Top {
			out = append(out, l.collection(ctx, project, parent, "", c)...)
		}
		return out
	}
}

// collection lists c under parent (a project, or a resource's name).
func (l *restLister) collection(ctx context.Context, project, parent, parentFull string, c restCollection) []assetinv.Resource {
	if !strings.Contains(c.Path, "{loc}") {
		return l.items(ctx, project, parent, parentFull, "", c, parent+"/"+c.Path)
	}
	if !c.NoWildcard {
		if out, ok := l.listKey(ctx, parent+"/"+strings.ReplaceAll(c.Path, "{loc}", "-"), c.Items); ok {
			return l.wrap(ctx, project, parent, parentFull, "", c, out)
		}
	}
	var out []assetinv.Resource
	for _, loc := range l.locations(ctx, project) {
		out = append(out, l.items(ctx, project, parent, parentFull, loc, c, parent+"/"+strings.ReplaceAll(c.Path, "{loc}", loc))...)
	}
	return out
}

func (l *restLister) items(ctx context.Context, project, parent, parentFull, loc string, c restCollection, path string) []assetinv.Resource {
	items, ok := l.listKey(ctx, path, c.Items)
	if !ok {
		return nil
	}
	return l.wrap(ctx, project, parent, parentFull, loc, c, items)
}

// wrap makes each item an asset, and lists its children.
func (l *restLister) wrap(ctx context.Context, project, parent, parentFull, loc string, c restCollection, items []map[string]any) []assetinv.Resource {
	var out []assetinv.Resource
	for _, item := range items {
		name := astr(item["name"])
		if c.NameOf != nil {
			name = c.NameOf(item, parent, loc)
		}
		if name == "" {
			continue
		}
		full := "//" + l.s.Host + "/" + name
		if restOwned(c.Type) {
			r := assetinv.Resource{Name: full, AssetType: c.Type, Data: item, Version: l.s.Version, DiscoveryName: c.Discovery,
				DiscoveryURI: discoveryURI(l.discoveryAPI(), l.s.Version), Location: restLocation(name, loc, c.Global),
				Parent: parentFull}
			if parentFull != "" {
				r.ParentType = parentType(l.s, parentFull)
			}
			if c.Policy {
				r.IAMPolicy = l.policy(ctx, name)
			}
			out = append(out, r)
		}
		for _, ch := range c.Children {
			out = append(out, l.collection(ctx, project, name, full, ch)...)
		}
	}
	return out
}

func (l *restLister) discoveryAPI() string {
	if l.s.DiscoveryAPI != "" {
		return l.s.DiscoveryAPI
	}
	return l.s.API
}

// parentType is the asset type of a parent the source listed.
func parentType(s restSource, full string) string {
	name := strings.TrimPrefix(full, "//"+s.Host+"/")
	parts := strings.Split(name, "/")
	if len(parts) < 2 {
		return ""
	}
	coll := parts[len(parts)-2]
	var find func([]restCollection) string
	find = func(cs []restCollection) string {
		for _, c := range cs {
			p := c.Path
			if i := strings.LastIndex(p, "/"); i >= 0 {
				p = p[i+1:]
			}
			if p == coll {
				return c.Type
			}
			if t := find(c.Children); t != "" {
				return t
			}
		}
		return ""
	}
	return find(s.Top)
}

// restLocation is an item's location: its name's, the location it was
// listed in, or global.
func restLocation(name, loc string, global bool) string {
	if l := assetLocation(name); l != "" {
		return l
	}
	if _, rest, ok := strings.Cut(name, "/regions/"); ok {
		r, _, _ := strings.Cut(rest, "/")
		return r
	}
	if loc != "" && loc != "-" {
		return loc
	}
	if global {
		return "global"
	}
	return ""
}

func (l *restLister) policy(ctx context.Context, name string) *iampolicy.Stored {
	host := l.s.PolicyHost
	if host == "" {
		host = l.s.Host
	}
	if p, ok := l.d.out.remotePolicy(ctx, host, name); ok {
		return p
	}
	return l.d.policyOf(ctx, host, name)
}

// locations are where a project's location collections are listed: its
// ListLocations answer, or Google's regions and global.
func (l *restLister) locations(ctx context.Context, project string) []string {
	if l.locs != nil {
		return l.locs
	}
	if items, ok := l.listKey(ctx, "projects/"+project+"/locations", "locations"); ok && len(items) > 0 {
		for _, it := range items {
			if id := astr(it["locationId"]); id != "" {
				l.locs = append(l.locs, id)
			}
		}
	}
	if len(l.locs) == 0 {
		l.locs = append(append([]string{}, locations.Regions...), "global")
	}
	return l.locs
}

// listKey is every page of a list at path, the items under key.
func (l *restLister) listKey(ctx context.Context, path, key string) ([]map[string]any, bool) {
	var out []map[string]any
	token := ""
	for page := 0; page < 1000; page++ {
		u := l.base + "/" + l.s.Version + "/" + path
		q := url.Values{}
		q.Set("pageSize", "1000")
		if token != "" {
			q.Set("pageToken", token)
		}
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + q.Encode()
		var body map[string]any
		if !restGet(ctx, u, &body) {
			return nil, false
		}
		list, _ := body[key].([]any)
		for _, x := range list {
			if m, ok := x.(map[string]any); ok {
				out = append(out, m)
			}
		}
		token = astr(body["nextPageToken"])
		if token == "" {
			break
		}
	}
	return out, true
}

// restGet is a GET of the instance's own API: it carries no bearer token,
// so it is served as the instance's own account, with every permission.
func restGet(ctx context.Context, u string, out any) bool {
	ctx, cancel := context.WithTimeout(ctx, restAssetsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return false
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out) == nil
}

func registerRESTAssetSources(r *assetinv.Registry, d assetDeps) {
	if d.local == nil {
		return
	}
	for _, s := range restAssetSources {
		r.Register(assetinv.Source{Service: s.Host, Types: s.types(), List: d.restAssets(s)})
	}
}
