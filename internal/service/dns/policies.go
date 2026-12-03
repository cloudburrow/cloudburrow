package dns

import (
	"fmt"
	"net/http"
	"net/netip"
	"sort"
	"strings"

	dnsv1 "google.golang.org/api/dns/v1"
)

// DNS server policies (#2350, round 2): dns.policies.*, as
// https://docs.cloud.google.com/dns/docs/policies and
// https://docs.cloud.google.com/dns/docs/server-policies-overview describe
// them (read 2026-12-01):
//   - "Each VPC network can reference no more than one DNS server policy";
//   - "To delete a DNS server policy, it must not be bound to any network";
//   - inbound forwarding (enableInboundForwarding) gives each bound
//     network an entry point in every subnet (Compute Engine addresses of
//     purpose DNS_RESOLVER), which answers as the network resolves;
//   - alternative name servers (alternativeNameServerConfig) take every
//     query of the bound networks, before response policies and zones; a
//     target is an IPv4 or IPv6 address, reached through the network
//     (forwardingPath private, or an RFC 1918 address) or directly;
//   - enableLogging logs the networks' queries to Cloud Logging.
// "You can't configure DNS64 with an inbound DNS server policy"; DNS64
// (round 3) synthesizes AAAA records for the IPv6-only VMs of its
// networks (resolver3.go).

// policyEntry is a server policy and its project.
type policyEntry struct {
	Policy  *dnsv1.Policy `json:"policy"`
	Project string        `json:"project"`
}

// prohibitedTargets are the ranges no forwarding target or alternative
// name server may be in (dns/docs/zones/zones-overview and
// server-policies-overview, read 2026-12-01).
var prohibitedTargets = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{"169.254.0.0/16", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.51.100.0/24",
		"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "::1/128", "::/128", "2001:db8::/32", "fe80::/10", "fec0::/10", "ff00::/8"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// checkTargetAddr checks a target's address: the right family, not in a
// prohibited range.
func checkTargetAddr(field, addr string, v6 bool) error {
	a, err := netip.ParseAddr(addr)
	if err != nil || a.Is4() == v6 || a.Zone() != "" {
		return invalidValue(field, addr)
	}
	for _, p := range prohibitedTargets {
		if p.Contains(a.Unmap()) {
			return invalidValue(field, addr)
		}
	}
	return nil
}

// checkForwardingPath checks a target's forwardingPath and returns its
// stored form ("" stays unset, as Google returns it).
func checkForwardingPath(field, path string) error {
	switch path {
	case "", "default", "private":
		return nil
	}
	return invalidValue(field, path)
}

// policyNameRE is a policy's name: the zones' rule
// (UNVERIFIED, re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/reference/rest/v1/policies, which
// states none).
var policyNameRE = zoneNameRE

// checkPolicy checks and normalises p, at field.
func (s *Server) checkPolicy(field, project string, p *dnsv1.Policy) error {
	if len(p.Description) > 1024 {
		return invalidValue(field+".description", p.Description)
	}
	if p.Dns64Config != nil && p.Dns64Config.Scope != nil && p.Dns64Config.Scope.AllQueries {
		if p.EnableInboundForwarding {
			// "You can't configure DNS64 with an inbound DNS server policy."
			return invalidValue(field+".dns64Config", "DNS64 with inbound forwarding")
		}
	}
	if p.Dns64Config != nil {
		p.Dns64Config.Kind = "dns#policyDns64Config"
		if p.Dns64Config.Scope != nil {
			p.Dns64Config.Scope.Kind = "dns#policyDns64ConfigScope"
		}
	}
	if len(p.Networks) > int(Quotas.NetworksPerPolicy) {
		return quotaExceeded("networksPerPolicy")
	}
	seen := map[string]bool{}
	for i, n := range p.Networks {
		f := fmt.Sprintf("%s.networks[%d].networkUrl", field, i)
		if n == nil || n.NetworkUrl == "" {
			return required(f)
		}
		rel, ok := s.network(n.NetworkUrl, project)
		if !ok || seen[rel] {
			return invalidValue(f, n.NetworkUrl)
		}
		seen[rel] = true
		n.NetworkUrl = computeURL + rel
		n.Kind = "dns#policyNetwork"
	}
	if c := p.AlternativeNameServerConfig; c != nil {
		c.Kind = "dns#policyAlternativeNameServerConfig"
		if len(c.OutboundEndpoints) > 0 {
			var names []string
			var targets []Target
			for _, e := range c.OutboundEndpoints {
				if e == nil || e.Name == "" {
					return required(field + ".alternativeNameServerConfig.outboundEndpoints.name")
				}
				e.Kind = "dns#policyAlternativeNameServerConfigOutboundEndpoint"
				names = append(names, e.Name)
			}
			for _, t := range c.TargetNameServers {
				if t != nil {
					targets = append(targets, targetOf(t.Ipv4Address+t.Ipv6Address, "", t.ForwardingPath))
				}
			}
			if len(names) > int(Quotas.OutboundEndpointsPerPolicy) {
				return quotaExceeded("outboundEndpointsPerPolicy")
			}
			s.mu.Lock()
			err := s.checkOutboundEndpointsLocked(field+".alternativeNameServerConfig.outboundEndpoints", project, names, targets)
			s.mu.Unlock()
			if err != nil {
				return err
			}
		}
		if len(c.TargetNameServers) > int(Quotas.TargetNameServersPerPolicy) {
			return quotaExceeded("targetNameServersPerPolicy")
		}
		for i, t := range c.TargetNameServers {
			f := fmt.Sprintf("%s.alternativeNameServerConfig.targetNameServers[%d]", field, i)
			if t == nil || (t.Ipv4Address == "") == (t.Ipv6Address == "") {
				return invalidValue(f, "exactly one of ipv4Address and ipv6Address")
			}
			if t.Ipv4Address != "" {
				if err := checkTargetAddr(f+".ipv4Address", t.Ipv4Address, false); err != nil {
					return err
				}
			} else if err := checkTargetAddr(f+".ipv6Address", t.Ipv6Address, true); err != nil {
				return err
			}
			if err := checkForwardingPath(f+".forwardingPath", t.ForwardingPath); err != nil {
				return err
			}
			t.Kind = "dns#policyAlternativeNameServerConfigTargetNameServer"
		}
		if len(c.TargetNameServers) == 0 {
			p.AlternativeNameServerConfig = nil
		}
	}
	return nil
}

// network is a network's relative name, when it exists.
func (s *Server) network(url, project string) (string, bool) {
	if s.opts.Networks == nil {
		return "", false
	}
	return s.opts.Networks(url, project)
}

// policyNetworks are p's networks, relative.
func policyNetworks(p *dnsv1.Policy) []string {
	var out []string
	for _, n := range p.Networks {
		out = append(out, strings.TrimPrefix(n.NetworkUrl, computeURL))
	}
	return out
}

// checkPolicyNetworksLocked refuses a network that another policy is
// bound to: "A network can only be bound to a single policy." The
// refusal's reason and message are UNVERIFIED (re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/error-messages, which has none).
func (s *Server) checkPolicyNetworksLocked(field, self string, p *dnsv1.Policy) error {
	mine := map[string]int{}
	for i, n := range policyNetworks(p) {
		mine[n] = i
	}
	for k, e := range s.policies {
		if k == self {
			continue
		}
		for _, n := range policyNetworks(e.Policy) {
			if i, ok := mine[n]; ok {
				return errf(http.StatusBadRequest, "invalid",
					"Invalid value for '%s.networks[%d].networkUrl': '%s': the network is already bound to policy '%s'.", field, i, computeURL+n, e.Policy.Name)
			}
		}
	}
	return nil
}

func copyPolicy(p *dnsv1.Policy) *dnsv1.Policy {
	c := *p
	c.Networks = nil
	for _, n := range p.Networks {
		nn := *n
		c.Networks = append(c.Networks, &nn)
	}
	if a := p.AlternativeNameServerConfig; a != nil {
		ac := *a
		ac.TargetNameServers = nil
		for _, t := range a.TargetNameServers {
			tt := *t
			ac.TargetNameServers = append(ac.TargetNameServers, &tt)
		}
		c.AlternativeNameServerConfig = &ac
	}
	// Google returns the booleans and the description even when unset.
	c.ForceSendFields = []string{"Description", "EnableInboundForwarding", "EnableLogging"}
	return &c
}

func policyKey(project, name string) string { return project + "/" + name }

// policyLocked is the policy named or numbered ref.
func (s *Server) policyLocked(project, ref string) (*policyEntry, error) {
	if e, ok := s.policies[policyKey(project, ref)]; ok {
		return e, nil
	}
	for _, e := range s.policies {
		if e.Project == project && fmt.Sprint(e.Policy.Id) == ref {
			return e, nil
		}
	}
	return nil, notFound("parameters.policy", ref)
}

// CreatePolicy is policies.create.
func (s *Server) CreatePolicy(project string, p *dnsv1.Policy) (*dnsv1.Policy, error) {
	const field = "entity.policy"
	if s.location != "" {
		return nil, zonalUnsupported(field, "a DNS server policy")
	}
	if p == nil {
		return nil, required(field)
	}
	if p.Name == "" {
		return nil, required(field + ".name")
	}
	if !policyNameRE.MatchString(p.Name) {
		return nil, invalidValue(field+".name", p.Name)
	}
	if err := s.checkPolicy(field, project, p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	key := policyKey(project, p.Name)
	if _, ok := s.policies[key]; ok {
		s.mu.Unlock()
		return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' named '%s' already exists", field, p.Name)
	}
	n := 0
	for _, e := range s.policies {
		if e.Project == project {
			n++
		}
	}
	if n >= int(Quotas.Policies) {
		s.mu.Unlock()
		return nil, quotaExceeded("policies")
	}
	if err := s.checkPolicyNetworksLocked(field, "", p); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	out := copyPolicy(p)
	out.Kind, out.Id = "dns#policy", newID()
	s.policies[key] = &policyEntry{Policy: out, Project: project}
	err := s.saveLocked()
	resp := copyPolicy(out)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.changed()
	return resp, nil
}

// GetPolicy is policies.get.
func (s *Server) GetPolicy(project, ref string) (*dnsv1.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.policyLocked(project, ref)
	if err != nil {
		return nil, err
	}
	return copyPolicy(e.Policy), nil
}

// ListPolicies is policies.list, by name.
func (s *Server) ListPolicies(project string, maxResults int, pageToken string) (*dnsv1.PoliciesListResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for _, e := range s.policies {
		if e.Project == project {
			keys = append(keys, e.Policy.Name)
		}
	}
	page, next, err := pageOf("policies/"+project, sortedStrings(keys), pageToken, maxResults)
	if err != nil {
		return nil, err
	}
	out := &dnsv1.PoliciesListResponse{Kind: "dns#policiesListResponse", NextPageToken: next, Policies: []*dnsv1.Policy{}}
	for _, k := range page {
		out.Policies = append(out.Policies, copyPolicy(s.policies[policyKey(project, k)].Policy))
	}
	return out, nil
}

// DeletePolicy is policies.delete: refused while the policy is bound to a
// network. The reason is the documented containerNotEmpty; whether
// Google answers this case with it is UNVERIFIED (re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/error-messages).
func (s *Server) DeletePolicy(project, ref string) error {
	s.mu.Lock()
	e, err := s.policyLocked(project, ref)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if len(e.Policy.Networks) > 0 {
		s.mu.Unlock()
		return errf(http.StatusBadRequest, "containerNotEmpty",
			"The resource named '%s' cannot be deleted because it is not empty: it is bound to %d network(s).", ref, len(e.Policy.Networks))
	}
	delete(s.policies, policyKey(project, e.Policy.Name))
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// UpdatePolicy is policies.patch (replace false) and policies.update
// (replace true). The name cannot change.
func (s *Server) UpdatePolicy(project, ref string, p *dnsv1.Policy, present map[string]bool, replace bool) (*dnsv1.Policy, error) {
	const field = "entity.policy"
	if p == nil {
		return nil, required(field)
	}
	s.mu.Lock()
	e, err := s.policyLocked(project, ref)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	cur := e.Policy
	if p.Name != "" && p.Name != cur.Name {
		s.mu.Unlock()
		return nil, invalidValue(field+".name", p.Name)
	}
	if p.Id != 0 && p.Id != cur.Id {
		s.mu.Unlock()
		return nil, invalidValue(field+".id", p.Id)
	}
	next := copyPolicy(cur)
	if replace || present["description"] {
		next.Description = p.Description
	}
	if replace || present["enableInboundForwarding"] {
		next.EnableInboundForwarding = p.EnableInboundForwarding
	}
	if replace || present["enableLogging"] {
		next.EnableLogging = p.EnableLogging
	}
	if replace || present["networks"] {
		next.Networks = p.Networks
	}
	if replace || present["alternativeNameServerConfig"] {
		next.AlternativeNameServerConfig = p.AlternativeNameServerConfig
	}
	if replace || present["dns64Config"] {
		next.Dns64Config = p.Dns64Config
	}
	s.mu.Unlock()
	if err := s.checkPolicy(field, project, next); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if err := s.checkPolicyNetworksLocked(field, policyKey(project, cur.Name), next); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	next = copyPolicy(next)
	e.Policy = next
	err = s.saveLocked()
	resp := copyPolicy(next)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.changed()
	return resp, nil
}

// InboundNetwork is a network whose server policy forwards inbound.
type InboundNetwork struct {
	// Network is projects/P/global/networks/N.
	Network string
	// Policy is the policy's project/name.
	Policy string
}

// InboundNetworks are the networks bound to a policy with inbound
// forwarding, sorted.
func (s *Server) InboundNetworks() []InboundNetwork {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []InboundNetwork
	for k, e := range s.policies {
		if !e.Policy.EnableInboundForwarding {
			continue
		}
		for _, n := range policyNetworks(e.Policy) {
			out = append(out, InboundNetwork{Network: n, Policy: k})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Network < out[j].Network })
	return out
}

// PolicyOfNetwork is the server policy bound to network, if any.
func (s *Server) PolicyOfNetwork(network string) (*dnsv1.Policy, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.policies {
		for _, n := range policyNetworks(e.Policy) {
			if n == network {
				return copyPolicy(e.Policy), e.Project, true
			}
		}
	}
	return nil, "", false
}
