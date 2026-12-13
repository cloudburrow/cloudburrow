package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Firewall Rules Logging of firewall policy rules (#2359), as
// https://docs.cloud.google.com/firewall/docs/firewall-rules-logging and
// .../firewall-policy-log-format describe it (re-read 2026-12-02): a rule
// of a hierarchical, global or regional network firewall policy whose
// enableLogging is true, and whose action is allow or deny, writes an
// entry for each TCP and UDP connection it decides ("firewall policy rules
// logging only records TCP and UDP connections") to the log
// compute.googleapis.com%2Ffirewall of the project of the network, on
// monitored resource gce_subnetwork: an allowed connection once, a denied
// one once per 5-tuple every 5 seconds while its packets are seen. Its
// jsonPayload is the connection, the disposition (ALLOWED or DENIED) and
// rule_details in the policy format (reference, priority, action,
// direction, the rule's ranges, protocols and ports, secure tags, address
// groups, network contexts, target resources and target type), with the
// instance, vpc, remote_instance and remote_vpc metadata (a policy rule
// has no metadata setting: it is always included).
//
// Where the decision is made decides where the entry comes from:
//
//   - a VM's own traffic is decided in its guest's nftables (vpc.go): each
//     logged rule's lines first note the connection's 5-tuple in an
//     nftables set of the rule's (fpLogSetName, with a timeout of
//     fwLogTimeout, refreshed by every packet the rule sees), and the
//     server reads every running VM's sets every FirewallLogEvery through
//     its VM backend (VMFirewallLog) and writes an entry for each new
//     5-tuple (an allowed one while it stays in the set, a denied one
//     again 5 seconds after its last entry while packets still come);
//   - the relay's connections (vmrelay.go) and those to internal
//     Application Load Balancers (fpLBDecideLocked) are decided here and
//     logged when decided.

// fwLogTimeout is how long, in seconds, a logged 5-tuple stays in its
// rule's set after the rule last saw a packet of it.
const fwLogTimeout = 10

// fwLogEvery is how often the guests' sets are read by default.
const fwLogEvery = 3 * time.Second

// fpLogSetName names a logged rule's nftables sets (fpLogSetFamily adds
// the family): a hash of its policy and priority and direction, so the
// same rule has the same set however the ruleset changes.
func fpLogSetName(policy, r obj) string {
	h := fnv.New32a()
	fmt.Fprintf(h, "%s|%v|%s", str(policy, "selfLink"), r["priority"], str(r, "direction"))
	return fmt.Sprintf("fpl%08x", h.Sum32())
}

// fpLogSetFamily is the set of name for IPv4 or IPv6 5-tuples.
func fpLogSetFamily(name string, v6 bool) string {
	if v6 {
		return name + "6"
	}
	return name + "4"
}

// fpLogSetsNFT declares the log sets of the stages' rules, both families
// (a rule's IPv6 lines are written whether or not the VM has IPv6).
func fpLogSetsNFT(self vmNet, stages []fwStage) string {
	seen := map[string]bool{}
	var b strings.Builder
	for _, st := range stages {
		for _, r := range st.rules {
			if r.logSet == "" || seen[r.logSet] {
				continue
			}
			seen[r.logSet] = true
			for _, fam := range []bool{false, true} {
				addr := map[bool]string{false: "ipv4_addr", true: "ipv6_addr"}[fam]
				fmt.Fprintf(&b, "  set %s {\n    type %s . inet_service . %s . inet_service . inet_proto\n    flags dynamic,timeout\n    timeout %ds\n    size 65535\n  }\n",
					fpLogSetFamily(r.logSet, fam), addr, addr, fwLogTimeout)
			}
		}
	}
	return b.String()
}

// VMFirewallLog is a VMBackend that can read a running VM's firewall log
// sets.
type VMFirewallLog interface {
	// FirewallLogSets is `nft -j list set inet cloudburrow NAME` of each
	// of sets, run in the VM's guest, one JSON document after another (a
	// set the guest has not made yet is left out).
	FirewallLogSets(ctx context.Context, vm VMSpec, sets []string) (string, error)
}

// fwLogRef is what one of a VM's log sets logs.
type fwLogRef struct {
	policy, rule obj
	dir          string
}

// fwLogTarget is a running VM with logged rules.
type fwLogTarget struct {
	rel  string
	spec VMSpec
	sets map[string]fwLogRef // by set name, each family's
}

// fwLogSeen is a logged 5-tuple's state.
type fwLogSeen struct {
	logged, last time.Time
}

// fwLogTargetsLocked are the running VM instances whose firewall has
// logged policy rules, with their sets.
func (s *Server) fwLogTargetsLocked() []fwLogTarget {
	logged := false
	for k, o := range s.res {
		if !strings.Contains(k, "/firewallPolicies/") {
			continue
		}
		for _, r := range listOf(o["rules"]) {
			if objOf(r)["enableLogging"] == true {
				logged = true
			}
		}
	}
	if !logged {
		return nil
	}
	var out []fwLogTarget
	for k, o := range s.res {
		if !strings.Contains(k, "/instances/") || !strings.Contains(k, "/zones/") || str(o, "status") != stRunning {
			continue
		}
		v, ok := vmNetAny(k, o)
		if !ok {
			continue
		}
		sets := map[string]fwLogRef{}
		for _, dir := range []string{"INGRESS", "EGRESS"} {
			for _, st := range s.fwStagesLocked(v, dir, nil) {
				for _, r := range st.rules {
					if r.logSet == "" {
						continue
					}
					ref := fwLogRef{policy: st.policy, rule: r.o, dir: dir}
					sets[fpLogSetFamily(r.logSet, false)] = ref
					sets[fpLogSetFamily(r.logSet, true)] = ref
				}
			}
		}
		if len(sets) > 0 {
			out = append(out, fwLogTarget{rel: k, spec: s.vmSpecLocked(o), sets: sets})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out
}

// fwLogLoop reads the guests' log sets every FirewallLogEvery until ctx
// ends.
func (s *Server) fwLogLoop(ctx context.Context) {
	every := s.opts.FirewallLogEvery
	if every <= 0 {
		every = fwLogEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.fwLogOnce(ctx)
	}
}

// fwLogOnce is one pass over the VMs with logged rules.
func (s *Server) fwLogOnce(ctx context.Context) {
	r, ok := s.opts.VMs.(VMFirewallLog)
	if !ok || s.opts.FirewallLog == nil {
		return
	}
	s.mu.Lock()
	targets := s.fwLogTargetsLocked()
	s.mu.Unlock()
	live := map[string]bool{}
	for _, t := range targets {
		live[t.rel] = true
		names := make([]string, 0, len(t.sets))
		for n := range t.sets {
			names = append(names, n)
		}
		sort.Strings(names)
		out, err := r.FirewallLogSets(ctx, t.spec, names)
		if err != nil {
			continue
		}
		elems := parseLogSets(out)
		s.mu.Lock()
		entries := s.fwLogElemsLocked(t, elems)
		s.mu.Unlock()
		for _, e := range entries {
			s.writeFirewallLog(e)
		}
	}
	s.mu.Lock()
	for k := range s.fwLogSeen {
		if rel, _, _ := strings.Cut(k, " "); !live[rel] {
			delete(s.fwLogSeen, k)
		}
	}
	s.mu.Unlock()
}

// fwLogElem is one 5-tuple of a log set.
type fwLogElem struct {
	set          string
	src, dst     netip.AddrPort
	proto        string
	expires, ttl int // seconds left, and the element's timeout
}

// parseLogSets reads `nft -j list set` documents.
func parseLogSets(out string) []fwLogElem {
	var elems []fwLogElem
	dec := json.NewDecoder(bytes.NewReader([]byte(out)))
	for {
		var doc struct {
			Nftables []struct {
				Set *struct {
					Name    string            `json:"name"`
					Timeout int               `json:"timeout"`
					Elem    []json.RawMessage `json:"elem"`
				} `json:"set"`
			} `json:"nftables"`
		}
		if err := dec.Decode(&doc); err == io.EOF {
			break
		} else if err != nil {
			// Skip to the next document: a set the guest had not made
			// yet answers an error line, not JSON.
			rest, _ := io.ReadAll(dec.Buffered())
			i := bytes.Index(rest, []byte("{"))
			if i < 0 {
				break
			}
			dec = json.NewDecoder(bytes.NewReader(rest[i:]))
			continue
		}
		for _, n := range doc.Nftables {
			if n.Set == nil {
				continue
			}
			for _, raw := range n.Set.Elem {
				var el struct {
					Elem struct {
						Val struct {
							Concat []any `json:"concat"`
						} `json:"val"`
						Timeout int `json:"timeout"`
						Expires int `json:"expires"`
					} `json:"elem"`
					Concat []any `json:"concat"`
				}
				if json.Unmarshal(raw, &el) != nil {
					continue
				}
				v := el.Elem.Val.Concat
				if v == nil {
					v = el.Concat
				}
				if len(v) != 5 {
					continue
				}
				src, err1 := netip.ParseAddr(fmt.Sprint(v[0]))
				dst, err2 := netip.ParseAddr(fmt.Sprint(v[2]))
				if err1 != nil || err2 != nil {
					continue
				}
				port := func(x any) uint16 {
					f, _ := x.(float64)
					return uint16(f)
				}
				proto := fmt.Sprint(v[4])
				switch proto {
				case "6":
					proto = "tcp"
				case "17":
					proto = "udp"
				}
				ttl := el.Elem.Timeout
				if ttl == 0 {
					ttl = n.Set.Timeout
				}
				elems = append(elems, fwLogElem{set: n.Set.Name, src: netip.AddrPortFrom(src, port(v[1])),
					dst: netip.AddrPortFrom(dst, port(v[3])), proto: proto, expires: el.Elem.Expires, ttl: ttl})
			}
		}
	}
	return elems
}

// fwLogElemsLocked are the entries of one VM's set elements: each new
// 5-tuple's, and a denied one's again once 5 seconds have passed since its
// last entry and a packet has come since.
func (s *Server) fwLogElemsLocked(t fwLogTarget, elems []fwLogElem) []*FirewallLogEntry {
	inst, ok := s.res[t.rel]
	if !ok {
		return nil
	}
	self, ok := vmNetAny(t.rel, inst)
	if !ok {
		return nil
	}
	if s.fwLogSeen == nil {
		s.fwLogSeen = map[string]fwLogSeen{}
	}
	now := s.opts.Now()
	present := map[string]bool{}
	var out []*FirewallLogEntry
	for _, e := range elems {
		ref, ok := t.sets[e.set]
		if !ok {
			continue
		}
		key := t.rel + " " + e.set + " " + e.proto + " " + e.src.String() + " " + e.dst.String()
		present[key] = true
		last := now
		if e.ttl > 0 && e.expires > 0 && e.expires <= e.ttl {
			last = now.Add(-time.Duration(e.ttl-e.expires) * time.Second)
		}
		prev, seen := s.fwLogSeen[key]
		deny := str(ref.rule, "action") == "deny"
		switch {
		case !seen:
		case deny && last.After(prev.logged) && now.Sub(prev.logged) >= fwDeniedEvery:
		default:
			prev.last = last
			s.fwLogSeen[key] = prev
			continue
		}
		s.fwLogSeen[key] = fwLogSeen{logged: now, last: last}
		if entry := s.fpLogEntryLocked(inst, self, ref.policy, ref.rule, ref.dir, e.src, e.dst, e.proto); entry != nil {
			out = append(out, entry)
		}
	}
	for k := range s.fwLogSeen {
		if strings.HasPrefix(k, t.rel+" ") && !present[k] {
			delete(s.fwLogSeen, k)
		}
	}
	return out
}

// fpLogReference is rule_details.reference of a policy's rule
// (firewall-policy-log-format, re-read 2026-12-02): a global policy's
// "network:{network name}/firewallPolicy:{id}", a regional one's
// "network:{network name}/region:{region name}/firewallPolicy:{id}", a
// hierarchical one's "{folder tier index}/firewallPolicy:{id}", the tier
// index here the policy's place in the network's hierarchy, the
// organization's 0 and each folder's one more than its parent's
// (UNVERIFIED, re-read 2026-12-02: the page gives no example of the index).
func (s *Server) fpLogReferenceLocked(policy obj, network string) string {
	id := fmt.Sprint(policy["id"])
	if strings.HasPrefix(str(policy, "selfLink"), orgPolicyPrefix) {
		tier := 0
		if s.opts.NodeAncestry != nil {
			nodes := s.opts.NodeAncestry("projects/" + strings.Split(network, "/")[1]) // nearest first
			for i := len(nodes) - 1; i >= 0; i-- {
				if fpAssociated(policy, nodes[i]) {
					tier = len(nodes) - 1 - i
				}
			}
		}
		return strconv.Itoa(tier) + "/firewallPolicy:" + id
	}
	if r := str(policy, "region"); r != "" {
		return "network:" + lastSeg(network) + "/region:" + lastSeg(r) + "/firewallPolicy:" + id
	}
	return "network:" + lastSeg(network) + "/firewallPolicy:" + id
}

// fpRuleDetails is a policy rule's rule_details.
func (s *Server) fpRuleDetailsLocked(policy, r obj, network string) map[string]any {
	m := objOf(r["match"])
	d := map[string]any{
		"reference": s.fpLogReferenceLocked(policy, network),
		"priority":  r["priority"], "action": strings.ToUpper(str(r, "action")), "direction": str(r, "direction"),
	}
	for k, f := range map[string]string{"source_range": "srcIpRanges", "destination_range": "destIpRanges",
		"source_address_groups": "srcAddressGroups", "destination_address_groups": "destAddressGroups", "source_networks": "srcNetworks",
		// "List of all the source (destination) domain names that the
		// firewall rule applies to" (firewall-rules-logging, #2561).
		"source_fqdn": "srcFqdns", "destination_fqdn": "destFqdns"} {
		if l := strsAny(m[f]); len(l) > 0 {
			d[k] = anyList(l)
		}
	}
	var ipPorts []any
	for _, e := range listOf(m["layer4Configs"]) {
		lm := objOf(e)
		p := strings.ToUpper(str(lm, "ipProtocol"))
		if p == "ALL" {
			continue // "It can't be set to ALL for firewall policy rules."
		}
		info := map[string]any{"ip_protocol": p}
		if ports := strsAny(lm["ports"]); len(ports) > 0 {
			info["port_range"] = anyList(ports)
		}
		ipPorts = append(ipPorts, info)
	}
	if ipPorts != nil {
		d["ip_port_info"] = ipPorts
	}
	tagNames := func(l any) []any {
		var out []any
		for _, t := range listOf(l) {
			out = append(out, str(objOf(t), "name"))
		}
		return out
	}
	if l := tagNames(m["srcSecureTags"]); l != nil {
		d["source_secure_tag"] = l
	}
	if l := tagNames(r["targetSecureTags"]); l != nil {
		d["target_secure_tag"] = l
	}
	if c := fpNetworkContext(r, "src"); c != "" {
		d["source_network_context"] = c
	}
	if c := fpNetworkContext(r, "dest"); c != "" {
		d["destination_network_context"] = c
	}
	if l := strsAny(r["targetResources"]); len(l) > 0 {
		var tr []any
		for _, n := range l {
			tr = append(tr, fpTargetRel(n))
		}
		d["target_resource"] = tr
	}
	if t := str(r, "targetType"); t != "" {
		d["target_type"] = t
	}
	if l := strsAny(r["targetForwardingRules"]); len(l) > 0 {
		d["target_forwarding_rules"] = anyList(l)
	}
	return d
}

// fpLogEntryLocked is the entry of a connection a policy rule decided for
// the VM inst (self), the source of an egress connection and the
// destination of an ingress one.
func (s *Server) fpLogEntryLocked(inst obj, self vmNet, policy, r obj, dir string, src, dst netip.AddrPort, proto string) *FirewallLogEntry {
	if s.opts.FirewallLog == nil {
		return nil
	}
	payload := map[string]any{
		"connection": map[string]any{"src_ip": src.Addr().String(), "src_port": int(src.Port()),
			"dest_ip": dst.Addr().String(), "dest_port": int(dst.Port()), "protocol": map[string]int{"tcp": 6, "udp": 17}[proto]},
		"disposition":  map[string]string{"allow": "ALLOWED", "deny": "DENIED"}[str(r, "action")],
		"rule_details": s.fpRuleDetailsLocked(policy, r, self.network),
	}
	subRel, region := s.vmSubnetLocked(inst, self)
	payload["instance"] = map[string]any{"project_id": self.project, "vm_name": self.name, "region": region, "zone": self.zone}
	payload["vpc"] = s.vpcDetailsLocked(self.network, subRel)
	remote := dst.Addr()
	if dir == "INGRESS" {
		remote = src.Addr()
	}
	s.addRemoteLocked(payload, self.network, remote)
	return s.subnetLogEntryLocked(self.network, subRel, region, payload)
}

// vmSubnetLocked is a VM's primary interface's subnetwork and its region.
func (s *Server) vmSubnetLocked(inst obj, self vmNet) (subRel, region string) {
	if nics := sliceOf(inst["networkInterfaces"]); len(nics) > 0 {
		nic, _ := nics[0].(map[string]any)
		subRel = Rel(str(nic, "subnetwork"), self.project)
	}
	if parts := strings.Split(subRel, "/"); len(parts) == 6 {
		region = parts[3]
	} else {
		region = regionOfZone(self.zone)
	}
	return subRel, region
}

// vpcDetailsLocked is a log entry's VpcDetails.
func (s *Server) vpcDetailsLocked(network, subRel string) map[string]any {
	vpc := map[string]any{"project_id": strings.Split(network, "/")[1], "vpc_name": lastSeg(network)}
	if subRel != "" {
		vpc["subnetwork_name"] = lastSeg(subRel)
	}
	return vpc
}

// addRemoteLocked adds remote_instance and remote_vpc when addr is a VM of
// network or of a network peered with it.
func (s *Server) addRemoteLocked(payload map[string]any, network string, addr netip.Addr) {
	nets := append([]string{network}, s.peeredNetworksLocked(network)...)
	for _, n := range nets {
		for _, m := range s.networkMembersLocked(n) {
			if m.ip != addr.String() && m.ip6 != addr.String() {
				continue
			}
			o, ok := s.res[m.rel]
			if !ok {
				return
			}
			sub, region := s.vmSubnetLocked(o, m)
			payload["remote_instance"] = map[string]any{"project_id": m.project, "vm_name": m.name, "region": region, "zone": m.zone}
			payload["remote_vpc"] = s.vpcDetailsLocked(m.network, sub)
			return
		}
	}
}

// subnetLogEntryLocked is a firewall log entry of payload in network's
// project on subRel's gce_subnetwork.
func (s *Server) subnetLogEntryLocked(network, subRel, region string, payload map[string]any) *FirewallLogEntry {
	netProject := strings.Split(network, "/")[1]
	labels := map[string]string{"project_id": netProject, "location": region}
	if sub, ok := s.res[subRel]; ok {
		labels["subnetwork_name"], labels["subnetwork_id"] = lastSeg(subRel), fmt.Sprint(sub["id"])
	}
	return &FirewallLogEntry{Project: netProject, Labels: labels, Payload: payload, Time: s.opts.Now()}
}

// fpDecidedLogLocked is the entry of a connection a policy rule decided in
// Go (the relay, fpLBDecideLocked), nil when the rule does not log or a
// denied 5-tuple was logged under fwDeniedEvery ago.
func (s *Server) fpDecidedLogLocked(r obj, src, dst netip.AddrPort, proto string, entry func() *FirewallLogEntry) *FirewallLogEntry {
	if r == nil || r["enableLogging"] != true || (proto != "tcp" && proto != "udp") || s.opts.FirewallLog == nil {
		return nil
	}
	if a := str(r, "action"); a != "allow" && a != "deny" {
		return nil
	}
	if str(r, "action") == "deny" {
		now := s.opts.Now()
		key := "policy " + proto + " " + src.String() + " " + dst.String()
		if s.fwDenied == nil {
			s.fwDenied = map[string]time.Time{}
		}
		if t, ok := s.fwDenied[key]; ok && now.Sub(t) < fwDeniedEvery {
			return nil
		}
		s.fwDenied[key] = now
	}
	return entry()
}
