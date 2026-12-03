package compute

import (
	"fmt"
	"sort"
	"strings"
)

// Service Networking's private connection (#2466): what
// servicenetworking.services.connections.create (gcloud services
// vpc-peerings connect, or the console's Create connection) leaves on the
// consumer's network, as Google describes it
// (https://docs.cloud.google.com/vpc/docs/configure-private-services-access,
// read 2026-12-03): a VPC Network Peering named
// servicenetworking-googleapis-com to the service producer's network,
// carrying the allocated ranges the connection reserves for the producer.
// Service Networking's own API is not served (internal/unserved); the
// connection is this peering and its reserved ranges, which the console's
// Set up connection makes. The producer network's project is Google's and
// its form is UNVERIFIED (re-read 2026-12-03: Google documents none).

// ServiceNetworkingPeering is the connection's peering name.
const ServiceNetworkingPeering = "servicenetworking-googleapis-com"

// serviceNetworkingMark marks the peering ConnectServiceNetworking makes,
// holding its reserved ranges (never returned: render drops "_" fields).
const serviceNetworkingMark = "_serviceNetworkingRanges"

// isServiceNetworkingPeering is whether a peering is the Service Networking
// connection's, whose peer network is Google's.
func isServiceNetworkingPeering(p map[string]any) bool {
	_, ok := p[serviceNetworkingMark]
	return ok
}

// isGooglePeering is whether a peering's peer network is Google's (GKE's
// control planes, Service Networking's producers), not one of this
// instance's.
func isGooglePeering(p map[string]any) bool {
	return isGKEPeering(p) || isServiceNetworkingPeering(p)
}

// ConnectServiceNetworking creates or updates network's Service Networking
// connection (projects/P/global/networks/N) with the named allocated
// ranges, each a VPC_PEERING global address on network, as
// services.connections.create and patch do: the peering is made the first
// time, and its reserved ranges replaced after.
func (s *Server) ConnectServiceNetworking(network string, ranges []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[network]
	if !ok {
		return notFound(network)
	}
	if len(ranges) == 0 {
		return invalid("Service Networking connection on %s: at least one allocated IP range is required.", network)
	}
	p := strings.Split(network, "/")
	if len(p) < 5 {
		return fmt.Errorf("%q is not a network", network)
	}
	var reserved []any
	sorted := append([]string(nil), ranges...)
	sort.Strings(sorted)
	for _, r := range sorted {
		a, ok := s.res["projects/"+p[1]+"/global/addresses/"+r]
		if !ok || str(a, "purpose") != "VPC_PEERING" || str(a, "network") != network {
			return invalid("Allocated IP range '%s' is not a VPC_PEERING range of network %s.", r, network)
		}
		reserved = append(reserved, r)
	}
	for _, e := range s.peeringsLocked(o) {
		if m, _ := e.(map[string]any); str(m, "name") == ServiceNetworkingPeering {
			m[serviceNetworkingMark] = reserved
			return s.saveLocked()
		}
	}
	peer := "https://www.googleapis.com/compute/v1/projects/" + shortID(network) + "-tp/global/networks/servicenetworking"
	o["peerings"] = append(s.peeringsLocked(o), obj{"name": ServiceNetworkingPeering, "network": peer, "state": "ACTIVE",
		"stateDetails": s.peeringStamp() + ": Connected.", "autoCreateRoutes": true, "exchangeSubnetRoutes": true,
		"exportCustomRoutes": false, "importCustomRoutes": false, "exportSubnetRoutesWithPublicIp": false,
		"importSubnetRoutesWithPublicIp": false, "stackType": "IPV4_ONLY", serviceNetworkingMark: reserved})
	return s.saveLocked()
}

// ServiceNetworkingRanges are the reserved ranges of network's Service
// Networking connection, sorted, and whether it has one.
func (s *Server) ServiceNetworkingRanges(network string) ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.res[network]
	if !ok {
		return nil, false
	}
	for _, e := range s.peeringsLocked(o) {
		m, _ := e.(map[string]any)
		if str(m, "name") != ServiceNetworkingPeering || !isServiceNetworkingPeering(m) {
			continue
		}
		// A reserved range whose address was deleted since is no longer
		// one (#2476).
		var out []string
		l, _ := m[serviceNetworkingMark].([]any)
		for _, r := range l {
			if v, ok := r.(string); ok {
				if a, ok := s.res["projects/"+strings.Split(network, "/")[1]+"/global/addresses/"+v]; ok && str(a, "purpose") == "VPC_PEERING" {
					out = append(out, v)
				}
			}
		}
		return out, true
	}
	return nil, false
}
