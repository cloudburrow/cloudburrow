package dns

import (
	"net/netip"
	"sort"
	"strings"
	"time"

	mdns "github.com/miekg/dns"
)

// snapshot is everything the resolver answers from, taken under the
// Server's lock once per change and read without it.
type snapshot struct {
	zones  []*zoneView
	public []*zoneView
	// unbound are the unbound automated records' views (automated.go).
	unbound []*zoneView
	// policyByNet is the server policy bound to each network.
	policyByNet map[string]*policyView
	// rpByNet and rpByCluster are the response policy bound to each
	// network and Kubernetes Engine cluster.
	rpByNet, rpByCluster map[string]*rpView
	// endpointIP are the outbound endpoints' addresses, by name.
	endpointIP map[string]string
}

// Target is a forwarding zone's target or a server policy's alternative
// name server.
type Target struct {
	// Addr is the target's IP address; Domain, a forwarding zone's domain
	// name target, which is resolved first.
	Addr, Domain string
	// Private is whether the query goes through the VPC network: the
	// forwardingPath private, or an RFC 1918 address with the default
	// path ("Standard routing: RFC 1918 targets go through an authorized
	// VPC").
	Private bool
	// Network is the network the query is forwarded from (relative).
	Network string
	// Source is the address the query is sent from: an outbound
	// endpoint's, "" for Cloud DNS's own range (35.199.192.0/19).
	Source string
}

// rfc1918 are the private ranges standard routing sends through the VPC.
var rfc1918 = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16")}

func targetOf(addr, domain, path string) Target {
	t := Target{Addr: addr, Domain: domain, Private: path == "private"}
	if a, err := netip.ParseAddr(addr); err == nil && path != "private" {
		for _, p := range rfc1918 {
			t.Private = t.Private || p.Contains(a)
		}
	}
	return t
}

// policyView is a server policy as the resolver needs it.
type policyView struct {
	name, project string
	alt           []Target
	logging       bool
	// dns64 is dns64Config.scope.allQueries; altEndpoints are the
	// alternative name servers' outbound endpoints, by name.
	dns64        bool
	altEndpoints []string
}

// rpView is a response policy and its rules.
type rpView struct {
	name, project string
	rules         []*ruleView
}

// ruleView is one rule.
type ruleView struct {
	name string
	// dnsName is lowercase; base is a wildcard's name without its "*.".
	dnsName, base string
	wildcard      bool
	bypass        bool
	data          map[uint16][]mdns.RR
}

// match is the rule of rp that applies to name, if any: an exact name
// before a wildcard, the longest suffix among wildcards.
func (rp *rpView) match(name string) *ruleView {
	var best *ruleView
	for _, r := range rp.rules {
		if !r.wildcard {
			if r.dnsName == name {
				return r
			}
			continue
		}
		if strings.HasSuffix(name, "."+r.base) || (r.base == "." && name != ".") {
			if best == nil || len(r.base) > len(best.base) {
				best = r
			}
		}
	}
	return best
}

// snapshot is the current snapshot, remade after a change.
func (s *Server) snapshot() *snapshot {
	var auto []AutoRecord
	if s.opts.Automated != nil {
		auto = s.opts.Automated()
	}
	var snz []ServiceNetworkingZone
	if s.opts.ServiceNetworking != nil {
		snz = s.opts.ServiceNetworking()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	// Remade daily too, so DNSSEC signatures are renewed (dnssec.go).
	if s.snap != nil && s.snapGen == s.gen && now.Sub(s.snapAt) < 24*time.Hour {
		return s.withGeneratedLocked(s.snap, now, auto, snz)
	}
	sn := &snapshot{policyByNet: map[string]*policyView{}, rpByNet: map[string]*rpView{}, rpByCluster: map[string]*rpView{},
		endpointIP: map[string]string{}}
	for n, e := range s.endpoints {
		sn.endpointIP[n] = e.EndpointIp
	}
	for _, z := range s.zones {
		sn.zones = append(sn.zones, snapshotLocked(z, now))
	}
	// Of two zones of one DNS name, the older answers.
	sort.Slice(sn.zones, func(i, j int) bool {
		a, b := sn.zones[i], sn.zones[j]
		if a.created != b.created {
			return a.created < b.created
		}
		return a.project+"/"+a.name < b.project+"/"+b.name
	})
	for _, z := range sn.zones {
		if z.public {
			sn.public = append(sn.public, z)
		}
	}
	for _, e := range s.policies {
		pv := &policyView{name: e.Policy.Name, project: e.Project, logging: e.Policy.EnableLogging,
			dns64: e.Policy.Dns64Config != nil && e.Policy.Dns64Config.Scope != nil && e.Policy.Dns64Config.Scope.AllQueries}
		if c := e.Policy.AlternativeNameServerConfig; c != nil {
			for _, t := range c.TargetNameServers {
				pv.alt = append(pv.alt, targetOf(t.Ipv4Address+t.Ipv6Address, "", t.ForwardingPath))
			}
			for _, o := range c.OutboundEndpoints {
				pv.altEndpoints = append(pv.altEndpoints, o.Name)
			}
		}
		for _, n := range policyNetworks(e.Policy) {
			sn.policyByNet[n] = pv
		}
	}
	for _, e := range s.respPolicies {
		rv := &rpView{name: e.Policy.ResponsePolicyName, project: e.Project}
		names := make([]string, 0, len(e.Rules))
		for n := range e.Rules {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			r := e.Rules[n]
			v := &ruleView{name: n, dnsName: strings.ToLower(r.DnsName), bypass: r.Behavior == "bypassResponsePolicy", data: map[uint16][]mdns.RR{}}
			if strings.HasPrefix(v.dnsName, "*.") {
				v.wildcard, v.base = true, strings.TrimPrefix(v.dnsName, "*.")
				if v.base == "" {
					v.base = "."
				}
			}
			if r.LocalData != nil {
				for _, rr := range r.LocalData.LocalDatas {
					t := mdns.StringToType[rr.Type]
					for _, d := range rr.Rrdatas {
						if x, ok := parseRR(strings.Replace(rr.Name, "*", "wild", 1), rr.Type, rr.Ttl, d); ok {
							v.data[t] = append(v.data[t], x)
						}
					}
				}
			}
			rv.rules = append(rv.rules, v)
		}
		for _, n := range rpNetworks(e.Policy) {
			sn.rpByNet[n] = rv
		}
		for _, c := range rpClusters(e.Policy) {
			sn.rpByCluster[c] = rv
		}
	}
	s.snap, s.snapGen, s.snapAt = sn, s.gen, now
	return s.withGeneratedLocked(sn, now, auto, snz)
}

// withGeneratedLocked is sn with the zones whose records another service
// makes, made again now: a Service Directory zone's from its namespace
// (#2357), and the automated records' zones (automated.go), which change
// without a change to this API. sn is returned as it is when there are
// none.
func (s *Server) withGeneratedLocked(sn *snapshot, now time.Time, auto []AutoRecord, snz []ServiceNetworkingZone) *snapshot {
	gen := map[string]*zone{}
	for _, z := range s.zones {
		if sdNamespace(z.Zone) != "" {
			gen[z.Project+"/"+z.Zone.Name] = z
		}
	}
	if len(gen) == 0 && len(auto) == 0 && len(snz) == 0 {
		return sn
	}
	out := *sn
	out.zones, out.public = make([]*zoneView, len(sn.zones)), nil
	for i, v := range sn.zones {
		out.zones[i] = v
		if z, ok := gen[v.project+"/"+v.name]; ok {
			nv := snapshotLocked(z, now)
			s.addServiceDirectoryRecords(nv, z)
			out.zones[i] = nv
		}
		if out.zones[i].public {
			out.public = append(out.public, out.zones[i])
		}
	}
	zs, unbound := autoViews(auto)
	for _, z := range zs {
		out.zones = append(out.zones, z)
		if z.public {
			out.public = append(out.public, z)
		}
	}
	out.unbound = unbound
	// Service Networking's zones (servicenetworking.go): private, never
	// public.
	out.zones = append(out.zones, serviceNetworkingViews(snz, now)...)
	return &out
}

// zonesOf are the private zones (private, forwarding and peering) bound
// to network or to cluster.
func (sn *snapshot) zonesOf(network, cluster string) []*zoneView {
	var out []*zoneView
	for _, z := range sn.zones {
		if z.public {
			continue
		}
		vis := false
		for _, n := range z.nets {
			vis = vis || (network != "" && n == network)
		}
		for _, c := range z.clus {
			vis = vis || (cluster != "" && c == cluster)
		}
		if vis {
			out = append(out, z)
		}
	}
	return out
}

// ForwardPlan is what a cluster's CoreDNS forwards to Cloud DNS: the
// names Cloud DNS may answer for its pods (the public zones', the
// private, forwarding and peering zones' and the response policy rules'
// of the networks in networks, any network when networks is nil, and of
// cluster), sorted; and whether it must forward every name, as a server
// policy's alternative name servers take every query of their networks.
func (s *Server) ForwardPlan(networks map[string]bool, cluster string) (names []string, root bool) {
	sn := s.snapshot()
	set := map[string]bool{}
	netOK := func(n string) bool { return networks == nil || networks[n] }
	for _, z := range sn.zones {
		if z.public {
			set[z.apex] = true
			continue
		}
		for _, n := range z.nets {
			if netOK(n) {
				set[z.apex] = true
			}
		}
		for _, c := range z.clus {
			if cluster != "" && c == cluster {
				set[z.apex] = true
			}
		}
	}
	rules := func(rp *rpView) {
		for _, r := range rp.rules {
			n := r.dnsName
			if r.wildcard {
				n = r.base
			}
			if n == "." {
				root = true
				continue
			}
			set[n] = true
		}
	}
	// The unbound automated records answer the instance's own cluster's
	// pods (networks nil).
	if networks == nil {
		for _, z := range sn.unbound {
			set[z.apex] = true
		}
	}
	for n, rp := range sn.rpByNet {
		if netOK(n) {
			rules(rp)
		}
	}
	if rp := sn.rpByCluster[cluster]; rp != nil && cluster != "" {
		rules(rp)
	}
	for n, p := range sn.policyByNet {
		if netOK(n) && len(p.alt) > 0 {
			root = true
		}
	}
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, root
}
