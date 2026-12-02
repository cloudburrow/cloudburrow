package dns

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"

	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// Routing policies and ALIAS records (#2350, round 3), as Google
// documents them (read 2026-12-01):
//   - https://docs.cloud.google.com/dns/docs/routing-policies-overview: a
//     record set has either rrdatas or a routing policy, "not both"; the
//     policy is weighted round robin, geolocation (optionally fenced) or
//     failover (primary targets, a geolocation backup and a trickle ratio);
//     A, AAAA, CNAME, MX, SRV and TXT take one, health checks only A (both
//     kinds of zone) and AAAA (public zones); "Combining WRR and
//     geolocation routing policies is not supported" beyond failover's
//     geolocation backup; no policy in forwarding, peering, managed reverse
//     lookup or Service Directory zones; weights "from 0 to 1000"; a
//     location "should correspond to a GCP region"; "If there are multiple
//     items with the same location, an error is returned"; WRR returns one
//     weighted bucket's records, in random order, all weights 0 an equal
//     split; geolocation answers a private zone's query from the asking
//     VM's region, the nearest region when no item matches; with fencing a
//     bucket whose targets are all unhealthy is answered as it is, without
//     failing over to the next nearest; "If all policy buckets are
//     unhealthy, Cloud DNS behaves as if all endpoints are healthy"; WRR
//     falls back to the zero-weight items when every weighted one fails;
//     with DNSSEC "only a single IP address can be used within each policy
//     item" that is health checked;
//   - .../dns/docs/zones/manage-routing-policies: internal load balancers
//     are health checked in private zones only, external endpoints (with
//     routingPolicy.healthCheck) in public zones only; a passthrough load
//     balancer is healthy when at least 20% of its backends are, "A load
//     balancer with no backends is considered healthy";
//   - https://docs.cloud.google.com/dns/quotas: "Number of items per
//     routing policy: 100";
//   - https://docs.cloud.google.com/dns/docs/records-overview: ALIAS
//     (Preview) "behaves like a CNAME record but can only be used at the
//     zone apex and only responds to address record (A or AAAA) queries";
//     "Alias records are only available for Cloud DNS public zones"; Cloud
//     DNS resolves the canonical name and answers synthesized A or AAAA
//     records with no CNAME, at the lower of the two TTLs; anything but
//     NOERROR from the target is SERVFAIL, NODATA stays NODATA.
//
// Distances between regions are great-circle distances between the
// regions' cities (https://cloud.google.com/about/locations); a query
// without a region (the host's, on the Cloud DNS port) is from
// the instance's default region, us-central1, as no address is
// geolocated here.

// routingTypes are the types that take a routing policy.
var routingTypes = map[string]bool{"A": true, "AAAA": true, "CNAME": true, "MX": true, "SRV": true, "TXT": true}

// lbTypes are LoadBalancerTarget.loadBalancerType's values.
var lbTypes = map[string]bool{"regionalL4ilb": true, "regionalL7ilb": true, "globalL7ilb": true}

// ILBTarget is an internal load balancer a routing policy item health
// checks: its forwarding rule's address, port and protocol, in network
// (relative), project and region.
type ILBTarget struct {
	Type, IP, Protocol, Network, Project, Region string
	Port                                         int
}

// HealthTarget is one health-checked target: an internal load balancer,
// or an external endpoint's address with the policy's health check (a
// Compute Engine healthChecks URL).
type HealthTarget struct {
	ILB         *ILBTarget
	External    string
	HealthCheck string
}

// Key identifies the target.
func (t HealthTarget) Key() string {
	if t.ILB != nil {
		return fmt.Sprintf("ilb|%s|%s|%d|%s|%s|%s", t.ILB.Network, t.ILB.IP, t.ILB.Port, t.ILB.Protocol, t.ILB.Region, t.ILB.Type)
	}
	return "ext|" + t.HealthCheck + "|" + t.External
}

// routedItem is one item of a policy.
type routedItem struct {
	weight   float64
	location string
	rrs      []mdns.RR
	targets  []HealthTarget
}

// routedSet is a record set's routing policy, as the resolver needs it.
type routedSet struct {
	typ     uint16
	ttl     uint32
	kind    string // wrr, geo, failover
	items   []routedItem
	fencing bool
	primary *routedItem
	backup  []routedItem
	// backupFencing is the backup geolocation policy's enableFencing.
	backupFencing bool
	trickle       float64
}

// answerCtx is who asks, for a routing policy's choice.
type answerCtx struct {
	region  string
	healthy func(HealthTarget) bool
	rnd     func() float64
}

func (ac *answerCtx) random() float64 {
	if ac != nil && ac.rnd != nil {
		return ac.rnd()
	}
	return rand.Float64()
}

func (ac *answerCtx) isHealthy(t HealthTarget) bool {
	if ac == nil || ac.healthy == nil {
		return true
	}
	return ac.healthy(t)
}

// DefaultRegion is the region of a query that comes from no region.
const DefaultRegion = "us-central1"

// regionCities are the regions' cities' coordinates (latitude,
// longitude), for the nearest region.
var regionCities = map[string][2]float64{
	"africa-south1": {-26.20, 28.05}, "asia-east1": {24.07, 120.54}, "asia-east2": {22.32, 114.17},
	"asia-northeast1": {35.68, 139.69}, "asia-northeast2": {34.69, 135.50}, "asia-northeast3": {37.57, 126.98},
	"asia-south1": {19.08, 72.88}, "asia-south2": {28.61, 77.21}, "asia-southeast1": {1.35, 103.82},
	"asia-southeast2": {-6.21, 106.85}, "asia-southeast3": {13.75, 100.50}, "australia-southeast1": {-33.87, 151.21},
	"australia-southeast2": {-37.81, 144.96}, "europe-central2": {52.23, 21.01}, "europe-north1": {60.57, 27.20},
	"europe-north2": {59.33, 18.07}, "europe-west1": {50.45, 3.82}, "europe-west2": {51.51, -0.13},
	"europe-west3": {50.11, 8.68}, "europe-west4": {53.44, 6.83}, "europe-west6": {47.37, 8.54},
	"europe-west8": {45.46, 9.19}, "europe-west9": {48.86, 2.35}, "europe-west10": {52.52, 13.40},
	"europe-west12": {45.07, 7.69}, "europe-southwest1": {40.42, -3.70}, "me-central1": {25.29, 51.53},
	"me-central2": {26.43, 50.10}, "me-west1": {32.09, 34.78}, "northamerica-northeast1": {45.50, -73.57},
	"northamerica-northeast2": {43.65, -79.38}, "northamerica-south1": {20.59, -100.39}, "southamerica-east1": {-23.55, -46.63},
	"southamerica-west1": {-33.45, -70.67}, "us-central1": {41.26, -95.86}, "us-east1": {33.20, -80.01},
	"us-east4": {39.04, -77.49}, "us-east5": {39.96, -83.00}, "us-south1": {32.78, -96.80},
	"us-west1": {45.60, -121.18}, "us-west2": {34.05, -118.24}, "us-west3": {40.76, -111.89}, "us-west4": {36.17, -115.14},
}

// regionDistance is the great-circle distance between two regions' cities,
// in km; an unknown region is farthest.
func regionDistance(a, b string) float64 {
	if a == b {
		return 0
	}
	p, ok1 := regionCities[a]
	q, ok2 := regionCities[b]
	if !ok1 || !ok2 {
		return math.MaxFloat64
	}
	rad := math.Pi / 180
	dlat, dlon := (q[0]-p[0])*rad, (q[1]-p[1])*rad
	h := math.Sin(dlat/2)*math.Sin(dlat/2) + math.Cos(p[0]*rad)*math.Cos(q[0]*rad)*math.Sin(dlon/2)*math.Sin(dlon/2)
	return 2 * 6371 * math.Asin(math.Sqrt(h))
}

// HealthChecks checks a public zone's routingPolicy.healthCheck: the
// relative name (projects/P/global/healthChecks/H) of an existing health
// check, false when it names none. Nil refuses every one.
type HealthChecks func(url, project string) (string, bool)

// checkRoutingPolicy checks and normalises r's routing policy in z.
func (s *Server) checkRoutingPolicy(z *zone, path string, r *dnsv1.ResourceRecordSet) error {
	rp := r.RoutingPolicy
	f := path + ".routingPolicy"
	if len(r.Rrdatas) > 0 {
		// "Specify only one of rrset.rrdatas or rrset.routingPolicy"; the
		// text is UNVERIFIED (re-read 2026-12-01:
		// https://docs.cloud.google.com/dns/docs/zones/manage-routing-policies).
		return errf(http.StatusBadRequest, "invalid", "Invalid value for '%s': Specify only one of rrset.rrdatas or rrset.routingPolicy.", path)
	}
	if !routingTypes[r.Type] {
		return invalidValue(f, r.Type+" record sets take no routing policy")
	}
	if z.Zone.ReverseLookupConfig != nil {
		return invalidValue(f, "a managed reverse lookup zone takes no routing policy")
	}
	set := 0
	for _, b := range []bool{rp.Wrr != nil, rp.Geo != nil, rp.PrimaryBackup != nil} {
		if b {
			set++
		}
	}
	if set != 1 {
		return invalidValue(f, "exactly one of wrr, geo and primaryBackup")
	}
	rp.Kind = "dns#rRSetRoutingPolicy"
	private := z.Zone.Visibility == "private"
	signed := signedState(zoneState(z.Zone))
	hasExternal := false
	checkTargets := func(at string, t *dnsv1.RRSetRoutingPolicyHealthCheckTargets) error {
		if t == nil {
			return nil
		}
		if len(t.InternalLoadBalancers) == 0 && len(t.ExternalEndpoints) == 0 {
			return nil
		}
		if len(t.InternalLoadBalancers) > 0 && len(t.ExternalEndpoints) > 0 {
			return invalidValue(at, "internal load balancers and external endpoints in one item")
		}
		switch {
		case r.Type != "A" && r.Type != "AAAA":
			return invalidValue(at, r.Type+" record sets are not health checked")
		case r.Type == "AAAA" && private:
			return invalidValue(at, "AAAA record sets are health checked in public zones only")
		case len(t.InternalLoadBalancers) > 0 && !private:
			return invalidValue(at+".internalLoadBalancers", "internal load balancers are health checked in private zones only")
		case len(t.ExternalEndpoints) > 0 && private:
			return invalidValue(at+".externalEndpoints", "external endpoints are health checked in public zones only")
		}
		for i, ep := range t.ExternalEndpoints {
			a, err := netip.ParseAddr(ep)
			if err != nil || a.Is4() != (r.Type == "A") {
				return invalidValue(fmt.Sprintf("%s.externalEndpoints[%d]", at, i), ep)
			}
			hasExternal = true
		}
		for i, lb := range t.InternalLoadBalancers {
			lf := fmt.Sprintf("%s.internalLoadBalancers[%d]", at, i)
			if lb == nil {
				return required(lf)
			}
			if !lbTypes[lb.LoadBalancerType] {
				return invalidValue(lf+".loadBalancerType", lb.LoadBalancerType)
			}
			if a, err := netip.ParseAddr(lb.IpAddress); err != nil || !a.Is4() {
				return invalidValue(lf+".ipAddress", lb.IpAddress)
			}
			if p, err := strconv.Atoi(lb.Port); err != nil || p < 1 || p > 65535 {
				return invalidValue(lf+".port", lb.Port)
			}
			switch lb.IpProtocol {
			case "tcp", "udp":
			default:
				return invalidValue(lf+".ipProtocol", lb.IpProtocol)
			}
			if lb.Project == "" {
				return required(lf + ".project")
			}
			if lb.LoadBalancerType != "globalL7ilb" && !locations.IsComputeRegion(lb.Region) {
				return invalidValue(lf+".region", lb.Region)
			}
			if lb.NetworkUrl == "" {
				return required(lf + ".networkUrl")
			}
			rel, ok := s.network(lb.NetworkUrl, lb.Project)
			if !ok {
				return invalidValue(lf+".networkUrl", lb.NetworkUrl)
			}
			lb.NetworkUrl = computeURL + rel
			lb.Kind = "dns#rRSetRoutingPolicyLoadBalancerTarget"
		}
		if signed && len(t.InternalLoadBalancers)+len(t.ExternalEndpoints) > 1 {
			// "only a single IP address can be used within each policy item".
			return invalidValue(at, "a DNSSEC-signed zone's health-checked item has one address")
		}
		return nil
	}
	checkRR := func(at string, data []string) error {
		for i, d := range data {
			if _, ok := parseRR(r.Name, r.Type, r.Ttl, d); !ok {
				return invalidValue(fmt.Sprintf("%s.rrdatas[%d]", at, i), d)
			}
		}
		return nil
	}
	checkGeo := func(at string, g *dnsv1.RRSetRoutingPolicyGeoPolicy) error {
		if len(g.Items) == 0 {
			return required(at + ".items")
		}
		if len(g.Items) > int(Quotas.ItemsPerRoutingPolicy) {
			return quotaExceeded("itemsPerRoutingPolicy")
		}
		seen := map[string]bool{}
		for i, it := range g.Items {
			itf := fmt.Sprintf("%s.items[%d]", at, i)
			if it == nil {
				return required(itf)
			}
			if !locations.IsComputeRegion(it.Location) {
				return invalidValue(itf+".location", it.Location)
			}
			if seen[it.Location] {
				return invalidValue(itf+".location", it.Location)
			}
			seen[it.Location] = true
			if len(it.SignatureRrdatas) > 0 {
				return invalidValue(itf+".signatureRrdatas", "signatures are made by Cloud DNS")
			}
			if err := checkRR(itf, it.Rrdatas); err != nil {
				return err
			}
			if err := checkTargets(itf+".healthCheckedTargets", it.HealthCheckedTargets); err != nil {
				return err
			}
			if len(it.Rrdatas) == 0 && (it.HealthCheckedTargets == nil ||
				len(it.HealthCheckedTargets.InternalLoadBalancers)+len(it.HealthCheckedTargets.ExternalEndpoints) == 0) {
				return required(itf + ".rrdatas")
			}
			if signed && it.HealthCheckedTargets != nil && len(it.Rrdatas) > 0 &&
				len(it.HealthCheckedTargets.InternalLoadBalancers)+len(it.HealthCheckedTargets.ExternalEndpoints) > 0 {
				return invalidValue(itf, "a DNSSEC-signed zone's item has rrdatas or health-checked targets, not both")
			}
			it.Kind = "dns#rRSetRoutingPolicyGeoPolicyGeoPolicyItem"
		}
		g.Kind = "dns#rRSetRoutingPolicyGeoPolicy"
		return nil
	}
	switch {
	case rp.Wrr != nil:
		at := f + ".wrr"
		if len(rp.Wrr.Items) == 0 {
			return required(at + ".items")
		}
		if len(rp.Wrr.Items) > int(Quotas.ItemsPerRoutingPolicy) {
			return quotaExceeded("itemsPerRoutingPolicy")
		}
		for i, it := range rp.Wrr.Items {
			itf := fmt.Sprintf("%s.items[%d]", at, i)
			if it == nil {
				return required(itf)
			}
			if it.Weight < 0 || it.Weight > 1000 || math.IsNaN(it.Weight) {
				return invalidValue(itf+".weight", it.Weight)
			}
			if len(it.SignatureRrdatas) > 0 {
				return invalidValue(itf+".signatureRrdatas", "signatures are made by Cloud DNS")
			}
			if err := checkRR(itf, it.Rrdatas); err != nil {
				return err
			}
			if err := checkTargets(itf+".healthCheckedTargets", it.HealthCheckedTargets); err != nil {
				return err
			}
			if len(it.Rrdatas) == 0 && (it.HealthCheckedTargets == nil ||
				len(it.HealthCheckedTargets.InternalLoadBalancers)+len(it.HealthCheckedTargets.ExternalEndpoints) == 0) {
				return required(itf + ".rrdatas")
			}
			if signed && it.HealthCheckedTargets != nil && len(it.Rrdatas) > 0 &&
				len(it.HealthCheckedTargets.InternalLoadBalancers)+len(it.HealthCheckedTargets.ExternalEndpoints) > 0 {
				return invalidValue(itf, "a DNSSEC-signed zone's item has rrdatas or health-checked targets, not both")
			}
			it.Kind = "dns#rRSetRoutingPolicyWrrPolicyWrrPolicyItem"
			// A weight of 0 is returned, as a weight.
			it.ForceSendFields = append(it.ForceSendFields, "Weight")
		}
		rp.Wrr.Kind = "dns#rRSetRoutingPolicyWrrPolicy"
	case rp.Geo != nil:
		if err := checkGeo(f+".geo", rp.Geo); err != nil {
			return err
		}
	default:
		pb := rp.PrimaryBackup
		at := f + ".primaryBackup"
		if pb.PrimaryTargets == nil || len(pb.PrimaryTargets.InternalLoadBalancers)+len(pb.PrimaryTargets.ExternalEndpoints) == 0 {
			return required(at + ".primaryTargets")
		}
		if err := checkTargets(at+".primaryTargets", pb.PrimaryTargets); err != nil {
			return err
		}
		if signed && len(pb.PrimaryTargets.ExternalEndpoints) > 1 {
			// "When DNSSEC is enabled, you can add only one primary
			// external IP address target."
			return invalidValue(at+".primaryTargets.externalEndpoints", "one primary target in a DNSSEC-signed zone")
		}
		if pb.BackupGeoTargets == nil {
			return required(at + ".backupGeoTargets")
		}
		if err := checkGeo(at+".backupGeoTargets", pb.BackupGeoTargets); err != nil {
			return err
		}
		if pb.TrickleTraffic < 0 || pb.TrickleTraffic > 1 || math.IsNaN(pb.TrickleTraffic) {
			return invalidValue(at+".trickleTraffic", pb.TrickleTraffic)
		}
		pb.Kind = "dns#rRSetRoutingPolicyPrimaryBackupPolicy"
	}
	if hasExternal {
		if rp.HealthCheck == "" {
			return required(f + ".healthCheck")
		}
		if s.opts.HealthChecks == nil {
			return invalidValue(f+".healthCheck", rp.HealthCheck)
		}
		rel, ok := s.opts.HealthChecks(rp.HealthCheck, z.Project)
		if !ok {
			return invalidValue(f+".healthCheck", rp.HealthCheck)
		}
		rp.HealthCheck = computeURL + rel
	} else if rp.HealthCheck != "" {
		return invalidValue(f+".healthCheck", "a health check is used with external endpoints")
	}
	return nil
}

// checkAlias checks an ALIAS record set: in a public, unsigned zone, at
// its apex, one canonical name, and no address record set beside it
// (UNVERIFIED, re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/records-overview, which does not
// say what an ALIAS beside an A or AAAA record set does).
func checkAlias(z *zone, path string, r *dnsv1.ResourceRecordSet) error {
	if z.Zone.Visibility == "private" {
		return invalidValue(path+".type", "ALIAS records are only available for public zones")
	}
	if !apex(z, r.Name) {
		return invalidValue(path+".name", r.Name+": an ALIAS record is at the zone apex")
	}
	if r.RoutingPolicy != nil {
		return invalidValue(path+".routingPolicy", "an ALIAS record set takes no routing policy")
	}
	if len(r.Rrdatas) != 1 {
		return errf(http.StatusBadRequest, "invalidRecordCount", "The resource record set '%s' is only permitted to have one record.", path)
	}
	target := r.Rrdatas[0]
	if !strings.HasSuffix(target, ".") {
		return invalidValue(path+".rrdata[0]", target)
	}
	if _, ok := mdns.IsDomainName(target); !ok || strings.Contains(target, "*") || strings.ContainsAny(target, " \t") || target == "." {
		return invalidValue(path+".rrdata[0]", target)
	}
	if r.Ttl < 0 || r.Ttl > math.MaxInt32 {
		return invalidValue(path+".ttl", r.Ttl)
	}
	return nil
}

// routedOf is r's routing policy as the resolver needs it.
func routedOf(r *dnsv1.ResourceRecordSet, zoneProject string) *routedSet {
	rp := r.RoutingPolicy
	rs := &routedSet{typ: mdns.StringToType[r.Type], ttl: uint32(r.Ttl)}
	item := func(location string, weight float64, data []string, t *dnsv1.RRSetRoutingPolicyHealthCheckTargets) routedItem {
		it := routedItem{weight: weight, location: location}
		for _, d := range data {
			if x, ok := parseRR(r.Name, r.Type, r.Ttl, d); ok {
				x.Header().Name = strings.ToLower(r.Name)
				it.rrs = append(it.rrs, x)
			}
		}
		if t != nil {
			for _, lb := range t.InternalLoadBalancers {
				port, _ := strconv.Atoi(lb.Port)
				it.targets = append(it.targets, HealthTarget{ILB: &ILBTarget{Type: lb.LoadBalancerType, IP: lb.IpAddress, Port: port,
					Protocol: lb.IpProtocol, Network: strings.TrimPrefix(lb.NetworkUrl, computeURL), Project: lb.Project, Region: lb.Region}})
			}
			for _, ep := range t.ExternalEndpoints {
				it.targets = append(it.targets, HealthTarget{External: ep, HealthCheck: strings.TrimPrefix(rp.HealthCheck, computeURL)})
			}
		}
		return it
	}
	geo := func(g *dnsv1.RRSetRoutingPolicyGeoPolicy) []routedItem {
		var out []routedItem
		for _, it := range g.Items {
			out = append(out, item(it.Location, 0, it.Rrdatas, it.HealthCheckedTargets))
		}
		return out
	}
	switch {
	case rp.Wrr != nil:
		rs.kind = "wrr"
		for _, it := range rp.Wrr.Items {
			rs.items = append(rs.items, item("", it.Weight, it.Rrdatas, it.HealthCheckedTargets))
		}
	case rp.Geo != nil:
		rs.kind, rs.items, rs.fencing = "geo", geo(rp.Geo), rp.Geo.EnableFencing
	case rp.PrimaryBackup != nil:
		rs.kind = "failover"
		p := item("", 0, nil, rp.PrimaryBackup.PrimaryTargets)
		rs.primary = &p
		if b := rp.PrimaryBackup.BackupGeoTargets; b != nil {
			rs.backup, rs.backupFencing = geo(b), b.EnableFencing
		}
		rs.trickle = rp.PrimaryBackup.TrickleTraffic
	}
	return rs
}

// HealthTargets are the targets a routing policy health checks, of every
// zone.
func (s *Server) HealthTargets() []HealthTarget {
	seen := map[string]bool{}
	var out []HealthTarget
	add := func(it routedItem) {
		for _, t := range it.targets {
			if !seen[t.Key()] {
				seen[t.Key()] = true
				out = append(out, t)
			}
		}
	}
	for _, z := range s.views() {
		for _, byType := range z.routed {
			for _, rs := range byType {
				for _, it := range rs.items {
					add(it)
				}
				if rs.primary != nil {
					add(*rs.primary)
				}
				for _, it := range rs.backup {
					add(it)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key() < out[j].Key() })
	return out
}

// records are an item's answers for owner: its rrdatas and, of its
// health-checked targets, the healthy ones' addresses (all of them when
// all is set).
func (it routedItem) records(owner string, rs *routedSet, ac *answerCtx, all bool) []mdns.RR {
	out := copyRRs(it.rrs, owner)
	for _, t := range it.targets {
		if !all && !ac.isHealthy(t) {
			continue
		}
		ip := t.External
		if t.ILB != nil {
			ip = t.ILB.IP
		}
		a, err := netip.ParseAddr(ip)
		if err != nil {
			continue
		}
		hdr := mdns.RR_Header{Name: owner, Class: mdns.ClassINET, Ttl: rs.ttl}
		if a.Is4() && rs.typ == mdns.TypeA {
			hdr.Rrtype = mdns.TypeA
			out = append(out, &mdns.A{Hdr: hdr, A: a.AsSlice()})
		} else if a.Is6() && rs.typ == mdns.TypeAAAA {
			hdr.Rrtype = mdns.TypeAAAA
			out = append(out, &mdns.AAAA{Hdr: hdr, AAAA: a.AsSlice()})
		}
	}
	return out
}

// healthy is whether an item may answer: it health checks nothing, or one
// of its targets is healthy.
func (it routedItem) healthy(ac *answerCtx) bool {
	if len(it.targets) == 0 {
		return true
	}
	for _, t := range it.targets {
		if ac.isHealthy(t) {
			return true
		}
	}
	return false
}

func shuffle(rrs []mdns.RR, ac *answerCtx) []mdns.RR {
	for i := len(rrs) - 1; i > 0; i-- {
		j := int(ac.random() * float64(i+1))
		if j > i {
			j = i
		}
		rrs[i], rrs[j] = rrs[j], rrs[i]
	}
	return rrs
}

// pick is the records rs answers owner with, for ac.
func (rs *routedSet) pick(owner string, ac *answerCtx) []mdns.RR {
	switch rs.kind {
	case "wrr":
		return shuffle(rs.wrr(owner, ac), ac)
	case "geo":
		return shuffle(geoPick(rs.items, rs.fencing, owner, rs, ac), ac)
	case "failover":
		p := *rs.primary
		if p.healthy(ac) && !(rs.trickle > 0 && ac.random() < rs.trickle) {
			return shuffle(p.records(owner, rs, ac, false), ac)
		}
		if len(rs.backup) == 0 {
			return shuffle(p.records(owner, rs, ac, true), ac)
		}
		return shuffle(geoPick(rs.backup, rs.backupFencing, owner, rs, ac), ac)
	}
	return nil
}

func (rs *routedSet) wrr(owner string, ac *answerCtx) []mdns.RR {
	var weighted, zero []int
	for i, it := range rs.items {
		if it.weight > 0 {
			weighted = append(weighted, i)
		} else {
			zero = append(zero, i)
		}
	}
	if len(weighted) == 0 {
		// "If all targets have a weight of 0, traffic is split equally".
		weighted, zero = zero, nil
	}
	healthy := func(idx []int) []int {
		var out []int
		for _, i := range idx {
			if rs.items[i].healthy(ac) {
				out = append(out, i)
			}
		}
		return out
	}
	cands, all := healthy(weighted), false
	if len(cands) == 0 {
		cands = healthy(zero)
	}
	if len(cands) == 0 {
		// "Cloud DNS behaves as if all endpoints are healthy."
		cands, all = weighted, true
	}
	total := 0.0
	for _, i := range cands {
		total += rs.items[i].weight
	}
	choice := cands[int(ac.random()*float64(len(cands)))%len(cands)]
	if total > 0 {
		x := ac.random() * total
		for _, i := range cands {
			x -= rs.items[i].weight
			if x < 0 {
				choice = i
				break
			}
		}
	}
	return rs.items[choice].records(owner, rs, ac, all)
}

// geoPick answers from the item of the asking region, or the nearest:
// without fencing, the nearest healthy one; with it, the nearest as it
// is.
func geoPick(items []routedItem, fencing bool, owner string, rs *routedSet, ac *answerCtx) []mdns.RR {
	region := DefaultRegion
	if ac != nil && ac.region != "" {
		region = ac.region
	}
	order := make([]int, len(items))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return regionDistance(region, items[order[a]].location) < regionDistance(region, items[order[b]].location)
	})
	if len(order) == 0 {
		return nil
	}
	if fencing {
		it := items[order[0]]
		return it.records(owner, rs, ac, !it.healthy(ac))
	}
	for _, i := range order {
		if items[i].healthy(ac) {
			return items[i].records(owner, rs, ac, false)
		}
	}
	return items[order[0]].records(owner, rs, ac, true)
}

// sameRoutingPolicy is whether two policies are the same, for a deletion
// that must match its record set.
func sameRoutingPolicy(a, b *dnsv1.RRSetRoutingPolicy) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	norm := func(p *dnsv1.RRSetRoutingPolicy) string {
		raw, _ := json.Marshal(p)
		var m any
		_ = json.Unmarshal(raw, &m)
		stripKinds(m)
		out, _ := json.Marshal(m)
		return string(out)
	}
	return norm(a) == norm(b)
}

// stripKinds drops every "kind" key, a project's URL prefix and every
// zero value (a weight of 0, fencing off, no trickle), which a deletion
// may leave out: Terraform's provider sends an item of weight 0 without
// its weight.
func stripKinds(v any) {
	switch x := v.(type) {
	case map[string]any:
		delete(x, "kind")
		for k, e := range x {
			if s, ok := e.(string); ok && (k == "networkUrl" || k == "healthCheck") {
				x[k] = strings.TrimPrefix(s, computeURL)
			}
			stripKinds(e)
			switch z := x[k].(type) {
			case nil:
				delete(x, k)
			case float64:
				if z == 0 {
					delete(x, k)
				}
			case bool:
				if !z {
					delete(x, k)
				}
			case string:
				if z == "" {
					delete(x, k)
				}
			case []any:
				if len(z) == 0 {
					delete(x, k)
				}
			case map[string]any:
				if len(z) == 0 {
					delete(x, k)
				}
			}
		}
	case []any:
		for _, e := range x {
			stripKinds(e)
		}
	}
}

func copyRoutingPolicy(p *dnsv1.RRSetRoutingPolicy) *dnsv1.RRSetRoutingPolicy {
	if p == nil {
		return nil
	}
	raw, _ := json.Marshal(p)
	var out dnsv1.RRSetRoutingPolicy
	_ = json.Unmarshal(raw, &out)
	// Zero weights survive the copy.
	if out.Wrr != nil {
		for _, it := range out.Wrr.Items {
			it.ForceSendFields = []string{"Weight"}
		}
	}
	return &out
}
