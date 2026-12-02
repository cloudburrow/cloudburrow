package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/iam/apiv1/iampb"
	dnsv1 "google.golang.org/api/dns/v1"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
)

// Cloud DNS's console, round 3 (#2350), as Google's console draws it
// (dns/docs/dnssec-config, dns/docs/zones/manage-routing-policies,
// dns/docs/zones/managed-reverse-lookup-zones, dns/docs/zones/iam-per-resource-zones,
// dns/docs/outbound-endpoints-overview, read 2026-12-01): a public zone's
// DNSSEC (Off, On, Transfer) and its Registrar setup (the DS record and
// the zone's keys); a record set's Routing policy (Weighted round robin,
// Geo-based, Failover) with its items, health-checked targets and health
// check; Create a DNS zone's Managed reverse lookup zone; a zone's
// Permissions; and the outbound endpoints (Preview), which Google's
// console does not show (UNVERIFIED, re-read 2026-12-01: the page above
// gives gcloud and the API only), on a tab of their own.

func dnssecState(z *dnsv1.ManagedZone) string {
	if z.DnssecConfig == nil || z.DnssecConfig.State == "" {
		return "off"
	}
	return z.DnssecConfig.State
}

func dnssecLabel(z *dnsv1.ManagedZone) string {
	switch dnssecState(z) {
	case "on":
		return "On"
	case "transfer":
		return "Transfer"
	}
	return "Off"
}

func routingLabel(r *dnsv1.ResourceRecordSet) string {
	rp := r.RoutingPolicy
	switch {
	case rp == nil:
		return "Default"
	case rp.Wrr != nil:
		return "Weighted round robin"
	case rp.Geo != nil:
		if rp.Geo.EnableFencing {
			return "Geo-based (fenced)"
		}
		return "Geo-based"
	case rp.PrimaryBackup != nil:
		return "Failover"
	}
	return "Default"
}

// targetText is a health-checked target as the item lines write it: an
// external endpoint's address, or ilb:REGION/RULE for an internal load
// balancer's forwarding rule found by address.
func targetsText(t *dnsv1.RRSetRoutingPolicyHealthCheckTargets) []string {
	if t == nil {
		return nil
	}
	var out []string
	for _, lb := range t.InternalLoadBalancers {
		region := lb.Region
		if region == "" {
			region = "global"
		}
		out = append(out, "ilb:"+region+"/"+lb.IpAddress+":"+lb.Port)
	}
	return append(out, t.ExternalEndpoints...)
}

// recordData is a record set's data: its records, or its policy's items,
// one a line.
func recordData(r *dnsv1.ResourceRecordSet) string {
	rp := r.RoutingPolicy
	if rp == nil {
		return strings.Join(r.Rrdatas, "\n")
	}
	var lines []string
	switch {
	case rp.Wrr != nil:
		for _, it := range rp.Wrr.Items {
			lines = append(lines, strconv.FormatFloat(it.Weight, 'f', -1, 64)+": "+strings.Join(append(append([]string{}, it.Rrdatas...), targetsText(it.HealthCheckedTargets)...), ", "))
		}
	case rp.Geo != nil:
		for _, it := range rp.Geo.Items {
			lines = append(lines, it.Location+": "+strings.Join(append(append([]string{}, it.Rrdatas...), targetsText(it.HealthCheckedTargets)...), ", "))
		}
	case rp.PrimaryBackup != nil:
		lines = append(lines, "primary: "+strings.Join(targetsText(rp.PrimaryBackup.PrimaryTargets), ", "))
		if b := rp.PrimaryBackup.BackupGeoTargets; b != nil {
			for _, it := range b.Items {
				lines = append(lines, "backup "+it.Location+": "+strings.Join(append(append([]string{}, it.Rrdatas...), targetsText(it.HealthCheckedTargets)...), ", "))
			}
		}
	}
	return strings.Join(lines, "\n")
}

// routingFields are Create record set's Routing policy and its items.
func routingFields(z *dnsv1.ManagedZone, r *dnsv1.ResourceRecordSet) []console.Field {
	kind, items, primary, hc, trickle, fencing := "default", "", "", "", "0", "false"
	if r != nil && r.RoutingPolicy != nil {
		rp := r.RoutingPolicy
		hc = vpcLast(rp.HealthCheck)
		switch {
		case rp.Wrr != nil:
			kind, items = "wrr", recordData(r)
		case rp.Geo != nil:
			kind, items, fencing = "geo", recordData(r), strconv.FormatBool(rp.Geo.EnableFencing)
		case rp.PrimaryBackup != nil:
			kind = "failover"
			primary = strings.Join(targetsText(rp.PrimaryBackup.PrimaryTargets), "\n")
			var lines []string
			if b := rp.PrimaryBackup.BackupGeoTargets; b != nil {
				for _, it := range b.Items {
					lines = append(lines, it.Location+": "+strings.Join(append(append([]string{}, it.Rrdatas...), targetsText(it.HealthCheckedTargets)...), ", "))
				}
				fencing = strconv.FormatBool(b.EnableFencing)
			}
			items = strings.Join(lines, "\n")
			trickle = strconv.FormatFloat(rp.PrimaryBackup.TrickleTraffic, 'f', -1, 64)
		}
	}
	target := "an internal load balancer's forwarding rule as ilb:REGION/RULE_NAME (private zones, A records)"
	if z.Visibility != "private" {
		target = "an external endpoint's address, health checked with the health check below (public zones, A and AAAA records)"
	}
	return []console.Field{
		{Name: "routingPolicy", Label: "Routing policy", Type: "select", Default: kind, Options: []string{"default", "wrr", "geo", "failover"},
			OptionLabels: map[string]string{"default": "Default record type", "wrr": "Weighted round robin", "geo": "Geo-based", "failover": "Failover"}},
		{Name: "policyItems", Label: "Policy items", Type: "textarea", Default: items, ShowWhen: "routingPolicy=wrr|geo|failover",
			Help: "One item per line: WEIGHT: DATA, DATA for weighted round robin (0 to 1000), REGION: DATA, DATA for geo-based and a failover's backup. " +
				"A DATA is a record, or " + target + "."},
		{Name: "primaryTargets", Label: "Primary health-checked targets", Type: "textarea", Default: primary, ShowWhen: "routingPolicy=failover",
			Help: "One per line: " + target + "."},
		{Name: "trickle", Label: "Trickle ratio", Type: "text", Default: trickle, ShowWhen: "routingPolicy=failover",
			Help: "The share of the traffic sent to the backup while the primary is healthy, 0 to 1."},
		{Name: "fencing", Label: "Geo fencing", Type: "checkbox", Default: fencing, ShowWhen: "routingPolicy=geo|failover",
			Help: "Answer from the asker's region's item even when its targets are unhealthy."},
		{Name: "healthCheck", Label: "Health check", Type: "text", Default: hc, ShowWhen: "routingPolicy=wrr|geo|failover",
			Help: "A public zone's external endpoints' health check, by name or URL."},
	}
}

// recordFromForm is the record set a form describes, its routing policy
// with it.
func (p cloudDNSProvider) recordFromForm(project string, z *dnsv1.ManagedZone, values map[string]string) (*dnsv1.ResourceRecordSet, error) {
	r, err := recordFromForm(z, values)
	if err != nil {
		return nil, err
	}
	kind := values["routingPolicy"]
	if kind == "" || kind == "default" {
		r.RoutingPolicy = nil
		if len(r.Rrdatas) == 0 {
			return nil, errors.New("resource record data: at least one record")
		}
		return r, nil
	}
	r.Rrdatas = nil
	rp := &dnsv1.RRSetRoutingPolicy{}
	if hc := strings.TrimSpace(values["healthCheck"]); hc != "" {
		rp.HealthCheck = hc
	}
	fencing := values["fencing"] == "true"
	parseItem := func(line string) (key string, data []string, targets *dnsv1.RRSetRoutingPolicyHealthCheckTargets, err error) {
		k, rest, ok := strings.Cut(line, ":")
		if !ok {
			return "", nil, nil, fmt.Errorf("policy item %q: KEY: DATA", line)
		}
		data, targets, err = p.itemData(project, z, r.Type, rest, rp.HealthCheck != "")
		return strings.TrimSpace(k), data, targets, err
	}
	geo := func(lines []string) (*dnsv1.RRSetRoutingPolicyGeoPolicy, error) {
		g := &dnsv1.RRSetRoutingPolicyGeoPolicy{EnableFencing: fencing}
		for _, l := range lines {
			loc, data, t, err := parseItem(l)
			if err != nil {
				return nil, err
			}
			g.Items = append(g.Items, &dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{Location: loc, Rrdatas: data, HealthCheckedTargets: t})
		}
		return g, nil
	}
	lines := itemLines(values["policyItems"])
	switch kind {
	case "wrr":
		w := &dnsv1.RRSetRoutingPolicyWrrPolicy{}
		for _, l := range lines {
			k, data, t, err := parseItem(l)
			if err != nil {
				return nil, err
			}
			weight, err := strconv.ParseFloat(k, 64)
			if err != nil {
				return nil, fmt.Errorf("policy item %q: the weight is a number", l)
			}
			w.Items = append(w.Items, &dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{Weight: weight, Rrdatas: data, HealthCheckedTargets: t,
				ForceSendFields: []string{"Weight"}})
		}
		rp.Wrr = w
	case "geo":
		g, err := geo(lines)
		if err != nil {
			return nil, err
		}
		rp.Geo = g
	case "failover":
		var b []string
		for _, l := range lines {
			b = append(b, strings.TrimPrefix(strings.TrimSpace(l), "backup "))
		}
		g, err := geo(b)
		if err != nil {
			return nil, err
		}
		_, t, err := p.itemData(project, z, r.Type, strings.Join(splitLines(values["primaryTargets"]), ","), true)
		if err != nil {
			return nil, err
		}
		trickle, err := strconv.ParseFloat(strings.TrimSpace(values["trickle"]), 64)
		if err != nil && strings.TrimSpace(values["trickle"]) != "" {
			return nil, fmt.Errorf("trickle ratio %q is not a number", values["trickle"])
		}
		rp.PrimaryBackup = &dnsv1.RRSetRoutingPolicyPrimaryBackupPolicy{PrimaryTargets: t, BackupGeoTargets: g, TrickleTraffic: trickle}
	default:
		return nil, fmt.Errorf("routing policy %q", kind)
	}
	r.RoutingPolicy = rp
	return r, nil
}

// itemLines are a textarea's non-empty lines (an item's DATA list has
// commas).
func itemLines(v string) []string {
	var out []string
	for _, l := range strings.Split(v, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// itemData splits an item's DATA list into records and health-checked
// targets: ilb:REGION/RULE (or ilb:REGION/IP:PORT, as the page shows one)
// for an internal load balancer, and, with a health check, a public
// zone's addresses as external endpoints.
func (p cloudDNSProvider) itemData(project string, z *dnsv1.ManagedZone, typ, list string, health bool) ([]string, *dnsv1.RRSetRoutingPolicyHealthCheckTargets, error) {
	var data []string
	var t *dnsv1.RRSetRoutingPolicyHealthCheckTargets
	for _, d := range strings.Split(list, ",") {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if ref, ok := strings.CutPrefix(d, "ilb:"); ok {
			lb, err := p.ilbTarget(project, ref)
			if err != nil {
				return nil, nil, err
			}
			if t == nil {
				t = &dnsv1.RRSetRoutingPolicyHealthCheckTargets{}
			}
			t.InternalLoadBalancers = append(t.InternalLoadBalancers, lb)
			continue
		}
		if health && z.Visibility != "private" && net.ParseIP(d) != nil {
			if t == nil {
				t = &dnsv1.RRSetRoutingPolicyHealthCheckTargets{}
			}
			t.ExternalEndpoints = append(t.ExternalEndpoints, d)
			continue
		}
		data = append(data, d)
	}
	return data, t, nil
}

// ilbTarget is the load balancer target of REGION/RULE, or of REGION/IP:PORT
// as the page writes one back.
func (p cloudDNSProvider) ilbTarget(project, ref string) (*dnsv1.RRSetRoutingPolicyLoadBalancerTarget, error) {
	region, name, ok := strings.Cut(ref, "/")
	if !ok {
		return nil, fmt.Errorf("internal load balancer %q: ilb:REGION/RULE_NAME", ref)
	}
	if host, port, err := net.SplitHostPort(name); err == nil && net.ParseIP(host) != nil {
		// Written back from the page: kept as it was.
		return p.ilbByAddress(project, region, host, port)
	}
	if p.api() == nil {
		return nil, errors.New(computeNotStarted)
	}
	lb, ok := p.api().InternalLBRule(project, region, name)
	if !ok {
		return nil, fmt.Errorf("%s is not an internal load balancer's forwarding rule in %s", name, region)
	}
	return &dnsv1.RRSetRoutingPolicyLoadBalancerTarget{LoadBalancerType: lb.Type, IpAddress: lb.IP, Port: lb.Port, IpProtocol: lb.Protocol,
		NetworkUrl: lb.Network, Project: lb.Project, Region: lb.Region}, nil
}

// ilbByAddress finds an existing record set's target again by its address,
// from the zone's own record sets.
func (p cloudDNSProvider) ilbByAddress(project, region, ip, port string) (*dnsv1.RRSetRoutingPolicyLoadBalancerTarget, error) {
	page, err := p.dns().ListZones(project, "", 500, "")
	if err != nil {
		return nil, err
	}
	for _, z := range page.ManagedZones {
		sets, err := p.dns().ListRecordSets(project, z.Name, "", "", "", 500, "")
		if err != nil {
			continue
		}
		for _, r := range sets.Rrsets {
			for _, lb := range allILBs(r.RoutingPolicy) {
				reg := lb.Region
				if reg == "" {
					reg = "global"
				}
				if lb.IpAddress == ip && lb.Port == port && reg == region {
					c := *lb
					return &c, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("no internal load balancer %s:%s in %s: name its forwarding rule, ilb:REGION/RULE_NAME", ip, port, region)
}

func allILBs(rp *dnsv1.RRSetRoutingPolicy) []*dnsv1.RRSetRoutingPolicyLoadBalancerTarget {
	if rp == nil {
		return nil
	}
	var out []*dnsv1.RRSetRoutingPolicyLoadBalancerTarget
	add := func(t *dnsv1.RRSetRoutingPolicyHealthCheckTargets) {
		if t != nil {
			out = append(out, t.InternalLoadBalancers...)
		}
	}
	if rp.Wrr != nil {
		for _, it := range rp.Wrr.Items {
			add(it.HealthCheckedTargets)
		}
	}
	geo := func(g *dnsv1.RRSetRoutingPolicyGeoPolicy) {
		if g != nil {
			for _, it := range g.Items {
				add(it.HealthCheckedTargets)
			}
		}
	}
	geo(rp.Geo)
	if rp.PrimaryBackup != nil {
		add(rp.PrimaryBackup.PrimaryTargets)
		geo(rp.PrimaryBackup.BackupGeoTargets)
	}
	return out
}

// registrarSetup is a signed zone's Registrar setup: the DS record to give
// the registrar and the zone's keys.
func (p cloudDNSProvider) registrarSetup(project string, z *dnsv1.ManagedZone) (console.Section, bool) {
	if dnssecState(z) == "off" {
		return console.Section{}, false
	}
	keys, err := p.dns().ListDNSKeys(project, z.Name, "sha256", 0, "")
	if err != nil {
		return console.Section{}, false
	}
	l := console.Listing{Columns: []string{"Key type", "Algorithm", "Key length", "Key tag", "Active", "DS record"}, Noun: "keys"}
	for _, k := range keys.DnsKeys {
		ds := ""
		for _, d := range k.Digests {
			ds = fmt.Sprintf("%s DS %d %d %d %s", z.DnsName, k.KeyTag, dnssecAlgorithmNumber(k.Algorithm), 2, d.Digest)
		}
		typ := "Zone signing"
		if k.Type == "keySigning" {
			typ = "Key signing"
		}
		l.Items = append(l.Items, console.Resource{Name: k.Id, Fields: map[string]string{"Key type": typ, "Algorithm": strings.ToUpper(k.Algorithm),
			"Key length": strconv.FormatInt(k.KeyLength, 10), "Key tag": strconv.FormatInt(k.KeyTag, 10), "Active": onOff(k.IsActive), "DS record": vpcDash(ds)}})
	}
	sort.Slice(l.Items, func(i, j int) bool { return l.Items[i].Fields["Key type"] < l.Items[j].Fields["Key type"] })
	l.Total = len(l.Items)
	return console.Section{ID: "registrar", Label: "Registrar setup", Listing: l,
		Note: "Give your registrar the key-signing key's DS record so resolvers validate the zone's signatures."}, true
}

func dnssecAlgorithmNumber(a string) int {
	return map[string]int{"rsasha1": 5, "rsasha256": 8, "rsasha512": 10, "ecdsap256sha256": 13, "ecdsap384sha384": 14}[a]
}

// The zone's Permissions tab.

// dnsZoneIAM is a managed zone's IAM methods, as the API serves them.
type dnsZoneIAM struct{ s *dns.Server }

func dnsZoneOf(resource string) (project, zone string, err error) {
	p := strings.Split(resource, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "managedZones" {
		return "", "", fmt.Errorf("%s is not a managed zone", resource)
	}
	return p[1], p[3], nil
}

func (d dnsZoneIAM) GetIamPolicy(_ context.Context, req *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	project, zone, err := dnsZoneOf(req.GetResource())
	if err != nil {
		return nil, err
	}
	return d.s.GetZoneIAMPolicy(project, zone, req.GetOptions())
}

func (d dnsZoneIAM) SetIamPolicy(_ context.Context, req *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	project, zone, err := dnsZoneOf(req.GetResource())
	if err != nil {
		return nil, err
	}
	return d.s.SetZoneIAMPolicy(project, zone, req)
}

func (d dnsZoneIAM) TestIamPermissions(_ context.Context, req *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	project, zone, err := dnsZoneOf(req.GetResource())
	if err != nil {
		return nil, err
	}
	held, err := d.s.TestZoneIAMPermissions(project, zone, req.GetPermissions())
	if err != nil {
		return nil, err
	}
	return &iampb.TestIamPermissionsResponse{Permissions: held}, nil
}

const cloudDNSIAMEnforced = "With --iam-enforcement=on, Cloud DNS checks a zone's bindings beside the project's on every call on the zone " +
	"and what is in it (DNS Administrator and DNS Reader may be granted here). With enforcement off, nothing is checked (ADR-0006)."

func (p cloudDNSProvider) PolicyOn(_ context.Context, path []string) *console.PolicyTarget {
	if len(path) != 1 {
		return nil
	}
	return &console.PolicyTarget{Link: compatibilityDoc + "cloud-dns--dnsgoogleapiscom-v1", RoleHelp: roleHelp("Cloud DNS", "roles/dns.reader"),
		Conditions: true, Enforced: cloudDNSIAMEnforced}
}

func (p cloudDNSProvider) zoneResource(project string, path []string) (string, error) {
	if p.dns() == nil {
		return "", errors.New(computeNotStarted)
	}
	if len(path) != 1 {
		return "", errors.New("a zone is addressed by its name")
	}
	return "projects/" + project + "/managedZones/" + path[0], nil
}

func (p cloudDNSProvider) GetPolicy(ctx context.Context, project string, path []string) (console.Policy, error) {
	res, err := p.zoneResource(project, path)
	if err != nil {
		return console.Policy{}, err
	}
	return getProtoPolicy(ctx, dnsZoneIAM{p.dns()}, res)
}

func (p cloudDNSProvider) SetPolicy(ctx context.Context, project string, path []string, pol console.Policy) error {
	res, err := p.zoneResource(project, path)
	if err != nil {
		return err
	}
	return setProtoPolicy(ctx, dnsZoneIAM{p.dns()}, res, pol)
}

func (p cloudDNSProvider) TestPermissions(ctx context.Context, project string, path []string, perms []string) ([]string, error) {
	res, err := p.zoneResource(project, path)
	if err != nil {
		return nil, err
	}
	return testProtoPermissions(ctx, dnsZoneIAM{p.dns()}, res, perms)
}

var _ console.PolicyEditor = cloudDNSProvider{}

// The Outbound endpoints tab.

type cloudDNSOutboundProvider struct{ computeScreen }

func (cloudDNSOutboundProvider) ID() string    { return "netservices-dns-outbound" }
func (cloudDNSOutboundProvider) Title() string { return "Outbound endpoints" }

func (p cloudDNSOutboundProvider) dns() *dns.Server {
	if p.svc == nil || p.svc.cloudDNS == nil {
		return nil
	}
	return p.svc.cloudDNS.api
}

const cloudDNSOutboundNote = "An outbound endpoint (Preview) is an address of a region's proxy-only subnet that a forwarding zone's or server policy's queries leave from: " +
	"the targets' firewall rules must allow it on port 53. Name it in a forwarding zone's or policy's Outbound endpoints."

func outboundColumns() []string {
	return []string{"Region", "Network", "Subnetwork", "Endpoint IP", "Description"}
}

func outboundRow(e *dnsv1.OutboundEndpoint) console.Resource {
	parts := strings.Split(e.Name, "/")
	region, name := parts[3], parts[5]
	return console.Resource{Name: name, Opens: []string{region, name}, Target: []string{region, name},
		Fields: map[string]string{"Region": region, "Network": vpcLast(e.Network), "Subnetwork": vpcLast(e.Subnetwork), "Endpoint IP": e.EndpointIp,
			"Description": vpcDash(e.Description)},
		Actions: []console.Action{{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
			Confirm: "Delete outbound endpoint " + name + "? One a zone or policy still names cannot be deleted."}}}
}

func (p cloudDNSOutboundProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: outboundColumns(), Noun: "outbound endpoints", Note: cloudDNSOutboundNote}
	if p.dns() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Outbound endpoints are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	regions := append([]string(nil), p.dnsRegions()...)
	for _, r := range regions {
		out, err := p.dns().ListOutboundEndpoints("projects/"+project+"/locations/"+r, 0, "")
		if err != nil {
			return listing, err
		}
		for _, e := range out.OutboundEndpoints {
			listing.Items = append(listing.Items, outboundRow(e))
		}
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (p cloudDNSOutboundProvider) dnsRegions() []string {
	return p.dns().Regions()
}

func (cloudDNSOutboundProvider) CreateOnPage() bool  { return true }
func (cloudDNSOutboundProvider) CreateTitle() string { return "Create outbound endpoint" }

func outboundFields(networks []string) []console.Field {
	nf := console.Field{Name: "network", Label: "Network", Type: "select", Options: networks, Required: true}
	if networks == nil {
		nf.Type = "text"
	}
	return []console.Field{
		{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`,
			Help: "Lowercase letters, numbers and hyphens, starting with a letter; at most 63 characters."},
		{Name: "region", Label: "Region", Type: "text", Required: true, Help: "The proxy-only subnet's region, such as us-central1."},
		nf,
		{Name: "subnetwork", Label: "Proxy-only subnet", Type: "text", Required: true,
			Help: "A subnet of the network in the region with purpose REGIONAL_MANAGED_PROXY."},
		{Name: "endpointIp", Label: "Endpoint IP", Type: "text", Help: "Optional: an unused address of the subnet; empty picks one."},
		{Name: "description", Label: "Description", Type: "text"},
	}
}

func (p cloudDNSOutboundProvider) CreateForm() (string, []console.Field) {
	return "Create outbound endpoint", outboundFields(nil)
}

func (p cloudDNSOutboundProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	if p.api() == nil || project == "" {
		return outboundFields(nil)
	}
	return outboundFields(p.networkNames(ctx, project))
}

func (p cloudDNSOutboundProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if p.dns() == nil {
		return "", errors.New(computeNotStarted)
	}
	region := strings.TrimSpace(values["region"])
	sub := strings.TrimSpace(values["subnetwork"])
	if !strings.Contains(sub, "/") {
		sub = "projects/" + project + "/regions/" + region + "/subnetworks/" + sub
	}
	name := strings.TrimSpace(values["name"])
	_, err := p.dns().CreateOutboundEndpoint("projects/"+project+"/locations/"+region, region, name, &dnsv1.OutboundEndpoint{
		Network: peerURL(project, strings.TrimSpace(values["network"])), Subnetwork: sub, EndpointIp: strings.TrimSpace(values["endpointIp"]),
		Description: strings.TrimSpace(values["description"])})
	if err != nil {
		return "", err
	}
	return name, nil
}

func (p cloudDNSOutboundProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.dns() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	if len(path) != 2 {
		return console.Detail{Unavailable: fmt.Sprintf("an outbound endpoint is addressed by its region and name, not %v", path)}, nil
	}
	e, err := p.dns().GetOutboundEndpoint("projects/" + project + "/locations/" + path[0] + "/outboundEndpoints/" + path[1])
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	row := outboundRow(e)
	props := []console.Property{{Label: "Name", Value: path[1]}}
	for _, c := range outboundColumns() {
		props = append(props, console.Property{Label: c, Value: row.Fields[c]})
	}
	props = append(props, console.Property{Label: "Created", Value: e.CreateTime})
	return console.Detail{Title: path[1], Heading: "Outbound endpoint details", Sections: []console.Section{
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
	}}, nil
}

func (p cloudDNSOutboundProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 2 {
		return nil
	}
	return []console.Action{{ID: "edit", Label: "Edit", Submit: "Save", Title: "Edit outbound endpoint " + path[1],
		Fields: []console.Field{{Name: "description", Label: "Description", Type: "text"}}},
		{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, ConfirmStyle: console.DeleteConfirmClick,
			Confirm: "Delete outbound endpoint " + path[1] + "?"}}
}

func (p cloudDNSOutboundProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if p.dns() == nil {
		return errors.New(computeNotStarted)
	}
	if len(path) != 2 {
		return fmt.Errorf("%s is not available here", action)
	}
	name := "projects/" + project + "/locations/" + path[0] + "/outboundEndpoints/" + path[1]
	switch action {
	case "delete":
		_, err := p.dns().DeleteOutboundEndpoint(name)
		return err
	case "edit":
		_, err := p.dns().PatchOutboundEndpoint(name, &dnsv1.OutboundEndpoint{Description: strings.TrimSpace(values["description"])},
			map[string]bool{"description": true}, "description")
		return err
	}
	return fmt.Errorf("%s is not available here", action)
}

func (p cloudDNSOutboundProvider) Act(ctx context.Context, project string, target []string, action string) error {
	return p.ActAt(ctx, project, target, action, nil)
}
