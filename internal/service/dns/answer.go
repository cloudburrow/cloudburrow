package dns

import (
	"strings"
	"time"

	mdns "github.com/miekg/dns"
)

// zoneView is a snapshot of one zone's records, answered from without
// the Server's lock.
type zoneView struct {
	name    string // the zone's managed zone name
	project string
	apex    string // lowercase, with the trailing dot
	public  bool
	created string
	nets    []string
	clus    []string
	// fwd are a forwarding zone's targets; peer is a peering zone's
	// target network (relative); logging is cloudLoggingConfig's.
	fwd     []Target
	peer    string
	logging bool
	// fwdEndpoints are a forwarding zone's outbound endpoints, by name.
	fwdEndpoints []string
	// reverse is a managed reverse lookup zone.
	reverse bool
	// rrs are the zone's records, parsed, by lowercase owner name and type.
	rrs map[string]map[uint16][]mdns.RR
	// routed are the record sets with a routing policy, by owner and type.
	routed map[string]map[uint16]*routedSet
	// alias is the apex's ALIAS target and TTL, "" for none.
	alias    string
	aliasTTL uint32
	// sig signs a DNSSEC zone's answers; nil for an unsigned zone.
	sig *signer
	// unbound and anyNet are an unbound automated record's (automated.go).
	unbound, anyNet bool
}

// snapshotLocked is a view of z.
func snapshotLocked(z *zone, now time.Time) *zoneView {
	v := &zoneView{name: z.Zone.Name, project: z.Project, apex: strings.ToLower(z.Zone.DnsName),
		public: z.Zone.Visibility != "private", created: z.Zone.CreationTime, rrs: map[string]map[uint16][]mdns.RR{},
		routed: map[string]map[uint16]*routedSet{}, reverse: z.Zone.ReverseLookupConfig != nil}
	v.nets, v.clus = bindings(z.Zone)
	if f := z.Zone.ForwardingConfig; f != nil {
		for _, t := range f.TargetNameServers {
			v.fwd = append(v.fwd, targetOf(t.Ipv4Address+t.Ipv6Address, t.DomainName, t.ForwardingPath))
		}
		for _, e := range f.OutboundEndpoints {
			v.fwdEndpoints = append(v.fwdEndpoints, e.Name)
		}
	}
	if p := z.Zone.PeeringConfig; p != nil && p.TargetNetwork != nil {
		v.peer = strings.TrimPrefix(p.TargetNetwork.NetworkUrl, computeURL)
	}
	v.logging = z.Zone.CloudLoggingConfig != nil && z.Zone.CloudLoggingConfig.EnableLogging
	add := func(owner string, t uint16, rr mdns.RR) {
		if v.rrs[owner] == nil {
			v.rrs[owner] = map[uint16][]mdns.RR{}
		}
		if rr == nil {
			if _, ok := v.rrs[owner][t]; !ok {
				v.rrs[owner][t] = nil
			}
			return
		}
		v.rrs[owner][t] = append(v.rrs[owner][t], rr)
	}
	for _, r := range z.Rrsets {
		owner := strings.ToLower(r.Name)
		if r.Type == "ALIAS" {
			if len(r.Rrdatas) > 0 {
				v.alias, v.aliasTTL = strings.ToLower(r.Rrdatas[0]), uint32(r.Ttl)
			}
			continue
		}
		t := mdns.StringToType[r.Type]
		if r.RoutingPolicy != nil {
			if v.routed[owner] == nil {
				v.routed[owner] = map[uint16]*routedSet{}
			}
			v.routed[owner][t] = routedOf(r, z.Project)
			add(owner, t, nil)
			continue
		}
		for _, d := range r.Rrdatas {
			rr, ok := parseRR(r.Name, r.Type, r.Ttl, d)
			if !ok {
				continue
			}
			rr.Header().Name = owner
			add(owner, t, rr)
		}
	}
	if v.public {
		v.sig = newSigner(z, now)
	}
	if v.sig != nil {
		for _, k := range v.sig.dnskeys() {
			add(v.apex, mdns.TypeDNSKEY, k)
		}
		if v.sig.nsec3 {
			add(v.apex, mdns.TypeNSEC3PARAM, &mdns.NSEC3PARAM{Hdr: mdns.RR_Header{Name: v.apex, Rrtype: mdns.TypeNSEC3PARAM, Class: mdns.ClassINET, Ttl: nsec3paramTTL},
				Hash: mdns.SHA1, Flags: 0, Iterations: nsec3Iterations, SaltLength: uint8(len(v.sig.salt) / 2), Salt: v.sig.salt})
		}
	}
	return v
}

// views are the zones' snapshots.
func (s *Server) views() []*zoneView { return s.snapshot().zones }

// within is whether name is apex or below it.
func within(name, apex string) bool {
	return name == apex || strings.HasSuffix(name, "."+apex) || apex == "."
}

// mostSpecific is the zone of zones whose apex is the longest suffix of
// name; with two of one name, the one first in zones.
func mostSpecific(zones []*zoneView, name string) *zoneView {
	var best *zoneView
	for _, z := range zones {
		if within(name, z.apex) && (best == nil || len(z.apex) > len(best.apex)) {
			best = z
		}
	}
	return best
}

// answeredSet is one record set of an answer: its records, under the
// owner asked, and the owner they come from (a wildcard's), which signs
// them.
type answeredSet struct {
	rrs []mdns.RR
	src string
}

// result is a zone's answer to one question.
type result struct {
	rcode      int
	answer     []mdns.RR
	ns         []mdns.RR
	extra      []mdns.RR
	authority  bool
	cnameChase string // a CNAME's target outside the zone, to follow
	// sets are answer's record sets, for DNSSEC's signatures.
	sets []answeredSet
	// final is the last name looked up (after CNAMEs in the zone); wild
	// the wildcard that answered it; cut the delegation it is below;
	// nodata that it has no record set of the type.
	final, wild, cut string
	nodata           bool
	// alias is an ALIAS target to resolve, for an address query of the
	// apex; aliasTTL is the ALIAS record's TTL.
	alias    string
	aliasTTL uint32
}

func (res *result) add(rrs []mdns.RR, owner, src string) {
	c := copyRRs(rrs, owner)
	res.answer = append(res.answer, c...)
	res.sets = append(res.sets, answeredSet{rrs: c, src: src})
}

func copyRRs(in []mdns.RR, owner string) []mdns.RR {
	out := make([]mdns.RR, len(in))
	for i, r := range in {
		out[i] = mdns.Copy(r)
		if owner != "" {
			out[i].Header().Name = owner
		}
	}
	return out
}

// soaNegative is the zone's SOA for a negative answer, its TTL the lower
// of the SOA's own and its minimum (RFC 2308).
func (z *zoneView) soaNegative() []mdns.RR {
	soas := z.rrs[z.apex][mdns.TypeSOA]
	if len(soas) == 0 {
		return nil
	}
	soa := mdns.Copy(soas[0]).(*mdns.SOA)
	if soa.Minttl < soa.Hdr.Ttl {
		soa.Hdr.Ttl = soa.Minttl
	}
	return []mdns.RR{soa}
}

// nodeExists is whether name owns records, or is an empty non-terminal
// above names that do.
func (z *zoneView) nodeExists(name string) bool {
	if _, ok := z.rrs[name]; ok {
		return true
	}
	if name == z.apex && z.alias != "" {
		return true
	}
	for owner := range z.rrs {
		if strings.HasSuffix(owner, "."+name) {
			return true
		}
	}
	return false
}

// glue are the addresses in z of the name servers ns.
func (z *zoneView) glue(ns []mdns.RR) []mdns.RR {
	var out []mdns.RR
	for _, r := range ns {
		n, ok := r.(*mdns.NS)
		if !ok {
			continue
		}
		host := strings.ToLower(n.Ns)
		if !within(host, z.apex) {
			continue
		}
		out = append(out, copyRRs(z.rrs[host][mdns.TypeA], "")...)
		out = append(out, copyRRs(z.rrs[host][mdns.TypeAAAA], "")...)
	}
	return out
}

// lookup are owner's records of type t: a routing policy's choice, or the
// record set's.
func (z *zoneView) lookup(owner string, t uint16, sets map[uint16][]mdns.RR, ac *answerCtx) []mdns.RR {
	if rs := z.routed[owner][t]; rs != nil {
		return rs.pick(owner, ac)
	}
	return sets[t]
}

// answer answers name and qtype from z, as an authoritative server does:
// a referral below a delegation, the record set (a routing policy's
// choice), a CNAME (followed within the zone), a wildcard's synthesis, an
// ALIAS at the apex, NODATA or NXDOMAIN with the SOA.
func (z *zoneView) answer(name string, qtype uint16, ac *answerCtx) result {
	name = strings.ToLower(name)
	var res result
	res.authority = true
	seen := map[string]bool{}
	for hops := 0; hops < 8; hops++ {
		if seen[name] {
			break
		}
		seen[name] = true
		res.final, res.wild = name, ""
		if !within(name, z.apex) {
			res.cnameChase = name
			return res
		}
		// A delegation between the apex and the name (the name itself
		// included, but for its DS).
		if cut := z.delegation(name, qtype); cut != "" {
			ns := copyRRs(z.rrs[cut][mdns.TypeNS], "")
			if len(res.answer) == 0 {
				res.authority = false
			}
			res.ns = ns
			res.extra = z.glue(ns)
			res.cut = cut
			return res
		}
		owner := name
		src := name
		sets, exists := z.rrs[name]
		if !exists && !z.nodeExists(name) {
			// The closest encloser's wildcard (RFC 4592).
			if w, ok := z.wildcard(name); ok {
				sets, exists, src = z.rrs[w], true, w
				res.wild = w
			}
		}
		if name == z.apex && z.alias != "" && (qtype == mdns.TypeA || qtype == mdns.TypeAAAA) {
			res.alias, res.aliasTTL = z.alias, z.aliasTTL
			return res
		}
		if !exists {
			if z.nodeExists(name) {
				res.ns = z.soaNegative()
				res.nodata = true
				return res
			}
			res.rcode = mdns.RcodeNameError
			res.ns = z.soaNegative()
			return res
		}
		if qtype == mdns.TypeANY {
			for t := range sets {
				if rrs := z.lookup(src, t, sets, ac); len(rrs) > 0 {
					res.add(rrs, owner, src)
				}
			}
			return res
		}
		if rrs := z.lookup(src, qtype, sets, ac); len(rrs) > 0 {
			res.add(rrs, owner, src)
			if qtype == mdns.TypeNS && name != z.apex {
				res.extra = z.glue(rrs)
			}
			if qtype == mdns.TypeMX || qtype == mdns.TypeSRV || (qtype == mdns.TypeNS && name == z.apex) {
				res.extra = append(res.extra, z.additional(rrs)...)
			}
			return res
		}
		if c := z.lookup(src, mdns.TypeCNAME, sets, ac); len(c) > 0 {
			res.add(c[:1], owner, src)
			name = strings.ToLower(c[0].(*mdns.CNAME).Target)
			continue
		}
		res.ns = z.soaNegative()
		res.nodata = true
		return res
	}
	return res
}

// delegation is the delegation point at or above name and below the apex,
// or "". A DS question at the point itself is the parent's, answered here.
func (z *zoneView) delegation(name string, qtype uint16) string {
	labels := mdns.SplitDomainName(name)
	for i := len(labels) - 1; i >= 0; i-- {
		cand := strings.Join(labels[i:], ".") + "."
		if !within(cand, z.apex) || cand == z.apex {
			continue
		}
		if len(z.rrs[cand][mdns.TypeNS]) > 0 {
			if cand == name && qtype == mdns.TypeDS {
				return ""
			}
			return cand
		}
	}
	return ""
}

// wildcard is the wildcard owner that synthesises name, if any.
func (z *zoneView) wildcard(name string) (string, bool) {
	labels := mdns.SplitDomainName(name)
	for i := 1; i < len(labels); i++ {
		encloser := strings.Join(labels[i:], ".") + "."
		if !within(encloser, z.apex) {
			break
		}
		if z.nodeExists(encloser) || encloser == z.apex {
			w := "*." + encloser
			if _, ok := z.rrs[w]; ok {
				return w, true
			}
			return "", false
		}
	}
	return "", false
}

// additional are the in-zone addresses of the hosts rrs name.
func (z *zoneView) additional(rrs []mdns.RR) []mdns.RR {
	var out []mdns.RR
	for _, r := range rrs {
		var host string
		switch v := r.(type) {
		case *mdns.MX:
			host = v.Mx
		case *mdns.SRV:
			host = v.Target
		case *mdns.NS:
			host = v.Ns
		default:
			continue
		}
		host = strings.ToLower(host)
		out = append(out, copyRRs(z.rrs[host][mdns.TypeA], "")...)
		out = append(out, copyRRs(z.rrs[host][mdns.TypeAAAA], "")...)
	}
	return out
}
