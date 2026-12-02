package dns

import (
	"net"
	"sort"
	"strings"

	mdns "github.com/miekg/dns"
)

// Records other services keep in a network's DNS (#2350, round 4).
//
// Cloud SQL's DNS automation (pscConfig.pscAutoDnsEnabled, #2348)
// "automatically provisions and manages DNS records for the per-instance
// DNS name" (and a write endpoint's global name) in the consumer networks
// of its automatic Private Service Connect endpoints
// (sql/docs/postgres/configure-dns, read 2026-12-02). Google does not say
// which zone holds them, so each name is answered here as a private zone
// of its own bound to its network: more specific than any zone a customer
// makes over sql-psc.goog., after a response policy, and not listed by
// managedZones.list (UNVERIFIED, re-read 2026-12-02:
// https://docs.cloud.google.com/sql/docs/postgres/configure-dns names no
// zone; their TTL, AutoTTL, is not documented either).

// AutoTTL is an automated record's TTL.
const AutoTTL = 300

// AutoZoneName is the name the automated records' zones have in query
// logs (UNVERIFIED, as above).
const AutoZoneName = "cloud-sql-psc-automation"

// AutoRecord is one automated A or AAAA record: Name resolves to IP for
// the VMs and pods of Network (projects/P/global/networks/N).
type AutoRecord struct {
	Network, Project, Name, IP string
}

// autoViews are the automated records as private zone views: one a name,
// bound to the networks that have it.
func autoViews(auto []AutoRecord) []*zoneView {
	byName := map[string]*zoneView{}
	var names []string
	for _, a := range auto {
		ip := net.ParseIP(a.IP)
		if ip == nil || a.Network == "" {
			continue
		}
		name := strings.ToLower(strings.TrimSuffix(a.Name, ".")) + "."
		if _, ok := mdns.IsDomainName(name); !ok {
			continue
		}
		v := byName[name]
		if v == nil {
			v = &zoneView{name: AutoZoneName, project: a.Project, apex: name, rrs: map[string]map[uint16][]mdns.RR{},
				routed: map[string]map[uint16]*routedSet{}}
			soa, _ := parseRR(name, "SOA", AutoTTL, soaData(PrivateNameServer))
			v.rrs[name] = map[uint16][]mdns.RR{mdns.TypeSOA: {soa}}
			byName[name] = v
			names = append(names, name)
		}
		has := false
		for _, n := range v.nets {
			has = has || n == a.Network
		}
		if !has {
			v.nets = append(v.nets, a.Network)
		}
		hdr := mdns.RR_Header{Name: name, Class: mdns.ClassINET, Ttl: AutoTTL}
		if ip4 := ip.To4(); ip4 != nil {
			hdr.Rrtype = mdns.TypeA
			v.rrs[name][mdns.TypeA] = appendUnique(v.rrs[name][mdns.TypeA], &mdns.A{Hdr: hdr, A: ip4})
		} else {
			hdr.Rrtype = mdns.TypeAAAA
			v.rrs[name][mdns.TypeAAAA] = appendUnique(v.rrs[name][mdns.TypeAAAA], &mdns.AAAA{Hdr: hdr, AAAA: ip})
		}
	}
	sort.Strings(names)
	out := make([]*zoneView, 0, len(names))
	for _, n := range names {
		out = append(out, byName[n])
	}
	return out
}

func appendUnique(rrs []mdns.RR, rr mdns.RR) []mdns.RR {
	for _, x := range rrs {
		if x.String() == rr.String() {
			return rrs
		}
	}
	return append(rrs, rr)
}

// PublicCNAME is the CNAME record of name in the public zone that holds
// it, as the Cloud DNS port answers it (the most specific public zone of
// the name, the oldest of one DNS name): its target, lowercase with its
// trailing dot. found is false when no public zone has a CNAME of the
// name. Certificate Manager's DNS authorizations look their records up
// here (#2350, round 4).
func (s *Server) PublicCNAME(name string) (target string, found bool) {
	name = strings.ToLower(strings.TrimSuffix(name, ".")) + "."
	z := mostSpecific(s.snapshot().public, name)
	if z == nil {
		return "", false
	}
	for _, rr := range z.rrs[name][mdns.TypeCNAME] {
		if c, ok := rr.(*mdns.CNAME); ok {
			return strings.ToLower(c.Target), true
		}
	}
	return "", false
}
