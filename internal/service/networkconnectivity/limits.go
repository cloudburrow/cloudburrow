package networkconnectivity

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
)

// Quotas and limits (#2400 round 2), as Network Connectivity Center's
// quotas page lists them
// (https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/quotas,
// re-read 2026-12-03).
//
// Limits, which "can't be changed": VPN tunnels linked to a spoke, 8; VLAN
// attachments linked to a spoke, 6; router appliance instances linked to
// a spoke, 8; active VPC spokes per hub, 250; VPC spokes (active and
// inactive) per hub, 1,000; include or exclude export ranges per VPC or
// producer VPC spoke, 16, and per hybrid spoke, 32 (filters.go).
//
// Quotas, which the page names by metric and gives no value for (they
// are on the console's Quotas page only): hubs per project, VPC spokes
// per project, VPN tunnel, VLAN attachment and router appliance spokes
// per project per region, and active VPC spokes per hub. As Service
// Directory's (#2357), each is a Cloud Quotas quota whose value with no
// preference is unlimited (-1), and a granted QuotaPreference is the
// project's value, enforced; active VPC spokes per hub is at most its
// limit, 250, whatever is granted. The quota IDs are CloudBurrow's, in
// Cloud Quotas' documented form (UNVERIFIED, 2026-12-03: Google publishes
// the metrics, not the IDs).
//
// #2425 adds the page's other quotas to the catalog: subnet routes per
// hub route table (routes_per_route_table) and routing VPC networks per
// hub (routing_vpcs_per_hub), enforced when a VPC spoke turns ACTIVE
// and when a hybrid spoke brings a new routing VPC; dynamic routes per
// hub route table per route region, static routes with a load balancer
// next hop per hub, Private Service Connect global API endpoints per
// route table and consumer forwarding rules per hub, and gateway spokes
// per hub per region are listed but not enforced, since CloudBurrow does
// not propagate what they count (docs/gaps.md). Their consumer is the
// hub's project; the refusal's wording is the other quotas'
// (UNVERIFIED, 2026-12-03).
//
// A quota's refusal is RESOURCE_EXHAUSTED with Google's "Quota exceeded"
// message and ErrorInfo; the JSON API answers it 413 Request Entity Too
// Large, as the page says ("With an API request, the response is HTTP
// status 413"). A limit's refusal is RESOURCE_EXHAUSTED too; its wording
// is ours (UNVERIFIED, 2026-12-03: the page gives no message).

// ServiceName is the API's service name.
const ServiceName = "networkconnectivity.googleapis.com"

// The limits.
const (
	maxVPNTunnelsPerSpoke       = 8
	maxAttachmentsPerSpoke      = 6
	maxRouterAppliancesPerSpoke = 8
	maxActiveVPCSpokesPerHub    = 250
	maxVPCSpokesPerHub          = 1000
)

// The quota IDs.
const (
	QuotaHubs              = "HUBS-per-project"
	QuotaVPCSpokes         = "VPC-SPOKES-per-project"
	QuotaVPNSpokes         = "VPN-TUNNEL-SPOKES-per-project-region"
	QuotaAttachmentSpokes  = "INTERCONNECT-ATTACHMENT-SPOKES-per-project-region"
	QuotaApplianceSpokes   = "ROUTER-APPLIANCE-INSTANCE-SPOKES-per-project-region"
	QuotaActiveVPCSpokeHub = "ACTIVE-VPC-SPOKES-per-hub"
	QuotaSubnetRoutes      = "ROUTES-per-route-table"
	QuotaRoutingVPCs       = "ROUTING-VPCS-per-hub"
	QuotaDynamicRoutes     = "DYNAMIC-ROUTE-PREFIXES-per-hub-route-table-per-route-region"
	QuotaStaticRoutes      = "STATIC-ROUTES-per-hub"
	QuotaPSCGlobalAPI      = "PSC-GLOBAL-GAPI-ROUTES-per-route-table"
	QuotaPSCForwardingRule = "PSC-ILB-CONSUMER-FORWARDING-RULES-per-hub"
	QuotaGatewaySpokes     = "GATEWAY-SPOKES-per-hub-per-region"
)

// QuotaDef is one of the API's quotas as Cloud Quotas describes it.
type QuotaDef struct {
	ID, Metric, MetricTitle, Title, Unit string
	// Regional quotas have the region dimension.
	Regional bool
	// Default is the value with no preference: -1 (unlimited) where the
	// page gives none.
	Default int64
}

// QuotaDefs are the quotas enforced, with the page's names and metrics.
var QuotaDefs = []QuotaDef{
	{ID: QuotaHubs, Metric: ServiceName + "/global-per-project-hubs", MetricTitle: "Hubs", Title: "Hubs per project", Unit: "1/{project}", Default: -1},
	{ID: QuotaVPCSpokes, Metric: ServiceName + "/global-per-project-vpc-spokes", MetricTitle: "VPC spokes", Title: "VPC spokes per project", Unit: "1/{project}", Default: -1},
	{ID: QuotaVPNSpokes, Metric: ServiceName + "/regional-per-project-vpn-tunnel-spokes", MetricTitle: "VPN tunnel spokes",
		Title: "VPN tunnel spokes per project per region", Unit: "1/{project}/{region}", Regional: true, Default: -1},
	{ID: QuotaAttachmentSpokes, Metric: ServiceName + "/regional-per-project-interconnect-attachment-spokes", MetricTitle: "Interconnect VLAN attachment spokes",
		Title: "Interconnect VLAN attachment spokes per project per region", Unit: "1/{project}/{region}", Regional: true, Default: -1},
	{ID: QuotaApplianceSpokes, Metric: ServiceName + "/regional-per-project-router-appliance-instance-spokes", MetricTitle: "Router appliance spokes",
		Title: "Router appliance spokes per project per region", Unit: "1/{project}/{region}", Regional: true, Default: -1},
	{ID: QuotaActiveVPCSpokeHub, Metric: ServiceName + "/active_vpc_spokes_per_hub", MetricTitle: "Active VPC spokes per hub",
		Title: "Active VPC spokes per hub", Unit: "1/{project}", Default: maxActiveVPCSpokesPerHub},
	{ID: QuotaSubnetRoutes, Metric: ServiceName + "/routes_per_route_table", MetricTitle: "Subnet routes per hub route table",
		Title: "Subnet routes per hub route table", Unit: "1/{project}", Default: -1},
	{ID: QuotaRoutingVPCs, Metric: ServiceName + "/routing_vpcs_per_hub", MetricTitle: "Routing VPC networks per hub",
		Title: "Routing VPC networks per hub", Unit: "1/{project}", Default: -1},
}

// CatalogOnly are the page's quotas CloudBurrow lists but does not
// enforce (#2425): what they count is not propagated.
var CatalogOnly = []QuotaDef{
	{ID: QuotaDynamicRoutes, Metric: ServiceName + "/dynamic_route_prefixes_per_hub_route_table_per_route_region", MetricTitle: "Dynamic routes per hub",
		Title: "Dynamic routes per hub route table per route region", Unit: "1/{project}/{region}", Regional: true, Default: -1},
	{ID: QuotaStaticRoutes, Metric: ServiceName + "/static_routes_per_hub", MetricTitle: "Static routes with an internal passthrough Network Load Balancer next hop per hub",
		Title: "Static routes with an internal passthrough Network Load Balancer next hop per hub", Unit: "1/{project}", Default: -1},
	{ID: QuotaPSCGlobalAPI, Metric: ServiceName + "/psc_global_gapi_routes_per_route_table", MetricTitle: "Private Service Connect endpoints for global Google APIs per route table",
		Title: "Private Service Connect endpoints for global Google APIs per route table", Unit: "1/{project}", Default: -1},
	{ID: QuotaPSCForwardingRule, Metric: ServiceName + "/psc_ilb_consumer_forwarding_rules_per_hub", MetricTitle: "Private Service Connect forwarding rules per hub",
		Title: "Private Service Connect forwarding rules per hub", Unit: "1/{project}", Default: -1},
	{ID: QuotaGatewaySpokes, Metric: ServiceName + "/gateway_spokes_per_hub_per_region", MetricTitle: "Gateway spokes per hub per region",
		Title: "Gateway spokes per hub per region", Unit: "1/{project}/{region}", Regional: true, Default: -1},
}

func quotaDef(id string) QuotaDef {
	for _, q := range QuotaDefs {
		if q.ID == id {
			return q
		}
	}
	return QuotaDef{ID: id, Default: -1}
}

// quotaValue is project's value of quota id in region ("" for a global
// one).
func quotaValue(project, id, region string) int64 {
	q := quotaDef(id)
	var dims map[string]string
	if q.Regional {
		dims = map[string]string{"region": region}
	}
	v := quotalimit.Limit(project, ServiceName, id, dims, q.Default)
	if id == QuotaActiveVPCSpokeHub && (v < 0 || v > maxActiveVPCSpokesPerHub) {
		v = maxActiveVPCSpokesPerHub
	}
	return v
}

// quotaExceeded is the refusal of one more past quota id's value.
func quotaExceeded(id, project, region string, value int64) error {
	q := quotaDef(id)
	msg := fmt.Sprintf("Quota exceeded for quota metric '%s' and limit '%s' of service '%s' for consumer 'project:%s'.",
		q.MetricTitle, q.Title, ServiceName, project)
	md := map[string]string{"service": ServiceName, "consumer": "projects/" + project, "quota_metric": q.Metric,
		"quota_limit": q.ID, "quota_limit_value": strconv.FormatInt(value, 10), "quota_unit": q.Unit}
	if q.Regional {
		md["quota_location"] = region
	}
	info, _ := anypb.New(&errdetails.ErrorInfo{Reason: "RESOURCE_EXHAUSTED", Domain: "googleapis.com", Metadata: md})
	help, _ := anypb.New(&errdetails.Help{Links: []*errdetails.Help_Link{{
		Description: "Request a higher quota limit.", Url: "https://cloud.google.com/docs/quotas/help/request_increase"}}})
	return &apierror.Error{Code: codes.ResourceExhausted, Message: msg, Reason: "quotaExceeded", Details: []*anypb.Any{info, help}}
}

// checkQuota refuses one more of quota id when count meets its value.
func checkQuota(id, project, region string, count int) error {
	if v := quotaValue(project, id, region); v >= 0 && int64(count) >= v {
		return quotaExceeded(id, project, region, v)
	}
	return nil
}

func limitExceeded(format string, a ...any) error {
	return &apierror.Error{Code: codes.ResourceExhausted, Message: fmt.Sprintf(format, a...)}
}

// checkLinkLimit refuses a hybrid spoke linking more resources than its
// type's limit.
func checkLinkLimit(t ncpb.SpokeType, field string, n int) error {
	limit := 0
	switch t {
	case ncpb.SpokeType_VPN_TUNNEL:
		limit = maxVPNTunnelsPerSpoke
	case ncpb.SpokeType_INTERCONNECT_ATTACHMENT:
		limit = maxAttachmentsPerSpoke
	case ncpb.SpokeType_ROUTER_APPLIANCE:
		limit = maxRouterAppliancesPerSpoke
	default:
		return nil
	}
	if n > limit {
		return apierror.InvalidArgument("%s has %d resources; a spoke links at most %d", field, n, limit)
	}
	return nil
}

// checkNewSpokeQuotasLocked refuses a new spoke sp (its hub and type
// set) of project in location past a quota or a hub's limit; active is
// whether it is to be ACTIVE at once.
func (s *Server) checkNewSpokeQuotasLocked(sp *ncpb.Spoke, project, location string, active bool) error {
	if isVPCSpoke(sp) {
		n, inHub := 0, 0
		for _, o := range s.spokes {
			if !isVPCSpoke(o) {
				continue
			}
			if spokeProject(o) == project {
				n++
			}
			if o.GetHub() == sp.GetHub() {
				inHub++
			}
		}
		if err := checkQuota(QuotaVPCSpokes, project, "", n); err != nil {
			return err
		}
		if inHub >= maxVPCSpokesPerHub {
			return limitExceeded("The hub %s has %d VPC spokes, active and inactive: a hub has at most %d", sp.GetHub(), inHub, maxVPCSpokesPerHub)
		}
		if active {
			if err := s.checkActiveVPCSpokesLocked(sp.GetHub()); err != nil {
				return err
			}
			return s.checkSubnetRoutesLocked(sp)
		}
		return nil
	}
	if sp.GetGateway() != nil {
		n := 0
		for _, o := range s.spokes {
			if o.GetGateway() != nil && o.GetHub() == sp.GetHub() && spokeLocation(o) == location {
				n++
			}
		}
		return checkQuota(QuotaGatewaySpokes, project, location, n)
	}
	if err := s.checkRoutingVPCsLocked(sp); err != nil {
		return err
	}
	id := ""
	switch sp.GetSpokeType() {
	case ncpb.SpokeType_VPN_TUNNEL:
		id = QuotaVPNSpokes
	case ncpb.SpokeType_INTERCONNECT_ATTACHMENT:
		id = QuotaAttachmentSpokes
	case ncpb.SpokeType_ROUTER_APPLIANCE:
		id = QuotaApplianceSpokes
	default:
		return nil
	}
	n := 0
	for _, o := range s.spokes {
		if o.GetSpokeType() == sp.GetSpokeType() && spokeProject(o) == project && spokeLocation(o) == location {
			n++
		}
	}
	return checkQuota(id, project, location, n)
}

// checkSubnetRoutesLocked refuses VPC spoke sp turning ACTIVE when a
// route table of its hub would then hold more subnet routes than the
// hub's project's routes_per_route_table quota (#2425).
func (s *Server) checkSubnetRoutesLocked(sp *ncpb.Spoke) error {
	hubProject := spokeProject(&ncpb.Spoke{Name: sp.GetHub()})
	v := quotaValue(hubProject, QuotaSubnetRoutes, "")
	if v < 0 {
		return nil
	}
	cand := clone(sp)
	cand.State = ncpb.State_ACTIVE
	for table := range s.routeTables {
		if !strings.HasPrefix(table, sp.GetHub()+"/routeTables/") {
			continue
		}
		group := sp.GetHub() + "/groups/" + table[strings.LastIndex(table, "/")+1:]
		ids := map[string]bool{}
		routes := s.tableRoutesLocked(sp.GetHub(), group)
		if exportsInto(cand.GetGroup(), group) {
			routes = append(routes, s.spokeRoutesLocked(cand)...)
		}
		for _, r := range routes {
			if r.typ == ncpb.RouteType_VPC_PRIMARY_SUBNET || r.typ == ncpb.RouteType_VPC_SECONDARY_SUBNET {
				ids[routeID(r)] = true
			}
		}
		if int64(len(ids)) > v {
			return quotaExceeded(QuotaSubnetRoutes, hubProject, "", v)
		}
	}
	return nil
}

// checkRoutingVPCsLocked refuses hybrid spoke sp when its VPC network is
// not yet a routing VPC of its hub and the hub has as many as its
// project's routing_vpcs_per_hub quota (#2425).
func (s *Server) checkRoutingVPCsLocked(sp *ncpb.Spoke) error {
	network, _, _, _ := hybridOf(sp)
	if network == "" {
		return nil
	}
	nets := map[string]bool{}
	for _, o := range s.spokes {
		if o.GetHub() != sp.GetHub() || isVPCSpoke(o) {
			continue
		}
		if n, _, _, _ := hybridOf(o); n != "" {
			nets[computeRel(n)] = true
		}
	}
	if nets[computeRel(network)] {
		return nil
	}
	return checkQuota(QuotaRoutingVPCs, spokeProject(&ncpb.Spoke{Name: sp.GetHub()}), "", len(nets))
}

// checkActiveVPCSpokesLocked refuses one more ACTIVE VPC spoke of hub:
// the hub's project's quota, at most the limit of 250.
func (s *Server) checkActiveVPCSpokesLocked(hub string) error {
	n := 0
	for _, o := range s.spokes {
		if isVPCSpoke(o) && o.GetHub() == hub && o.GetState() == ncpb.State_ACTIVE {
			n++
		}
	}
	hubProject := spokeProject(&ncpb.Spoke{Name: hub})
	return checkQuota(QuotaActiveVPCSpokeHub, hubProject, "", n)
}

// checkHubQuotaLocked refuses a new hub of project past its quota.
func (s *Server) checkHubQuotaLocked(project string) error {
	n := 0
	for k := range s.hubs {
		if spokeProject(&ncpb.Spoke{Name: k}) == project {
			n++
		}
	}
	return checkQuota(QuotaHubs, project, "", n)
}

// spokeProject is the project segment of a resource name.
func spokeProject(sp *ncpb.Spoke) string {
	return segment(sp.GetName(), 1)
}

// spokeLocation is the location segment of a resource name.
func spokeLocation(sp *ncpb.Spoke) string {
	return segment(sp.GetName(), 3)
}

func segment(name string, i int) string {
	n := 0
	start := 0
	for j := 0; j <= len(name); j++ {
		if j == len(name) || name[j] == '/' {
			if n == i {
				return name[start:j]
			}
			n++
			start = j + 1
		}
	}
	return ""
}

// quota413 answers the JSON API's quota refusals (429, RESOURCE_EXHAUSTED
// with the quotaExceeded reason) 413, as the quotas page gives it.
type quota413 struct {
	http.ResponseWriter
	hit bool
}

func (w *quota413) WriteHeader(code int) {
	if code == http.StatusTooManyRequests {
		w.hit = true
		w.Header().Del("Content-Length")
		code = http.StatusRequestEntityTooLarge
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *quota413) Write(b []byte) (int, error) {
	if w.hit {
		out := bytes.Replace(b, []byte(`"code":429`), []byte(`"code":413`), 1)
		out = bytes.Replace(out, []byte(`"code": 429`), []byte(`"code": 413`), 1)
		if _, err := w.ResponseWriter.Write(out); err != nil {
			return 0, err
		}
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *quota413) Unwrap() http.ResponseWriter { return w.ResponseWriter }
