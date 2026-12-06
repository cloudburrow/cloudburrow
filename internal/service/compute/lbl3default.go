package compute

import (
	"net/netip"
	"sort"
	"strconv"
	"strings"
)

// A load-balancing forwarding rule of protocol L3_DEFAULT that no
// Kubernetes Engine Service made (#2427). On Google such a rule takes
// every port ("L3_DEFAULT ... Port specification: all ports",
// load-balancing/docs/forwarding-rule-concepts, read 2026-12-03), and a
// passthrough load balancer delivers each packet on its own destination
// port, where the backends' ingress firewall decides it. Here a rule's
// ports are host listeners, at most maxRulePorts of them, and a VM's
// relay redirects one address and port per line, so every port cannot be
// listened on. The ports a backend can be reached on are the ones an
// ingress allow rule names, so those are the rule's: the TCP and UDP
// ports (and port ranges) of the enabled INGRESS firewall rules of the
// rule's project, of its network when it has one, whose
// destinationRanges are none or hold the rule's address, lowest first, at
// most maxRulePorts. A port only an allow rule of every port admits
// ("all", a protocol without ports, or a span wider than maxRulePorts)
// is not listened on
// (docs/gaps.md). This machine reaches them at the host addresses
// RuleAddresses gives; the VMs and Kubernetes Engine nodes at the rule's
// address, through their relays.

// l3DefaultPortsLocked are the ports an L3_DEFAULT rule o that no Service
// made listens on.
func (s *Server) l3DefaultPortsLocked(rel string, o obj) []rulePort {
	project := ""
	if parts := strings.SplitN(rel, "/", 3); len(parts) == 3 && parts[0] == "projects" {
		project = parts[1]
	}
	network := str(o, "network")
	if network == "" {
		if sub, ok := s.res[str(o, "subnetwork")]; ok {
			network = str(sub, "network")
		}
	}
	ip, _ := netip.ParseAddr(strings.TrimSuffix(str(o, "IPAddress"), "/96"))
	tcp, udp := map[int]bool{}, map[int]bool{}
	for k, fw := range s.res {
		if str(fw, "kind") != "compute#firewall" || !strings.HasPrefix(k, "projects/"+project+"/") ||
			str(fw, "direction") != "INGRESS" || fw["disabled"] == true {
			continue
		}
		if network != "" && str(fw, "network") != network {
			continue
		}
		if dst := strs(fw, "destinationRanges"); len(dst) > 0 && (!ip.IsValid() || !inRanges(ip, dst)) {
			continue
		}
		allowed, _ := fw["allowed"].([]any)
		for _, a := range allowed {
			m, _ := a.(map[string]any)
			var into map[int]bool
			switch strings.ToLower(str(m, "IPProtocol")) {
			case "tcp", "6":
				into = tcp
			case "udp", "17":
				into = udp
			default:
				continue
			}
			for _, p := range strs(m, "ports") {
				// A span wider than a rule's listeners is taken as every
				// port (GKE's node rules allow 1-65535, the default
				// network's internal rule 0-65535), which is not listened
				// on.
				lo, hi, ok := portSpan(p)
				if hi-lo >= maxRulePorts {
					continue
				}
				for n := lo; ok && n <= hi; n++ {
					into[n] = true
				}
			}
		}
	}
	var out []rulePort
	for _, pr := range []struct {
		set map[int]bool
		udp bool
	}{{tcp, false}, {udp, true}} {
		for p := range pr.set {
			out = append(out, rulePort{port: p, udp: pr.udp})
		}
	}
	// Lowest ports first, TCP before UDP of the same port, within the
	// bound.
	sort.Slice(out, func(i, j int) bool {
		if out[i].port != out[j].port {
			return out[i].port < out[j].port
		}
		return !out[i].udp && out[j].udp
	})
	if len(out) > maxRulePorts {
		out = out[:maxRulePorts]
	}
	return out
}

// portSpan is a firewall port ("80" or "8000-8010").
func portSpan(p string) (int, int, bool) {
	lo, hi, found := strings.Cut(p, "-")
	a, err := strconv.Atoi(strings.TrimSpace(lo))
	if err != nil || a < 1 || a > 65535 {
		return 0, 0, false
	}
	if !found {
		return a, a, true
	}
	b, err := strconv.Atoi(strings.TrimSpace(hi))
	if err != nil || b < a || b > 65535 {
		return 0, 0, false
	}
	return a, b, true
}

// siblingAddrsLocked are the host addresses, by port, that the other
// load-balancing rules at rule o's address listen on (#2427): a split
// mixed-protocol Kubernetes Engine Service's TCP and UDP rules share one
// address on Google, as do a TCP and a UDP rule a user makes at one
// reserved address, so here a port's TCP and UDP listeners take the same
// host port whichever rule they are, as one rule's do.
func (s *Server) siblingAddrsLocked(rel string, o obj) map[int]string {
	out := map[int]string{}
	ip := str(o, "IPAddress")
	if ip == "" {
		return out
	}
	keys := make([]string, 0)
	for k, x := range s.res {
		if k != rel && x["_lb"] == true && str(x, "IPAddress") == ip && str(x, "region") == str(o, "region") &&
			str(x, "loadBalancingScheme") == str(o, "loadBalancingScheme") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, e := range strs(s.res[k], "cloudburrowAddresses") {
			if i := strings.Index(e, "="); i > 0 {
				if n, err := strconv.Atoi(e[:i]); err == nil && out[n] == "" {
					out[n] = e[i+1:]
				}
			}
		}
	}
	return out
}
