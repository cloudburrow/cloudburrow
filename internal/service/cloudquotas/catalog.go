package cloudquotas

// Quota is one quota of a served API, as Cloud Quotas describes it.
type Quota struct {
	Service           string
	QuotaID           string
	Metric            string
	MetricDisplayName string
	QuotaDisplayName  string
	MetricUnit        string
	// Default is the value Google's quotas page documents for a project.
	Default int64
	// Dimensions are the quota's dimension keys ("region"), empty for a
	// project-wide quota.
	Dimensions []string
	// RefreshInterval is "minute" or "day" for a rate quota, empty for an
	// allocation quota.
	RefreshInterval string
	// Fixed is a limit Google documents as not adjustable: a preference
	// for it is refused.
	Fixed bool
	// Enforced says CloudBurrow refuses calls past the value, through
	// internal/quotalimit, so a granted preference changes what the API
	// allows. A quota that is not enforced is described, not applied.
	Enforced bool
	// Source is the Google page the default and the names were read from.
	Source string
	// Container is the level of the resource hierarchy the quota applies
	// to: ContainerProject (the zero value), ContainerFolder or
	// ContainerOrganization. A folder's or organization's quota counts the
	// usage of everything under it (Google's Cloud Quotas overview), and is
	// read and adjusted under folders/{n} or organizations/{n} only.
	Container Container
}

// Container is a level of the resource hierarchy a quota applies to.
type Container int

// The levels Google documents (QuotaInfo.ContainerType).
const (
	ContainerProject Container = iota
	ContainerFolder
	ContainerOrganization
)

// Collection is the level's collection in a resource name.
func (c Container) Collection() string {
	switch c {
	case ContainerFolder:
		return "folders"
	case ContainerOrganization:
		return "organizations"
	}
	return "projects"
}

// Catalog is every quota CloudBurrow describes (#2030). The defaults and
// display names are Google's quotas pages', read 2026-11-20; Google's docs
// give no quota IDs or metric names for them (only Compute Engine's
// CPUS-per-project-region is documented as an ID), so the IDs follow that
// documented form and are CloudBurrow's (UNVERIFIED, re-read 2026-11-20: https://docs.cloud.google.com/docs/quotas/reference/rest).
var Catalog = []Quota{
	{
		Service: "iam.googleapis.com", QuotaID: "SERVICE-ACCOUNT-COUNT-per-project",
		Metric: "iam.googleapis.com/service_account_count", MetricDisplayName: "Service Account Count",
		QuotaDisplayName: "Service Account Count", MetricUnit: "1/{project}", Default: 100, Enforced: true,
		Source: "https://docs.cloud.google.com/iam/quotas",
	},
	{
		Service: "iam.googleapis.com", QuotaID: "READ-REQUESTS-per-minute-per-project",
		Metric: "iam.googleapis.com/read_requests", MetricDisplayName: "Read requests",
		QuotaDisplayName: "Read requests per minute", MetricUnit: "1/min/{project}", Default: 6000, RefreshInterval: "minute",
		Source: "https://docs.cloud.google.com/iam/quotas",
	},
	{
		Service: "iam.googleapis.com", QuotaID: "WRITE-REQUESTS-per-minute-per-project",
		Metric: "iam.googleapis.com/write_requests", MetricDisplayName: "Write requests",
		QuotaDisplayName: "Write requests per minute", MetricUnit: "1/min/{project}", Default: 600, RefreshInterval: "minute",
		Source: "https://docs.cloud.google.com/iam/quotas",
	},
	{
		Service: "iamcredentials.googleapis.com", QuotaID: "GENERATE-CREDENTIALS-per-minute-per-project",
		Metric: "iamcredentials.googleapis.com/generate_credentials", MetricDisplayName: "Generate credentials requests",
		QuotaDisplayName: "Generate credentials requests per minute", MetricUnit: "1/min/{project}", Default: 60000, RefreshInterval: "minute",
		Source: "https://docs.cloud.google.com/iam/quotas",
	},
	{
		Service: "iamcredentials.googleapis.com", QuotaID: "SIGN-REQUESTS-per-minute-per-project",
		Metric: "iamcredentials.googleapis.com/sign_requests", MetricDisplayName: "Sign JWT or blob requests",
		QuotaDisplayName: "Sign JWT or blob requests per minute", MetricUnit: "1/min/{project}", Default: 60000, RefreshInterval: "minute",
		Source: "https://docs.cloud.google.com/iam/quotas",
	},
	{
		Service: "privateca.googleapis.com", QuotaID: "CAS-per-project-region",
		Metric: "privateca.googleapis.com/certificate_authorities", MetricDisplayName: "Certificate authorities",
		QuotaDisplayName: "CAs per location per project", MetricUnit: "1/{project}/{region}", Default: 1000,
		Dimensions: []string{"region"}, Enforced: true,
		Source: "https://docs.cloud.google.com/certificate-authority-service/quotas",
	},
	{
		Service: "workflows.googleapis.com", QuotaID: "WORKFLOWS-per-project",
		Metric: "workflows.googleapis.com/workflows", MetricDisplayName: "Workflows",
		QuotaDisplayName: "Workflows per project", MetricUnit: "1/{project}", Default: 10000, Fixed: true, Enforced: true,
		Source: "https://docs.cloud.google.com/workflows/quotas",
	},
	// Service Directory (#2357 round 4): the five quotas its page names
	// (re-read 2026-12-02: https://docs.cloud.google.com/service-directory/quotas).
	// The page gives no value for any of them, so the default is -1
	// (unlimited, Cloud Quotas' form) and only a granted preference is
	// enforced (internal/service/servicedirectory/quota.go).
	{
		Service: "servicedirectory.googleapis.com", QuotaID: "NAMESPACES-per-project-region",
		Metric: "servicedirectory.googleapis.com/namespaces", MetricDisplayName: "Namespaces",
		QuotaDisplayName: "Namespaces per project per region", MetricUnit: "1/{project}/{region}", Default: -1,
		Dimensions: []string{"region"}, Enforced: true, Source: "https://docs.cloud.google.com/service-directory/quotas",
	},
	{
		Service: "servicedirectory.googleapis.com", QuotaID: "SERVICES-per-namespace",
		Metric: "servicedirectory.googleapis.com/services", MetricDisplayName: "Services",
		QuotaDisplayName: "Services per namespace", MetricUnit: "1/{project}/{region}", Default: -1,
		Dimensions: []string{"region"}, Enforced: true, Source: "https://docs.cloud.google.com/service-directory/quotas",
	},
	{
		Service: "servicedirectory.googleapis.com", QuotaID: "ENDPOINTS-per-service",
		Metric: "servicedirectory.googleapis.com/endpoints", MetricDisplayName: "Endpoints",
		QuotaDisplayName: "Endpoints per service", MetricUnit: "1/{project}/{region}", Default: -1,
		Dimensions: []string{"region"}, Enforced: true, Source: "https://docs.cloud.google.com/service-directory/quotas",
	},
	{
		Service: "servicedirectory.googleapis.com", QuotaID: "REGISTRATION-REQUESTS-per-minute-per-project-region",
		Metric: "servicedirectory.googleapis.com/registration_requests", MetricDisplayName: "Registration requests",
		QuotaDisplayName: "Registration requests per minute per region", MetricUnit: "1/min/{project}/{region}", Default: -1,
		Dimensions: []string{"region"}, RefreshInterval: "minute", Enforced: true, Source: "https://docs.cloud.google.com/service-directory/quotas",
	},
	{
		Service: "servicedirectory.googleapis.com", QuotaID: "LOOKUP-REQUESTS-per-minute-per-project-region",
		Metric: "servicedirectory.googleapis.com/lookup_requests", MetricDisplayName: "Lookup requests",
		QuotaDisplayName: "Lookup requests per minute per region", MetricUnit: "1/min/{project}/{region}", Default: -1,
		Dimensions: []string{"region"}, RefreshInterval: "minute", Enforced: true, Source: "https://docs.cloud.google.com/service-directory/quotas",
	},
	// Network Connectivity Center (#2400 round 2): the quotas its page
	// names by metric (re-read 2026-12-03). It gives no value for them, so
	// the default is -1 (unlimited) and only a granted preference is
	// enforced (internal/service/networkconnectivity/limits.go); active VPC
	// spokes per hub is at most its documented limit, 250.
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "HUBS-per-project",
		Metric: "networkconnectivity.googleapis.com/global-per-project-hubs", MetricDisplayName: "Hubs",
		QuotaDisplayName: "Hubs per project", MetricUnit: "1/{project}", Default: -1,
		Enforced: true, Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "VPC-SPOKES-per-project",
		Metric: "networkconnectivity.googleapis.com/global-per-project-vpc-spokes", MetricDisplayName: "VPC spokes",
		QuotaDisplayName: "VPC spokes per project", MetricUnit: "1/{project}", Default: -1,
		Enforced: true, Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "VPN-TUNNEL-SPOKES-per-project-region",
		Metric: "networkconnectivity.googleapis.com/regional-per-project-vpn-tunnel-spokes", MetricDisplayName: "VPN tunnel spokes",
		QuotaDisplayName: "VPN tunnel spokes per project per region", MetricUnit: "1/{project}/{region}", Default: -1,
		Dimensions: []string{"region"}, Enforced: true, Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "INTERCONNECT-ATTACHMENT-SPOKES-per-project-region",
		Metric: "networkconnectivity.googleapis.com/regional-per-project-interconnect-attachment-spokes", MetricDisplayName: "Interconnect VLAN attachment spokes",
		QuotaDisplayName: "Interconnect VLAN attachment spokes per project per region", MetricUnit: "1/{project}/{region}", Default: -1,
		Dimensions: []string{"region"}, Enforced: true, Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "ROUTER-APPLIANCE-INSTANCE-SPOKES-per-project-region",
		Metric: "networkconnectivity.googleapis.com/regional-per-project-router-appliance-instance-spokes", MetricDisplayName: "Router appliance spokes",
		QuotaDisplayName: "Router appliance spokes per project per region", MetricUnit: "1/{project}/{region}", Default: -1,
		Dimensions: []string{"region"}, Enforced: true, Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "ACTIVE-VPC-SPOKES-per-hub",
		Metric: "networkconnectivity.googleapis.com/active_vpc_spokes_per_hub", MetricDisplayName: "Active VPC spokes per hub",
		QuotaDisplayName: "Active VPC spokes per hub", MetricUnit: "1/{project}", Default: 250,
		Enforced: true, Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	// The page's other quotas (#2425): subnet routes per route table and
	// routing VPCs per hub enforced (limits.go); the rest listed only,
	// since CloudBurrow does not propagate what they count.
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "ROUTES-per-route-table",
		Metric: "networkconnectivity.googleapis.com/routes_per_route_table", MetricDisplayName: "Subnet routes per hub route table",
		QuotaDisplayName: "Subnet routes per hub route table", MetricUnit: "1/{project}", Default: -1,
		Enforced: true, Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "ROUTING-VPCS-per-hub",
		Metric: "networkconnectivity.googleapis.com/routing_vpcs_per_hub", MetricDisplayName: "Routing VPC networks per hub",
		QuotaDisplayName: "Routing VPC networks per hub", MetricUnit: "1/{project}", Default: -1,
		Enforced: true, Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "DYNAMIC-ROUTE-PREFIXES-per-hub-route-table-per-route-region",
		Metric: "networkconnectivity.googleapis.com/dynamic_route_prefixes_per_hub_route_table_per_route_region", MetricDisplayName: "Dynamic routes per hub",
		QuotaDisplayName: "Dynamic routes per hub route table per route region", MetricUnit: "1/{project}/{region}", Default: -1,
		Dimensions: []string{"region"}, Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "STATIC-ROUTES-per-hub",
		Metric: "networkconnectivity.googleapis.com/static_routes_per_hub", MetricDisplayName: "Static routes with an internal passthrough Network Load Balancer next hop per hub",
		QuotaDisplayName: "Static routes with an internal passthrough Network Load Balancer next hop per hub", MetricUnit: "1/{project}", Default: -1,
		Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "PSC-GLOBAL-GAPI-ROUTES-per-route-table",
		Metric: "networkconnectivity.googleapis.com/psc_global_gapi_routes_per_route_table", MetricDisplayName: "Private Service Connect endpoints for global Google APIs per route table",
		QuotaDisplayName: "Private Service Connect endpoints for global Google APIs per route table", MetricUnit: "1/{project}", Default: -1,
		Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "PSC-ILB-CONSUMER-FORWARDING-RULES-per-hub",
		Metric: "networkconnectivity.googleapis.com/psc_ilb_consumer_forwarding_rules_per_hub", MetricDisplayName: "Private Service Connect forwarding rules per hub",
		QuotaDisplayName: "Private Service Connect forwarding rules per hub", MetricUnit: "1/{project}", Default: -1,
		Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	{
		Service: "networkconnectivity.googleapis.com", QuotaID: "GATEWAY-SPOKES-per-hub-per-region",
		Metric: "networkconnectivity.googleapis.com/gateway_spokes_per_hub_per_region", MetricDisplayName: "Gateway spokes per hub per region",
		QuotaDisplayName: "Gateway spokes per hub per region", MetricUnit: "1/{project}/{region}", Default: -1,
		Dimensions: []string{"region"}, Source: "https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas",
	},
	// Organization-level quotas (#2102): IAM's quotas page lists these per
	// organization, read 2026-11-21.
	{
		Service: "iam.googleapis.com", QuotaID: WorkforcePoolQuotaID,
		Metric: "iam.googleapis.com/workforce_pools", MetricDisplayName: "Number of workforce identity pools",
		QuotaDisplayName: "Workforce identity pools per organization", MetricUnit: "1/{organization}", Default: 100, Enforced: true,
		Container: ContainerOrganization, Source: "https://docs.cloud.google.com/iam/quotas",
	},
	{
		Service: "iam.googleapis.com", QuotaID: "WORKFORCE-POOL-CREATE-DELETE-REQUESTS-per-minute-per-organization",
		Metric: "iam.googleapis.com/workforce_pool_create_delete_requests", MetricDisplayName: "Workforce Identity Federation create/delete/undelete requests",
		QuotaDisplayName: "Create/delete/undelete requests per minute per organization", MetricUnit: "1/min/{organization}", Default: 60, RefreshInterval: "minute",
		Container: ContainerOrganization, Source: "https://docs.cloud.google.com/iam/quotas",
	},
	{
		Service: "iam.googleapis.com", QuotaID: "WORKFORCE-POOL-READ-REQUESTS-per-minute-per-organization",
		Metric: "iam.googleapis.com/workforce_pool_read_requests", MetricDisplayName: "Workforce Identity Federation read requests",
		QuotaDisplayName: "Read requests per minute per organization", MetricUnit: "1/min/{organization}", Default: 120, RefreshInterval: "minute",
		Container: ContainerOrganization, Source: "https://docs.cloud.google.com/iam/quotas",
	},
	{
		Service: "iam.googleapis.com", QuotaID: "WORKFORCE-POOL-UPDATE-REQUESTS-per-minute-per-organization",
		Metric: "iam.googleapis.com/workforce_pool_update_requests", MetricDisplayName: "Workforce Identity Federation update requests",
		QuotaDisplayName: "Update requests per minute per organization", MetricUnit: "1/min/{organization}", Default: 120, RefreshInterval: "minute",
		Container: ContainerOrganization, Source: "https://docs.cloud.google.com/iam/quotas",
	},
	{
		Service: "iam.googleapis.com", QuotaID: "CUSTOM-ROLES-per-organization",
		Metric: "iam.googleapis.com/organization_custom_roles", MetricDisplayName: "Custom roles for an organization",
		QuotaDisplayName: "Custom roles per organization", MetricUnit: "1/{organization}", Default: 300, Fixed: true, Enforced: true,
		Container: ContainerOrganization, Source: "https://docs.cloud.google.com/iam/quotas",
	},
	// Firewall policy quotas (#2359, internal/service/compute's
	// fpSetRulesLocked and fpCheckPolicyCountLocked). Google's firewall
	// quotas page names the metrics and gives no default (UNVERIFIED,
	// re-read 2026-12-02): these defaults are CloudBurrow's.
	{
		Service: "compute.googleapis.com", QuotaID: "RULE-ATTRIBUTES-PER-HIERARCHICAL-FIREWALL-POLICY-per-organization",
		Metric: "compute.googleapis.com/rule_attributes_per_hierarchical_firewall_policy", MetricDisplayName: "Rule attributes per hierarchical firewall policy",
		QuotaDisplayName: "Rule attributes per hierarchical firewall policy", MetricUnit: "1/{organization}", Default: 2000, Enforced: true,
		Container: ContainerOrganization, Source: "https://docs.cloud.google.com/firewall/docs/quotas",
	},
	{
		Service: "compute.googleapis.com", QuotaID: "UNASSOCIATED-HIERARCHICAL-FIREWALL-POLICIES-per-organization",
		Metric: "compute.googleapis.com/unassociated_hierarchical_firewall_policies_in_organization", MetricDisplayName: "Unassociated hierarchical firewall policies",
		QuotaDisplayName: "Unassociated hierarchical firewall policies per organization", MetricUnit: "1/{organization}", Default: 1000, Enforced: true,
		Container: ContainerOrganization, Source: "https://docs.cloud.google.com/firewall/docs/quotas",
	},
	{
		// #2511, #2517: the documented metric; neither load-balancing/docs/quotas
		// nor vpc/docs/quota gives a default (re-read 2026-12-03), and 500
		// is the limit of the error text ingress-gce's tests capture
		// (pkg/l4/utils/errors_test.go, kubernetes/ingress-gce master
		// 3b16d969d, read 2026-12-03; UNVERIFIED 2026-12-03). The quota is
		// per VPC network: network_id, Compute Engine's dimension
		// (docs/quotas/terminology, read 2026-12-03), is the network's
		// numeric ID; a preference without it sets every network. The
		// quota ID is CloudBurrow's (Google's is not documented).
		Service: "compute.googleapis.com", QuotaID: "INTERNAL-FORWARDING-RULES-PER-NETWORK-per-project",
		Metric: "compute.googleapis.com/internal_lb_forwarding_rules_per_vpc_network", MetricDisplayName: "Internal passthrough Network Load Balancer forwarding rules per network",
		QuotaDisplayName: "Internal passthrough Network Load Balancer forwarding rules per network", MetricUnit: "1/{project}", Default: 500, Enforced: true,
		Dimensions: []string{"network_id"},
		Source:     "https://docs.cloud.google.com/load-balancing/docs/quotas",
	},
	{
		Service: "compute.googleapis.com", QuotaID: "RULE-ATTRIBUTES-PER-GLOBAL-NETWORK-FIREWALL-POLICY-per-project",
		Metric: "compute.googleapis.com/rule_attributes_per_global_network_firewall_policy", MetricDisplayName: "Rule attributes per global network firewall policy",
		QuotaDisplayName: "Rule attributes per global network firewall policy", MetricUnit: "1/{project}", Default: 2000, Enforced: true,
		Source: "https://docs.cloud.google.com/firewall/docs/quotas",
	},
	{
		Service: "compute.googleapis.com", QuotaID: "RULE-ATTRIBUTES-PER-REGIONAL-NETWORK-FIREWALL-POLICY-per-project-region",
		Metric: "compute.googleapis.com/rule_attributes_per_regional_network_firewall_policy", MetricDisplayName: "Rule attributes per regional network firewall policy",
		QuotaDisplayName: "Rule attributes per regional network firewall policy", MetricUnit: "1/{project}/{region}", Default: 2000, Enforced: true,
		Dimensions: []string{"region"}, Source: "https://docs.cloud.google.com/firewall/docs/quotas",
	},
	{
		// #2561: firewall/docs/quotas (read 2026-12-13) names the quota and
		// its metric but gives no default; 1,000 is the per-network FQDN
		// limit, and the quota ID is CloudBurrow's (UNVERIFIED, re-read 2026-12-13).
		Service: "compute.googleapis.com", QuotaID: "FIREWALL-RULE-FQDNS-PER-REGION-PER-VPC-NETWORK-per-project-region",
		Metric: "compute.googleapis.com/firewall_rule_fqdns_per_region_per_vpc_network", MetricDisplayName: "Firewall rule FQDNs per region per VPC network",
		QuotaDisplayName: "Firewall rule FQDNs per region per VPC network", MetricUnit: "1/{project}/{region}", Default: 1000, Enforced: true,
		Dimensions: []string{"region", "network_id"}, Source: "https://docs.cloud.google.com/firewall/docs/quotas",
	},
	{
		Service: "compute.googleapis.com", QuotaID: "NETWORK-FIREWALL-POLICIES-per-project",
		Metric: "compute.googleapis.com/network_firewall_policies", MetricDisplayName: "Global network firewall policies",
		QuotaDisplayName: "Global network firewall policies per project", MetricUnit: "1/{project}", Default: 1000, Enforced: true,
		Source: "https://docs.cloud.google.com/firewall/docs/quotas",
	},
	{
		Service: "compute.googleapis.com", QuotaID: "REGIONAL-NETWORK-FIREWALL-POLICIES-per-project-region",
		Metric: "compute.googleapis.com/regional_network_firewall_policies", MetricDisplayName: "Regional network firewall policies",
		QuotaDisplayName: "Regional network firewall policies per project per region", MetricUnit: "1/{project}/{region}", Default: 1000, Enforced: true,
		Dimensions: []string{"region"}, Source: "https://docs.cloud.google.com/firewall/docs/quotas",
	},
}

// WorkforcePoolQuotaID is the organization's workforce pool count, the
// limit IAM's CreateWorkforcePool enforces (#2102).
const WorkforcePoolQuotaID = "WORKFORCE-POOL-COUNT-per-organization"
