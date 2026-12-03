package main

import (
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// Round 5 of Cloud Asset Inventory's sources (#2366): the served
// products whose asset types no source reported yet. Their asset types
// and full resource name formats are Google's
// (https://docs.cloud.google.com/asset-inventory/docs/supported-asset-types
// and .../resource-name-format, read 2026-12-02):
//
//   - Certificate Manager, Network Security, Network Services and
//     Serverless VPC Access, served on Compute Engine's port under /v1/;
//   - BigQuery sharing (Analytics Hub) and the BigQuery Data Transfer
//     Service, on ports of their own;
//   - API Keys and Service Usage, on Resource Manager's;
//   - Cloud Monitoring's notification channels, snoozes, uptime checks
//     and dashboards, beside its alert policies;
//   - Cloud Build's private pools and 2nd-gen connections and
//     repositories, and Cloud Run's worker pools, on Cloud Run's port.
//
// gcloud-setup writes no override for the first two groups, so their
// base is the one `cloudburrow terraform` sets for the product
// (terraformAttrBase).

// terraformAttrBase is the REST base of the product the google
// provider's attr argument points at on this instance ("" when not
// served), without the version path the provider is given.
func terraformAttrBase(attr string) func(d assetDeps) string {
	return func(d assetDeps) string {
		if d.cfg == nil {
			return ""
		}
		cfg := *d.cfg
		if d.live != nil {
			cfg = withLivePorts(cfg, d.live())
		}
		set, _ := terraformSettings(cfg)
		for _, u := range set {
			if u.attr == attr {
				return strings.TrimSuffix(u.url, u.path)
			}
		}
		return ""
	}
}

// byProjectID is an asset name under the project's ID where the API
// names the item by the project's number, as API Keys does: Google's
// format for a key is projects/PROJECT_ID/locations/LOCATION/keys/KEY_ID.
func byProjectID(_ map[string]any, name, _, project string) string {
	if rest, ok := strings.CutPrefix(name, projectNumberName(project)+"/"); ok {
		return "projects/" + project + "/" + rest
	}
	return name
}

// bigQueryLocations are BigQuery's multi-regions and Google's regions.
func bigQueryLocations() []string { return append([]string{"us", "eu"}, locations.Regions...) }

// restAssetSources5 are the round 5 products.
var restAssetSources5 = []restSource{
	{API: "certificatemanager", Host: "certificatemanager.googleapis.com", Version: "v1",
		Base: terraformAttrBase("certificate_manager_custom_endpoint"), Top: []restCollection{
			{Type: "certificatemanager.googleapis.com/Certificate", Path: "locations/{loc}/certificates", Items: "certificates", Discovery: "Certificate"},
			{Type: "certificatemanager.googleapis.com/CertificateMap", Path: "locations/{loc}/certificateMaps", Items: "certificateMaps",
				Discovery: "CertificateMap", Children: []restCollection{{Type: "certificatemanager.googleapis.com/CertificateMapEntry",
					Path: "certificateMapEntries", Items: "certificateMapEntries", Discovery: "CertificateMapEntry"}}},
			{Type: "certificatemanager.googleapis.com/DnsAuthorization", Path: "locations/{loc}/dnsAuthorizations", Items: "dnsAuthorizations",
				Discovery: "DnsAuthorization"},
			{Type: "certificatemanager.googleapis.com/CertificateIssuanceConfig", Path: "locations/{loc}/certificateIssuanceConfigs",
				Items: "certificateIssuanceConfigs", Discovery: "CertificateIssuanceConfig"},
			{Type: "certificatemanager.googleapis.com/TrustConfig", Path: "locations/{loc}/trustConfigs", Items: "trustConfigs", Discovery: "TrustConfig"},
		}},
	{API: "networksecurity", Host: "networksecurity.googleapis.com", Version: "v1",
		Base: terraformAttrBase("network_security_custom_endpoint"), Top: []restCollection{
			// Google names a project's address groups by project number.
			{Type: "networksecurity.googleapis.com/AddressGroup", Path: "locations/{loc}/addressGroups", Items: "addressGroups",
				Discovery: "AddressGroup", Policy: true, ByNumber: true},
			{Type: "networksecurity.googleapis.com/AuthorizationPolicy", Path: "locations/{loc}/authorizationPolicies",
				Items: "authorizationPolicies", Discovery: "AuthorizationPolicy", Policy: true},
			{Type: "networksecurity.googleapis.com/AuthzPolicy", Path: "locations/{loc}/authzPolicies", Items: "authzPolicies",
				Discovery: "AuthzPolicy", Policy: true},
			{Type: "networksecurity.googleapis.com/ClientTlsPolicy", Path: "locations/{loc}/clientTlsPolicies", Items: "clientTlsPolicies",
				Discovery: "ClientTlsPolicy", Policy: true},
			{Type: "networksecurity.googleapis.com/ServerTlsPolicy", Path: "locations/{loc}/serverTlsPolicies", Items: "serverTlsPolicies",
				Discovery: "ServerTlsPolicy", Policy: true},
			{Type: "networksecurity.googleapis.com/TlsInspectionPolicy", Path: "locations/{loc}/tlsInspectionPolicies",
				Items: "tlsInspectionPolicies", Discovery: "TlsInspectionPolicy"},
			{Type: "networksecurity.googleapis.com/GatewaySecurityPolicy", Path: "locations/{loc}/gatewaySecurityPolicies",
				Items: "gatewaySecurityPolicies", Discovery: "GatewaySecurityPolicy", Children: []restCollection{
					{Type: "networksecurity.googleapis.com/GatewaySecurityPolicyRule", Path: "rules", Items: "gatewaySecurityPolicyRules",
						Discovery: "GatewaySecurityPolicyRule"}}},
			{Type: "networksecurity.googleapis.com/UrlList", Path: "locations/{loc}/urlLists", Items: "urlLists", Discovery: "UrlList"},
		}},
	{API: "networkservices", Host: "networkservices.googleapis.com", Version: "v1",
		Base: terraformAttrBase("network_services_custom_endpoint"), Top: []restCollection{
			{Type: "networkservices.googleapis.com/Gateway", Path: "locations/{loc}/gateways", Items: "gateways", Discovery: "Gateway"},
			{Type: "networkservices.googleapis.com/AuthzExtension", Path: "locations/{loc}/authzExtensions", Items: "authzExtensions",
				Discovery: "AuthzExtension"},
			{Type: "networkservices.googleapis.com/EndpointPolicy", Path: "locations/{loc}/endpointPolicies", Items: "endpointPolicies",
				Discovery: "EndpointPolicy"},
		}},
	{API: "vpcaccess", Host: "vpcaccess.googleapis.com", Version: "v1",
		Base: terraformAttrBase("vpc_access_custom_endpoint"), Top: []restCollection{
			// Google names connectors by project number.
			{Type: "vpcaccess.googleapis.com/Connector", Path: "locations/{loc}/connectors", Items: "connectors", Discovery: "Connector",
				ByNumber: true},
		}},
	// BigQuery sharing refuses locations/- ("not a BigQuery location") and
	// has no ListLocations: it is listed at each BigQuery location.
	{API: "analyticshub", Host: "analyticshub.googleapis.com", Version: "v1", Locations: bigQueryLocations,
		Base: terraformAttrBase("bigquery_analytics_hub_custom_endpoint"), Top: []restCollection{
			{Type: "analyticshub.googleapis.com/DataExchange", Path: "locations/{loc}/dataExchanges", Items: "dataExchanges",
				Discovery: "DataExchange", Policy: true, NoWildcard: true, Children: []restCollection{
					{Type: "analyticshub.googleapis.com/Listing", Path: "listings", Items: "listings", Discovery: "Listing", Policy: true}}},
		}},
	{API: "bigquerydatatransfer", Host: "bigquerydatatransfer.googleapis.com", Version: "v1",
		Base: terraformAttrBase("bigquery_data_transfer_custom_endpoint"), Top: []restCollection{
			// Google names transfer configs by project number.
			// Listed at each location its ListLocations answers: the
			// service answers locations/- with nothing.
			{Type: "bigquerydatatransfer.googleapis.com/TransferConfig", Path: "locations/{loc}/transferConfigs", Items: "transferConfigs",
				Discovery: "TransferConfig", ByNumber: true, NoWildcard: true},
		}},
	{API: "apikeys", Host: "apikeys.googleapis.com", Version: "v2", Top: []restCollection{
		// The API names a key by its project's number; Google's asset
		// name has the project's ID.
		{Type: "apikeys.googleapis.com/Key", Path: "locations/global/keys", Items: "keys", Discovery: "V2Key", Global: true,
			AssetNameOf: byProjectID},
	}},
	{API: "serviceusage", Host: "serviceusage.googleapis.com", Version: "v1", Top: []restCollection{
		// A project's enabled services, named by project number as the
		// API and Google's asset name both do.
		{Type: "serviceusage.googleapis.com/Service", Path: "services", Items: "services", Discovery: "GoogleApiServiceusageV1Service",
			Query: "filter=state:ENABLED", Global: true, ByNumber: true},
	}},
	{API: "monitoring", Host: "monitoring.googleapis.com", Version: "v3", Top: []restCollection{
		// Google names these by project number.
		{Type: "monitoring.googleapis.com/NotificationChannel", Path: "notificationChannels", Items: "notificationChannels",
			Discovery: "NotificationChannel", Global: true, ByNumber: true},
		{Type: "monitoring.googleapis.com/Snooze", Path: "snoozes", Items: "snoozes", Discovery: "Snooze", Global: true, ByNumber: true},
		{Type: "monitoring.googleapis.com/UptimeCheckConfig", Path: "uptimeCheckConfigs", Items: "uptimeCheckConfigs",
			Discovery: "UptimeCheckConfig", Global: true, ByNumber: true},
		{Type: "monitoring.googleapis.com/Dashboard", Path: "dashboards", Items: "dashboards", Discovery: "Dashboard", Version: "v1",
			Global: true, ByNumber: true},
	}},
	{API: "cloudbuild", Host: "cloudbuild.googleapis.com", Version: "v1", Top: []restCollection{
		// Google names private pools by project number, 2nd-gen
		// connections and repositories by project ID.
		{Type: "cloudbuild.googleapis.com/WorkerPool", Path: "locations/{loc}/workerPools", Items: "workerPools", Discovery: "WorkerPool",
			ByNumber: true},
		{Type: "cloudbuild.googleapis.com/Connection", Path: "locations/{loc}/connections", Items: "connections", Discovery: "Connection",
			Version: "v2", Policy: true, Children: []restCollection{
				{Type: "cloudbuild.googleapis.com/Repository", Path: "repositories", Items: "repositories", Discovery: "Repository", Version: "v2"}}},
	}},
	{API: "eventarc", Host: "eventarc.googleapis.com", Version: "v1", Prefix: "/eventarc", Top: []restCollection{
		// Eventarc Advanced's buses, pipelines, enrollments and Google API
		// sources, and Eventarc Standard's channel connections.
		{Type: "eventarc.googleapis.com/MessageBus", Path: "locations/{loc}/messageBuses", Items: "messageBuses", Discovery: "MessageBus",
			Policy: true},
		{Type: "eventarc.googleapis.com/Pipeline", Path: "locations/{loc}/pipelines", Items: "pipelines", Discovery: "Pipeline", Policy: true},
		{Type: "eventarc.googleapis.com/Enrollment", Path: "locations/{loc}/enrollments", Items: "enrollments", Discovery: "Enrollment",
			Policy: true},
		{Type: "eventarc.googleapis.com/GoogleApiSource", Path: "locations/{loc}/googleApiSources", Items: "googleApiSources",
			Discovery: "GoogleApiSource", Policy: true},
		{Type: "eventarc.googleapis.com/ChannelConnection", Path: "locations/{loc}/channelConnections", Items: "channelConnections",
			Discovery: "ChannelConnection"},
	}},
	{API: "artifactregistry", Host: "artifactregistry.googleapis.com", Version: "v1", Top: []restCollection{
		// A repository's packages by format and its cleanup and access
		// rules; the repository itself is round 2's. Google names rules
		// by project number.
		{Type: "artifactregistry.googleapis.com/Repository", Path: "locations/{loc}/repositories", Items: "repositories", NotOwned: true,
			Children: []restCollection{
				{Type: "artifactregistry.googleapis.com/MavenArtifact", Path: "mavenArtifacts", Items: "mavenArtifacts", Discovery: "MavenArtifact"},
				{Type: "artifactregistry.googleapis.com/NpmPackage", Path: "npmPackages", Items: "npmPackages", Discovery: "NpmPackage"},
				{Type: "artifactregistry.googleapis.com/PythonPackage", Path: "pythonPackages", Items: "pythonPackages", Discovery: "PythonPackage"},
				{Type: "artifactregistry.googleapis.com/Rule", Path: "rules", Items: "rules", Discovery: "GoogleDevtoolsArtifactregistryV1Rule",
					ByNumber: true},
			}},
	}},
	{API: "run", Host: "run.googleapis.com", Version: "v2", Top: []restCollection{
		{Type: "run.googleapis.com/WorkerPool", Path: "locations/{loc}/workerPools", Items: "workerPools",
			Discovery: "GoogleCloudRunV2WorkerPool", Policy: true},
	}},
}
