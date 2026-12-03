package dns

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
)

// Quotas are a project's Cloud DNS quotas, as projects.get reports them
// and as the API enforces them. The values are Google's defaults where
// https://docs.cloud.google.com/dns/quotas states them (read 2026-11-30):
// its Limits table for additions and deletions per change (1,000), the
// record data per change (100,000 bytes), name servers per delegation (8),
// items per routing policy (100), rules per response policy (10,000),
// labels per zone (64); its example output for zones per project, record
// sets per zone and records per record set (10,000 each). The others are
// UNVERIFIED (re-read 2026-11-30: https://docs.cloud.google.com/dns/quotas),
// which gives no number for them.
var Quotas = dnsv1.Quota{
	Kind:                                 "dns#quota",
	ManagedZones:                         10000,
	RrsetsPerManagedZone:                 10000,
	ResourceRecordsPerRrset:              10000,
	RrsetAdditionsPerChange:              1000,
	RrsetDeletionsPerChange:              1000,
	TotalRrdataSizePerChange:             100000,
	NetworksPerManagedZone:               10000,
	ManagedZonesPerNetwork:               10000,
	GkeClustersPerManagedZone:            10000,
	ManagedZonesPerGkeCluster:            10000,
	NameserversPerDelegation:             8,
	ItemsPerRoutingPolicy:                100,
	ResponsePolicyRulesPerResponsePolicy: 10000,
	Policies:                             100,
	NetworksPerPolicy:                    1000,
	ResponsePolicies:                     100,
	NetworksPerResponsePolicy:            1000,
	GkeClustersPerPolicy:                 1000,
	GkeClustersPerResponsePolicy:         1000,
	TargetNameServersPerManagedZone:      50,
	TargetNameServersPerPolicy:           50,
	PeeringZonesPerTargetNetwork:         1000,
	DnsKeysPerManagedZone:                4,
	InternetHealthChecksPerManagedZone:   100,
	OutboundEndpointsPerManagedZone:      100,
	OutboundEndpointsPerPolicy:           100,
}

// MaxPublicZonesPerName is "Public zones with the same DNS name: 5", a
// limit of https://docs.cloud.google.com/dns/quotas.
const MaxPublicZonesPerName = 5

// maxLabels is "Labels per managed zone: 64".
const maxLabels = 64

// zoneNameRE is a managed zone's name: "1-63 characters long, must begin
// with a letter, end with a letter or digit, and only contain lowercase
// letters, digits or dashes" (the discovery document's ManagedZone.name).
var zoneNameRE = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// labelKeyRE and labelValueRE are Google's label rules.
var (
	labelKeyRE   = regexp.MustCompile(`^[\p{Ll}\p{Lo}][\p{Ll}\p{Lo}\p{N}_-]{0,62}$`)
	labelValueRE = regexp.MustCompile(`^[\p{Ll}\p{Lo}\p{N}_-]{0,63}$`)
)

// computeURL is the form a private zone's networkUrl is returned in.
const computeURL = "https://www.googleapis.com/compute/v1/"

// PrivateNameServer is every private zone's name server.
const PrivateNameServer = "ns-gcp-private.googledomains.com."

// hostmaster is the SOA's RNAME Cloud DNS writes.
const hostmaster = "cloud-dns-hostmaster.google.com."

// apexTTL is the TTL of a new zone's NS and SOA record sets.
const apexTTL = 21600

// publicNameServers are the four name servers of one of Google's sets,
// ns-cloud-X1..4.googledomains.com., X chosen from the zone's ID.
func publicNameServers(id uint64) []string {
	letters := "abcde"
	x := string(letters[id%uint64(len(letters))])
	out := make([]string, 4)
	for i := range out {
		out[i] = fmt.Sprintf("ns-cloud-%s%d.googledomains.com.", x, i+1)
	}
	return out
}

func soaData(ns string) string {
	return ns + " " + hostmaster + " 1 21600 3600 259200 300"
}

// zoneLocked is the zone named or numbered ref in project.
func (s *Server) zoneLocked(project, ref string) (*zone, error) {
	if z, ok := s.zones[zoneKey(project, ref)]; ok {
		return z, nil
	}
	if _, err := strconv.ParseUint(ref, 10, 64); err == nil {
		for _, z := range s.zones {
			if z.Project == project && strconv.FormatUint(z.Zone.Id, 10) == ref {
				return z, nil
			}
		}
	}
	return nil, notFound("parameters.managedZone", ref)
}

// checkLabels applies Google's label rules to field.
func checkLabels(field string, labels map[string]string) error {
	if len(labels) > maxLabels {
		return invalidValue(field, fmt.Sprintf("%d labels", len(labels)))
	}
	for k, v := range labels {
		if !labelKeyRE.MatchString(k) || len(k) > 128 {
			return invalidValue(field+"."+k, k)
		}
		if !labelValueRE.MatchString(v) || len(v) > 128 {
			return invalidValue(field+"."+k, v)
		}
	}
	return nil
}

// checkDNSName checks a zone's DNS name: a fully qualified domain name.
func checkDNSName(field, name string) error {
	if name == "" {
		return required(field)
	}
	if !strings.HasSuffix(name, ".") || name == "." {
		return invalidValue(field, name)
	}
	if _, ok := mdns.IsDomainName(name); !ok || strings.Contains(name, "*") || strings.Contains(name, " ") {
		return invalidValue(field, name)
	}
	return nil
}

// unsupportedZoneConfig answers 501 for a zone's configuration that is
// not served: name server sets.
func unsupportedZoneConfig(field string, z *dnsv1.ManagedZone) error {
	switch {
	case z.NameServerSet != "":
		return unimplemented("name server sets (%s.nameServerSet) are not served", field)
	}
	return nil
}

// checkReverseLookup checks a managed reverse lookup zone
// (reverseLookupConfig): "a private zone with a special attribute", whose
// "suffix must end with in-addr.arpa" (dns/docs/zones/managed-reverse-lookup-zones,
// read 2026-12-01), neither forwarding nor peering.
func checkReverseLookup(field string, mz *dnsv1.ManagedZone) error {
	if mz.ReverseLookupConfig == nil {
		return nil
	}
	f := field + ".reverseLookupConfig"
	switch {
	case mz.Visibility != "private":
		return invalidValue(f, "a managed reverse lookup zone is private")
	case mz.ForwardingConfig != nil || mz.PeeringConfig != nil:
		return invalidValue(f, "a managed reverse lookup zone neither forwards nor peers")
	case !strings.HasSuffix(strings.ToLower(mz.DnsName), "in-addr.arpa."):
		return invalidValue(field+".dnsName", mz.DnsName)
	}
	mz.ReverseLookupConfig.Kind = "dns#managedZoneReverseLookupConfig"
	return nil
}

// checkOutboundEndpoints checks a forwarding zone's or server policy's
// outbound endpoints (outbound.go): at most 100, each an endpoint of
// project; targets reached through them must be private ("Forwarding
// targets must be private", dns/docs/outbound-endpoints-overview, read
// 2026-12-01). The refusals' texts are UNVERIFIED (re-read 2026-12-01:
// that page).
func (s *Server) checkOutboundEndpointsLocked(field, project string, names []string, targets []Target) error {
	if len(names) == 0 {
		return nil
	}
	if len(names) > int(Quotas.OutboundEndpointsPerManagedZone) {
		return quotaExceeded("outboundEndpointsPerManagedZone")
	}
	for i, n := range names {
		n = strings.TrimPrefix(n, "//dns.googleapis.com/")
		if _, ok := s.endpoints[n]; !ok || projectOf(n) != project {
			return invalidValue(fmt.Sprintf("%s[%d].name", field, i), names[i])
		}
	}
	for _, t := range targets {
		if t.Domain == "" && !t.Private {
			return invalidValue(field, "the targets of outbound endpoints are private: "+t.Addr)
		}
	}
	return nil
}

// checkZoneKind checks and normalises a forwarding zone's targets and a
// peering zone's target network (#2350, round 2), as
// https://docs.cloud.google.com/dns/docs/zones/zones-overview describes
// them (read 2026-12-01): both are private zones; a forwarding target is
// an IPv4 or IPv6 address outside the prohibited ranges, or one fully
// qualified domain name ("You can only have a single forwarding target"
// then), at most 50; a peering zone's target network must exist.
func (s *Server) checkZoneKind(field, project string, mz *dnsv1.ManagedZone) error {
	fc, pc := mz.ForwardingConfig, mz.PeeringConfig
	if fc == nil && pc == nil {
		return nil
	}
	if fc != nil && pc != nil {
		return invalidValue(field+".peeringConfig", "a zone forwards or peers, not both")
	}
	if mz.Visibility != "private" {
		f := field + ".forwardingConfig"
		if pc != nil {
			f = field + ".peeringConfig"
		}
		return invalidValue(f, "only a private zone forwards or peers")
	}
	if fc != nil {
		fc.Kind = "dns#managedZoneForwardingConfig"
		if len(fc.TargetNameServers) == 0 {
			return required(field + ".forwardingConfig.targetNameServers")
		}
		if len(fc.TargetNameServers) > int(Quotas.TargetNameServersPerManagedZone) {
			return quotaExceeded("targetNameServersPerManagedZone")
		}
		for i, t := range fc.TargetNameServers {
			f := fmt.Sprintf("%s.forwardingConfig.targetNameServers[%d]", field, i)
			if t == nil {
				return required(f)
			}
			set := 0
			for _, v := range []string{t.Ipv4Address, t.Ipv6Address, t.DomainName} {
				if v != "" {
					set++
				}
			}
			if set != 1 {
				return invalidValue(f, "exactly one of ipv4Address, ipv6Address and domainName")
			}
			switch {
			case t.Ipv4Address != "":
				if err := checkTargetAddr(f+".ipv4Address", t.Ipv4Address, false); err != nil {
					return err
				}
			case t.Ipv6Address != "":
				if err := checkTargetAddr(f+".ipv6Address", t.Ipv6Address, true); err != nil {
					return err
				}
			default:
				if len(fc.TargetNameServers) > 1 {
					return invalidValue(f+".domainName", "a forwarding zone with a domain name target has no other target")
				}
				d := t.DomainName
				if !strings.HasSuffix(d, ".") {
					d += "."
				}
				if _, ok := mdns.IsDomainName(d); !ok || strings.Contains(d, "*") || d == "." {
					return invalidValue(f+".domainName", t.DomainName)
				}
			}
			if err := checkForwardingPath(f+".forwardingPath", t.ForwardingPath); err != nil {
				return err
			}
			t.Kind = "dns#managedZoneForwardingConfigNameServerTarget"
		}
		return nil
	}
	pc.Kind = "dns#managedZonePeeringConfig"
	if pc.TargetNetwork == nil || pc.TargetNetwork.NetworkUrl == "" {
		return required(field + ".peeringConfig.targetNetwork.networkUrl")
	}
	rel, ok := s.network(pc.TargetNetwork.NetworkUrl, project)
	if !ok {
		return invalidValue(field+".peeringConfig.targetNetwork.networkUrl", pc.TargetNetwork.NetworkUrl)
	}
	pc.TargetNetwork.NetworkUrl = computeURL + rel
	pc.TargetNetwork.Kind = "dns#managedZonePeeringConfigTargetNetwork"
	return nil
}

// checkVisibility checks and normalises a zone's visibility and its
// private bindings, the networks returned as Compute Engine URLs.
func (s *Server) checkVisibility(field, project string, mz *dnsv1.ManagedZone) error {
	switch mz.Visibility {
	case "":
		mz.Visibility = "public"
	case "public", "private":
	default:
		return invalidValue(field+".visibility", mz.Visibility)
	}
	pvc := mz.PrivateVisibilityConfig
	if mz.Visibility == "public" {
		if pvc != nil && (len(pvc.Networks) > 0 || len(pvc.GkeClusters) > 0) {
			return invalidValue(field+".privateVisibilityConfig", "a public zone has no private visibility")
		}
		mz.PrivateVisibilityConfig = nil
		return nil
	}
	if pvc == nil {
		pvc = &dnsv1.ManagedZonePrivateVisibilityConfig{}
		mz.PrivateVisibilityConfig = pvc
	}
	pvc.Kind = "dns#managedZonePrivateVisibilityConfig"
	if len(pvc.Networks) > int(Quotas.NetworksPerManagedZone) {
		return quotaExceeded("networksPerManagedZone")
	}
	seen := map[string]bool{}
	for i, n := range pvc.Networks {
		f := fmt.Sprintf("%s.privateVisibilityConfig.networks[%d].networkUrl", field, i)
		if n == nil || n.NetworkUrl == "" {
			return required(f)
		}
		if s.opts.Networks == nil {
			return invalidValue(f, n.NetworkUrl)
		}
		rel, ok := s.opts.Networks(n.NetworkUrl, project)
		if !ok {
			return invalidValue(f, n.NetworkUrl)
		}
		if seen[rel] {
			return invalidValue(f, n.NetworkUrl)
		}
		if err := s.checkSameOrganization(f, project, rel); err != nil {
			return err
		}
		seen[rel] = true
		n.NetworkUrl = computeURL + rel
		n.Kind = "dns#managedZonePrivateVisibilityConfigNetwork"
	}
	if len(pvc.GkeClusters) > int(Quotas.GkeClustersPerManagedZone) {
		return quotaExceeded("gkeClustersPerManagedZone")
	}
	for i, c := range pvc.GkeClusters {
		f := fmt.Sprintf("%s.privateVisibilityConfig.gkeClusters[%d].gkeClusterName", field, i)
		if c == nil || c.GkeClusterName == "" {
			return required(f)
		}
		name := strings.TrimPrefix(strings.TrimPrefix(c.GkeClusterName, "https://container.googleapis.com/v1/"), "//container.googleapis.com/")
		p := strings.Split(name, "/")
		if len(p) != 6 || p[0] != "projects" || p[2] != "locations" || p[4] != "clusters" || s.opts.Clusters == nil || !s.opts.Clusters(name) {
			return invalidValue(f, c.GkeClusterName)
		}
		if seen[name] {
			return invalidValue(f, c.GkeClusterName)
		}
		seen[name] = true
		c.GkeClusterName = name
		c.Kind = "dns#managedZonePrivateVisibilityConfigGKECluster"
	}
	return nil
}

func quotaExceeded(quota string) error {
	// HTTP 413 with quotaExceeded, as https://docs.cloud.google.com/dns/quotas
	// says the API answers; the message is UNVERIFIED (re-read 2026-11-30:
	// https://docs.cloud.google.com/dns/docs/error-messages, which gives
	// none).
	return errf(http.StatusRequestEntityTooLarge, "quotaExceeded", "Quota exceeded for quota '%s'.", quota)
}

// bindings are the networks and clusters a private zone is visible to.
func bindings(mz *dnsv1.ManagedZone) (networks, clusters []string) {
	if mz.Visibility != "private" || mz.PrivateVisibilityConfig == nil {
		return nil, nil
	}
	for _, n := range mz.PrivateVisibilityConfig.Networks {
		networks = append(networks, strings.TrimPrefix(n.NetworkUrl, computeURL))
	}
	for _, c := range mz.PrivateVisibilityConfig.GkeClusters {
		clusters = append(clusters, c.GkeClusterName)
	}
	return networks, clusters
}

// checkOverlapLocked refuses a private zone whose DNS name another private
// zone already has on one of its networks or clusters, and a sixth public
// zone of one DNS name. The refusal's reason is the documented
// managedZoneDnsNameNotAvailable; its message is
// UNVERIFIED (re-read 2026-11-30: https://docs.cloud.google.com/dns/docs/error-messages).
func (s *Server) checkOverlapLocked(project string, mz *dnsv1.ManagedZone, self string) error {
	name := strings.ToLower(mz.DnsName)
	nets, clus := bindings(mz)
	mine := map[string]bool{}
	for _, b := range append(nets, clus...) {
		mine[b] = true
	}
	public := 0
	for k, z := range s.zones {
		if k == self || z.Project != project || strings.ToLower(z.Zone.DnsName) != name {
			continue
		}
		if z.Zone.Visibility == "public" && mz.Visibility == "public" {
			public++
			continue
		}
		if z.Zone.Visibility != "private" || mz.Visibility != "private" {
			continue
		}
		n2, c2 := bindings(z.Zone)
		for _, b := range append(n2, c2...) {
			if mine[b] {
				return errf(http.StatusBadRequest, "managedZoneDnsNameNotAvailable",
					"The specified managed zone is not available and thus, cannot be created: managed zone '%s' already has the DNS name '%s' on '%s'.", z.Zone.Name, mz.DnsName, b)
			}
		}
	}
	if public >= MaxPublicZonesPerName {
		return errf(http.StatusBadRequest, "managedZoneDnsNameNotAvailable",
			"The specified managed zone is not available and thus, cannot be created: the project already has %d public zones named '%s'.", public, mz.DnsName)
	}
	return nil
}

// CreateZone is managedZones.create.
func (s *Server) CreateZone(project string, mz *dnsv1.ManagedZone) (*dnsv1.ManagedZone, error) {
	return s.createZone(project, mz, false)
}

// createZone is CreateZone; root lets a forwarding zone be of the root
// (.), as Cloud DNS for GKE's upstream name servers' zone is (gke.go).
func (s *Server) createZone(project string, mz *dnsv1.ManagedZone, root bool) (*dnsv1.ManagedZone, error) {
	const field = "entity.managedZone"
	if mz == nil {
		return nil, required(field)
	}
	if mz.Name == "" {
		return nil, required(field + ".name")
	}
	if !zoneNameRE.MatchString(mz.Name) {
		// invalidFieldValue, as error-messages names a zone name's refusal.
		return nil, errf(http.StatusBadRequest, "invalidFieldValue", "Invalid value for '%s.name': '%s'", field, mz.Name)
	}
	if !(root && mz.DnsName == "." && mz.ForwardingConfig != nil) {
		if err := checkDNSName(field+".dnsName", mz.DnsName); err != nil {
			return nil, err
		}
	}
	if len(mz.Description) > 1024 {
		return nil, invalidValue(field+".description", mz.Description)
	}
	if err := unsupportedZoneConfig(field, mz); err != nil {
		return nil, err
	}
	if err := checkLabels(field+".labels", mz.Labels); err != nil {
		return nil, err
	}
	if err := s.checkVisibility(field, project, mz); err != nil {
		return nil, err
	}
	if err := s.checkZonalZone(field, mz); err != nil {
		return nil, err
	}
	if err := s.checkZoneKind(field, project, mz); err != nil {
		return nil, err
	}
	if err := checkReverseLookup(field, mz); err != nil {
		return nil, err
	}
	if fc := mz.ForwardingConfig; fc != nil && len(fc.OutboundEndpoints) > 0 {
		var names []string
		for _, e := range fc.OutboundEndpoints {
			if e == nil || e.Name == "" {
				return nil, required(field + ".forwardingConfig.outboundEndpoints.name")
			}
			e.Kind = "dns#managedZoneForwardingConfigOutboundEndpoint"
			names = append(names, e.Name)
		}
		s.mu.Lock()
		err := s.checkOutboundEndpointsLocked(field+".forwardingConfig.outboundEndpoints", project, names, forwardTargets(fc))
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	dnssec, err := dnssecConfig(field, mz.DnssecConfig, nil, mz.Visibility, nil)
	if err != nil {
		return nil, err
	}
	sdc, sdName, err := s.checkServiceDirectory(field, project, mz)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	key := zoneKey(project, mz.Name)
	if _, ok := s.zones[key]; ok {
		s.mu.Unlock()
		return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' named '%s' already exists", field, mz.Name)
	}
	n := 0
	for _, z := range s.zones {
		if z.Project == project {
			n++
		}
	}
	if n >= int(Quotas.ManagedZones) {
		s.mu.Unlock()
		return nil, quotaExceeded("managedZones")
	}
	if err := s.checkOverlapLocked(project, mz, ""); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if sdName != "" {
		if err := s.checkNamespaceFreeLocked(field, sdName); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	out := &dnsv1.ManagedZone{
		Kind: "dns#managedZone", Name: mz.Name, DnsName: mz.DnsName, Description: mz.Description, Labels: mz.Labels,
		Visibility: mz.Visibility, PrivateVisibilityConfig: mz.PrivateVisibilityConfig, Id: newID(), CreationTime: s.stamp(),
		CloudLoggingConfig: &dnsv1.ManagedZoneCloudLoggingConfig{Kind: "dns#managedZoneCloudLoggingConfig"},
		ForwardingConfig:   mz.ForwardingConfig, PeeringConfig: mz.PeeringConfig, ReverseLookupConfig: mz.ReverseLookupConfig,
		DnssecConfig: dnssec, ServiceDirectoryConfig: sdc,
	}
	if mz.CloudLoggingConfig != nil {
		out.CloudLoggingConfig.EnableLogging = mz.CloudLoggingConfig.EnableLogging
	}
	// A zone's description is returned even when empty.
	out.ForceSendFields = []string{"Description"}
	if out.Visibility == "private" {
		out.NameServers = []string{PrivateNameServer}
	} else {
		out.NameServers = publicNameServers(out.Id)
	}
	ns := &dnsv1.ResourceRecordSet{Kind: "dns#resourceRecordSet", Name: out.DnsName, Type: "NS", Ttl: apexTTL, Rrdatas: append([]string(nil), out.NameServers...)}
	soa := &dnsv1.ResourceRecordSet{Kind: "dns#resourceRecordSet", Name: out.DnsName, Type: "SOA", Ttl: apexTTL, Rrdatas: []string{soaData(out.NameServers[0])}}
	z := &zone{Zone: out, Project: project, Rrsets: map[string]*dnsv1.ResourceRecordSet{
		rrKey(ns.Name, ns.Type): ns, rrKey(soa.Name, soa.Type): soa}}
	z.Changes = []*dnsv1.Change{{Kind: "dns#change", Id: "0", StartTime: out.CreationTime, Status: "done",
		Additions: []*dnsv1.ResourceRecordSet{copyRR(ns), copyRR(soa)}}}
	if err := s.setKeysLocked(z); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.zones[key] = z
	err = s.saveLocked()
	resp := s.decorate(copyZone(out))
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.changed()
	return resp, nil
}

// GetZone is managedZones.get.
func (s *Server) GetZone(project, ref string) (*dnsv1.ManagedZone, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	return s.decorate(copyZone(z.Zone)), nil
}

// ListZones is managedZones.list: the project's zones by name, those of
// dnsName only when it is given.
func (s *Server) ListZones(project, dnsName string, maxResults int, pageToken string) (*dnsv1.ManagedZonesListResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	byKey := map[string]*zone{}
	for k, z := range s.zones {
		if z.Project != project {
			continue
		}
		if dnsName != "" && !strings.EqualFold(strings.TrimSuffix(z.Zone.DnsName, "."), strings.TrimSuffix(dnsName, ".")) {
			continue
		}
		keys = append(keys, z.Zone.Name)
		byKey[z.Zone.Name] = z
		_ = k
	}
	page, next, err := pageOf("managedZones/"+project+"/"+dnsName, sortedStrings(keys), pageToken, maxResults)
	if err != nil {
		return nil, err
	}
	out := &dnsv1.ManagedZonesListResponse{Kind: "dns#managedZonesListResponse", NextPageToken: next, ManagedZones: []*dnsv1.ManagedZone{}}
	for _, k := range page {
		out.ManagedZones = append(out.ManagedZones, s.decorate(copyZone(byKey[k].Zone)))
	}
	return out, nil
}

// DeleteZone is managedZones.delete: refused while the zone holds record
// sets other than its apex NS and SOA.
func (s *Server) DeleteZone(project, ref string) error {
	s.mu.Lock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	for _, r := range z.Rrsets {
		if apex(z, r.Name) && (r.Type == "NS" || r.Type == "SOA") {
			continue
		}
		s.mu.Unlock()
		return errf(http.StatusBadRequest, "containerNotEmpty", "The resource named '%s' cannot be deleted because it is not empty", ref)
	}
	key := zoneKey(project, z.Zone.Name)
	delete(s.zones, key)
	delete(s.zoneOps, key)
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// UpdateZone is managedZones.patch (replace false) and managedZones.update
// (replace true): the description, labels, private visibility and the
// DNSSEC and logging configurations change; the name, DNS name and
// visibility cannot. It answers the operation, done.
func (s *Server) UpdateZone(project, ref string, mz *dnsv1.ManagedZone, present map[string]bool, replace bool, user string) (*dnsv1.Operation, error) {
	const field = "entity.managedZone"
	if mz == nil {
		return nil, required(field)
	}
	if err := unsupportedZoneConfig(field, mz); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	cur := z.Zone
	if mz.Name != "" && mz.Name != cur.Name {
		return nil, invalidValue(field+".name", mz.Name)
	}
	if mz.DnsName != "" && !strings.EqualFold(mz.DnsName, cur.DnsName) {
		return nil, invalidValue(field+".dnsName", mz.DnsName)
	}
	if mz.Visibility != "" && mz.Visibility != cur.Visibility {
		return nil, invalidValue(field+".visibility", mz.Visibility)
	}
	if mz.Id != 0 && mz.Id != cur.Id {
		return nil, invalidValue(field+".id", mz.Id)
	}
	// "You can associate a Service Directory zone with a namespace only
	// when you create the zone" (configuring-service-directory-zone).
	if !s.sameServiceDirectory(cur, mz) {
		return nil, invalidValue(field+".serviceDirectoryConfig.namespace.namespaceUrl", mz.ServiceDirectoryConfig.Namespace.NamespaceUrl)
	}
	next := copyZone(cur)
	if replace || present["description"] {
		next.Description = mz.Description
	}
	if len(next.Description) > 1024 {
		return nil, invalidValue(field+".description", next.Description)
	}
	if replace || present["labels"] {
		if err := checkLabels(field+".labels", mz.Labels); err != nil {
			return nil, err
		}
		next.Labels = mz.Labels
	}
	if replace || present["privateVisibilityConfig"] {
		probe := &dnsv1.ManagedZone{Visibility: cur.Visibility, PrivateVisibilityConfig: mz.PrivateVisibilityConfig}
		if err := s.checkVisibility(field, project, probe); err != nil {
			return nil, err
		}
		next.PrivateVisibilityConfig = probe.PrivateVisibilityConfig
		if err := s.checkOverlapLocked(project, next, zoneKey(project, cur.Name)); err != nil {
			return nil, err
		}
	}
	if replace || present["forwardingConfig"] || present["peeringConfig"] {
		// A zone keeps its kind: a forwarding zone's targets and a peering
		// zone's network change, neither is added to nor taken from a zone.
		probe := &dnsv1.ManagedZone{Visibility: cur.Visibility, ForwardingConfig: mz.ForwardingConfig, PeeringConfig: mz.PeeringConfig}
		if !replace && !present["forwardingConfig"] {
			probe.ForwardingConfig = cur.ForwardingConfig
		}
		if !replace && !present["peeringConfig"] {
			probe.PeeringConfig = cur.PeeringConfig
		}
		if (probe.ForwardingConfig == nil) != (cur.ForwardingConfig == nil) {
			return nil, invalidValue(field+".forwardingConfig", "a zone's kind cannot change")
		}
		if (probe.PeeringConfig == nil) != (cur.PeeringConfig == nil) {
			return nil, invalidValue(field+".peeringConfig", "a zone's kind cannot change")
		}
		if err := s.checkZoneKind(field, project, probe); err != nil {
			return nil, err
		}
		if fc := probe.ForwardingConfig; fc != nil && len(fc.OutboundEndpoints) > 0 {
			var names []string
			for _, e := range fc.OutboundEndpoints {
				if e == nil || e.Name == "" {
					return nil, required(field + ".forwardingConfig.outboundEndpoints.name")
				}
				e.Kind = "dns#managedZoneForwardingConfigOutboundEndpoint"
				names = append(names, e.Name)
			}
			if err := s.checkOutboundEndpointsLocked(field+".forwardingConfig.outboundEndpoints", project, names, forwardTargets(fc)); err != nil {
				return nil, err
			}
		}
		next.ForwardingConfig, next.PeeringConfig = probe.ForwardingConfig, probe.PeeringConfig
	}
	if replace || present["cloudLoggingConfig"] {
		next.CloudLoggingConfig = &dnsv1.ManagedZoneCloudLoggingConfig{Kind: "dns#managedZoneCloudLoggingConfig"}
		if mz.CloudLoggingConfig != nil {
			next.CloudLoggingConfig.EnableLogging = mz.CloudLoggingConfig.EnableLogging
		}
	}
	if (replace || present["dnssecConfig"]) && mz.DnssecConfig != nil {
		d, err := dnssecConfig(field, mz.DnssecConfig, cur.DnssecConfig, cur.Visibility, z)
		if err != nil {
			return nil, err
		}
		next.DnssecConfig = d
	}
	if replace || present["reverseLookupConfig"] {
		if (mz.ReverseLookupConfig == nil) != (cur.ReverseLookupConfig == nil) {
			return nil, invalidValue(field+".reverseLookupConfig", "a zone's kind cannot change")
		}
	}
	next.ForceSendFields = []string{"Description"}
	if err := s.checkZonalZone(field, next); err != nil {
		return nil, err
	}
	key := zoneKey(project, cur.Name)
	z.NextOp++
	op := &dnsv1.Operation{Kind: "dns#operation", Id: strconv.Itoa(z.NextOp), StartTime: s.stamp(), Status: "done", Type: "update", User: user,
		ZoneContext: &dnsv1.OperationManagedZoneContext{OldValue: copyZone(cur), NewValue: copyZone(next)}}
	z.Zone = next
	if err := s.setKeysLocked(z); err != nil {
		return nil, err
	}
	s.zoneOps[key] = append(s.zoneOps[key], op)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	go s.changed()
	return op, nil
}

// GetZoneOperation is managedZoneOperations.get.
func (s *Server) GetZoneOperation(project, ref, id string) (*dnsv1.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	for _, op := range s.zoneOps[zoneKey(project, z.Zone.Name)] {
		if op.Id == id {
			return op, nil
		}
	}
	return nil, notFound("parameters.operation", id)
}

// ListZoneOperations is managedZoneOperations.list, in start order.
func (s *Server) ListZoneOperations(project, ref string, maxResults int, pageToken string) (*dnsv1.ManagedZoneOperationsListResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	ops := s.zoneOps[zoneKey(project, z.Zone.Name)]
	keys := make([]string, len(ops))
	byKey := map[string]*dnsv1.Operation{}
	for i, op := range ops {
		keys[i] = fmt.Sprintf("%012d", i)
		byKey[keys[i]] = op
	}
	page, next, err := pageOf("operations/"+project+"/"+z.Zone.Name, keys, pageToken, maxResults)
	if err != nil {
		return nil, err
	}
	out := &dnsv1.ManagedZoneOperationsListResponse{Kind: "dns#managedZoneOperationsListResponse", NextPageToken: next, Operations: []*dnsv1.Operation{}}
	for _, k := range page {
		out.Operations = append(out.Operations, byKey[k])
	}
	return out, nil
}

// Project is projects.get.
func (s *Server) Project(project string) *dnsv1.Project {
	q := Quotas
	number := "0"
	if s.opts.ProjectNumber != nil {
		if n := s.opts.ProjectNumber(project); n != "" {
			number = n
		}
	}
	num, _ := strconv.ParseUint(number, 10, 64)
	return &dnsv1.Project{Kind: "dns#project", Id: project, Number: num, Quota: &q}
}

func copyZone(z *dnsv1.ManagedZone) *dnsv1.ManagedZone {
	c := *z
	if z.Labels != nil {
		c.Labels = map[string]string{}
		for k, v := range z.Labels {
			c.Labels[k] = v
		}
	}
	c.NameServers = append([]string(nil), z.NameServers...)
	if p := z.PrivateVisibilityConfig; p != nil {
		cp := *p
		cp.Networks = nil
		for _, n := range p.Networks {
			nn := *n
			cp.Networks = append(cp.Networks, &nn)
		}
		cp.GkeClusters = nil
		for _, g := range p.GkeClusters {
			gg := *g
			cp.GkeClusters = append(cp.GkeClusters, &gg)
		}
		c.PrivateVisibilityConfig = &cp
	}
	if f := z.ForwardingConfig; f != nil {
		fc := *f
		fc.TargetNameServers = nil
		for _, t := range f.TargetNameServers {
			tt := *t
			fc.TargetNameServers = append(fc.TargetNameServers, &tt)
		}
		fc.OutboundEndpoints = nil
		for _, e := range f.OutboundEndpoints {
			ee := *e
			fc.OutboundEndpoints = append(fc.OutboundEndpoints, &ee)
		}
		c.ForwardingConfig = &fc
	}
	if p := z.PeeringConfig; p != nil {
		pc := *p
		if p.TargetNetwork != nil {
			tn := *p.TargetNetwork
			pc.TargetNetwork = &tn
		}
		c.PeeringConfig = &pc
	}
	if l := z.CloudLoggingConfig; l != nil {
		lc := *l
		c.CloudLoggingConfig = &lc
	}
	if d := z.DnssecConfig; d != nil {
		dc := *d
		dc.DefaultKeySpecs = nil
		for _, k := range d.DefaultKeySpecs {
			kk := *k
			dc.DefaultKeySpecs = append(dc.DefaultKeySpecs, &kk)
		}
		c.DnssecConfig = &dc
	}
	if r := z.ReverseLookupConfig; r != nil {
		rc := *r
		c.ReverseLookupConfig = &rc
	}
	if sd := z.ServiceDirectoryConfig; sd != nil {
		cs := *sd
		if sd.Namespace != nil {
			ns := *sd.Namespace
			cs.Namespace = &ns
		}
		c.ServiceDirectoryConfig = &cs
	}
	c.ForceSendFields = []string{"Description"}
	return &c
}

func copyRR(r *dnsv1.ResourceRecordSet) *dnsv1.ResourceRecordSet {
	c := *r
	c.Rrdatas = append([]string(nil), r.Rrdatas...)
	c.SignatureRrdatas = append([]string(nil), r.SignatureRrdatas...)
	c.ForceSendFields = []string{"Ttl"}
	if len(c.SignatureRrdatas) == 0 {
		c.SignatureRrdatas = nil
	}
	return &c
}

// forwardTargets are a forwarding config's targets, as the resolver
// sees them.
func forwardTargets(fc *dnsv1.ManagedZoneForwardingConfig) []Target {
	var out []Target
	for _, t := range fc.TargetNameServers {
		if t != nil {
			out = append(out, targetOf(t.Ipv4Address+t.Ipv6Address, t.DomainName, t.ForwardingPath))
		}
	}
	return out
}

// apex is whether name is z's apex.
func apex(z *zone, name string) bool { return strings.EqualFold(name, z.Zone.DnsName) }

// ZoneDigest is a digest of the zones' bindings, for the clusters'
// resolvers to tell whether theirs changed.
func zoneDigest(parts []string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:16]
}
