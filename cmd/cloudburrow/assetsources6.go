package main

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// Round 6 of Cloud Asset Inventory's sources (#2366): the served
// products' types round 5 left without one. Their asset types and full
// resource name formats are Google's
// (https://docs.cloud.google.com/asset-inventory/docs/supported-asset-types
// and .../resource-name-format, read 2026-12-02):
//
//   - Spanner's InstanceConfig (projects/PROJECT_ID/instanceConfigs/C) and
//     InstancePartition (.../instances/I/instancePartitions/P);
//   - Document AI's Processor and ProcessorVersion, by project number;
//   - Vertex AI Workbench's notebooks.googleapis.com/Instance;
//   - Cloud Build's Build (projects/PROJECT_NUMBER/locations/L/builds/B);
//   - Storage Transfer's TransferJob (projects/PROJECT_NUMBER/transferJobs/J);
//   - Eventarc's GoogleChannelConfig (projects/PROJECT_ID/locations/L/googleChannelConfig);
//   - Network Connectivity's Hub, Spoke, InternalRange and
//     PolicyBasedRoute, whose methods answer UNIMPLEMENTED here: the
//     source lists nothing until they are served;
//   - GKE Hub's Membership and Feature (#2357 round 5's API);
//   - an organization's address groups (organizations/O/locations/L/addressGroups/N),
//     beside round 5's projects';
//   - Cloud SQL's Backup (//cloudsql.googleapis.com/projects/PROJECT_ID/backups/B),
//     in the Cloud SQL source (assetsources.go).

// documentAILocations are Document AI's locations: its processors are
// made in us and eu only (docAITypes), and its API has no locations/-.
func documentAILocations() []string { return []string{"us", "eu"} }

// spannerOwnConfig keeps the project's own instance configurations:
// ListInstanceConfigs also answers Google's, which are no project's
// resources (UNVERIFIED, re-read 2026-12-02: the supported asset types
// page lists the type without saying which configurations it reports).
func spannerOwnConfig(item map[string]any) bool { return astr(item["configType"]) == "USER_MANAGED" }

// transferJobLive drops a deleted transfer job, which transferJobs.list
// still answers for a while as Google's does.
func transferJobLive(item map[string]any) bool { return astr(item["status"]) != "DELETED" }

// channelConfigSet keeps a location's Google channel configuration once
// it was set: one never set is answered with its name alone, at every
// location (UNVERIFIED, re-read 2026-12-02: Google does not say which
// locations' configurations the inventory reports).
func channelConfigSet(item map[string]any) bool { return astr(item["updateTime"]) != "" }

// transferJobs lists a project's transfer jobs: transferJobs.list takes the
// project in its JSON filter, not in the path.
func transferJobs(ctx context.Context, l *restLister, c restCollection, path string) ([]map[string]any, bool) {
	project := strings.TrimSuffix(strings.TrimPrefix(path, "projects/"), "/transferJobs")
	filter, _ := json.Marshal(map[string]string{"projectId": project})
	c.Query = "filter=" + string(filter)
	return l.listKey(ctx, c, "transferJobs")
}

// transferJobAsset names a job (transferJobs/J) under its project's number.
func transferJobAsset(_ map[string]any, name, _, project string) string {
	return projectNumberName(project) + "/" + name
}

// restAssetSources6 are the round 6 products.
var restAssetSources6 = []restSource{
	{API: "spanner", Host: "spanner.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "spanner.googleapis.com/InstanceConfig", Path: "instanceConfigs", Items: "instanceConfigs", Discovery: "InstanceConfig",
			Keep: spannerOwnConfig},
		// The instance is round 2's; its partitions are listed here.
		{Type: "spanner.googleapis.com/Instance", Path: "instances", Items: "instances", NotOwned: true, Children: []restCollection{
			{Type: "spanner.googleapis.com/InstancePartition", Path: "instancePartitions", Items: "instancePartitions",
				Discovery: "InstancePartition"}}},
	}},
	{API: "documentai", Host: "documentai.googleapis.com", Version: "v1", Locations: documentAILocations,
		Base: terraformAttrBase("document_ai_custom_endpoint"), Top: []restCollection{
			// Google names processors and their versions by project number.
			{Type: "documentai.googleapis.com/Processor", Path: "locations/{loc}/processors", Items: "processors",
				Discovery: "GoogleCloudDocumentaiV1Processor", ByNumber: true, NoWildcard: true, Children: []restCollection{
					{Type: "documentai.googleapis.com/ProcessorVersion", Path: "processorVersions", Items: "processorVersions",
						Discovery: "GoogleCloudDocumentaiV1ProcessorVersion", ByNumber: true}}},
		}},
	{API: "notebooks", Host: "notebooks.googleapis.com", Version: "v2", Base: terraformAttrBase("workbench_custom_endpoint"),
		Top: []restCollection{
			{Type: "notebooks.googleapis.com/Instance", Path: "locations/{loc}/instances", Items: "instances", Discovery: "Instance"},
		}},
	{API: "cloudbuild", Host: "cloudbuild.googleapis.com", Version: "v1", Top: []restCollection{
		// projects/P/builds is every location's; each build's name has
		// its location. Google names builds by project number.
		{Type: "cloudbuild.googleapis.com/Build", Path: "builds", Items: "builds", Discovery: "Build", ByNumber: true},
	}},
	{API: "transfer", Host: "storagetransfer.googleapis.com", Version: "v1", Top: []restCollection{
		{Type: "storagetransfer.googleapis.com/TransferJob", Path: "transferJobs", Items: "transferJobs", Discovery: "TransferJob",
			Global: true, Lister: transferJobs, AssetNameOf: transferJobAsset, Keep: transferJobLive},
	}},
	{API: "eventarc", Host: "eventarc.googleapis.com", Version: "v1", Prefix: "/eventarc", Top: []restCollection{
		{Type: "eventarc.googleapis.com/GoogleChannelConfig", Path: "locations/{loc}/googleChannelConfig", Single: true,
			Discovery: "GoogleChannelConfig", Keep: channelConfigSet},
	}},
	{API: "networkconnectivity", Host: "networkconnectivity.googleapis.com", Version: "v1",
		Base: terraformAttrBase("network_connectivity_custom_endpoint"), Top: []restCollection{
			{Type: "networkconnectivity.googleapis.com/Hub", Path: "locations/global/hubs", Items: "hubs", Discovery: "Hub", Policy: true},
			{Type: "networkconnectivity.googleapis.com/Spoke", Path: "locations/{loc}/spokes", Items: "spokes", Discovery: "Spoke", Policy: true},
			{Type: "networkconnectivity.googleapis.com/InternalRange", Path: "locations/{loc}/internalRanges", Items: "internalRanges",
				Discovery: "InternalRange"},
			{Type: "networkconnectivity.googleapis.com/PolicyBasedRoute", Path: "locations/global/policyBasedRoutes",
				Items: "policyBasedRoutes", Discovery: "PolicyBasedRoute", Policy: true},
		}},
	{API: "gkehub", Host: "gkehub.googleapis.com", Version: "v1", Prefix: "/gkehub", Top: []restCollection{
		{Type: "gkehub.googleapis.com/Membership", Path: "locations/{loc}/memberships", Items: "resources", Discovery: "Membership"},
		{Type: "gkehub.googleapis.com/Feature", Path: "locations/{loc}/features", Items: "resources", Discovery: "Feature"},
	}},
}

// orgAddressGroupSource is Network Security's REST API, for an
// organization's address groups.
var orgAddressGroupSource = restSource{API: "networksecurity", Host: "networksecurity.googleapis.com", Version: "v1",
	Base: terraformAttrBase("network_security_custom_endpoint")}

// orgAddressGroupAssets are an organization's address groups, named
// //networksecurity.googleapis.com/organizations/O/locations/L/addressGroups/N:
// a folder has none.
func (d assetDeps) orgAddressGroupAssets(ctx context.Context, container string) ([]assetinv.Resource, error) {
	if !strings.HasPrefix(container, "organizations/") {
		return nil, nil
	}
	base := d.restBase(orgAddressGroupSource)
	if base == "" {
		return nil, nil
	}
	l := &restLister{d: d, s: orgAddressGroupSource, base: base}
	c := restCollection{Type: "networksecurity.googleapis.com/AddressGroup", Items: "addressGroups", Discovery: "AddressGroup", Policy: true}
	items, ok := l.listKey(ctx, c, container+"/locations/-/addressGroups")
	if !ok {
		for _, loc := range append(append([]string{}, locations.Regions...), "global") {
			more, _ := l.listKey(ctx, c, container+"/locations/"+loc+"/addressGroups")
			items = append(items, more...)
		}
	}
	var out []assetinv.Resource
	for _, item := range items {
		name := astr(item["name"])
		if name == "" {
			continue
		}
		out = append(out, assetinv.Resource{Name: "//networksecurity.googleapis.com/" + name, AssetType: c.Type, Data: item,
			Version: "v1", DiscoveryName: c.Discovery, DiscoveryURI: discoveryURI("networksecurity", "v1"),
			Location: restLocation(name, "", false), Parent: "//cloudresourcemanager.googleapis.com/" + container,
			ParentType: "cloudresourcemanager.googleapis.com/Organization", IAMPolicy: l.policy(ctx, name)})
	}
	return out, l.err
}
