package compute

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
)

// Cloud DNS's round 3 (#2350) asks Compute Engine for: the internal DNS
// names of its VMs and their PTR records, the health of the internal load
// balancers and external endpoints a routing policy health checks, the
// proxy-only subnet an outbound endpoint takes its address from, and the
// IPv6-only interfaces DNS64 applies to.

// rfc1918 are the ranges whose PTR records Compute Engine's internal DNS
// answers without a managed reverse lookup zone
// (dns/docs/zones/zones-overview, read 2026-12-01).
var rfc1918 = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

func isRFC1918(ip net.IP) bool {
	for _, n := range rfc1918 {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// InternalHost is one VM's internal DNS name and the address of its
// primary interface.
type InternalHost struct {
	FQDN, IP, IP6 string
}

// InternalHosts are the internal DNS names of the VMs on network
// (projects/P/global/networks/N): INSTANCE.ZONE.c.PROJECT.internal, each
// with its nic0 address, "accessible only by VM instances on the same
// network" (compute/docs/internal-dns, read 2026-12-01).
func (s *Server) InternalHosts(network string) []InternalHost {
	want := Rel(network, "")
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []InternalHost
	for rel, o := range s.res {
		if !strings.Contains(rel, "/instances/") || strings.Count(rel, "/") != 5 {
			continue
		}
		v, ok := vmNetAny(rel, o)
		if !ok || v.gateway || v.speaker || Rel(v.network, "") != want {
			continue
		}
		out = append(out, InternalHost{FQDN: v.fqdn() + ".", IP: v.ip, IP6: v.ip6})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FQDN < out[j].FQDN })
	return out
}

// InternalDNSProjects are the projects that have a network: their
// c.PROJECT.internal names are Compute Engine's.
func (s *Server) InternalDNSProjects() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	for rel := range s.res {
		p := strings.Split(rel, "/")
		if len(p) == 5 && p[0] == "projects" && p[2] == "global" && p[3] == "networks" {
			seen[p[1]] = true
		}
	}
	var out []string
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// InternalReverseZones are the /24 reverse zones
// (C.B.A.in-addr.arpa.) of the VMs' primary internal addresses: the
// names a cluster's CoreDNS forwards to Cloud DNS for their PTR records.
func (s *Server) InternalReverseZones() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	for rel, o := range s.res {
		if !strings.Contains(rel, "/instances/") || strings.Count(rel, "/") != 5 {
			continue
		}
		v, ok := vmNetOf(rel, o)
		if !ok || v.ip == "" {
			continue
		}
		ip := net.ParseIP(v.ip).To4()
		if ip == nil {
			continue
		}
		seen[fmt.Sprintf("%d.%d.%d.in-addr.arpa.", ip[2], ip[1], ip[0])] = true
	}
	var out []string
	for z := range seen {
		out = append(out, z)
	}
	sort.Strings(out)
	return out
}

// InternalPTR is the internal DNS name of the VM on network whose primary
// interface has ip: for an RFC 1918 address always, for any other only
// when anyAddress (a managed reverse lookup zone's). The zonal name is the
// target (UNVERIFIED, re-read 2026-12-01: compute/docs/internal-dns, which
// does not say which of a VM's names its PTR record points to).
func (s *Server) InternalPTR(network, ip string, anyAddress bool) (string, bool) {
	p := net.ParseIP(ip)
	if p == nil || p.To4() == nil || (!anyAddress && !isRFC1918(p)) {
		return "", false
	}
	for _, h := range s.InternalHosts(network) {
		if h.IP == p.String() {
			return h.FQDN, true
		}
	}
	return "", false
}

// IPv6Only is whether the VM whose pod has ip has an IPv6-only primary
// interface: DNS64's VMs (dns/docs/configure-dns64).
func (s *Server) podIPv6OnlyLocked(rel string, o obj) bool {
	v, ok := vmNetAny(rel, o)
	return ok && v.ip == "" && v.ip6 != ""
}

// HealthCheckName is the relative name of the health check url names in
// project (a global or regional healthChecks resource), false when there
// is none.
func (s *Server) HealthCheckName(url, project string) (string, bool) {
	rel := Rel(url, project)
	if !strings.Contains(rel, "/") {
		rel = "projects/" + project + "/global/healthChecks/" + rel
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[rel]
	if !ok || !strings.Contains(rel, "/healthChecks/") {
		return "", false
	}
	// A global health check with source regions: Cloud DNS probes
	// external endpoints from them (dns/docs/zones/manage-routing-policies,
	// read 2026-12-01: "--source-regions" with three regions; that the API
	// refuses one without them is UNVERIFIED, re-read 2026-12-01).
	if len(strs(o, "sourceRegions")) == 0 {
		return "", false
	}
	return rel, true
}

// ILBHealthy is whether the internal load balancer whose forwarding rule
// has ip, port and protocol in network and region is healthy, as Cloud
// DNS's routing policies see it: a passthrough one when at least 20% of
// its backends are healthy, a proxy one when any is; one with no backends
// is healthy ("A load balancer with no backends is considered healthy",
// dns/docs/zones/manage-routing-policies, read 2026-12-01). No such
// forwarding rule is unhealthy.
func (s *Server) ILBHealthy(network, ip string, port int, protocol, region string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lb == nil {
		return true
	}
	want := Rel(network, "")
	for rel, o := range s.res {
		if !strings.Contains(rel, "/forwardingRules/") || o["_lb"] != true || str(o, "IPAddress") != ip {
			continue
		}
		sch := str(o, "loadBalancingScheme")
		if (sch != "INTERNAL" && sch != "INTERNAL_MANAGED") || Rel(str(o, "network"), "") != want {
			continue
		}
		if region != "" && str(o, "region") != "" && lastSeg(str(o, "region")) != region {
			continue
		}
		if p := strings.ToUpper(str(o, "IPProtocol")); p != "" && protocol != "" && !strings.EqualFold(p, protocol) {
			continue
		}
		if ports := rulePorts(o); ports != nil && port != 0 {
			found := false
			for _, p := range ports {
				found = found || p == port
			}
			if !found {
				continue
			}
		}
		if sch == "INTERNAL" {
			return s.fractionHealthyLocked(str(o, "backendService"), 0.2)
		}
		for _, bs := range s.proxyServicesLocked(str(o, "target")) {
			if s.fractionHealthyLocked(bs, 0) {
				return true
			}
		}
		return false
	}
	return false
}

// fractionHealthyLocked is whether more than min (at least min, for a
// non-zero min) of the backend service's endpoints are healthy; true with
// none.
func (s *Server) fractionHealthyLocked(bsRel string, min float64) bool {
	set, ok := s.backendSetLocked(bsRel)
	if !ok {
		return false
	}
	total, healthy := 0, 0
	for _, g := range set.groups {
		for _, ep := range g.endpoints {
			total++
			if s.endpointHealthyLocked(set, ep) {
				healthy++
			}
		}
	}
	if total == 0 {
		return true
	}
	if min == 0 {
		return healthy > 0
	}
	return float64(healthy)/float64(total) >= min
}

// proxyServicesLocked are the backend services a target proxy's URL map
// sends to (or a TCP proxy's service).
func (s *Server) proxyServicesLocked(target string) []string {
	t, ok := s.res[target]
	if !ok {
		return nil
	}
	if bs := str(t, "service"); bs != "" {
		return []string{bs}
	}
	um, ok := s.res[str(t, "urlMap")]
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	add := func(v string) {
		if strings.Contains(v, "/backendServices/") {
			seen[v] = true
		}
	}
	add(str(um, "defaultService"))
	for _, pm := range listOf(um["pathMatchers"]) {
		pmo := objOf(pm)
		add(str(pmo, "defaultService"))
		for _, pr := range listOf(pmo["pathRules"]) {
			add(str(objOf(pr), "service"))
		}
	}
	var out []string
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ProbeExternal probes ip with the health check hc once, as Cloud DNS's
// probers check a routing policy's external endpoint: a VM's external
// address through the VM (its firewall rules applying), an external
// forwarding rule's through its load balancer's listener; any other
// address as it is.
func (s *Server) ProbeExternal(ctx context.Context, hc, ip string) error {
	s.mu.Lock()
	o, ok := s.res[hc]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("no health check %s", hc)
	}
	p := probeOf(o)
	ep := lbEndpoint{id: "dns|" + ip, kind: "ip", ip: ip, running: true}
	port := p.port
	if port == 0 {
		port = int(hcDefaultPort[p.typ])
	}
	found := false
	for rel, r := range s.res {
		switch {
		case strings.Contains(rel, "/instances/") && strings.Count(rel, "/") == 5:
			for _, n := range sliceOf(r["networkInterfaces"]) {
				for _, ac := range listOf(objOf(n)["accessConfigs"]) {
					if str(objOf(ac), "natIP") == ip {
						if e, ok := s.instanceEndpointLocked(rel, port, ""); ok {
							if !s.firewallAllowsLocked(e.vmNet, hcProbeSources[0], port) {
								s.mu.Unlock()
								return errors.New("the firewall rules do not allow the probes")
							}
							ep, found = e, true
						}
					}
				}
			}
		case strings.Contains(rel, "/forwardingRules/") && r["_lb"] == true && str(r, "IPAddress") == ip && !found:
			for _, e := range strs(r, "cloudburrowAddresses") {
				k, v, ok := strings.Cut(e, "=")
				if ok && k == fmt.Sprint(port) {
					h, pp, err := net.SplitHostPort(v)
					if err == nil {
						ep = lbEndpoint{id: "dns|" + ip, kind: "ip", ip: h, running: true}
						fmt.Sscan(pp, &port)
						found = true
					}
				}
			}
		}
		if found {
			break
		}
	}
	s.mu.Unlock()
	return s.probeOnce(ctx, lbProbeTask{probe: p, ep: ep, port: port})
}

// HealthThresholds are a health check's interval (seconds) and healthy
// and unhealthy thresholds.
func (s *Server) HealthThresholds(hc string) (interval, healthy, unhealthy int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := probeOf(s.res[hc])
	return max(p.interval, 1), max(p.healthy, 1), max(p.unhealthy, 1)
}

// ProxySubnet is an outbound endpoint's subnetwork (#2350): network and
// subnetwork in project, the subnetwork's region and purpose, and ip, an
// address of its range taken by nothing else, nor by taken (the other
// endpoints'); "" picks the first free one.
func (s *Server) ProxySubnet(network, subnetwork, project, ip string, taken map[string]bool) (netRel, subRel, region, purpose, addr string, err error) {
	netRel, ok := NetworkName(network, project)
	if !ok {
		return "", "", "", "", "", fmt.Errorf("invalid network %q", network)
	}
	subRel = Rel(subnetwork, project)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.res[netRel]; !ok {
		return "", "", "", "", "", fmt.Errorf("the network %s does not exist", netRel)
	}
	so, ok := s.res[subRel]
	if !ok || !strings.Contains(subRel, "/subnetworks/") {
		return "", "", "", "", "", fmt.Errorf("the subnetwork %s does not exist", subnetwork)
	}
	if Rel(str(so, "network"), "") != netRel {
		return "", "", "", "", "", fmt.Errorf("the subnetwork %s is not in %s", subRel, netRel)
	}
	n, ok := ParseCIDR(str(so, "ipCidrRange"))
	if !ok {
		return "", "", "", "", "", fmt.Errorf("the subnetwork %s has no IPv4 range", subRel)
	}
	used := s.usedInSubnetLocked(subRel)
	region, purpose = strings.Split(subRel, "/")[3], str(so, "purpose")
	if purpose == "" {
		purpose = "PRIVATE"
	}
	if ip != "" {
		cand := net.ParseIP(ip)
		if cand == nil || cand.To4() == nil || !n.Contains(cand) || reservedAddr(n, cand) {
			return "", "", "", "", "", fmt.Errorf("the address %s is not usable in %s", ip, subRel)
		}
		if used[cand.String()] != "" || taken[cand.String()] {
			return "", "", "", "", "", fmt.Errorf("the address %s is in use", ip)
		}
		return netRel, subRel, region, purpose, cand.String(), nil
	}
	for c := ip4(n.IP) + 2; n.Contains(fromU32(c)); c++ {
		cand := fromU32(c)
		if !reservedAddr(n, cand) && used[cand.String()] == "" && !taken[cand.String()] {
			return netRel, subRel, region, purpose, cand.String(), nil
		}
	}
	return "", "", "", "", "", fmt.Errorf("the subnetwork %s has no free address", subRel)
}

// SetInternalDNS says Cloud DNS answers the VMs' internal DNS names
// through their cluster's CoreDNS (#2350): a guest's /etc/hosts then has
// its own name only, and its resolv.conf Google's search domains.
func (s *Server) SetInternalDNS(on bool) {
	s.mu.Lock()
	s.internalDNS = on
	s.mu.Unlock()
}

// InternalLB is an internal load balancer's forwarding rule, as a Cloud
// DNS routing policy names it (RRSetRoutingPolicyLoadBalancerTarget).
type InternalLB struct {
	// Type is regionalL4ilb, regionalL7ilb or globalL7ilb.
	Type, IP, Port, Protocol, Network, Project, Region string
}

// InternalLBRule is the internal forwarding rule name of project, in
// region ("global" for a global one), as a routing policy target; false
// when it is not an internal load balancer's.
func (s *Server) InternalLBRule(project, region, name string) (InternalLB, bool) {
	rel := "projects/" + project + "/regions/" + region + "/forwardingRules/" + name
	if region == "global" {
		rel = "projects/" + project + "/global/forwardingRules/" + name
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[rel]
	if !ok || o["_lb"] != true {
		return InternalLB{}, false
	}
	lb := InternalLB{IP: str(o, "IPAddress"), Protocol: strings.ToLower(str(o, "IPProtocol")), Network: Rel(str(o, "network"), ""),
		Project: project, Region: region}
	switch str(o, "loadBalancingScheme") {
	case "INTERNAL":
		lb.Type = "regionalL4ilb"
	case "INTERNAL_MANAGED":
		lb.Type = "regionalL7ilb"
		if region == "global" {
			lb.Type, lb.Region = "globalL7ilb", ""
		}
	default:
		return InternalLB{}, false
	}
	if lb.Protocol == "" || lb.Protocol == "http" || lb.Protocol == "https" {
		lb.Protocol = "tcp"
	}
	if ports := rulePorts(o); len(ports) > 0 {
		lb.Port = fmt.Sprint(ports[0])
	} else {
		lb.Port = "80"
	}
	return lb, true
}
