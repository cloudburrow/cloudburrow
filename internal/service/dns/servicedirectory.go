package dns

import (
	"net"
	"net/http"
	"strings"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
)

// Service Directory zones (#2357): a private zone whose
// serviceDirectoryConfig names a Service Directory namespace answers from
// the namespace's services and endpoints, as
// https://docs.cloud.google.com/service-directory/docs/query-dns and
// .../configuring-service-directory-zone document them (read 2026-12-01):
//
//   - A and AAAA at SERVICE.ZONE (every endpoint of the service) and at
//     ENDPOINT.SERVICE.ZONE (that endpoint);
//   - SRV at _SERVICE._tcp.SERVICE.ZONE and _SERVICE._tcp.ENDPOINT.SERVICE.ZONE
//     ("All services and endpoints ... default to having their service name
//     as the symbolic service and a protocol of tcp"), each pointing at
//     ENDPOINT.SERVICE.ZONE and its port;
//   - SOA and NS at the zone's apex;
//   - only endpoints with a valid IPv4 or IPv6 address are served
//     (quotas page, "System limits"); annotations are never in an answer;
//   - "SRV records can't be customized. Service Directory manages the
//     service, protocol, TTL, weight, and priority values": the values are
//     not published, so the TTL, priority and weight here are UNVERIFIED
//     (re-read 2026-12-02: https://docs.cloud.google.com/service-directory/docs/query-dns);
//   - "You can't add your own resource records to the Service Directory
//     zone": a change other than to the apex's SOA and NS is refused;
//   - a zone is bound to a namespace only when it is created, in the
//     namespace's project, one zone per namespace and one namespace per
//     zone, and is private; deleting the namespace leaves the zone, whose
//     names then answer NXDOMAIN and whose namespace shows its deletionTime.

// ServiceDirectory is what a Service Directory zone reads from the
// instance's Service Directory, declared here so the two adapters do not
// import each other (cmd/cloudburrow joins them).
type ServiceDirectory interface {
	// Namespace resolves a zone's namespaceUrl (the URL, or the relative
	// name) to the namespace's relative name and its project as the name
	// gives it; ok is false for a URL that names no namespace.
	Namespace(url string) (name, project string, ok bool)
	// Deleted is when the namespace was deleted (RFC 3339), "" while it
	// exists.
	Deleted(name string) string
	// Services are the namespace's services and their endpoints.
	Services(name string) []SDService
}

// SDService is a Service Directory service, by its ID.
type SDService struct {
	ID        string
	Endpoints []SDEndpoint
}

// SDEndpoint is one of its endpoints.
type SDEndpoint struct {
	ID      string
	Address string
	Port    int
}

// SDURLPrefix is the form namespaceUrl is returned in.
const SDURLPrefix = "https://servicedirectory.googleapis.com/v1/"

// SDTTL is the TTL of a Service Directory zone's generated records.
// UNVERIFIED (re-read 2026-12-02: https://docs.cloud.google.com/service-directory/docs/query-dns):
// Google manages it and does not publish it.
const SDTTL = 300

// checkServiceDirectory checks a new zone's serviceDirectoryConfig and
// returns it as stored, the namespace named by its v1 URL. The caller
// holds no lock; the one-zone-per-namespace check is made under it.
func (s *Server) checkServiceDirectory(field, project string, mz *dnsv1.ManagedZone) (*dnsv1.ManagedZoneServiceDirectoryConfig, string, error) {
	c := mz.ServiceDirectoryConfig
	if c == nil {
		return nil, "", nil
	}
	f := field + ".serviceDirectoryConfig.namespace.namespaceUrl"
	if c.Namespace == nil || c.Namespace.NamespaceUrl == "" {
		return nil, "", required(f)
	}
	if mz.Visibility != "private" {
		return nil, "", errf(http.StatusBadRequest, "invalid",
			"Invalid value for '%s.visibility': '%s'. A Service Directory zone must be private.", field, mz.Visibility)
	}
	if s.opts.ServiceDirectory == nil {
		return nil, "", unimplemented("Service Directory zones need Service Directory, which this instance does not serve")
	}
	name, nsProject, ok := s.opts.ServiceDirectory.Namespace(c.Namespace.NamespaceUrl)
	if !ok {
		return nil, "", invalidValue(f, c.Namespace.NamespaceUrl)
	}
	if nsProject != project && (s.opts.ProjectNumber == nil || s.opts.ProjectNumber(project) != nsProject) {
		return nil, "", errf(http.StatusBadRequest, "invalid",
			"Invalid value for '%s': '%s'. The namespace must be in the zone's project.", f, c.Namespace.NamespaceUrl)
	}
	out := &dnsv1.ManagedZoneServiceDirectoryConfig{Kind: "dns#managedZoneServiceDirectoryConfig",
		Namespace: &dnsv1.ManagedZoneServiceDirectoryConfigNamespace{Kind: "dns#managedZoneServiceDirectoryConfigNamespace",
			NamespaceUrl: SDURLPrefix + name}}
	return out, name, nil
}

// sdNamespace is the relative name of z's namespace, "" for a zone that
// is not a Service Directory zone.
func sdNamespace(z *dnsv1.ManagedZone) string {
	if z.ServiceDirectoryConfig == nil || z.ServiceDirectoryConfig.Namespace == nil {
		return ""
	}
	return strings.TrimPrefix(z.ServiceDirectoryConfig.Namespace.NamespaceUrl, SDURLPrefix)
}

// sameServiceDirectory is whether an update's serviceDirectoryConfig
// leaves the zone's as it is (a zone is bound only when created).
func (s *Server) sameServiceDirectory(cur, next *dnsv1.ManagedZone) bool {
	if next.ServiceDirectoryConfig == nil || next.ServiceDirectoryConfig.Namespace == nil {
		return true
	}
	want := next.ServiceDirectoryConfig.Namespace.NamespaceUrl
	if want == "" {
		return true
	}
	have := sdNamespace(cur)
	if have == "" || s.opts.ServiceDirectory == nil {
		return false
	}
	name, _, ok := s.opts.ServiceDirectory.Namespace(want)
	return ok && name == have
}

// checkNamespaceFreeLocked refuses a second zone of one namespace.
func (s *Server) checkNamespaceFreeLocked(field, name string) error {
	for _, z := range s.zones {
		if sdNamespace(z.Zone) == name {
			return errf(http.StatusBadRequest, "invalid",
				"Invalid value for '%s.serviceDirectoryConfig.namespace.namespaceUrl': '%s%s'. Managed zone '%s' is already associated with this namespace.",
				field, SDURLPrefix, name, z.Zone.Name)
		}
	}
	return nil
}

// checkSDChange refuses records of one's own in a Service Directory zone:
// only the apex's SOA and NS may change.
func checkSDChange(z *zone, adds, dels []*dnsv1.ResourceRecordSet, path, dpath func(int) string) error {
	if sdNamespace(z.Zone) == "" {
		return nil
	}
	for i, a := range adds {
		if a != nil && !(apex(z, a.Name) && (strings.EqualFold(a.Type, "SOA") || strings.EqualFold(a.Type, "NS"))) {
			return errf(http.StatusBadRequest, "invalid",
				"The resource record set '%s' is invalid because records cannot be added to a Service Directory zone: its records are generated from the namespace's endpoints.", path(i))
		}
	}
	for i, d := range dels {
		if d != nil && !(apex(z, d.Name) && (strings.EqualFold(d.Type, "SOA") || strings.EqualFold(d.Type, "NS"))) {
			return errf(http.StatusBadRequest, "invalid",
				"The resource record set '%s' is invalid because records cannot be deleted from a Service Directory zone: its records are generated from the namespace's endpoints.", dpath(i))
		}
	}
	return nil
}

// decorate fills in what a zone shows of its namespace now: its deletion
// time once it is deleted.
func (s *Server) decorate(z *dnsv1.ManagedZone) *dnsv1.ManagedZone {
	name := sdNamespace(z)
	if name == "" || s.opts.ServiceDirectory == nil {
		return z
	}
	z.ServiceDirectoryConfig.Namespace.DeletionTime = s.opts.ServiceDirectory.Deleted(name)
	return z
}

// addServiceDirectoryRecords adds to v the records z's namespace
// generates.
func (s *Server) addServiceDirectoryRecords(v *zoneView, z *zone) {
	name := sdNamespace(z.Zone)
	if name == "" || s.opts.ServiceDirectory == nil {
		return
	}
	add := func(rr mdns.RR) {
		owner := strings.ToLower(rr.Header().Name)
		rr.Header().Name = owner
		if v.rrs[owner] == nil {
			v.rrs[owner] = map[uint16][]mdns.RR{}
		}
		t := rr.Header().Rrtype
		v.rrs[owner][t] = append(v.rrs[owner][t], rr)
	}
	addr := func(owner, a string) {
		ip := net.ParseIP(a)
		if ip == nil {
			return
		}
		if ip4 := ip.To4(); ip4 != nil {
			add(&mdns.A{Hdr: mdns.RR_Header{Name: owner, Rrtype: mdns.TypeA, Class: mdns.ClassINET, Ttl: SDTTL}, A: ip4})
			return
		}
		add(&mdns.AAAA{Hdr: mdns.RR_Header{Name: owner, Rrtype: mdns.TypeAAAA, Class: mdns.ClassINET, Ttl: SDTTL}, AAAA: ip})
	}
	srv := func(owner, target string, port int) {
		// Priority and weight are UNVERIFIED (re-read 2026-12-02:
		// https://docs.cloud.google.com/service-directory/docs/query-dns): Google manages them.
		add(&mdns.SRV{Hdr: mdns.RR_Header{Name: owner, Rrtype: mdns.TypeSRV, Class: mdns.ClassINET, Ttl: SDTTL},
			Priority: 0, Weight: 0, Port: uint16(port), Target: target})
	}
	for _, svc := range s.opts.ServiceDirectory.Services(name) {
		base := strings.ToLower(svc.ID) + "." + v.apex
		srvName := "_" + strings.ToLower(svc.ID) + "._tcp."
		for _, e := range svc.Endpoints {
			if net.ParseIP(e.Address) == nil {
				continue
			}
			host := strings.ToLower(e.ID) + "." + base
			addr(base, e.Address)
			addr(host, e.Address)
			srv(srvName+base, host, e.Port)
			srv(srvName+host, host, e.Port)
		}
	}
}
