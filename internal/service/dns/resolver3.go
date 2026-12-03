package dns

import (
	"context"
	"net"
	"strings"

	mdns "github.com/miekg/dns"
)

// The resolver's round 3 (#2350): routing policies' context, ALIAS
// records, DNS64 and outbound endpoints.

// answerCtx is the routing context of a query from id: its region (the
// default region for one from no region) and the targets' health.
func (r *Resolver) answerCtx(id identity) *answerCtx {
	region := id.region
	if region == "" {
		region = DefaultRegion
	}
	return &answerCtx{region: region, healthy: r.opts.Healthy}
}

// alias answers an address query of a zone's apex from its ALIAS target:
// the target resolved (Cloud DNS's own public zones first, then this
// machine's resolver, as Google's recursive resolvers would), its address
// records synthesized at the apex with the lower of the two TTLs and no
// CNAME; SERVFAIL for any answer but NOERROR, NODATA (with the zone's SOA)
// for none of the type (dns/docs/records-overview).
func (r *Resolver) alias(ctx context.Context, sn *snapshot, z *zoneView, res result, qtype uint16) result {
	target := res.alias
	out := result{authority: true, final: z.apex}
	var tr resolution
	if tz := mostSpecific(sn.public, target); tz != nil && tz != z {
		zr := tz.answer(target, qtype, r.answerCtx(identity{}))
		tr = resolution{handled: true, rcode: zr.rcode, answer: zr.answer}
		if zr.cnameChase != "" {
			tr = r.upstream(ctx, zr.cnameChase, qtype)
		}
	} else if tz == z {
		// An ALIAS to a name of its own zone.
		zr := z.answer(target, qtype, r.answerCtx(identity{}))
		if zr.alias != "" {
			tr = resolution{handled: true, rcode: mdns.RcodeServerFailure}
		} else {
			tr = resolution{handled: true, rcode: zr.rcode, answer: zr.answer}
		}
	} else {
		tr = r.upstream(ctx, target, qtype)
	}
	if tr.rcode != mdns.RcodeSuccess {
		out.rcode = mdns.RcodeServerFailure
		return out
	}
	var recs []mdns.RR
	for _, a := range tr.answer {
		if a.Header().Rrtype != qtype {
			continue
		}
		c := mdns.Copy(a)
		c.Header().Name = z.apex
		if c.Header().Ttl > res.aliasTTL {
			c.Header().Ttl = res.aliasTTL
		}
		recs = append(recs, c)
	}
	if len(recs) == 0 {
		out.ns = z.soaNegative()
		out.nodata = true
		return out
	}
	out.add(recs, z.apex, z.apex)
	return out
}

// nat64Prefix is DNS64's prefix, 64:ff9b::/96 (dns/docs/configure-dns64).
var nat64Prefix = net.ParseIP("64:ff9b::")

// dns64Applies is whether DNS64 synthesizes for id: a query of a network
// whose server policy has dns64Config.scope.allQueries, from an IPv6-only
// VM: "DNS64 server policies don't apply to dual-stack virtual machine
// (VM) instances", nor IPv4-only ones, serverless workloads or queries to
// inbound forwarding's entry points (dns/docs/configure-dns64, read
// 2026-12-01).
func (r *Resolver) dns64Applies(sn *snapshot, id identity) bool {
	if id.network == "" || !id.pod.IPv6Only || id.pod.Instance == "" || id.source != "gce-vm" {
		return false
	}
	pol := sn.policyByNet[id.network]
	return pol != nil && pol.dns64
}

// synthesize64 is DNS64's answer to an AAAA query: res when it has AAAA
// records (or failed), else the name's A records as AAAA records of
// 64:ff9b::/96, "If no AAAA DNS record exists, Cloud DNS looks for A
// records".
func (r *Resolver) synthesize64(ctx context.Context, sn *snapshot, id identity, name string, res resolution) resolution {
	if res.rcode != mdns.RcodeSuccess {
		return res
	}
	for _, a := range res.answer {
		if a.Header().Rrtype == mdns.TypeAAAA {
			return res
		}
	}
	ar := r.resolve(ctx, sn, id, name, mdns.TypeA, 0)
	if !ar.handled {
		ar = r.upstream(ctx, name, mdns.TypeA)
	}
	if ar.rcode != mdns.RcodeSuccess {
		return res
	}
	out := res
	out.answer = nil
	found := false
	for _, a := range ar.answer {
		v, ok := a.(*mdns.A)
		if !ok {
			out.answer = append(out.answer, a)
			continue
		}
		ip := make(net.IP, net.IPv6len)
		copy(ip, nat64Prefix)
		copy(ip[12:], v.A.To4())
		out.answer = append(out.answer, &mdns.AAAA{Hdr: mdns.RR_Header{Name: v.Hdr.Name, Rrtype: mdns.TypeAAAA, Class: mdns.ClassINET, Ttl: v.Hdr.Ttl}, AAAA: ip})
		found = true
	}
	if !found {
		return res
	}
	out.ns = nil
	return out
}

// withSource are targets sent from the first of endpoints (outbound
// endpoints, by name) that has an address: "the highest-ranked outbound
// endpoint" (dns/docs/outbound-endpoints-overview).
func withSource(targets []Target, sn *snapshot, endpoints []string) []Target {
	if len(endpoints) == 0 {
		return targets
	}
	src := ""
	for _, e := range endpoints {
		if ip := sn.endpointIP[strings.TrimPrefix(e, "//dns.googleapis.com/")]; ip != "" {
			src = ip
			break
		}
	}
	out := make([]Target, len(targets))
	for i, t := range targets {
		t.Source = src
		// "Forwarding targets must be private": the query goes through the
		// VPC network.
		t.Private = true
		out[i] = t
	}
	return out
}
