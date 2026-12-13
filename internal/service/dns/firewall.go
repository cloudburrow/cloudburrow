package dns

import (
	"context"
	"errors"
	"time"

	mdns "github.com/miekg/dns"
)

// Firewall policy rules' FQDN objects (#2561): "Cloud NGFW periodically
// resolves FQDN objects to IP addresses. Cloud NGFW follows the Cloud DNS
// VPC name resolution order in the VPC network that contains the firewall
// rule's targets", with CNAME chasing, and "performs DNS queries in each
// region that contains the VM network interface to which the firewall rule
// applies" (firewall/docs/fqdn-objects-overview, read 2026-12-13).

// ErrFirewallAltNameServer is the answer for a network whose server
// policy has alternative name servers: "To use FQDN objects, the Virtual
// Private Cloud (VPC) network can't use an outbound server policy with an
// alternative name server". Its FQDN objects are ignored
// (UNVERIFIED, re-read 2026-12-13 fqdn-objects-overview: the page does not
// say what Cloud NGFW does then; ignoring a name it cannot resolve is what
// it does otherwise).
var ErrFirewallAltNameServer = errors.New("the network's server policy has alternative name servers, which FQDN objects cannot use")

// ErrFirewallNoAnswer is a name that answered NXDOMAIN, SERVFAIL (an
// unreachable server) or another error code.
var ErrFirewallNoAnswer = errors.New("the name has no answer")

// FirewallAnswer is a domain name's addresses as a network resolves it.
type FirewallAnswer struct {
	// V4 and V6 are the addresses in answer order.
	V4, V6 []string
	// TTL is the shortest TTL of the records the answers held.
	TTL time.Duration
}

// FirewallLookup resolves name (A and AAAA) for network
// (projects/P/global/networks/N) asking from region, through the network's
// resolution order: its response policy, its private zones (forwarding
// and peering zones too), Compute Engine's internal DNS, then public DNS.
// An error when neither type answers NOERROR.
func (r *Resolver) FirewallLookup(ctx context.Context, network, region, name string) (FirewallAnswer, error) {
	sn := r.s.snapshot()
	if pol := sn.policyByNet[network]; pol != nil && len(pol.alt) > 0 {
		return FirewallAnswer{}, ErrFirewallAltNameServer
	}
	id := identity{private: true, network: network, region: region, project: projectOf(network), source: "gce-vm",
		pod: PodInfo{Network: network, Project: projectOf(network), Region: region}}
	var out FirewallAnswer
	ok := false
	var ttl uint32
	first := true
	for _, qtype := range []uint16{mdns.TypeA, mdns.TypeAAAA} {
		res := r.resolve(ctx, sn, id, mdns.Fqdn(name), qtype, 0)
		if !res.handled {
			res = r.upstream(ctx, mdns.Fqdn(name), qtype)
		}
		if res.rcode != mdns.RcodeSuccess {
			continue
		}
		ok = true
		for _, a := range res.answer {
			h := a.Header()
			switch v := a.(type) {
			case *mdns.A:
				out.V4 = append(out.V4, v.A.String())
			case *mdns.AAAA:
				out.V6 = append(out.V6, v.AAAA.String())
			case *mdns.CNAME:
			default:
				continue
			}
			if first || h.Ttl < ttl {
				ttl, first = h.Ttl, false
			}
		}
	}
	if !ok {
		return FirewallAnswer{}, ErrFirewallNoAnswer
	}
	out.TTL = time.Duration(ttl) * time.Second
	return out, nil
}
