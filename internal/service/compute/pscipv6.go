package compute

import (
	"net"
	"sort"
	"strings"
)

// IPv6 Private Service Connect endpoints for published services (#2543).
// Google (https://docs.cloud.google.com/vpc/docs/configure-private-service-connect-services,
// read 2026-12-07): "You can use a /96 IPv6 address from an IPv6-only or
// dual-stack subnet if the subnet has an internal IPv6 address range";
// the endpoint's address is "the name of the reserved IPv4 or /96 IPv6
// address", whose ipVersion is IPV4 (the default) or IPV6; the
// forwarding rule's IPAddress is then an "IPv6 address range, as in
// 2600:1234::/96" (compute/docs/reference/rest/v1/forwardingRules). An
// IPv6 endpoint may connect to an IPv4 service attachment
// (vpc/docs/about-service-connection-policies: "IPv6 endpoint to IPv4
// service attachment", "Private Service Connect automatically translates
// between the two IP versions").
//
// Here an endpoint is IPv6 when its ipVersion is IPV6, or its IPAddress
// is an IPv6 address or a reserved IPV6 address; its /96 is the reserved
// address, or the first free /96 of the subnetwork given (or of the
// network's first subnetwork in the region with an internal IPv6 range).
// A dual-stack VM reaches the producer at the /96's first address: the
// guest's relay6 carries the connection to the producer's IPv4 target
// (vpc.go, vpcservices.go), the version translation Google does.

// pscIPv6Locked is whether the endpoint body b asks for IPv6, and an
// error for an ipVersion that is neither.
func (s *Server) pscIPv6Locked(project, region string, b obj) (bool, error) {
	switch v := str(b, "ipVersion"); v {
	case "IPV6":
		return true, nil
	case "IPV4":
		return false, nil
	case "":
	default:
		return false, invalid("Invalid value for field 'resource.ipVersion': '%s'. Must be one of [IPV4, IPV6].", v)
	}
	ref := strings.TrimSuffix(str(b, "IPAddress"), "/96")
	if ref == "" {
		return false, nil
	}
	if ip := net.ParseIP(ref); ip != nil {
		return ip.To4() == nil, nil
	}
	rel := Rel(ref, project)
	if !strings.Contains(rel, "/") {
		rel = "projects/" + project + "/regions/" + region + "/addresses/" + ref
	}
	return str(s.res[rel], "ipVersion") == "IPV6", nil
}

// pscV6AddressLocked is an IPv6 endpoint's /96: a reserved regional
// internal IPv6 address of network (its name, link or address), or the
// first free /96 of subnetwork sub (or of the network's first subnetwork
// in region with an internal IPv6 range). It returns the /96's address,
// the reserved address's relative name ("" for an ephemeral one) and the
// subnetwork.
func (s *Server) pscV6AddressLocked(project, region, network, ref, sub string) (ip, addrRel, subnet string, err error) {
	ref = strings.TrimSuffix(ref, "/96")
	if ref != "" {
		if p := net.ParseIP(ref); p == nil {
			addrRel = Rel(ref, project)
			if !strings.Contains(addrRel, "/") {
				addrRel = "projects/" + project + "/regions/" + region + "/addresses/" + ref
			}
		} else {
			if p.To4() != nil {
				return "", "", "", invalid("Invalid value for field 'resource.IPAddress': '%s'. The address's IP version (IPV4) is not the forwarding rule's ipVersion.", ref)
			}
			ref = p.String()
			for k, a := range s.res {
				if strings.Contains(k, "/regions/"+region+"/addresses/") && str(a, "address") == ref && addressNetwork(a) == network {
					addrRel = k
				}
			}
		}
	}
	if addrRel != "" {
		a, ok := s.res[addrRel]
		if !ok {
			return "", "", "", notFound(addrRel)
		}
		switch {
		case str(a, "ipVersion") != "IPV6":
			return "", "", "", invalid("Invalid value for field 'resource.IPAddress': '%s'. The address's IP version (IPV4) is not the forwarding rule's ipVersion.", ref)
		case str(a, "addressType") != "INTERNAL" || lastSeg(str(a, "region")) != region:
			return "", "", "", invalid("Invalid value for field 'resource.IPAddress': '%s'. A Private Service Connect endpoint's address must be a regional internal address in region '%s'.", ref, region)
		case addressNetwork(a) != network:
			return "", "", "", invalid("Invalid value for field 'resource.IPAddress': '%s'. The address is not in network '%s'.", ref, network)
		case len(strs(a, "users")) > 0:
			return "", "", "", invalid("IP address '%s' is already being used by another resource.", str(a, "address"))
		}
		return str(a, "address"), addrRel, str(a, "subnetwork"), nil
	}
	if sub != "" {
		sub = Rel(sub, project)
		if !strings.Contains(sub, "/") {
			sub = subnetRel(project, region, sub)
		}
	} else {
		subs := s.internalIPv6SubnetsLocked(network, region)
		if len(subs) == 0 {
			return "", "", "", invalid("Invalid value for field 'resource.network': '%s'. The network has no subnetwork in region '%s' with an internal IPv6 range for an IPv6 endpoint.", network, region)
		}
		sub = subs[0]
	}
	so, ok := s.res[sub]
	if !ok {
		return "", "", "", notFound(sub)
	}
	if Rel(str(so, "network"), project) != network && str(so, "network") != network {
		return "", "", "", invalid("Invalid value for field 'resource.subnetwork': '%s'. The subnetwork is not in network '%s'.", sub, network)
	}
	if !subnetTakes(so, true) {
		return "", "", "", invalid("Invalid value for field 'resource.subnetwork': '%s'. An IPv6 endpoint takes a /96 of an IPv6-only or dual-stack subnetwork with an internal IPv6 address range.", sub)
	}
	_, base, perr := net.ParseCIDR(str(so, "ipv6CidrRange"))
	if perr != nil {
		return "", "", "", invalid("Invalid value for field 'resource.subnetwork': '%s'. The subnetwork has no IPv6 range.", sub)
	}
	addr, err := s.freeV6Locked(so, base, true)
	if err != nil {
		return "", "", "", err
	}
	return addr, "", sub, nil
}

// subnetTakes is whether a subnetwork gives an endpoint of the version
// (v6) its address (about-service-connection-policies: "IPv4-only
// subnets support IPv4 endpoints. Dual-stack subnets support both IPv4
// and IPv6 endpoints. IPv6-only subnets support IPv6 endpoints."): an
// IPv6 one a /96 of an internal IPv6 range.
func subnetTakes(sub obj, v6 bool) bool {
	st := str(sub, "stackType")
	if !v6 {
		return st != "IPV6_ONLY" && str(sub, "ipCidrRange") != ""
	}
	return (st == "IPV4_IPV6" || st == "IPV6_ONLY") && str(sub, "ipv6AccessType") == "INTERNAL"
}

// internalIPv6SubnetsLocked are network's regular subnetworks in region
// with an internal IPv6 range, by name.
func (s *Server) internalIPv6SubnetsLocked(network, region string) []string {
	p := strings.Split(network, "/")
	if len(p) != 5 {
		return nil
	}
	prefix := "projects/" + p[1] + "/regions/" + region + "/subnetworks/"
	var out []string
	for rel, o := range s.res {
		if !strings.HasPrefix(rel, prefix) || Rel(str(o, "network"), p[1]) != network {
			continue
		}
		if pu := str(o, "purpose"); pu != "" && pu != "PRIVATE" {
			continue
		}
		if subnetTakes(o, true) {
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out
}

// CompatibleSubnetworks are those of subs (a service connection policy's
// subnetworks, in project) in region that give an endpoint of ipVersion
// (IPV4 or IPV6) its address, in order (#2543).
func (s *Server) CompatibleSubnetworks(subs []string, project, region, ipVersion string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, sub := range subs {
		rel := Rel(sub, project)
		if p := strings.Split(rel, "/"); len(p) != 6 || p[3] != region {
			continue
		}
		if o, ok := s.res[rel]; ok && subnetTakes(o, ipVersion == "IPV6") {
			out = append(out, rel)
		}
	}
	return out
}
