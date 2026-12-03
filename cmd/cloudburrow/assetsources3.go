package main

import (
	"context"
	"net"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/config"
)

// Round 3 of Cloud Asset Inventory's sources (#2366): the asset types of
// served products that rounds 1 and 2 left out, each read through its
// product's own REST API as round 2's are (assetsources2.go), under
// Google's asset types and full resource names
// (https://docs.cloud.google.com/asset-inventory/docs/supported-asset-types
// and .../resource-name-format, read 2026-12-02). Resource Manager's
// TagBinding and Lien are the hierarchy's (assetinventory.go), and Compute
// Engine's firewall policies its source's (assetsources.go).
//
// The types a product serves no collection for answer 404 or 501 and
// contribute nothing until it does: Cloud DNS's server policies (#2350's
// later round), Managed Kafka's Connect clusters (#2358's), Dataform's
// folders and team folders and the Vertex AI collections not listed in
// docs/compatibility.md.

// byNumber is a collection's name with the project by number.
func byNumber(c restCollection) restCollection { c.ByNumber = true; return c }

// idName names an item by its numeric "id" under parent, as Cloud DNS's
// managed zones and policies are in Google's resource name format.
func idName(coll string) func(item map[string]any, parent, _ string) string {
	return func(item map[string]any, parent, _ string) string {
		id := astr(item["id"])
		if id == "" {
			return ""
		}
		return parent + "/" + coll + "/" + id
	}
}

// fieldName names an item by one of its fields under parent: a Cloud
// DNS zone by its name, a response policy by responsePolicyName.
func fieldName(coll, field string) func(item map[string]any, parent, _ string) string {
	return func(item map[string]any, parent, _ string) string {
		v := astr(item[field])
		if v == "" {
			return ""
		}
		return parent + "/" + coll + "/" + v
	}
}

// dnsIDName is a Cloud DNS zone's or server policy's asset name, by its
// numeric "id": projects/{id}/managedZones/{number}, as Google's
// resource name format has it.
func dnsIDName(coll string) func(item map[string]any, name, parentFull, project string) string {
	return func(item map[string]any, _, _, project string) string {
		id := astr(item["id"])
		if id == "" {
			return ""
		}
		return "projects/" + project + "/" + coll + "/" + id
	}
}

// dnsLocatedName is a response policy's or its rule's asset name: the
// project by number and the location global, as Google's resource name
// format has them (projects/{number}/locations/global/responsePolicies/
// {policy}[/rules/{rule}]; the policy's segment is its name, UNVERIFIED,
// re-read 2026-12-02 at https://cloud.google.com/asset-inventory/docs/asset-types: the format says
// RESPONSE_POLICY, not its number).
func dnsLocatedName(_ map[string]any, name, _, project string) string {
	rest, ok := strings.CutPrefix(name, "projects/"+project+"/")
	if !ok {
		return ""
	}
	return projectNumberName(project) + "/locations/global/" + rest
}

// dnsRecordSetName is a record set's path under its zone: rrsets/{name}/
// {type}, as Cloud DNS's v2 paths name one.
func dnsRecordSetName(item map[string]any, parent, _ string) string {
	n, t := astr(item["name"]), astr(item["type"])
	if n == "" || t == "" {
		return ""
	}
	return parent + "/rrsets/" + n + "/" + t
}

// dnsRecordSetAssetName is a record set's asset name: projects/{number}/
// locations/global/managedZones/{zone number}/rrsets/{name}/{type}. Google's
// format names the zone by number and the record set RESOURCE_RECORD_SET;
// that it is {name}/{type}, as Cloud DNS's v2 paths, is UNVERIFIED
// (re-read 2026-12-02 at https://cloud.google.com/asset-inventory/docs/asset-types).
// The zone's number is its asset name's last segment.
func dnsRecordSetAssetName(_ map[string]any, name, parentFull, project string) string {
	_, rr, ok := strings.Cut(name, "/rrsets/")
	if !ok || parentFull == "" {
		return ""
	}
	zone := parentFull[strings.LastIndex(parentFull, "/")+1:]
	return projectNumberName(project) + "/locations/global/managedZones/" + zone + "/rrsets/" + rr
}

// vertexCollections are Vertex AI's asset types, each under
// projects/{number}/locations/{location} (Google's format), whatever the
// local endpoint serves of them.
var vertexCollections = []struct{ kind, path, items string }{
	{"BatchPredictionJob", "batchPredictionJobs", "batchPredictionJobs"},
	{"CachedContent", "cachedContents", "cachedContents"},
	{"CustomJob", "customJobs", "customJobs"},
	{"DataLabelingJob", "dataLabelingJobs", "dataLabelingJobs"},
	{"Dataset", "datasets", "datasets"},
	{"DeploymentResourcePool", "deploymentResourcePools", "deploymentResourcePools"},
	{"Endpoint", "endpoints", "endpoints"},
	{"FeatureGroup", "featureGroups", "featureGroups"},
	{"FeatureOnlineStore", "featureOnlineStores", "featureOnlineStores"},
	{"Featurestore", "featurestores", "featurestores"},
	{"HyperparameterTuningJob", "hyperparameterTuningJobs", "hyperparameterTuningJobs"},
	{"Index", "indexes", "indexes"},
	{"IndexEndpoint", "indexEndpoints", "indexEndpoints"},
	{"MetadataStore", "metadataStores", "metadataStores"},
	{"Model", "models", "models"},
	{"ModelDeploymentMonitoringJob", "modelDeploymentMonitoringJobs", "modelDeploymentMonitoringJobs"},
	{"NasJob", "nasJobs", "nasJobs"},
	{"NotebookExecutionJob", "notebookExecutionJobs", "notebookExecutionJobs"},
	{"NotebookRuntime", "notebookRuntimes", "notebookRuntimes"},
	{"NotebookRuntimeTemplate", "notebookRuntimeTemplates", "notebookRuntimeTemplates"},
	{"PipelineJob", "pipelineJobs", "pipelineJobs"},
	{"ReasoningEngine", "reasoningEngines", "reasoningEngines"},
	{"SpecialistPool", "specialistPools", "specialistPools"},
	{"Tensorboard", "tensorboards", "tensorboards"},
	{"TrainingPipeline", "trainingPipelines", "trainingPipelines"},
	{"TuningJob", "tuningJobs", "tuningJobs"},
}

func vertexTop() []restCollection {
	out := make([]restCollection, 0, len(vertexCollections))
	for _, v := range vertexCollections {
		out = append(out, restCollection{Type: "aiplatform.googleapis.com/" + v.kind, Path: "locations/{loc}/" + v.path, Items: v.items,
			Discovery: "GoogleCloudAiplatformV1" + v.kind, ByNumber: true, NoWildcard: true})
	}
	return out
}

// dataformTeamFolders are a location's team folders, by
// teamFolders:search (path is .../locations/{loc}/teamFolders).
func dataformTeamFolders(ctx context.Context, l *restLister, c restCollection, path string) ([]map[string]any, bool) {
	results, ok := l.listKey(ctx, restCollection{Items: "results", Version: c.Version}, path+":search")
	if !ok {
		return nil, false
	}
	var out []map[string]any
	for _, r := range results {
		if tf, ok := r["teamFolder"].(map[string]any); ok {
			out = append(out, tf)
		}
	}
	return out, true
}

// dataformFolders are a location's folders (path is
// .../locations/{loc}/folders): the user root's, and each team folder's
// and each folder's, at any depth.
func dataformFolders(ctx context.Context, l *restLister, c restCollection, path string) ([]map[string]any, bool) {
	loc := strings.TrimSuffix(path, "/folders")
	q := func(p string) ([]map[string]any, bool) {
		entries, ok := l.listKey(ctx, restCollection{Items: "entries", Version: c.Version}, p)
		var fs []map[string]any
		for _, e := range entries {
			if f, ok := e["folder"].(map[string]any); ok {
				fs = append(fs, f)
			}
		}
		return fs, ok
	}
	queue, ok := q(loc + ":queryUserRootContents")
	if !ok {
		return nil, false
	}
	teams, _ := dataformTeamFolders(ctx, l, c, loc+"/teamFolders")
	for _, tf := range teams {
		if n := astr(tf["name"]); n != "" {
			fs, _ := q(n + ":queryContents") // Google's REST verb for QueryTeamFolderContents
			queue = append(queue, fs...)
		}
	}
	var out []map[string]any
	seen := map[string]bool{}
	for len(queue) > 0 && len(seen) < 10000 {
		f := queue[0]
		queue = queue[1:]
		n := astr(f["name"])
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, f)
		fs, _ := q(n + ":queryFolderContents")
		queue = append(queue, fs...)
	}
	return out, true
}

// dataformBase is Dataform's REST base: gcloud has no Dataform commands,
// so gcloud-setup writes no override for it, and its port is read from
// the instance's configuration.
func (d assetDeps) dataformBase() string {
	if d.cfg == nil {
		return ""
	}
	cfg := *d.cfg
	if !dataformEnabled(cfg) || cfg.Endpoints.Dataform <= 0 {
		return ""
	}
	host := cfg.BindAddress
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(cfg.Endpoints.Dataform))
}

// restAssetSources3 are the round 3 products.
var restAssetSources3 = []restSource{
	{API: "run", Host: "run.googleapis.com", Version: "v1", Top: []restCollection{
		// Cloud Run's v1 (Knative) domain mappings, by location: Google
		// names them projects/{id}/locations/{loc}/domainmappings/{domain}.
		{Type: "run.googleapis.com/DomainMapping", Path: "locations/{loc}/domainmappings", Items: "domainmappings",
			Discovery: "DomainMapping", Knative: true, NoWildcard: true},
	}},
	{API: "iam", Host: "iam.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "iam.googleapis.com/ServiceAccount", Path: "serviceAccounts", Items: "accounts", NotOwned: true, Children: []restCollection{
			{Type: "iam.googleapis.com/ServiceAccountKey", Path: "keys", Items: "keys", Discovery: "ServiceAccountKey", Global: true, Unpaged: true}}},
		{Type: "iam.googleapis.com/WorkloadIdentityPool", Path: "locations/global/workloadIdentityPools", Items: "workloadIdentityPools",
			Discovery: "WorkloadIdentityPool", Children: []restCollection{
				{Type: "iam.googleapis.com/WorkloadIdentityPoolProvider", Path: "providers", Items: "workloadIdentityPoolProviders",
					Discovery: "WorkloadIdentityPoolProvider"}}},
	}},
	{API: "backupdr", Host: "backupdr.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "backupdr.googleapis.com/BackupVault", Path: "locations/{loc}/backupVaults", Items: "backupVaults", Discovery: "BackupVault",
			Children: []restCollection{{Type: "backupdr.googleapis.com/DataSource", Path: "dataSources", Items: "dataSources", Discovery: "DataSource",
				Children: []restCollection{{Type: "backupdr.googleapis.com/Backup", Path: "backups", Items: "backups", Discovery: "Backup"}}}}},
		{Type: "backupdr.googleapis.com/BackupPlan", Path: "locations/{loc}/backupPlans", Items: "backupPlans", Discovery: "BackupPlan",
			Children: []restCollection{{Type: "backupdr.googleapis.com/BackupPlanRevision", Path: "revisions", Items: "backupPlanRevisions",
				Discovery: "BackupPlanRevision"}}},
		{Type: "backupdr.googleapis.com/BackupPlanAssociation", Path: "locations/{loc}/backupPlanAssociations", Items: "backupPlanAssociations",
			Discovery: "BackupPlanAssociation"},
		{Type: "backupdr.googleapis.com/DataSourceReference", Path: "locations/{loc}/dataSourceReferences", Items: "dataSourceReferences",
			Discovery: "DataSourceReference"},
		{Type: "backupdr.googleapis.com/ManagementServer", Path: "locations/{loc}/managementServers", Items: "managementServers",
			Discovery: "ManagementServer"},
	}},
	{API: "developerconnect", Host: "developerconnect.googleapis.com", Version: "v1", Prefix: "/developerconnect", Top: []restCollection{
		{Type: "developerconnect.googleapis.com/Connection", Path: "locations/{loc}/connections", Items: "connections", Discovery: "Connection",
			Children: []restCollection{{Type: "developerconnect.googleapis.com/GitRepositoryLink", Path: "gitRepositoryLinks",
				Items: "gitRepositoryLinks", Discovery: "GitRepositoryLink"}}},
		{Type: "developerconnect.googleapis.com/InsightsConfig", Path: "locations/{loc}/insightsConfigs", Items: "insightsConfigs",
			Discovery: "InsightsConfig"},
	}},
	{API: "dataform", Host: "dataform.googleapis.com", Version: "v1beta1", Base: func(d assetDeps) string { return d.dataformBase() },
		Top: []restCollection{
			{Type: "dataform.googleapis.com/Repository", Path: "locations/{loc}/repositories", Items: "repositories", Discovery: "Repository",
				Children: []restCollection{
					{Type: "dataform.googleapis.com/Workspace", Path: "workspaces", Items: "workspaces", Discovery: "Workspace"},
					{Type: "dataform.googleapis.com/ReleaseConfig", Path: "releaseConfigs", Items: "releaseConfigs", Discovery: "ReleaseConfig"},
					{Type: "dataform.googleapis.com/WorkflowConfig", Path: "workflowConfigs", Items: "workflowConfigs", Discovery: "WorkflowConfig"},
					{Type: "dataform.googleapis.com/CompilationResult", Path: "compilationResults", Items: "compilationResults",
						Discovery: "CompilationResult"},
					{Type: "dataform.googleapis.com/WorkflowInvocation", Path: "workflowInvocations", Items: "workflowInvocations",
						Discovery: "WorkflowInvocation"},
				}},
			// Dataform has no list method of folders or team folders
			// (#2366 round 4): its team folders are found by
			// teamFolders:search, and its folders in the user root's,
			// each team folder's and each folder's contents.
			{Type: "dataform.googleapis.com/Folder", Path: "locations/{loc}/folders", Items: "folders", Discovery: "Folder", Version: "v1",
				Lister: dataformFolders},
			{Type: "dataform.googleapis.com/TeamFolder", Path: "locations/{loc}/teamFolders", Items: "teamFolders", Discovery: "TeamFolder",
				Version: "v1", Lister: dataformTeamFolders},
		}},
	{API: "logging", Host: "logging.googleapis.com", Version: "v2", Top: []restCollection{
		// Round 2's buckets again, for their links.
		{Type: "logging.googleapis.com/LogBucket", Path: "locations/{loc}/buckets", Items: "buckets", NotOwned: true, Children: []restCollection{
			byNumber(restCollection{Type: "logging.googleapis.com/Link", Path: "links", Items: "links", Discovery: "Link"})}},
		byNumber(restCollection{Type: "logging.googleapis.com/SavedQuery", Path: "locations/{loc}/savedQueries", Items: "savedQueries",
			Discovery: "SavedQuery"}),
		byNumber(restCollection{Type: "logging.googleapis.com/RecentQuery", Path: "locations/{loc}/recentQueries", Items: "recentQueries",
			Discovery: "RecentQuery"}),
		byNumber(restCollection{Type: "logging.googleapis.com/Settings", Path: "settings", Discovery: "Settings", Single: true, Global: true}),
	}},
	{API: "dns", Host: "dns.googleapis.com", Version: "v1", Prefix: "/dns", Top: []restCollection{
		// A zone's API paths take its name, its asset name its number
		// (#2366 round 4: its record sets are listed under the name).
		{Type: "dns.googleapis.com/ManagedZone", Path: "managedZones", Items: "managedZones", Discovery: "ManagedZone", Global: true,
			NameOf: fieldName("managedZones", "name"), AssetNameOf: dnsIDName("managedZones"),
			Children: []restCollection{{Type: "dns.googleapis.com/ResourceRecordSet", Path: "rrsets", Items: "rrsets",
				Discovery: "ResourceRecordSet", Global: true, NameOf: dnsRecordSetName, AssetNameOf: dnsRecordSetAssetName}}},
		{Type: "dns.googleapis.com/Policy", Path: "policies", Items: "policies", Discovery: "Policy", Global: true,
			NameOf: fieldName("policies", "name"), AssetNameOf: dnsIDName("policies")},
		{Type: "dns.googleapis.com/ResponsePolicy", Path: "responsePolicies", Items: "responsePolicies", Discovery: "ResponsePolicy",
			Global: true, NameOf: fieldName("responsePolicies", "responsePolicyName"), AssetNameOf: dnsLocatedName,
			Children: []restCollection{{Type: "dns.googleapis.com/ResponsePolicyRule", Path: "rules", Items: "responsePolicyRules",
				Discovery: "ResponsePolicyRule", Global: true, NameOf: fieldName("rules", "ruleName"), AssetNameOf: dnsLocatedName}}},
	}},
	{API: "servicedirectory", Host: "servicedirectory.googleapis.com", Version: "v1", Prefix: "/servicedirectory", Top: []restCollection{
		{Type: "servicedirectory.googleapis.com/Namespace", Path: "locations/{loc}/namespaces", Items: "namespaces", Discovery: "Namespace",
			ByNumber: true, Policy: true, Children: []restCollection{
				{Type: "servicedirectory.googleapis.com/Service", Path: "services", Items: "services", Discovery: "Service", Policy: true,
					Children: []restCollection{{Type: "servicedirectory.googleapis.com/Endpoint", Path: "endpoints", Items: "endpoints",
						Discovery: "Endpoint"}}},
			}},
	}},
	{API: "managedkafka", Host: "managedkafka.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "managedkafka.googleapis.com/Cluster", Path: "locations/{loc}/clusters", Items: "clusters", Discovery: "Cluster"},
		{Type: "managedkafka.googleapis.com/ConnectCluster", Path: "locations/{loc}/connectClusters", Items: "connectClusters",
			Discovery: "ConnectCluster"},
	}},
	{API: "aiplatform", Host: "aiplatform.googleapis.com", Version: "v1", Top: vertexTop()},
}

// registerContainerAssetSources registers the sources of a folder's and
// the organization's resources beside their projects' (#2366): Compute
// Engine's hierarchical firewall policies.
func registerContainerAssetSources(r *assetinv.Registry, d assetDeps) {
	// IAM's workforce pools, their providers and the providers' keys:
	// resources of the organization (#2366 round 4).
	r.Register(assetinv.Source{Service: "iam.googleapis.com", Types: []string{"iam.googleapis.com/WorkforcePool",
		"iam.googleapis.com/WorkforcePoolProvider", "iam.googleapis.com/WorkforcePoolProviderKey"}, Container: d.workforceAssets})
	// Network Security's organization address groups (#2366 round 6).
	r.Register(assetinv.Source{Service: "networksecurity.googleapis.com", Types: []string{"networksecurity.googleapis.com/AddressGroup"},
		Container: d.orgAddressGroupAssets})
	if d.compute == nil {
		return
	}
	r.Register(assetinv.Source{Service: "compute.googleapis.com", Types: []string{"compute.googleapis.com/FirewallPolicy"},
		Container: d.computeContainerAssets})
}

// computeContainerAssets are the hierarchical firewall policies a folder
// or the organization parents, named
// //compute.googleapis.com/locations/global/firewallPolicies/{id}.
func (d assetDeps) computeContainerAssets(_ context.Context, container string) ([]assetinv.Resource, error) {
	api := d.compute.API()
	if api == nil {
		return nil, nil
	}
	var out []assetinv.Resource
	for _, x := range api.HierarchicalFirewallPolicies(container) {
		r := assetinv.Resource{Name: "//compute.googleapis.com/" + x.Rel, AssetType: "compute.googleapis.com/FirewallPolicy",
			Location: "global", Data: x.Data, Version: "v1", DiscoveryName: "FirewallPolicy", DiscoveryURI: discoveryURI("compute", "v1"),
			Parent: "//cloudresourcemanager.googleapis.com/" + container, IAMPolicy: x.Policy}
		r.ParentType = "cloudresourcemanager.googleapis.com/Folder"
		if strings.HasPrefix(container, "organizations/") {
			r.ParentType = "cloudresourcemanager.googleapis.com/Organization"
		}
		out = append(out, r)
	}
	return out, nil
}

// assetConfig is the instance's configuration, for the sources that read
// a port gcloud-setup writes no override for.
func assetConfig(cfg config.Config) *config.Config { return &cfg }

// workforceSource is IAM's REST API, for the workforce pools' listing.
var workforceSource = restSource{API: "iam", Host: "iam.googleapis.com", Version: "v1"}

// workforceAssets are an organization's workforce pools, named
// //iam.googleapis.com/locations/global/workforcePools/{pool}, with their
// providers and the providers' keys: a folder has none (a pool's parent
// is an organization). A deleted pool leaves the list (IAM lists it only
// with showDeleted), and the inventory records its deletion.
func (d assetDeps) workforceAssets(ctx context.Context, container string) ([]assetinv.Resource, error) {
	if !strings.HasPrefix(container, "organizations/") {
		return nil, nil
	}
	base := d.restBase(workforceSource)
	if base == "" {
		return nil, nil
	}
	l := &restLister{d: d, s: workforceSource, base: base}
	pools, _ := l.listKey(ctx, restCollection{Items: "workforcePools", Query: "parent=" + container}, "locations/global/workforcePools")
	var out []assetinv.Resource
	add := func(item map[string]any, typ, discovery, parentFull, parentType string) string {
		name := astr(item["name"])
		if name == "" {
			return ""
		}
		full := "//iam.googleapis.com/" + name
		out = append(out, assetinv.Resource{Name: full, AssetType: typ, Data: item, Version: "v1", DiscoveryName: discovery,
			DiscoveryURI: discoveryURI("iam", "v1"), Location: restLocation(name, "", true), Parent: parentFull, ParentType: parentType})
		return name
	}
	for _, p := range pools {
		pool := add(p, "iam.googleapis.com/WorkforcePool", "WorkforcePool", "//cloudresourcemanager.googleapis.com/"+container,
			"cloudresourcemanager.googleapis.com/Organization")
		if pool == "" {
			continue
		}
		provs, _ := l.listKey(ctx, restCollection{Items: "workforcePoolProviders"}, pool+"/providers")
		for _, pr := range provs {
			prov := add(pr, "iam.googleapis.com/WorkforcePoolProvider", "WorkforcePoolProvider", "//iam.googleapis.com/"+pool,
				"iam.googleapis.com/WorkforcePool")
			if prov == "" {
				continue
			}
			keys, _ := l.listKey(ctx, restCollection{Items: "workforcePoolProviderKeys"}, prov+"/keys")
			for _, k := range keys {
				add(k, "iam.googleapis.com/WorkforcePoolProviderKey", "WorkforcePoolProviderKey", "//iam.googleapis.com/"+prov,
					"iam.googleapis.com/WorkforcePoolProvider")
			}
		}
	}
	return out, l.err
}
