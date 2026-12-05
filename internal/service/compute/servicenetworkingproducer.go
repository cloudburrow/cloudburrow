package compute

// Service Networking's service-producer methods (#2489), from the API
// reference
// (https://cloud.google.com/service-infrastructure/docs/service-networking/reference/rest,
// read 2026-12-03) and the field documentation of Google's discovery
// client (google.golang.org/api/servicenetworking/v1). The local service
// producer is servicenetworking.googleapis.com itself: its shared producer
// host project is the connection's tenant project ({network's project}-tp)
// and its VPC network the connection peers with
// (projects/{tenant number}/global/networks/servicenetworking), as
// ConnectServiceNetworking names them.
//   - services.addSubnetwork (parent services/{service}/projects/{tenant
//     number}): a subnet of the producer network, its range drawn from the
//     connection's allocated ranges ("The method checks against the
//     assigned allocated ranges to find a non-conflicting IP address
//     range"), at requestedAddress when given ("If the CIDR range isn't
//     available, the call fails"), only from requestedRanges when given;
//     its secondaryIpRangeSpecs likewise. The same subnet name, region and
//     prefix length answer the subnet already made ("The method will reuse
//     a subnet if subsequent calls contain the same subnet name, region,
//     and prefix length"). The consumer network "must have an existing
//     private connection". Each subnet's ranges count as used by
//     searchRange, networks.get's usedIpRanges and later subnets.
//   - services.validate: the ValidationError checks in the enum's order,
//     the first failure answered: NETWORK_NOT_FOUND (validateNetwork),
//     NETWORK_NOT_PEERED, NETWORK_NOT_IN_CONSUMERS_PROJECT (consumerProject),
//     RANGES_NOT_RESERVED, RANGES_DELETED_LATER and RANGES_EXHAUSTED
//     (rangeReservation), with existingSubnetworkCandidates; with nothing
//     requested, VALIDATION_NOT_REQUESTED.
//   - services.dnsZones.add, remove, and services.projects.global.networks.
//     dnsZones.get, list: a private zone in the producer host project and
//     the matching peering zone of the consumer network, one name and DNS
//     suffix for both;
//   - services.dnsRecordSets.add, update, remove, get, list: record sets of
//     those private zones (domain inside the zone's suffix, a supported
//     type, a ttl, data);
//   - services.roles.add: the policy bindings, each role from Google's
//     allowlist, added to the IAM policy of the consumer network's project
//     (the Shared VPC host project).
// Each is kept with the consumer network, and goes with it. Errors'
// wording is UNVERIFIED (re-read 2026-12-03: the reference quotes none).
//
// Cloud DNS answers the producer's private zones to the consumer network
// through its peering zone (#2502, servicenetworkingdns.go and the dns
// package's servicenetworking.go); neither zone is a managed zone of
// Cloud DNS's API. No producer workload runs in the subnets.

import (
	"encoding/binary"
	"net"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

const (
	snProducerSubnets = "_serviceNetworkingSubnets"
	snProducerZones   = "_serviceNetworkingDnsZones"
	snProducerRecords = "_serviceNetworkingDnsRecords"
)

var (
	snAddSubnetwork = regexp.MustCompile(`^services/([^/:]+)/([^/:]+)/([^/:]+):addSubnetwork$`)
	snVerb          = regexp.MustCompile(`^services/([^/:]+)(?:/(dnsZones|dnsRecordSets|roles))?:(validate|add|remove|update|get|list)$`)
	snZoneRes       = regexp.MustCompile(`^services/([^/:]+)/projects/([^/]+)/global/networks/([^/:]+)/dnsZones(?:/([^/:]+)|:list)$`)
	snRegion        = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
	snDuration      = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,9})?s$`)
)

// snRecordTypes are the record types Cloud DNS supports
// (https://cloud.google.com/dns/docs/records-overview, read 2026-12-03).
var snRecordTypes = []string{"A", "AAAA", "CAA", "CNAME", "DNSKEY", "DS", "HTTPS", "IPSECKEY", "MX", "NAPTR", "NS", "PTR", "SOA", "SPF", "SRV",
	"SSHFP", "SVCB", "TLSA", "TXT"}

// snAllowedRoles is roles.add's allowlist, from AddRolesRequest's
// policyBinding.role documentation, each on the Shared VPC host project.
var snAllowedRoles = []string{"roles/container.hostServiceAgentUser", "roles/compute.securityAdmin", "roles/compute.networkAdmin",
	"roles/tpu.xpnAgent", "roles/dns.admin", "roles/logging.admin", "roles/monitoring.viewer", "roles/servicemanagement.quotaViewer"}

var snMemberRE = regexp.MustCompile(`^(user|serviceAccount|group|domain|principal|principalSet):.+$`)

// SetServiceNetworkingRoles makes roles.add add bindings (role, member
// pairs) to a project's IAM policy; nil refuses roles.add.
func (s *Server) SetServiceNetworkingRoles(f func(project string, bindings [][2]string) error) {
	s.mu.Lock()
	s.snRoles = f
	s.mu.Unlock()
}

// serveServiceNetworkingProducer serves the producer methods; ok is false
// for a path that is none of theirs.
func (s *Server) serveServiceNetworkingProducer(r *http.Request, path string, body map[string]any) (any, bool, error) {
	q := r.URL.Query()
	if m := snAddSubnetwork.FindStringSubmatch(path); m != nil && r.Method == http.MethodPost {
		if err := snService(m[1]); err != nil {
			return nil, true, err
		}
		v, err := s.snAddSubnetwork(m[2], m[3], body)
		return v, true, err
	}
	if m := snZoneRes.FindStringSubmatch(path); m != nil && r.Method == http.MethodGet {
		if err := snService(m[1]); err != nil {
			return nil, true, err
		}
		v, err := s.snGetDNSZones("projects/"+m[2]+"/global/networks/"+m[3], m[4], !strings.HasSuffix(path, ":list"))
		return v, true, err
	}
	m := snVerb.FindStringSubmatch(path)
	if m == nil {
		return nil, false, nil
	}
	if err := snService(m[1]); err != nil {
		return nil, true, err
	}
	get := r.Method == http.MethodGet
	var v any
	var err error
	switch m[2] + ":" + m[3] {
	case ":validate":
		if get {
			return nil, false, nil
		}
		v, err = s.snValidate(body)
	case "dnsZones:add", "dnsZones:remove":
		if get {
			return nil, false, nil
		}
		v, err = s.snDNSZone(m[3], body)
	case "dnsRecordSets:add", "dnsRecordSets:update", "dnsRecordSets:remove":
		if get {
			return nil, false, nil
		}
		v, err = s.snDNSRecordSet(m[3], body)
	case "dnsRecordSets:get", "dnsRecordSets:list":
		if !get {
			return nil, false, nil
		}
		v, err = s.snGetDNSRecordSets(m[3] == "list", q.Get("consumerNetwork"), q.Get("zone"), q.Get("domain"), q.Get("type"))
	case "roles:add":
		if get {
			return nil, false, nil
		}
		v, err = s.snAddRoles(body)
	default:
		return nil, false, nil
	}
	return v, true, err
}

// snConnected resolves a consumer network that must have the connection:
// FAILED_PRECONDITION without one.
func (s *Server) snConnected(ref string) (rel, numbered string, err error) {
	rel, numbered, err = s.snNetwork(ref)
	if err != nil {
		return "", "", err
	}
	if _, ok := s.ServiceNetworkingRanges(rel); !ok {
		return "", "", apierror.FailedPrecondition("Network '%s' has no private connection: create one with services.connections.create first.", numbered)
	}
	return rel, numbered, nil
}

// snTenant is the connection's tenant (shared producer host) project, by
// ID and number, and its producer network, by number.
func snTenant(rel string) (id, number, network string) {
	id = shortID(rel) + "-tp"
	number = strconv.FormatInt(resource.ProjectNumber(id), 10)
	return id, number, "projects/" + number + "/global/networks/servicenetworking"
}

// snUsedNets are the blocks taken in network's connection: producers'
// addresses (each a /32) and the producer subnets' ranges.
func (s *Server) snUsedNets(network string) []*net.IPNet {
	var out []*net.IPNet
	for _, ip := range s.snUsersOf(network) {
		out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(32, 32)})
	}
	for _, sub := range s.snSubnets(network) {
		for _, c := range snSubnetCIDRs(sub) {
			if _, n, err := net.ParseCIDR(c); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

func snSubnetCIDRs(sub map[string]any) []string {
	out := []string{str(sub, "ipCidrRange")}
	l, _ := sub["secondaryIpRanges"].([]any)
	for _, e := range l {
		m, _ := e.(map[string]any)
		out = append(out, str(m, "ipCidrRange"))
	}
	return out
}

func overlaps(a, b *net.IPNet) bool { return a.Contains(b.IP) || b.Contains(a.IP) }

// snFree is a free block of prefix length pl in network's connected
// ranges (only names when given), away from used; at want when it is set
// ("" any), which must be a block of one of them.
func (s *Server) snFree(network string, names []string, pl int, want string, used []*net.IPNet) (*net.IPNet, bool) {
	conn := s.ConnectedRanges(network)
	var keys []string
	for k := range conn {
		if len(names) == 0 || slices.Contains(names, k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	free := func(n *net.IPNet) bool {
		for _, u := range used {
			if overlaps(n, u) {
				return false
			}
		}
		return true
	}
	if want != "" {
		ip := net.ParseIP(want).To4()
		if ip == nil {
			return nil, false
		}
		n := &net.IPNet{IP: ip.Mask(net.CIDRMask(pl, 32)), Mask: net.CIDRMask(pl, 32)}
		if !n.IP.Equal(ip) {
			return nil, false
		}
		for _, k := range keys {
			r := conn[k]
			ones, _ := r.Mask.Size()
			if pl >= ones && r.Contains(ip) && free(n) {
				return n, true
			}
		}
		return nil, false
	}
	for _, k := range keys {
		r := conn[k]
		ones, _ := r.Mask.Size()
		if pl < ones || r.IP.To4() == nil {
			continue
		}
		size := uint32(1) << (32 - pl)
		base := binary.BigEndian.Uint32(r.IP.To4())
		end := base + uint32(1)<<(32-ones)
		for v := base; v < end && v >= base; v += size {
			n := &net.IPNet{IP: fromU32(v), Mask: net.CIDRMask(pl, 32)}
			if free(n) {
				return n, true
			}
		}
	}
	return nil, false
}

func (s *Server) snSubnets(network string) map[string]map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]map[string]any{}
	o, ok := s.res[network]
	if !ok {
		return out
	}
	m, _ := o[snProducerSubnets].(map[string]any)
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok {
			out[k] = sub
		}
	}
	return out
}

func snInt(v any) int {
	f, _ := v.(float64)
	return int(f)
}

func (s *Server) snAddSubnetwork(collection, tenant string, body map[string]any) (any, error) {
	if collection != "projects" {
		return nil, apierror.InvalidArgument("parent: only 'projects' collections are supported, not '%s'.", collection)
	}
	if _, err := strconv.ParseInt(tenant, 10, 64); err != nil {
		return nil, apierror.InvalidArgument("parent: '%s' is not a tenant project number.", tenant)
	}
	for _, f := range []string{"consumer", "consumerNetwork", "region", "subnetwork"} {
		if str(body, f) == "" {
			return nil, apierror.InvalidArgument("%s is required.", f)
		}
	}
	if !strings.HasPrefix(str(body, "consumer"), "projects/") {
		return nil, apierror.InvalidArgument("consumer: '%s' must be projects/{project number}.", str(body, "consumer"))
	}
	pl := snInt(body["ipPrefixLength"])
	if pl < 8 || pl > 29 {
		return nil, apierror.InvalidArgument("ipPrefixLength must be between 8 and 29, got %d.", pl)
	}
	region, name := str(body, "region"), str(body, "subnetwork")
	if !snRegion.MatchString(region) {
		return nil, apierror.InvalidArgument("region: '%s' is not a region name, such as europe-west1.", region)
	}
	if !snDNSName.MatchString(name) {
		return nil, apierror.InvalidArgument("subnetwork: '%s' must be 1-63 lower-case letters, digits or hyphens, starting with a letter.", name)
	}
	rel, numbered, err := s.snConnected(str(body, "consumerNetwork"))
	if err != nil {
		return s.snFailed(err), nil
	}
	_, _, producer := snTenant(rel)
	if sub, ok := s.snSubnets(rel)[name]; ok {
		if str(sub, "region") == region && snInt(sub["_prefixLength"]) == pl {
			return s.snDone(snSubnetJSON(sub), "google.cloud.servicenetworking.v1.Subnetwork"), nil
		}
		return s.snFailed(apierror.AlreadyExists("Subnetwork '%s' already exists with another region or prefix length.", name)), nil
	}
	names := snStrings(body["requestedRanges"])
	conn := s.ConnectedRanges(rel)
	for _, n := range names {
		if _, ok := conn[n]; !ok {
			return s.snFailed(apierror.InvalidArgument("requestedRanges: '%s' is not an allocated range of the private connection of '%s'.", n, numbered)), nil
		}
	}
	used := s.snUsedNets(rel)
	want := str(body, "requestedAddress")
	if want != "" && net.ParseIP(want).To4() == nil {
		return nil, apierror.InvalidArgument("requestedAddress: '%s' is not an IPv4 address in the x.x.x.x format.", want)
	}
	primary, ok := s.snFree(rel, names, pl, want, used)
	if !ok {
		if want != "" {
			return s.snFailed(apierror.FailedPrecondition("Requested range %s/%d is not available in the allocated ranges of the private connection.", want, pl)), nil
		}
		return s.snFailed(apierror.FailedPrecondition("Couldn't find free blocks in allocated IP ranges. Allocate new ranges for this service provider.")), nil
	}
	used = append(used, primary)
	sub := map[string]any{"name": name, "region": region, "network": producer, "ipCidrRange": primary.String(), "_prefixLength": float64(pl),
		"description": str(body, "description")}
	var secondary []any
	specs, _ := body["secondaryIpRangeSpecs"].([]any)
	seen := map[string]bool{}
	for i, e := range specs {
		spec, _ := e.(map[string]any)
		rn, spl := str(spec, "rangeName"), snInt(spec["ipPrefixLength"])
		if !snDNSName.MatchString(rn) || seen[rn] {
			return nil, apierror.InvalidArgument("secondaryIpRangeSpecs[%d].rangeName: '%s' must be a unique RFC 1035 name of 1-63 characters.", i, rn)
		}
		seen[rn] = true
		if spl < 8 || spl > 29 {
			return nil, apierror.InvalidArgument("secondaryIpRangeSpecs[%d].ipPrefixLength must be between 8 and 29, got %d.", i, spl)
		}
		n, ok := s.snFree(rel, names, spl, str(spec, "requestedAddress"), used)
		if !ok {
			return s.snFailed(apierror.FailedPrecondition("Couldn't find a free block for secondary range '%s' in the allocated ranges.", rn)), nil
		}
		used = append(used, n)
		secondary = append(secondary, map[string]any{"rangeName": rn, "ipCidrRange": n.String()})
	}
	if secondary != nil {
		sub["secondaryIpRanges"] = secondary
	}
	s.mu.Lock()
	o, ok := s.res[rel]
	if !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("Network '%s' not found.", numbered)
	}
	subs, _ := o[snProducerSubnets].(map[string]any)
	if subs == nil {
		subs = map[string]any{}
		o[snProducerSubnets] = subs
	}
	subs[name] = sub
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.snDone(snSubnetJSON(sub), "google.cloud.servicenetworking.v1.Subnetwork"), nil
}

func snSubnetJSON(sub map[string]any) map[string]any {
	out := map[string]any{"name": sub["name"], "region": sub["region"], "network": sub["network"], "ipCidrRange": sub["ipCidrRange"]}
	if v, ok := sub["secondaryIpRanges"]; ok {
		out["secondaryIpRanges"] = v
	}
	return out
}

func (s *Server) snValidate(body map[string]any) (any, error) {
	ref := str(body, "consumerNetwork")
	if ref == "" {
		return nil, apierror.InvalidArgument("consumerNetwork is required: projects/{project}/global/networks/{network}.")
	}
	res, _ := body["rangeReservation"].(map[string]any)
	cp, _ := body["consumerProject"].(map[string]any)
	validateNet := body["validateNetwork"] == true
	fail := func(e string) any { return map[string]any{"isValid": false, "validationError": e} }
	if !validateNet && res == nil && cp == nil {
		return fail("VALIDATION_NOT_REQUESTED"), nil
	}
	rel, ok := s.ResolveNetwork(ref, "")
	if !ok {
		if validateNet {
			return fail("NETWORK_NOT_FOUND"), nil
		}
		return fail("NETWORK_NOT_PEERED"), nil
	}
	reserved, connected := s.ServiceNetworkingRanges(rel)
	if !connected {
		return fail("NETWORK_NOT_PEERED"), nil
	}
	if cp != nil {
		want, _ := cp["projectNum"].(string)
		if want == "" {
			if f, ok := cp["projectNum"].(float64); ok {
				want = strconv.FormatInt(int64(f), 10)
			}
		}
		if want != strconv.FormatInt(resource.ProjectNumber(strings.Split(rel, "/")[1]), 10) {
			return fail("NETWORK_NOT_IN_CONSUMERS_PROJECT"), nil
		}
	}
	out := map[string]any{"isValid": true}
	if res == nil {
		return out, nil
	}
	names := snStrings(res["requestedRanges"])
	conn := s.ConnectedRanges(rel)
	for _, n := range names {
		if _, ok := conn[n]; ok {
			continue
		}
		if slices.Contains(reserved, n) {
			return fail("RANGES_DELETED_LATER"), nil
		}
		return fail("RANGES_NOT_RESERVED"), nil
	}
	pl := snInt(res["ipPrefixLength"])
	if pl < 8 || pl > 29 {
		return nil, apierror.InvalidArgument("rangeReservation.ipPrefixLength must be between 8 and 29, got %d.", pl)
	}
	used := s.snUsedNets(rel)
	lengths := []int{pl}
	if l, _ := res["secondaryRangeIpPrefixLengths"].([]any); l != nil {
		for _, e := range l {
			lengths = append(lengths, snInt(e))
		}
	}
	for _, l := range lengths {
		n, ok := s.snFree(rel, names, l, "", used)
		if !ok {
			return fail("RANGES_EXHAUSTED"), nil
		}
		used = append(used, n)
	}
	subs := s.snSubnets(rel)
	var existing []any
	cands, _ := res["subnetworkCandidates"].([]any)
	for _, e := range cands {
		c, _ := e.(map[string]any)
		if sub, ok := subs[str(c, "name")]; ok && str(sub, "region") == str(c, "region") {
			existing = append(existing, snSubnetJSON(sub))
		}
	}
	if existing != nil {
		out["existingSubnetworkCandidates"] = existing
	}
	return out, nil
}

// snZones are network's DNS zones (name: DNS suffix); called locked.
func snZonesLocked(o obj) map[string]any {
	m, _ := o[snProducerZones].(map[string]any)
	return m
}

func snZoneJSON(rel, name, suffix string) map[string]any {
	return map[string]any{"producerPrivateZone": map[string]any{"name": name, "dnsSuffix": suffix},
		"consumerPeeringZone": map[string]any{"name": name, "dnsSuffix": suffix}}
}

func (s *Server) snDNSZone(verb string, body map[string]any) (any, error) {
	rel, numbered, err := s.snConnected(str(body, "consumerNetwork"))
	if err != nil {
		if e := apierror.From(err); e.Code == http.StatusBadRequest && strings.Contains(e.Message, "required") {
			return nil, err
		}
		return s.snFailed(err), nil
	}
	name, suffix := str(body, "name"), str(body, "dnsSuffix")
	if !snDNSName.MatchString(name) {
		return nil, apierror.InvalidArgument("name: '%s' must be 1-63 characters, begin with a letter, end with a letter or digit, and contain only "+
			"lowercase letters, digits or dashes.", name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[rel]
	if !ok {
		return nil, apierror.NotFound("Network '%s' not found.", numbered)
	}
	zones := snZonesLocked(o)
	if verb == "remove" {
		if _, ok := zones[name]; !ok {
			return s.snFailed(apierror.NotFound("DNS zone '%s' not found for network '%s'.", name, numbered)), nil
		}
		delete(zones, name)
		if recs, _ := o[snProducerRecords].(map[string]any); recs != nil {
			delete(recs, name)
		}
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return s.snDone(map[string]any{}, "google.cloud.servicenetworking.v1.RemoveDnsZoneResponse"), nil
	}
	if suffix == "" || !strings.HasSuffix(suffix, ".") || strings.HasPrefix(suffix, ".") {
		return nil, apierror.InvalidArgument("dnsSuffix: '%s' must be a DNS name ending with a trailing dot, such as example.com.", suffix)
	}
	if _, ok := zones[name]; ok {
		return s.snFailed(apierror.AlreadyExists("DNS zone '%s' already exists for network '%s'.", name, numbered)), nil
	}
	if zones == nil {
		zones = map[string]any{}
		o[snProducerZones] = zones
	}
	zones[name] = strings.ToLower(suffix)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s.snDone(snZoneJSON(rel, name, zones[name].(string)), "google.cloud.servicenetworking.v1.AddDnsZoneResponse"), nil
}

func (s *Server) snGetDNSZones(network, name string, one bool) (any, error) {
	rel, numbered, err := s.snConnected(network)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	zones := snZonesLocked(s.res[rel])
	if one {
		suffix, ok := zones[name].(string)
		if !ok {
			return nil, apierror.NotFound("DNS zone '%s' not found for network '%s'.", name, numbered)
		}
		return snZoneJSON(rel, name, suffix), nil
	}
	var keys []string
	for k := range zones {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := []any{}
	for _, k := range keys {
		pairs = append(pairs, snZoneJSON(rel, k, zones[k].(string)))
	}
	return map[string]any{"dnsZonePairs": pairs}, nil
}

// snRecordSet checks a DnsRecordSet of the zone with suffix, and answers
// it with the domain lower-cased.
func snRecordSet(what string, v any, suffix string) (map[string]any, error) {
	rs, _ := v.(map[string]any)
	if rs == nil {
		return nil, apierror.InvalidArgument("%s is required.", what)
	}
	domain, typ, ttl := strings.ToLower(str(rs, "domain")), str(rs, "type"), str(rs, "ttl")
	data := snStrings(rs["data"])
	switch {
	case domain == "" || !strings.HasSuffix(domain, "."):
		return nil, apierror.InvalidArgument("%s.domain: '%s' must be a DNS name ending with a trailing dot.", what, domain)
	case domain != suffix && !strings.HasSuffix(domain, "."+suffix):
		return nil, apierror.InvalidArgument("%s.domain: '%s' is not inside the zone's DNS suffix '%s'.", what, domain, suffix)
	case !slices.Contains(snRecordTypes, typ):
		return nil, apierror.InvalidArgument("%s.type: '%s' is not a supported record type (%s).", what, typ, strings.Join(snRecordTypes, ", "))
	case !snDuration.MatchString(ttl):
		return nil, apierror.InvalidArgument("%s.ttl: '%s' must be a duration in seconds, such as 300s.", what, ttl)
	case len(data) == 0:
		return nil, apierror.InvalidArgument("%s.data: at least one record is required.", what)
	}
	d, _ := time.ParseDuration(ttl)
	return map[string]any{"domain": domain, "type": typ, "ttl": strconv.FormatInt(int64(d/time.Second), 10) + "s", "data": data}, nil
}

func snRecords(o obj, zone string) []any {
	recs, _ := o[snProducerRecords].(map[string]any)
	l, _ := recs[zone].([]any)
	return l
}

func snFind(l []any, domain, typ string) int {
	for i, e := range l {
		m, _ := e.(map[string]any)
		if str(m, "domain") == domain && str(m, "type") == typ {
			return i
		}
	}
	return -1
}

func (s *Server) snDNSRecordSet(verb string, body map[string]any) (any, error) {
	rel, numbered, err := s.snConnected(str(body, "consumerNetwork"))
	if err != nil {
		if e := apierror.From(err); e.Code == http.StatusBadRequest && strings.Contains(e.Message, "required") {
			return nil, err
		}
		return s.snFailed(err), nil
	}
	zone := str(body, "zone")
	if zone == "" {
		return nil, apierror.InvalidArgument("zone is required.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[rel]
	if !ok {
		return nil, apierror.NotFound("Network '%s' not found.", numbered)
	}
	suffix, ok := snZonesLocked(o)[zone].(string)
	if !ok {
		return s.snFailed(apierror.NotFound("DNS zone '%s' not found for network '%s'.", zone, numbered)), nil
	}
	l := snRecords(o, zone)
	var answer map[string]any
	switch verb {
	case "add":
		rs, err := snRecordSet("dnsRecordSet", body["dnsRecordSet"], suffix)
		if err != nil {
			return nil, err
		}
		if snFind(l, rs["domain"].(string), rs["type"].(string)) >= 0 {
			return s.snFailed(apierror.AlreadyExists("A record set %s %s already exists in zone '%s'.", rs["domain"], rs["type"], zone)), nil
		}
		l, answer = append(l, rs), rs
	case "update":
		old, err := snRecordSet("existingDnsRecordSet", body["existingDnsRecordSet"], suffix)
		if err != nil {
			return nil, err
		}
		rs, err := snRecordSet("newDnsRecordSet", body["newDnsRecordSet"], suffix)
		if err != nil {
			return nil, err
		}
		i := snFind(l, old["domain"].(string), old["type"].(string))
		if i < 0 {
			return s.snFailed(apierror.NotFound("Record set %s %s not found in zone '%s'.", old["domain"], old["type"], zone)), nil
		}
		if j := snFind(l, rs["domain"].(string), rs["type"].(string)); j >= 0 && j != i {
			return s.snFailed(apierror.AlreadyExists("A record set %s %s already exists in zone '%s'.", rs["domain"], rs["type"], zone)), nil
		}
		l[i], answer = rs, rs
	case "remove":
		rs, err := snRecordSet("dnsRecordSet", body["dnsRecordSet"], suffix)
		if err != nil {
			return nil, err
		}
		i := snFind(l, rs["domain"].(string), rs["type"].(string))
		if i < 0 {
			return s.snFailed(apierror.NotFound("Record set %s %s not found in zone '%s'.", rs["domain"], rs["type"], zone)), nil
		}
		l = append(l[:i:i], l[i+1:]...)
	}
	recs, _ := o[snProducerRecords].(map[string]any)
	if recs == nil {
		recs = map[string]any{}
		o[snProducerRecords] = recs
	}
	recs[zone] = l
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	if answer == nil {
		return s.snDone(map[string]any{}, "google.cloud.servicenetworking.v1.RemoveDnsRecordSetResponse"), nil
	}
	return s.snDone(answer, "google.cloud.servicenetworking.v1.DnsRecordSet"), nil
}

func (s *Server) snGetDNSRecordSets(list bool, network, zone, domain, typ string) (any, error) {
	if network == "" {
		return nil, apierror.InvalidArgument("consumerNetwork is required: projects/{project}/global/networks/{network}.")
	}
	if zone == "" {
		return nil, apierror.InvalidArgument("zone is required.")
	}
	if !list && (domain == "" || typ == "") {
		return nil, apierror.InvalidArgument("domain and type are required.")
	}
	rel, numbered, err := s.snConnected(network)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.res[rel]
	if _, ok := snZonesLocked(o)[zone]; !ok {
		return nil, apierror.NotFound("DNS zone '%s' not found for network '%s'.", zone, numbered)
	}
	l := snRecords(o, zone)
	if list {
		out := []any{}
		out = append(out, l...)
		return map[string]any{"dnsRecordSets": out}, nil
	}
	d := strings.ToLower(domain)
	if !strings.HasSuffix(d, ".") {
		d += "."
	}
	i := snFind(l, d, typ)
	if i < 0 {
		return nil, apierror.NotFound("Record set %s %s not found in zone '%s'.", domain, typ, zone)
	}
	return l[i], nil
}

func (s *Server) snAddRoles(body map[string]any) (any, error) {
	rel, numbered, err := s.snNetwork(str(body, "consumerNetwork"))
	if err != nil {
		return nil, err
	}
	l, _ := body["policyBinding"].([]any)
	if len(l) == 0 {
		return nil, apierror.InvalidArgument("policyBinding: at least one policy binding is required.")
	}
	var pairs [][2]string
	var echo []any
	for i, e := range l {
		b, _ := e.(map[string]any)
		role, member := str(b, "role"), str(b, "member")
		if !slices.Contains(snAllowedRoles, role) {
			return nil, apierror.InvalidArgument("policyBinding[%d].role: '%s' is not an allowlisted role; the role must be one of %s.", i, role,
				strings.Join(snAllowedRoles, ", "))
		}
		if !snMemberRE.MatchString(member) {
			return nil, apierror.InvalidArgument("policyBinding[%d].member: '%s' is not a member such as user:myuser@mydomain.com or "+
				"serviceAccount:my-service-account@app.gserviceaccount.com.", i, member)
		}
		pairs = append(pairs, [2]string{role, member})
		echo = append(echo, map[string]any{"role": role, "member": member})
	}
	if _, ok := s.ServiceNetworkingRanges(rel); !ok {
		return s.snFailed(apierror.FailedPrecondition("Network '%s' has no private connection: create one with services.connections.create first.", numbered)), nil
	}
	s.mu.Lock()
	f := s.snRoles
	s.mu.Unlock()
	if f == nil {
		return nil, apierror.Unimplemented("Not available locally: roles.add needs the project registry, which this instance does not run.")
	}
	if err := f(strings.Split(rel, "/")[1], pairs); err != nil {
		return nil, err
	}
	return s.snDone(map[string]any{"policyBinding": echo}, "google.cloud.servicenetworking.v1.AddRolesResponse"), nil
}
