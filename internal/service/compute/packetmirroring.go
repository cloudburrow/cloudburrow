package compute

import (
	"fmt"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
)

// Packet Mirroring (#2562), as https://docs.cloud.google.com/vpc/docs/packet-mirroring,
// using-packet-mirroring and the v1 PacketMirroring reference (read
// 2026-12-13) describe it:
//
//   - a regional policy on one VPC network (network.url, immutable) that
//     mirrors the traffic of the VMs it selects (mirroredResources: up to
//     5 subnetworks of its region, 50 instances in its region's zones, or
//     5 network tags) to one collector: an internal passthrough Network
//     Load Balancer's forwarding rule (collectorIlb.url) of the same
//     region, loadBalancingScheme INTERNAL and isMirroringCollector true,
//     on the policy's network or a peered one;
//   - filter: cidrRanges (matched against the source of ingress and the
//     destination of egress packets; none is all IPv4 traffic),
//     IPProtocols (none is every protocol) and direction (INGRESS, EGRESS
//     or BOTH, the default); ranges times protocols at most 30;
//   - enable TRUE (default) or FALSE, which stops mirroring without
//     deleting the policy;
//   - priority 0-65535, default 1000; overlapping policies: the most
//     specific CIDR range, then the most specific protocol, wins;
//   - a VM cannot mirror and collect on the same interface, and a
//     collector's forwarding rule takes no other traffic ("Any
//     non-mirrored traffic that is sent to the load balancer is dropped").
//
// Mirroring is real: each selected VM's guest gets a table ip
// cloudburrow-mirror (and table ip6 for the IPv6 ranges a filter names)
// whose prerouting (ingress) and postrouting (egress)
// chains duplicate every matching packet, headers and payload unchanged,
// to one of the collector's backend VMs over the network's VXLAN segment
// (nftables dup, the next hop rewritten, as Google delivers mirrored
// packets with their original headers), choosing the backend by a
// symmetric hash of the addresses so both directions of a flow reach the
// same collector.

// pmMax are the per-policy limits of packet-mirroring ("5 subnets, 5
// tags, or 50 instances"; "The maximum is 30" filters).
const (
	pmMaxSubnets   = 5
	pmMaxTags      = 5
	pmMaxInstances = 50
	pmMaxFilters   = 30
)

// pmProtocols are the IPProtocols filter values gcloud's
// --filter-protocols documents (tcp, udp, icmp, esp, ah, ipip, sctp),
// with their IANA numbers; a number 0-255 is taken as it is.
var pmProtocols = map[string]int{"tcp": 6, "udp": 17, "icmp": 1, "esp": 50, "ah": 51, "ipip": 4, "sctp": 132}

// packetMirrorings serves a region's packetMirrorings.
func (s *Server) packetMirrorings(c call, region string) (obj, error) {
	p, n := c.parts, len(c.parts)
	scope := "regions/" + region
	rel := "projects/" + c.project + "/" + scope + "/packetMirrorings"
	switch {
	case n == 3 && c.method == http.MethodGet:
		return s.listOut("compute#packetMirroringList", rel, s.res, c.query)
	case n == 3 && c.method == http.MethodPost:
		return s.insertPacketMirroring(c.project, region, c.body)
	case n == 4 && c.method == http.MethodGet:
		return s.getRes(rel + "/" + p[3])
	case n == 4 && c.method == http.MethodPatch:
		return s.patchPacketMirroring(c.project, region, rel+"/"+p[3], c.body)
	case n == 4 && c.method == http.MethodDelete:
		o, ok := s.res[rel+"/"+p[3]]
		if !ok {
			return nil, notFound(rel + "/" + p[3])
		}
		delete(s.res, rel+"/"+p[3])
		return s.done(c.project, scope, "delete", rel+"/"+p[3], o["id"])
	case n == 5 && c.method == http.MethodPost && p[4] == "testIamPermissions":
		return s.iamCall(call{method: c.method, query: c.query, body: c.body, parts: p[3:]}, rel+"/"+p[3])
	}
	return nil, unimplemented("%s %s/%s is not served", c.method, rel, strings.Join(p[3:], "/"))
}

// pmLink is a {url, canonicalUrl} reference to rel: canonicalUrl names
// the resource by its project and ID, which stay when it is renamed
// (the form is CloudBurrow's: UNVERIFIED, re-read 2026-12-13: https://docs.cloud.google.com/vpc/docs/packet-mirroring).
func (s *Server) pmLink(rel string) obj {
	o := obj{"url": rel}
	if r, ok := s.res[rel]; ok {
		parts := strings.Split(rel, "/")
		parts[len(parts)-1] = str(r, "id")
		o["canonicalUrl"] = strings.Join(parts, "/")
	}
	return o
}

// pmRef is the relative name a {url} reference (or a bare string) holds.
func pmRef(v any, project string) string {
	if m, ok := v.(map[string]any); ok {
		return Rel(str(m, "url"), project)
	}
	if t, ok := v.(string); ok {
		return Rel(t, project)
	}
	return ""
}

// checkPacketMirroring validates b's settable fields into o.
func (s *Server) checkPacketMirroring(project, region string, b, o obj, create bool) error {
	if v, ok := b["network"]; ok || create {
		ref := pmRef(v, project)
		if ref == "" {
			return required("resource.network.url")
		}
		nw, ok := NetworkName(ref, project)
		if !ok {
			return invalid("Invalid value for field 'resource.network.url': '%s'. The URL is malformed.", ref)
		}
		if _, ok := s.res[nw]; !ok {
			return notFound(nw)
		}
		if !create && nw != str(objOf(o["network"]), "url") {
			return invalid("Invalid value for field 'resource.network.url': '%s'. The network of a packet mirroring policy cannot be changed.", ref)
		}
		o["network"] = s.pmLink(nw)
	}
	network := str(objOf(o["network"]), "url")
	if v, ok := b["priority"]; ok {
		f, isNum := v.(float64)
		if !isNum {
			if t, isStr := v.(string); isStr {
				n, err := strconv.ParseFloat(t, 64)
				f, isNum = n, err == nil
			}
		}
		if !isNum || f < 0 || f > 65535 || f != float64(int64(f)) {
			return invalid("Invalid value for field 'resource.priority': '%v'. Must be between 0 and 65535.", v)
		}
		o["priority"] = f
	} else if create {
		o["priority"] = float64(1000)
	}
	if v, ok := b["collectorIlb"]; ok || create {
		ref := pmRef(v, project)
		if ref == "" {
			return required("resource.collectorIlb.url")
		}
		fr, ok := s.res[ref]
		if !ok || !strings.Contains(ref, "/forwardingRules/") {
			return notFound(ref)
		}
		if lastSeg(str(fr, "region")) != region {
			return invalid("Invalid value for field 'resource.collectorIlb.url': '%s'. The collector must be in the same region as the packet mirroring policy.", ref)
		}
		if str(fr, "loadBalancingScheme") != "INTERNAL" || fr["isMirroringCollector"] != true {
			return invalid("Invalid value for field 'resource.collectorIlb.url': '%s'. The collector must be an internal passthrough load balancer's forwarding rule (loadBalancingScheme INTERNAL) with isMirroringCollector set to true.", ref)
		}
		frNet := str(fr, "network")
		if frNet != network && !hasStr(s.peeredNetworksLocked(network), frNet) {
			return invalid("Invalid value for field 'resource.collectorIlb.url': '%s'. The collector must be in the packet mirroring policy's network or a network peered with it.", ref)
		}
		o["collectorIlb"] = s.pmLink(ref)
	}
	if v, ok := b["mirroredResources"]; ok || create {
		mr := objOf(v)
		out := obj{}
		subs := listOf(mr["subnetworks"])
		if len(subs) > pmMaxSubnets {
			return invalid("Invalid value for field 'resource.mirroredResources.subnetworks': a packet mirroring policy mirrors at most %d subnetworks, not %d.", pmMaxSubnets, len(subs))
		}
		var l []any
		for i, e := range subs {
			ref := pmRef(e, project)
			if !strings.Contains(ref, "/") {
				ref = subnetRel(project, region, ref)
			}
			so, ok := s.res[ref]
			if !ok || !strings.Contains(ref, "/subnetworks/") {
				return notFound(ref)
			}
			if lastSeg(str(so, "region")) != region {
				return invalid("Invalid value for field 'resource.mirroredResources.subnetworks[%d].url': '%s'. Mirrored subnetworks must be in the packet mirroring policy's region.", i, ref)
			}
			if str(so, "network") != network {
				return invalid("Invalid value for field 'resource.mirroredResources.subnetworks[%d].url': '%s'. Mirrored subnetworks must be in the packet mirroring policy's network.", i, ref)
			}
			l = append(l, s.pmLink(ref))
		}
		if len(l) > 0 {
			out["subnetworks"] = l
		}
		insts := listOf(mr["instances"])
		if len(insts) > pmMaxInstances {
			return invalid("Invalid value for field 'resource.mirroredResources.instances': a packet mirroring policy mirrors at most %d instances, not %d.", pmMaxInstances, len(insts))
		}
		l = nil
		for i, e := range insts {
			ref := pmRef(e, project)
			io, ok := s.res[ref]
			if n, nok := s.gkeNodes[ref]; !ok && nok {
				// A Kubernetes Engine node is an instance of its network
				// (#2562: "mirroring GKE nodes", by instance or tag).
				io, ok = s.gkeNodeObjLocked(n), true
			}
			if !ok || !strings.Contains(ref, "/instances/") {
				return notFound(ref)
			}
			if regionOfZone(lastSeg(str(io, "zone"))) != region {
				return invalid("Invalid value for field 'resource.mirroredResources.instances[%d].url': '%s'. Mirrored instances must be in a zone of the packet mirroring policy's region.", i, ref)
			}
			onNet := false
			for _, nic := range listOf(io["networkInterfaces"]) {
				if str(objOf(nic), "network") == network {
					onNet = true
				}
			}
			if !onNet {
				return invalid("Invalid value for field 'resource.mirroredResources.instances[%d].url': '%s'. Mirrored instances must have a network interface in the packet mirroring policy's network.", i, ref)
			}
			l = append(l, s.pmLink(ref))
		}
		if len(l) > 0 {
			out["instances"] = l
		}
		tags := strsAny(mr["tags"])
		if len(tags) > pmMaxTags {
			return invalid("Invalid value for field 'resource.mirroredResources.tags': a packet mirroring policy mirrors at most %d tags, not %d.", pmMaxTags, len(tags))
		}
		for i, t := range tags {
			if err := checkName(fmt.Sprintf("resource.mirroredResources.tags[%d]", i), t); err != nil {
				return err
			}
		}
		if len(tags) > 0 {
			out["tags"] = toAny(tags)
		}
		if len(out) == 0 {
			// "you must specify at least one" source (using-packet-mirroring;
			// wording UNVERIFIED, re-read 2026-12-13: https://docs.cloud.google.com/vpc/docs/packet-mirroring).
			return invalid("Invalid value for field 'resource.mirroredResources': a packet mirroring policy needs at least one mirrored subnetwork, instance or tag.")
		}
		o["mirroredResources"] = out
	}
	if v, ok := b["filter"]; ok || create {
		f := objOf(v)
		out := obj{}
		ranges := strsAny(f["cidrRanges"])
		for i, r := range ranges {
			if _, err := netip.ParsePrefix(r); err != nil {
				return invalid("Invalid value for field 'resource.filter.cidrRanges[%d]': '%s'. Must be a valid IPv4 or IPv6 CIDR range.", i, r)
			}
		}
		protos := strsAny(f["IPProtocols"])
		for i, p := range protos {
			if _, ok := pmProtocolNumber(p); !ok {
				return invalid("Invalid value for field 'resource.filter.IPProtocols[%d]': '%s'. Must be one of tcp, udp, icmp, esp, ah, ipip, sctp or a protocol number.", i, p)
			}
		}
		if max(len(ranges), 1)*max(len(protos), 1) > pmMaxFilters {
			return invalid("Invalid value for field 'resource.filter': %d CIDR ranges and %d protocols make %d filters; a packet mirroring policy takes at most %d.",
				len(ranges), len(protos), len(ranges)*len(protos), pmMaxFilters)
		}
		if len(ranges) > 0 {
			out["cidrRanges"] = toAny(ranges)
		}
		if len(protos) > 0 {
			out["IPProtocols"] = toAny(protos)
		}
		dir, err := oneOf("resource.filter.direction", str(f, "direction"), "BOTH", "BOTH", "INGRESS", "EGRESS")
		if err != nil {
			return err
		}
		out["direction"] = dir
		o["filter"] = out
	}
	if v, ok := b["enable"]; ok || create {
		e, _ := v.(string)
		e, err := oneOf("resource.enable", e, "TRUE", "TRUE", "FALSE")
		if err != nil {
			return err
		}
		o["enable"] = e
	}
	if v, ok := b["description"]; ok {
		o["description"] = v
	}
	return nil
}

// pmProtocolNumber is an IPProtocols value's IANA number.
func pmProtocolNumber(p string) (int, bool) {
	if n, ok := pmProtocols[strings.ToLower(p)]; ok {
		return n, true
	}
	n, err := strconv.Atoi(p)
	return n, err == nil && n >= 0 && n <= 255
}

func (s *Server) insertPacketMirroring(project, region string, b obj) (obj, error) {
	name := str(b, "name")
	if err := checkName("resource.name", name); err != nil {
		return nil, err
	}
	scope := "regions/" + region
	rel := "projects/" + project + "/" + scope + "/packetMirrorings/" + name
	if _, ok := s.res[rel]; ok {
		return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' already exists", rel)
	}
	o := obj{"kind": "compute#packetMirroring", "name": name, "selfLink": rel, "region": "projects/" + project + "/" + scope}
	if err := s.checkPacketMirroring(project, region, b, o, true); err != nil {
		return nil, err
	}
	if err := s.pmIdenticalLocked(rel, o); err != nil {
		return nil, err
	}
	id := newID()
	o["id"], o["creationTimestamp"] = id, s.stamp()
	s.res[rel] = norm(o)
	return s.done(project, scope, "insert", rel, id)
}

func (s *Server) patchPacketMirroring(project, region, rel string, b obj) (obj, error) {
	o, ok := s.res[rel]
	if !ok {
		return nil, notFound(rel)
	}
	if n := str(b, "name"); n != "" && n != str(o, "name") {
		return nil, invalid("Invalid value for field 'resource.name': '%s'. The name of a packet mirroring policy cannot be changed.", n)
	}
	next := copyObj(o)
	if err := s.checkPacketMirroring(project, region, b, next, false); err != nil {
		return nil, err
	}
	if err := s.pmIdenticalLocked(rel, next); err != nil {
		return nil, err
	}
	s.res[rel] = norm(next)
	return s.done(project, "regions/"+region, "patch", rel, o["id"])
}

// pmIdenticalLocked refuses a policy identical to another ("Identical
// policies are not supported"): the same network, mirrored resources and
// filter. The wording is CloudBurrow's (UNVERIFIED, re-read 2026-12-13: https://docs.cloud.google.com/vpc/docs/packet-mirroring).
func (s *Server) pmIdenticalLocked(rel string, o obj) error {
	key := func(p obj) string {
		return fmt.Sprint(norm(obj{"n": objOf(p["network"])["url"], "m": p["mirroredResources"], "f": p["filter"]}))
	}
	k := key(o)
	for r, p := range s.res {
		if r != rel && strings.Contains(r, "/packetMirrorings/") && key(p) == k {
			return errf(http.StatusConflict, "alreadyExists", "Packet mirroring policy '%s' is identical to '%s': identical policies are not supported.", rel, r)
		}
	}
	return nil
}

// pmUsersLocked are the packet mirroring policies whose collector is the
// forwarding rule rel.
func (s *Server) pmUsersLocked(rel string) []string {
	var out []string
	for k, o := range s.res {
		if strings.Contains(k, "/packetMirrorings/") && str(objOf(o["collectorIlb"]), "url") == rel {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// pmCol is a collector backend VM's internal IPv4 address and, when its
// interface is dual-stack, its IPv6 address.
type pmCol struct{ ip, ip6 string }

// pmCollectorsLocked are a collector forwarding rule's backend VMs: the
// healthy ones, or every one while none is healthy (an internal
// passthrough load balancer's failing open), by IPv4 address.
func (s *Server) pmCollectorsLocked(rule obj) []pmCol {
	set, ok := s.backendSetLocked(str(rule, "backendService"))
	if !ok {
		return nil
	}
	var healthy, all []pmCol
	add := func(l []pmCol, v vmNet) []pmCol {
		for _, c := range l {
			if c.ip == v.ip {
				return l
			}
		}
		return append(l, pmCol{v.ip, v.ip6})
	}
	for _, g := range set.groups {
		for _, ep := range g.endpoints {
			if ep.hasVM && ep.vmNet.ip != "" {
				all = add(all, ep.vmNet)
			}
		}
		for _, ep := range g.healthy {
			if ep.hasVM && ep.vmNet.ip != "" {
				healthy = add(healthy, ep.vmNet)
			}
		}
	}
	if len(healthy) == 0 {
		healthy = all
	}
	sort.Slice(healthy, func(i, j int) bool { return healthy[i].ip < healthy[j].ip })
	return healthy
}

// pmCollectors is pmCollectorsLocked; unit tests replace it.
var pmCollectors = (*Server).pmCollectorsLocked

// pmSelects is whether policy p mirrors the VM inst (self).
func pmSelects(p obj, self vmNet, inst obj) bool {
	if str(p, "enable") == "FALSE" || str(objOf(p["network"]), "url") != self.network {
		return false
	}
	if lastSeg(str(p, "region")) != regionOfZone(self.zone) {
		return false
	}
	mr := objOf(p["mirroredResources"])
	for _, e := range listOf(mr["instances"]) {
		if str(objOf(e), "url") == self.rel {
			return true
		}
	}
	// The subnet of the interface on the policy's network (#2838): "In
	// cases where an instance has multiple network interfaces, the other
	// interfaces aren't mirrored unless another policy has been
	// configured to do so".
	subnet := self.subnet
	if nics := listOf(inst["networkInterfaces"]); subnet == "" && len(nics) > self.nic {
		subnet = str(objOf(nics[self.nic]), "subnetwork")
	}
	for _, e := range listOf(mr["subnetworks"]) {
		if subnet != "" && str(objOf(e), "url") == subnet {
			return true
		}
	}
	return anyIn(self.tags, strsAny(mr["tags"]))
}

// pmRule is one mirroring match of a guest's table, in Google's order.
type pmRule struct {
	prefix   int // the CIDR range's length (-1: none)
	proto    bool
	priority float64
	name     string
	nft      string
}

// mirrorNFTLocked is what a VM's guest mirrors: its table ip
// cloudburrow-mirror and, for a dual-stack VM a policy mirrors IPv6
// ranges of, its table ip6 cloudburrow-mirror, each duplicating the
// matching packets to the collector's backends; "" when no enabled policy
// selects it.
//
// IPv6 (vpc/docs/packet-mirroring, re-read 2026-12-13): "By default,
// Packet Mirroring collects all IPv4 traffic of mirrored instances", and
// "To mirror IPv6 traffic, use filters to specify the IPv6 CIDR ranges of
// the IPv6 traffic that you want to mirror" (::/0 for all of it). The
// IPv6 copies go to the collector backends' own IPv6 addresses, so a
// collector VM on an IPv4-only interface receives none (UNVERIFIED: Google
// does not say how it delivers IPv6 copies to a collector).
//
// A VM with additional interfaces on the data path (extra, #2838) is
// mirrored on each interface by the policies of that interface's network
// only ("A policy mirrors resources from a single network"), each
// interface's packets duplicated on its own device to its policy's
// collector.
func (s *Server) mirrorNFTLocked(self vmNet, inst obj, extra ...vmNet) string {
	all := append([]vmNet{self}, extra...)
	out := s.mirrorFamilyNFTLocked(all, inst, false)
	out += s.mirrorFamilyNFTLocked(all, inst, true)
	return out
}

// mirrorFamilyNFTLocked is one family's table of mirrorNFTLocked.
func (s *Server) mirrorFamilyNFTLocked(nets []vmNet, inst obj, v6 bool) string {
	var in, out []pmRule
	for _, self := range nets {
		if self.ip == "" || (v6 && self.ip6 == "") {
			continue
		}
		i, o := s.mirrorRulesLocked(self, inst, v6)
		in, out = append(in, i...), append(out, o...)
	}
	if len(in) == 0 && len(out) == 0 {
		return ""
	}
	fam := "ip"
	if v6 {
		fam = "ip6"
	}
	var b strings.Builder
	b.WriteString("table " + fam + " cloudburrow-mirror {\n")
	b.WriteString("  chain ingress {\n    type filter hook prerouting priority -300; policy accept;\n")
	for _, r := range in {
		b.WriteString(r.nft)
	}
	b.WriteString("  }\n  chain egress {\n    type filter hook postrouting priority 300; policy accept;\n")
	for _, r := range out {
		b.WriteString(r.nft)
	}
	b.WriteString("  }\n}\n")
	return b.String()
}

// mirrorRulesLocked are one interface's ingress and egress mirroring
// rules of one family, each list in Google's order. Each interface's
// rules match its own device only, so interfaces' lists follow each
// other in one chain.
func (s *Server) mirrorRulesLocked(self vmNet, inst obj, v6 bool) (in, out []pmRule) {
	addr := "ip"
	if v6 {
		addr = "ip6"
	}
	dev := strconv.Quote(self.dev())
	for k, p := range s.res {
		if !strings.Contains(k, "/packetMirrorings/") || !pmSelects(p, self, inst) {
			continue
		}
		rule, ok := s.res[str(objOf(p["collectorIlb"]), "url")]
		if !ok {
			continue
		}
		cols := pmCollectors(s, rule)
		var to4, to6 []string
		self4 := false
		for _, c := range cols {
			to4 = append(to4, c.ip)
			if c.ip6 != "" {
				to6 = append(to6, c.ip6)
			}
			self4 = self4 || c.ip == self.ip
		}
		if len(cols) == 0 || self4 {
			// "You cannot mirror and collect traffic on the same network
			// interface of a VM instance".
			continue
		}
		dests := to4
		if v6 {
			dests = to6
		}
		if len(dests) == 0 {
			continue
		}
		to := "dup to " + dests[0] + " device " + dev
		if len(dests) > 1 {
			var m []string
			for i, c := range dests {
				m = append(m, strconv.Itoa(i)+" : "+c)
			}
			to = "dup to symhash mod " + strconv.Itoa(len(dests)) + " map { " + strings.Join(m, ", ") + " } device " + dev
		}
		f := objOf(p["filter"])
		dir := str(f, "direction")
		var ranges []netip.Prefix
		for _, r := range strsAny(f["cidrRanges"]) {
			if pr, err := netip.ParsePrefix(r); err == nil && pr.Addr().Is4() != v6 {
				ranges = append(ranges, pr.Masked())
			}
		}
		if len(ranges) == 0 && (v6 || len(strsAny(f["cidrRanges"])) > 0) {
			// IPv4 is mirrored by default, IPv6 only for its ranges; a
			// policy whose ranges are all of the other family mirrors
			// none of this one.
			continue
		}
		var protos []string
		for _, pr := range strsAny(f["IPProtocols"]) {
			if n, ok := pmProtocolNumber(pr); ok {
				if v6 && n == 1 {
					n = 58 // icmp is ICMPv6 for IPv6 traffic
				}
				protos = append(protos, strconv.Itoa(n))
			}
		}
		protoMatch := ""
		if len(protos) > 0 {
			protoMatch = " meta l4proto " + nftSet(protos)
		}
		prio, _ := p["priority"].(float64)
		emit := func(side, ifk string) pmRule {
			r := pmRule{prefix: -1, proto: len(protos) > 0, priority: prio, name: lastSeg(k)}
			match := ""
			if len(ranges) > 0 {
				var l []string
				r.prefix = 128
				for _, pr := range ranges {
					l = append(l, pr.String())
					r.prefix = min(r.prefix, pr.Bits())
				}
				match = " " + addr + " " + side + " " + nftSet(l)
			}
			// counter: what each rule mirrored, for nft list (#2893).
			r.nft = "    " + ifk + " " + dev + match + protoMatch + " counter " + to + " accept comment \"" + lastSeg(k) + "\"\n"
			return r
		}
		if dir != "EGRESS" {
			in = append(in, emit("saddr", "iifname"))
		}
		if dir != "INGRESS" {
			out = append(out, emit("daddr", "oifname"))
		}
	}
	order := func(l []pmRule) {
		// The most specific CIDR range, then the most specific protocol,
		// then the lowest priority number, wins (packet-mirroring's
		// overlapping policies); each packet is mirrored once.
		sort.SliceStable(l, func(i, j int) bool {
			a, b := l[i], l[j]
			if a.prefix != b.prefix {
				return a.prefix > b.prefix
			}
			if a.proto != b.proto {
				return a.proto
			}
			if a.priority != b.priority {
				return a.priority < b.priority
			}
			return a.name < b.name
		})
	}
	order(in)
	order(out)
	return in, out
}
