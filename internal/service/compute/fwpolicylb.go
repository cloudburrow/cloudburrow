package compute

import (
	"fmt"
	"net/netip"
	"sort"
)

// Firewall policy rules for internal Application Load Balancers and
// internal proxy Network Load Balancers (#2359), as
// https://docs.cloud.google.com/firewall/docs/firewall-policies-rule-details
// ("Targets") and firewall-policies-rule-eval-order describe them (re-read
// 2026-12-02): a rule of a global or regional network firewall policy whose
// targetType is INTERNAL_MANAGED_LB applies to the managed proxies of the
// load balancers whose forwarding rules (loadBalancingScheme
// INTERNAL_MANAGED) are on the policy's network: a global policy's to
// every such forwarding rule of the network, a regional policy's to those
// of its region, and with targetForwardingRules only to those (bound by
// ID). They are ingress rules on TCP, matched against the client. The
// network's global policy, then its regional ones, decide in their order
// (no hierarchical policy or VPC firewall rule targets a load balancer);
// with no rule matching, "the implied ingress action is allow".
//
// A client reaches such a load balancer here through the VM relay
// (vmrelay.go), which knows the client VM and the forwarding rule, so the
// decision is made there, before the connection is carried; a client on
// this machine (the forwarding rule's cloudburrowAddress) is not on the
// network and is not filtered.

// fpLBDecision is the decision on a connection to a load balancer.
type fpLBDecision struct {
	allow        bool
	rule, policy obj
	log          *FirewallLogEntry
}

// fpLBDecideLocked decides a connection from the client VM (src) to the
// forwarding rule fr at dst.
func (s *Server) fpLBDecideLocked(fr obj, client obj, self vmNet, src, dst netip.AddrPort) fpLBDecision {
	network := Rel(str(fr, "network"), "")
	if network == "" {
		network = self.network
	}
	region := lastSeg(str(fr, "region"))
	if region == "" {
		// A cross-region load balancer's proxies in the client's region.
		region = regionOfZone(self.zone)
	}
	id := fmt.Sprint(fr["id"])
	g, rs := s.fpNetworkPoliciesLocked(network, region)
	var policies []obj
	if g != nil {
		policies = append(policies, g)
	}
	policies = append(policies, rs...)
	c := fwConn{src: src.Addr(), dst: dst.Addr(), proto: "tcp", port: int(dst.Port())}
	for _, p := range policies {
		var rules []fpResolved
		for _, e := range listOf(p["rules"]) {
			r := objOf(e)
			if r == nil || r["disabled"] == true || str(r, "direction") != "INGRESS" || str(r, "targetType") != "INTERNAL_MANAGED_LB" {
				continue
			}
			if ids := strsAny(r["_targetForwardingRuleIds"]); len(listOf(r["targetForwardingRules"])) > 0 && !hasStr(ids, id) {
				continue
			}
			rules = append(rules, s.fpResolveRuleLocked(p, r, network, region, "INGRESS", nil))
		}
		sort.SliceStable(rules, func(i, j int) bool { return rules[i].prio < rules[j].prio })
		for _, r := range rules {
			if !fpRuleHolds(r, "INGRESS", c) {
				continue
			}
			if r.action == "goto_next" {
				break
			}
			d := fpLBDecision{allow: r.action == "allow", rule: r.o, policy: p}
			d.log = s.fpDecidedLogLocked(r.o, src, dst, "tcp", func() *FirewallLogEntry {
				return s.fpLBLogEntryLocked(fr, network, region, p, r.o, client, self, src, dst)
			})
			return d
		}
	}
	return fpLBDecision{allow: true}
}

// fpLBLogEntryLocked is the entry of a connection to a load balancer a
// rule decided: the load balancer's network and subnet, the client as the
// remote instance.
func (s *Server) fpLBLogEntryLocked(fr obj, network, region string, policy, r obj, client obj, self vmNet, src, dst netip.AddrPort) *FirewallLogEntry {
	payload := map[string]any{
		"connection": map[string]any{"src_ip": src.Addr().String(), "src_port": int(src.Port()),
			"dest_ip": dst.Addr().String(), "dest_port": int(dst.Port()), "protocol": 6},
		"disposition":  map[string]string{"allow": "ALLOWED", "deny": "DENIED"}[str(r, "action")],
		"rule_details": s.fpRuleDetailsLocked(policy, r, network),
	}
	subRel := Rel(str(fr, "subnetwork"), "")
	payload["vpc"] = s.vpcDetailsLocked(network, subRel)
	csub, cregion := s.vmSubnetLocked(client, self)
	payload["remote_instance"] = map[string]any{"project_id": self.project, "vm_name": self.name, "region": cregion, "zone": self.zone}
	payload["remote_vpc"] = s.vpcDetailsLocked(self.network, csub)
	return s.subnetLogEntryLocked(network, subRel, region, payload)
}
