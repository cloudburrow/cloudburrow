package main

import (
	"context"
	"encoding/json"
	"fmt"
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
	// AssetName, when set, is the asset's name for an item whose REST
	// name (NameOf's, which its children are listed under) differs from
	// Google's resource name format: Cloud DNS's record sets and
	// response policies, named under locations/global (#2350, round 5).
	AssetName func(name string) string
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
	// answers it with no jobs; Certificate Authority Service's answers it
	// with nothing (#2366).
	NoWildcard bool
	// NotOwned lists the collection only to reach its children: its own
	// type is another source's (Cloud Run's jobs, IAM's service accounts).
	NotOwned bool
	// Unpaged lists in one call with no page parameters, which the
	// method refuses (IAM's serviceAccounts.keys.list).
	Unpaged bool
	// NoPageSize pages by pageToken alone: the method has no page size,
	// and an unknown parameter is refused (Bigtable's instances.list and
	// clusters.list).
	NoPageSize bool
	// ByNumber names the item's project by number, as Google's resource
	// name format does for the type (Service Directory's namespaces,
	// Logging's and Vertex AI's resources).
	ByNumber bool
	// Knative is a Kubernetes-style list: its items under "items", each
	// named by metadata.name, paged by limit and continue (Cloud Run's v1
	// domain mappings).
	Knative bool
	// Single is a singleton, not a collection: Path is the resource
	// (Logging's settings).
	Single bool
	// Version is the REST version of this collection where it differs
	// from its source's (Dataform's v1beta1 types beside v1).
	Version string
	// AssetNameOf is the item's asset name (without the //host/) where
	// it differs from the name its API's paths use, which its children
	// are listed under: Cloud DNS names a zone by its number in the asset
	// name, by its name in the API's paths (#2366 round 4). parentFull is
	// the parent's full asset name, project the project's ID.
	AssetNameOf func(item map[string]any, name, parentFull, project string) string
	// Lister lists the collection at path (Path with its location) where
	// the API has no list method of the collection: Dataform's folders
	// and team folders, found by its search and query methods. It is
	// called at each location, never at locations/-.
	Lister func(ctx context.Context, l *restLister, c restCollection, path string) ([]map[string]any, bool)
	// Keep is whether an item listed is an asset: Spanner's own instance
	// configurations, not Google's; a transfer job not deleted; a Google
	// channel configuration that was set (#2366 round 6). nil keeps all.
	Keep func(item map[string]any) bool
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
	// Prefix is the path the product is served under on its port, as
	// gcloud-setup's override names it ("/developerconnect"): the
	// products that share Cloud Run's or Compute Engine's port.
	Prefix string
	// Base is the product's REST base where gcloud-setup writes none
	// (Dataform, which gcloud has no commands for): its config port.
	Base func(d assetDeps) string
	// Top are the collections under projects/{project}.
	Top []restCollection
	// Locations are where its location collections are listed, where
	// the API has no ListLocations (BigQuery sharing): nil asks the API.
	Locations func() []string
}

// restAssetSources are the round 2 products.
var restAssetSources = []restSource{
	{API: "secretmanager", Host: "secretmanager.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "secretmanager.googleapis.com/Secret", Path: "secrets", Items: "secrets", Discovery: "Secret", Policy: true, Global: true,
			Children: []restCollection{{Type: "secretmanager.googleapis.com/SecretVersion", Path: "versions", Items: "versions", Discovery: "SecretVersion", Global: true}}},
	}},
	{API: "cloudtasks", Host: "cloudtasks.googleapis.com", Version: "v2", Top: []restCollection{
		// Google names queues by project number (#2366).
		{Type: "cloudtasks.googleapis.com/Queue", Path: "locations/{loc}/queues", Items: "queues", Discovery: "Queue", Policy: true, ByNumber: true},
	}},
	{API: "cloudscheduler", Host: "cloudscheduler.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "cloudscheduler.googleapis.com/Job", Path: "locations/{loc}/jobs", Items: "jobs", Discovery: "Job", NoWildcard: true},
	}},
	{API: "logging", Host: "logging.googleapis.com", Version: "v2", Top: []restCollection{
		// Google names Logging's assets by project number (#2366).
		{Type: "logging.googleapis.com/LogBucket", Path: "locations/{loc}/buckets", Items: "buckets", Discovery: "LogBucket", ByNumber: true,
			Children: []restCollection{{Type: "logging.googleapis.com/LogView", Path: "views", Items: "views", Discovery: "LogView", Policy: true,
				ByNumber: true}}},
		{Type: "logging.googleapis.com/LogSink", Path: "sinks", Items: "sinks", Discovery: "LogSink", Global: true, ByNumber: true,
			NameOf: func(item map[string]any, parent, _ string) string { return parent + "/sinks/" + astr(item["name"]) }},
		{Type: "logging.googleapis.com/LogMetric", Path: "metrics", Items: "metrics", Discovery: "LogMetric", Global: true, ByNumber: true,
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
		{Type: "bigtableadmin.googleapis.com/Instance", Path: "instances", Items: "instances", Discovery: "Instance", Policy: true, NoPageSize: true,
			Children: []restCollection{
				{Type: "bigtableadmin.googleapis.com/Cluster", Path: "clusters", Items: "clusters", Discovery: "Cluster", NoPageSize: true,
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
	{API: "memorystore", Host: "memorystore.googleapis.com", Version: "v1", Prefix: "/memorystore", Top: []restCollection{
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
		// Dataproc has no "-" region or location: a list at one answers
		// nothing (Google's refuses it), so each is listed by location.
		{Type: "dataproc.googleapis.com/Cluster", Path: "regions/{loc}/clusters", Items: "clusters", Discovery: "Cluster", NoWildcard: true,
			NameOf: func(item map[string]any, parent, loc string) string {
				return parent + "/regions/" + loc + "/clusters/" + astr(item["clusterName"])
			}},
		{Type: "dataproc.googleapis.com/Job", Path: "regions/{loc}/jobs", Items: "jobs", Discovery: "Job", NoWildcard: true,
			NameOf: func(item map[string]any, parent, loc string) string {
				ref, _ := item["reference"].(map[string]any)
				return parent + "/regions/" + loc + "/jobs/" + astr(ref["jobId"])
			}},
		{Type: "dataproc.googleapis.com/AutoscalingPolicy", Path: "regions/{loc}/autoscalingPolicies", Items: "policies", Discovery: "AutoscalingPolicy", NoWildcard: true},
		{Type: "dataproc.googleapis.com/WorkflowTemplate", Path: "regions/{loc}/workflowTemplates", Items: "templates", Discovery: "WorkflowTemplate", NoWildcard: true},
		{Type: "dataproc.googleapis.com/Batch", Path: "locations/{loc}/batches", Items: "batches", Discovery: "Batch", NoWildcard: true},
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
	{API: "securesourcemanager", Host: "securesourcemanager.googleapis.com", Version: "v1", Prefix: "/securesourcemanager", Top: []restCollection{
		{Type: "securesourcemanager.googleapis.com/Instance", Path: "locations/{loc}/instances", Items: "instances", Discovery: "Instance", Policy: true},
		{Type: "securesourcemanager.googleapis.com/Repository", Path: "locations/{loc}/repositories", Items: "repositories", Discovery: "Repository", Policy: true},
	}},
	{API: "workflows", Host: "workflows.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "workflows.googleapis.com/Workflow", Path: "locations/{loc}/workflows", Items: "workflows", Discovery: "Workflow"},
	}},
	{API: "eventarc", Host: "eventarc.googleapis.com", Version: "v1", Prefix: "/eventarc", Top: []restCollection{
		{Type: "eventarc.googleapis.com/Trigger", Path: "locations/{loc}/triggers", Items: "triggers", Discovery: "Trigger"},
		{Type: "eventarc.googleapis.com/Channel", Path: "locations/{loc}/channels", Items: "channels", Discovery: "Channel"},
	}},
	{API: "privateca", Host: "privateca.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "privateca.googleapis.com/CaPool", Path: "locations/{loc}/caPools", Items: "caPools", Discovery: "CaPool", Policy: true, NoWildcard: true,
			Children: []restCollection{
				{Type: "privateca.googleapis.com/CertificateAuthority", Path: "certificateAuthorities", Items: "certificateAuthorities", Discovery: "CertificateAuthority"},
				{Type: "privateca.googleapis.com/Certificate", Path: "certificates", Items: "certificates", Discovery: "Certificate"},
			}},
		{Type: "privateca.googleapis.com/CertificateTemplate", Path: "locations/{loc}/certificateTemplates", Items: "certificateTemplates", Discovery: "CertificateTemplate", Policy: true, NoWildcard: true},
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
		{Type: "run.googleapis.com/Job", Path: "locations/{loc}/jobs", Items: "jobs", Discovery: "GoogleCloudRunV2Job", NotOwned: true, Children: []restCollection{
			{Type: "run.googleapis.com/Execution", Path: "executions", Items: "executions", Discovery: "GoogleCloudRunV2Execution"}}},
	}},
	{API: "cloudkms", Host: "cloudkms.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "cloudkms.googleapis.com/KeyHandle", Path: "locations/{loc}/keyHandles", Items: "keyHandles", Discovery: "KeyHandle"},
	}},
}

// types are the asset types a REST source lists, each collection's with
// its children's, but only those it owns.
func (s restSource) types() []string {
	var out []string
	var walk func([]restCollection)
	walk = func(cs []restCollection) {
		for _, c := range cs {
			if !c.NotOwned {
				out = append(out, c.Type)
			}
			walk(c.Children)
		}
	}
	walk(s.Top)
	return out
}

// restAssetsTimeout bounds one list request.
const restAssetsTimeout = 20 * time.Second

// restLister lists one source's assets of one project.
type restLister struct {
	d    assetDeps
	s    restSource
	base string
	// locs are the locations to list, read once, nil until needed.
	locs []string
	// err is the first request that failed: a transport error, a 5xx
	// other than 501, or a timeout. A 4xx or a 501 is an answer (the
	// collection is not there, or not served), so it lists nothing and
	// is no failure.
	err error
}

// restBase is a source's REST base on this instance, "" when its
// product is not served.
func (d assetDeps) restBase(s restSource) string {
	if s.Base != nil {
		return strings.TrimSuffix(s.Base(d), "/")
	}
	if d.local == nil {
		return ""
	}
	base := strings.TrimSuffix(d.local(s.API), "/")
	if base == "" {
		return ""
	}
	return base + s.Prefix
}

func (d assetDeps) restAssets(s restSource) func(ctx context.Context, project string) ([]assetinv.Resource, error) {
	return func(ctx context.Context, project string) ([]assetinv.Resource, error) {
		base := d.restBase(s)
		if base == "" {
			return nil, nil
		}
		l := &restLister{d: d, s: s, base: base}
		var out []assetinv.Resource
		parent := "projects/" + project
		for _, c := range s.Top {
			out = append(out, l.collection(ctx, project, parent, "", c)...)
		}
		return out, l.err
	}
}

// collection lists c under parent (a project, or a resource's name).
func (l *restLister) collection(ctx context.Context, project, parent, parentFull string, c restCollection) []assetinv.Resource {
	if c.Single && strings.Contains(c.Path, "{loc}") {
		// A singleton per location (Eventarc's Google channel
		// configuration): read at each location.
		var out []assetinv.Resource
		for _, loc := range l.locations(ctx, project) {
			var item map[string]any
			if l.get(ctx, l.url(c, parent+"/"+strings.ReplaceAll(c.Path, "{loc}", loc), nil), &item) {
				out = append(out, l.wrap(ctx, project, parent, parentFull, loc, c, []map[string]any{item})...)
			}
		}
		return out
	}
	if c.Single {
		var item map[string]any
		if !l.get(ctx, l.url(c, parent+"/"+c.Path, nil), &item) {
			return nil
		}
		return l.wrap(ctx, project, parent, parentFull, "", c, []map[string]any{item})
	}
	if !strings.Contains(c.Path, "{loc}") {
		return l.items(ctx, project, parent, parentFull, "", c, parent+"/"+c.Path)
	}
	if !c.NoWildcard && c.Lister == nil {
		if out, ok := l.listKey(ctx, c, parent+"/"+strings.ReplaceAll(c.Path, "{loc}", "-")); ok {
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
	list := l.listKey
	if c.Lister != nil {
		list = func(ctx context.Context, c restCollection, path string) ([]map[string]any, bool) {
			return c.Lister(ctx, l, c, path)
		}
	}
	items, ok := list(ctx, c, path)
	if !ok {
		return nil
	}
	return l.wrap(ctx, project, parent, parentFull, loc, c, items)
}

// wrap makes each item an asset, and lists its children.
func (l *restLister) wrap(ctx context.Context, project, parent, parentFull, loc string, c restCollection, items []map[string]any) []assetinv.Resource {
	var out []assetinv.Resource
	version := l.s.Version
	if c.Version != "" {
		version = c.Version
	}
	for _, item := range items {
		if c.Keep != nil && !c.Keep(item) {
			continue
		}
		name := astr(item["name"])
		if c.Knative {
			md, _ := item["metadata"].(map[string]any)
			name = ""
			if n := astr(md["name"]); n != "" {
				labels, _ := md["labels"].(map[string]any)
				if l := astr(labels["cloud.googleapis.com/location"]); l != "" {
					loc = l
				}
				name = parent + "/locations/" + loc + "/" + c.Items + "/" + n
			}
		}
		if c.NameOf != nil {
			name = c.NameOf(item, parent, loc)
		}
		if name == "" {
			continue
		}
		assetName := name
		if c.AssetName != nil {
			assetName = c.AssetName(name)
		}
		if c.ByNumber {
			assetName = projectByNumber(assetName, project)
		}
		if c.AssetNameOf != nil {
			if assetName = c.AssetNameOf(item, name, parentFull, project); assetName == "" {
				continue
			}
		}
		full := "//" + l.s.Host + "/" + assetName
		if !c.NotOwned {
			r := assetinv.Resource{Name: full, AssetType: c.Type, Data: item, Version: version, DiscoveryName: c.Discovery,
				DiscoveryURI: discoveryURI(l.discoveryAPI(), version), Location: restLocation(assetName, loc, c.Global),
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

// projectByNumber is name with its leading projects/{id} by number.
func projectByNumber(name, project string) string {
	rest, ok := strings.CutPrefix(name, "projects/"+project+"/")
	if !ok {
		return name
	}
	return projectNumberName(project) + "/" + rest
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
	if l.s.Locations != nil {
		l.locs = l.s.Locations()
		return l.locs
	}
	if items, ok := l.listKey(ctx, restCollection{Items: "locations"}, "projects/"+project+"/locations"); ok && len(items) > 0 {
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

// url is a request's URL: the collection's version, path and query.
func (l *restLister) url(c restCollection, path string, extra url.Values) string {
	version := l.s.Version
	if c.Version != "" {
		version = c.Version
	}
	u := l.base + "/" + version + "/" + path
	q := url.Values{}
	if c.Query != "" {
		q, _ = url.ParseQuery(c.Query)
	}
	for k, v := range extra {
		q[k] = v
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// listKey is every page of c's list at path.
func (l *restLister) listKey(ctx context.Context, c restCollection, path string) ([]map[string]any, bool) {
	var out []map[string]any
	token := ""
	key := c.Items
	if c.Knative {
		key = "items"
	}
	for page := 0; page < 1000; page++ {
		q := url.Values{}
		if c.Knative {
			q.Set("limit", "500")
			if token != "" {
				q.Set("continue", token)
			}
		} else if !c.Unpaged {
			if !c.NoPageSize {
				q.Set("pageSize", "1000")
			}
			if token != "" {
				q.Set("pageToken", token)
			}
		}
		var body map[string]any
		if !l.get(ctx, l.url(c, path, q), &body) {
			return nil, false
		}
		list, _ := body[key].([]any)
		for _, x := range list {
			if m, ok := x.(map[string]any); ok {
				out = append(out, m)
			}
		}
		if c.Knative {
			md, _ := body["metadata"].(map[string]any)
			token = astr(md["continue"])
		} else {
			token = astr(body["nextPageToken"])
		}
		if token == "" {
			break
		}
	}
	return out, true
}

// get is restGet, keeping the first failure.
func (l *restLister) get(ctx context.Context, u string, out any) bool {
	ok, err := restGet(ctx, u, out)
	if err != nil && l.err == nil {
		l.err = err
	}
	return ok
}

// restGet is a GET of the instance's own API: it carries no bearer token,
// so it is served as the instance's own account, with every permission.
// ok is a 200 with a body read; err is a failure to get an answer (a
// transport error, a timeout, a 5xx other than 501 Not Implemented).
func restGet(ctx context.Context, u string, out any) (ok bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, restAssetsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode >= 500 && resp.StatusCode != http.StatusNotImplemented {
			return false, fmt.Errorf("GET %s: %s", u, resp.Status)
		}
		return false, nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out); err != nil {
		return false, fmt.Errorf("GET %s: %w", u, err)
	}
	return true, nil
}

func registerRESTAssetSources(r *assetinv.Registry, d assetDeps) {
	for _, s := range append(append(append(append([]restSource(nil), restAssetSources...), restAssetSources3...), restAssetSources5...), restAssetSources6...) {
		r.Register(assetinv.Source{Service: s.Host, Types: s.types(), ListErr: d.restAssets(s)})
	}
}
