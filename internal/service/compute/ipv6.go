package compute

import (
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"net"
	"net/http"
	"strings"
)

// IPv6 (#2140, https://docs.cloud.google.com/vpc/docs/subnets#ipv6-ranges,
// .../vpc/docs/create-modify-vpc-networks ("Enable ULA internal IPv6"),
// .../vpc/docs/create-modify-vpc-networks#create-dual-stack-subnet,
// .../compute/docs/ip-addresses/configure-ipv6-address and the networks,
// subnetworks and instances REST references, read 2026-11-22):
//
//   - a network's enableUlaInternalIpv6 gives it internalIpv6Range, a /48
//     of fd20::/20 (one given must be a /48 of it, free among networks);
//   - a dual-stack subnet (stackType IPV4_IPV6) has an ipv6AccessType:
//     INTERNAL takes a /64 of its network's ULA /48 (internalIpv6Prefix),
//     which needs enableUlaInternalIpv6; EXTERNAL a /64 of Google's
//     2600:1900::/28 (externalIpv6Prefix); ipv6CidrRange is the /64 either
//     way. An IPv4-only subnet is made dual-stack by patch. An IPv6-only
//     subnet (IPV6_ONLY) has the /64 and no IPv4 range, secondary range or
//     gateway; no stack type changes to or from IPV6_ONLY, and neither
//     kind of IPv6 subnet is allowed on an auto mode network;
//   - a VM's network interface of stackType IPV4_IPV6, on a dual-stack
//     subnet, gets a /96 of the subnet's /64: ipv6Address (and
//     internalIpv6PrefixLength 96) on an INTERNAL subnet, an
//     ipv6AccessConfigs entry (DIRECT_IPV6, externalIpv6, prefix length 96)
//     on an EXTERNAL one; an IPV6_ONLY interface, on an IPv6-only or a
//     dual-stack subnet, has the IPv6 address only (no networkIP, no IPv4
//     accessConfigs), and its guest's vpc0 holds no IPv4 address;
//   - firewall rules take IPv6 ranges, matched against IPv6 traffic only.
//
// The data plane (vpc.go) carries the VMs' IPv6 addresses on the same
// VXLAN segment as their IPv4 ones: each guest's vpc0 holds its address,
// an on-link route per dual-stack /64 of the network and a permanent IPv6
// neighbour entry per peer, so VMs reach each other over IPv6 on the
// network whatever the cluster's own pod network carries (kind's is IPv4
// only); nothing routes an IPv6 address off the network.

var (
	ulaPool      = mustCIDR("fd20::/20")
	externalPool = mustCIDR("2600:1900::/28")
	// globalV6Pool is where global external IPv6 addresses (global load
	// balancers') are taken from, a /64 each: a /32 of Google's
	// 2600:1900::/28 that no subnet's /64 is chosen from (subnetV6Locked
	// skips it).
	globalV6Pool = mustCIDR("2600:1901::/32")
)

func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

// v6Add is ip plus off<<shift.
func v6Add(ip net.IP, off uint64, shift uint) net.IP {
	v := new(big.Int).SetBytes(ip.To16())
	v.Add(v, new(big.Int).Lsh(new(big.Int).SetUint64(off), shift))
	b := v.Bytes()
	out := make(net.IP, 16)
	copy(out[16-len(b):], b)
	return out
}

// v6Block is the index-th block of prefix length bits inside pool.
func v6Block(pool *net.IPNet, index uint64, bits int) *net.IPNet {
	return &net.IPNet{IP: v6Add(pool.IP, index, uint(128-bits)), Mask: net.CIDRMask(bits, 128)}
}

// hashIndex is a stable starting index of size bits for seed.
func hashIndex(seed string, size uint) uint64 {
	h := sha256.Sum256([]byte(seed))
	return binary.BigEndian.Uint64(h[:8]) & (1<<size - 1)
}

// usedV6Locked is every IPv6 range or address in use, by its string.
func (s *Server) usedV6Locked() map[string]bool {
	used := map[string]bool{}
	for k, o := range s.res {
		switch {
		case strings.Contains(k, "/global/networks/"):
			used[str(o, "internalIpv6Range")] = true
		case strings.Contains(k, "/subnetworks/"):
			used[str(o, "ipv6CidrRange")] = true
		case strings.Contains(k, "/addresses/") && str(o, "ipVersion") == "IPV6":
			used[str(o, "address")] = true
		case strings.Contains(k, "/forwardingRules/") && str(o, "ipVersion") == "IPV6":
			used[strings.TrimSuffix(str(o, "IPAddress"), "/96")] = true
		case strings.Contains(k, "/instances/"):
			for _, e := range listOf(o["networkInterfaces"]) {
				nic, _ := e.(map[string]any)
				used[str(nic, "ipv6Address")] = true
				for _, a := range listOf(nic["ipv6AccessConfigs"]) {
					ac, _ := a.(map[string]any)
					used[str(ac, "externalIpv6")] = true
				}
			}
		}
	}
	// Kubernetes Engine's nodes and dual-stack clusters' pod ranges
	// (gkenodesipv6.go, #2483).
	s.gkeUsedV6Locked(used)
	delete(used, "")
	return used
}

// ulaRangeLocked is a network's internal IPv6 /48: want when given (a /48
// of fd20::/20), else a free one chosen from the network's ID.
func (s *Server) ulaRangeLocked(seed, want string) (string, error) {
	used := s.usedV6Locked()
	if want != "" {
		ip, n, err := net.ParseCIDR(want)
		ones, _ := n.Mask.Size()
		if err != nil || ip.To4() != nil || ones != 48 || !ulaPool.Contains(ip) || !ip.Equal(n.IP) {
			return "", invalid("Invalid value for field 'resource.internalIpv6Range': '%s'. Must be a /48 range of fd20::/20.", want)
		}
		if used[n.String()] {
			return "", invalid("Invalid value for field 'resource.internalIpv6Range': '%s'. The range is already in use by another network.", want)
		}
		return n.String(), nil
	}
	start := hashIndex(seed, 28)
	for i := uint64(0); i < 1<<28; i++ {
		n := v6Block(ulaPool, (start+i)&(1<<28-1), 48)
		if !used[n.String()] {
			return n.String(), nil
		}
	}
	return "", errf(http.StatusBadRequest, "ipSpaceExhausted", "No free /48 of fd20::/20.")
}

// subnetV6Locked is a free /64 for a subnet: of the network's ULA /48 for
// INTERNAL, of the external pool for EXTERNAL.
func (s *Server) subnetV6Locked(netObj obj, access, seed string) (string, error) {
	used := s.usedV6Locked()
	switch access {
	case "INTERNAL":
		_, base, err := net.ParseCIDR(str(netObj, "internalIpv6Range"))
		if err != nil {
			return "", invalid("Invalid value for field 'resource.ipv6AccessType': 'INTERNAL'. The network '%s' does not have ULA internal IPv6 enabled (enableUlaInternalIpv6).", str(netObj, "name"))
		}
		for i := uint64(0); i < 1<<16; i++ {
			if n := v6Block(base, i, 64); !used[n.String()] {
				return n.String(), nil
			}
		}
	case "EXTERNAL":
		// The search runs over the /64s of externalPool outside
		// globalV6Pool (its second /32), so a start that hashes into the
		// global pool no longer spends every probe there and fails a
		// subnet that has 15 free /32s to take from (#2140 flake,
		// Landing 168: 1 subnet in 16 was refused).
		const per32, n32 = uint64(1) << 32, uint64(15)
		start := hashIndex(seed, 36) % (n32 * per32)
		for i := uint64(0); i < 1<<20; i++ {
			idx := (start + i) % (n32 * per32)
			if idx >= per32 {
				idx += per32 // skip 2600:1901::/32, the global pool
			}
			if n := v6Block(externalPool, idx, 64); !used[n.String()] && !globalV6Pool.Contains(n.IP) {
				return n.String(), nil
			}
		}
	}
	return "", errf(http.StatusBadRequest, "ipSpaceExhausted", "No free IPv6 /64 for the subnetwork.")
}

// dualStackLocked fills o, a subnet of network netObj, from b's stackType
// and ipv6AccessType.
func (s *Server) dualStackLocked(netObj, b, o obj, field string) error {
	st := str(b, "stackType")
	switch st {
	case "", "IPV4_ONLY":
		if at := str(b, "ipv6AccessType"); at != "" {
			return invalid("Invalid value for field '%s.ipv6AccessType': '%s'. An IPv4-only subnetwork has no IPv6 access type.", field, at)
		}
		return nil
	case "IPV4_IPV6", "IPV6_ONLY":
	default:
		return invalid("Invalid value for field '%s.stackType': '%s'. Must be one of [IPV4_ONLY, IPV4_IPV6, IPV6_ONLY].", field, st)
	}
	if auto, _ := netObj["autoCreateSubnetworks"].(bool); auto {
		// "Subnets with IPv6 address ranges aren't supported on auto mode
		// VPC networks or legacy networks" (vpc/docs/subnets).
		return invalid("Invalid value for field '%s.stackType': '%s'. Subnetworks with IPv6 address ranges aren't supported on auto mode VPC networks; convert the network '%s' to custom mode first.", field, st, str(netObj, "name"))
	}
	at := str(b, "ipv6AccessType")
	if at != "INTERNAL" && at != "EXTERNAL" {
		if at == "" {
			return required(field + ".ipv6AccessType")
		}
		return invalid("Invalid value for field '%s.ipv6AccessType': '%s'. Must be INTERNAL or EXTERNAL.", field, at)
	}
	r, err := s.subnetV6Locked(netObj, at, str(o, "selfLink"))
	if err != nil {
		return err
	}
	o["stackType"], o["ipv6AccessType"], o["ipv6CidrRange"] = st, at, r
	if at == "INTERNAL" {
		o["internalIpv6Prefix"] = r
	} else {
		o["externalIpv6Prefix"] = r
	}
	return nil
}

// nicV6Locked gives nic, on subnet sub, its IPv6 address when the
// interface asks for IPV4_IPV6.
func (s *Server) nicV6Locked(e map[string]any, nic obj, sub obj, field string) error {
	st := str(e, "stackType")
	switch st {
	case "", "IPV4_ONLY":
		return nil
	case "IPV4_IPV6", "IPV6_ONLY":
	default:
		return invalid("Invalid value for field '%s.stackType': '%s'.", field, st)
	}
	switch sst := str(sub, "stackType"); {
	case sst == "IPV6_ONLY" && st == "IPV4_IPV6":
		return invalid("Invalid value for field '%s.stackType': 'IPV4_IPV6'. The subnetwork '%s' is IPv6-only: it takes IPv6-only interfaces.", field, str(sub, "name"))
	case sst != "IPV4_IPV6" && sst != "IPV6_ONLY":
		return invalid("Invalid value for field '%s.stackType': '%s'. The subnetwork '%s' does not have IPv6 enabled: its stack type is IPV4_ONLY.", field, st, str(sub, "name"))
	}
	_, base, err := net.ParseCIDR(str(sub, "ipv6CidrRange"))
	if err != nil {
		return invalid("Invalid value for field '%s.subnetwork': the subnetwork has no IPv6 range.", field)
	}
	// An address asked for: a reserved static IPv6 address of the subnet
	// (taken), or a free /96 of its range (ephemeral).
	want, wantField := str(e, "ipv6Address"), field+".ipv6Address"
	if acs := listOf(e["ipv6AccessConfigs"]); str(sub, "ipv6AccessType") == "EXTERNAL" && len(acs) > 0 {
		ac, _ := acs[0].(map[string]any)
		want, wantField = str(ac, "externalIpv6"), field+".ipv6AccessConfigs[0].externalIpv6"
	} else if str(sub, "ipv6AccessType") == "EXTERNAL" {
		want = ""
	}
	addr, static, err := s.wantV6Locked(sub, base, want, wantField, false)
	if err != nil {
		return err
	}
	if static != "" {
		if a := s.res[static]; str(a, "addressType") == "EXTERNAL" && str(a, "ipv6EndpointType") == "NETLB" {
			return endpointTypeError(wantField, addr, "NETLB", "VM", "an instance's interface")
		}
		nic["_staticV6"] = static
	}
	nic["stackType"], nic["ipv6AccessType"] = st, str(sub, "ipv6AccessType")
	if str(sub, "ipv6AccessType") == "INTERNAL" {
		nic["ipv6Address"], nic["internalIpv6PrefixLength"] = addr, 96.0
		return nil
	}
	name := "external-ipv6"
	tier := "PREMIUM"
	if acs := listOf(e["ipv6AccessConfigs"]); len(acs) > 0 {
		ac, _ := acs[0].(map[string]any)
		name = vpcOrStr(str(ac, "name"), name)
		if t := str(ac, "networkTier"); t != "" && t != "PREMIUM" {
			return invalid("Invalid value for field '%s.ipv6AccessConfigs[0].networkTier': '%s'. External IPv6 addresses are in the Premium tier.", field, t)
		}
	}
	nic["ipv6AccessConfigs"] = []any{obj{"kind": "compute#accessConfig", "type": "DIRECT_IPV6", "name": name,
		"externalIpv6": addr, "externalIpv6PrefixLength": 96.0, "networkTier": tier}}
	return nil
}

// isV6 is whether a firewall range or address is IPv6.
func isV6(r string) bool { return strings.Contains(r, ":") }

// byFamily keeps the IPv4 (v6 false) or IPv6 entries of l.
func byFamily(l []string, v6 bool) []string {
	var out []string
	for _, r := range l {
		if isV6(r) == v6 {
			out = append(out, r)
		}
	}
	return out
}

// patchUlaLocked turns a network's ULA internal IPv6 on (a /48 given or
// chosen) or off (refused while a subnet takes an internal IPv6 range).
func (s *Server) patchUlaLocked(rel string, cur, next obj, on bool, want string) error {
	if was, _ := cur["enableUlaInternalIpv6"].(bool); was == on {
		return nil
	}
	if !on {
		for k, o := range s.res {
			if strings.Contains(k, "/subnetworks/") && str(o, "network") == rel && str(o, "ipv6AccessType") == "INTERNAL" {
				return errf(http.StatusBadRequest, "resourceInUseByAnotherResource",
					"The network's internal IPv6 range is in use by subnetwork '%s': make it IPv4 only first.", k)
			}
		}
		delete(next, "enableUlaInternalIpv6")
		delete(next, "internalIpv6Range")
		return nil
	}
	r, err := s.ulaRangeLocked(rel, want)
	if err != nil {
		return err
	}
	next["enableUlaInternalIpv6"], next["internalIpv6Range"] = true, r
	return nil
}

// patchStackLocked changes a subnet's stack type (vpc/docs/create-modify-vpc-networks,
// "Change a subnet's stack type"): IPV4_ONLY to IPV4_IPV6 with an
// ipv6AccessType, or back to IPV4_ONLY while no VM holds one of its IPv6
// addresses; a dual-stack subnet's access type is fixed.
func (s *Server) patchStackLocked(rel string, cur, next, b obj) error {
	want := vpcOrStr(str(b, "stackType"), str(cur, "stackType"))
	if want == str(cur, "stackType") {
		if at := str(b, "ipv6AccessType"); at != "" && at != str(cur, "ipv6AccessType") {
			return invalid("Invalid value for field 'resource.ipv6AccessType': '%s'. A subnetwork's IPv6 access type cannot be changed.", at)
		}
		return nil
	}
	if want == "IPV6_ONLY" || str(cur, "stackType") == "IPV6_ONLY" {
		// "You can't change a dual-stack or IPv4-only subnet to IPv6-only.
		// Conversely, you can't change an IPv6-only subnet to IPv4-only or
		// dual-stack" (vpc/docs/subnets, read 2026-11-22).
		return invalid("Invalid value for field 'resource.stackType': '%s'. The stack type of subnetwork '%s' (%s) cannot be changed to or from IPV6_ONLY.", want, str(cur, "name"), str(cur, "stackType"))
	}
	if want == "IPV4_ONLY" {
		for k, o := range s.res {
			if !strings.Contains(k, "/instances/") {
				continue
			}
			for _, e := range listOf(o["networkInterfaces"]) {
				nic, _ := e.(map[string]any)
				if str(nic, "subnetwork") == rel && (str(nic, "stackType") == "IPV4_IPV6" || str(nic, "stackType") == "IPV6_ONLY") {
					return errf(http.StatusBadRequest, "resourceInUseByAnotherResource",
						"The subnetwork's IPv6 range is in use by instance '%s'.", k)
				}
			}
		}
		for _, k := range []string{"ipv6AccessType", "ipv6CidrRange", "internalIpv6Prefix", "externalIpv6Prefix"} {
			delete(next, k)
		}
		next["stackType"] = "IPV4_ONLY"
		return nil
	}
	return s.dualStackLocked(s.res[str(cur, "network")], b, next, "resource")
}

// dualStackPeeringLocked is whether network's peering with peer exchanges
// IPv6 routes (stackType IPV4_IPV6).
func (s *Server) dualStackPeeringLocked(network, peer string) bool {
	o, ok := s.res[network]
	if !ok {
		return false
	}
	for _, e := range s.peeringsLocked(o) {
		if m, _ := e.(map[string]any); Rel(str(m, "network"), "") == peer && str(m, "stackType") == "IPV4_IPV6" {
			return true
		}
	}
	return false
}

// A subnet's /64 is split by purpose (#2557). On an EXTERNAL
// (Google-provided) range, vpc/docs/subnets (re-read 2026-12-05):
// "External /96 IPv6 address ranges of VM network interfaces can use the
// first half (/65) of the subnet's /64 range", "External /96 IPv6 address
// ranges of forwarding rules for external protocol forwarding or backend
// service-based regional external passthrough Network Load Balancers can
// use the second half (/65)", and "You must create the preceding resources
// using IP addresses from the corresponding /65 range allocated for the
// resource; otherwise, Google Cloud returns an error" (its example: VMs
// 2001:db8:981:4::/65, Cloud Load Balancing 2001:db8:981:4:8000::/65);
// vpc/docs/reserve-static-external-ip-address (re-read 2026-12-05): "For
// Google-provided external IPv6 subnet ranges, IP addresses for VMs must
// be from the first half (/65) of the subnet's /64 external IPv6 address
// range and IP addresses for load balancing must be from the second half
// (/65)". So a VM's interface (a GKE node's too), a VM-type address and
// the /96s of a GKE node's pods take the first half; a NETLB-type address
// and an external IPv6 forwarding rule's /96 the second.
//
// An INTERNAL (ULA) range has no halves: "Internal subnet /64 IPv6 ranges
// can be used by the following, regardless of the type of addresses:"
// VMs' interfaces and internal forwarding rules (vpc/docs/subnets, re-read
// 2026-12-05). Its first and last /96 are not given: "The first and last
// /96 range of a subnet's internal /64 range cannot be specified manually
// because Google Cloud reserves the first and last /96 range of a subnet's
// internal /64 range for system use" (same page).
//
// What already holds a /96 (an address reserved, a VM made or a rule made
// before #2557, in either half) keeps it: only new choices follow the
// halves. UNVERIFIED 2026-12-05: Google's error text for a /96 given in the
// wrong half, and whether an external range's first /96 is handed out
// (never chosen here, as before #2557; a given one is taken).

// v6Index is ip's /96 index within its /64 (bits 32 to 63).
func v6Index(ip net.IP) uint64 {
	return uint64(binary.BigEndian.Uint32(ip.To16()[8:12]))
}

// v6Span is the /96 indexes [lo, hi) of sub's /64 that a new /96 of the
// purpose (lb: load balancing, else a VM) is chosen from.
func v6Span(sub obj, lb bool) (lo, hi uint64) {
	if str(sub, "ipv6AccessType") != "EXTERNAL" {
		return 1, 1<<32 - 1 // the first and last /96 reserved
	}
	if lb {
		return 1 << 31, 1 << 32
	}
	return 1, 1 << 31
}

// v6HalfError refuses want, a /96 of sub's range base given for the
// purpose lb, outside the purpose's part of the range; nil when it is in
// it.
func v6HalfError(sub obj, base *net.IPNet, ip net.IP, lb bool, field, want string) error {
	i := v6Index(ip)
	if str(sub, "ipv6AccessType") != "EXTERNAL" {
		if i == 0 || i == 1<<32-1 {
			return invalid("Invalid value for field '%s': '%s'. The first and last /96 ranges of subnetwork '%s''s internal IPv6 range (%s) are reserved for system use.", field, want, str(sub, "name"), base)
		}
		return nil
	}
	half := v6Block(base, 0, 65)
	if lb {
		half = v6Block(base, 1, 65)
	}
	if half.Contains(ip) {
		return nil
	}
	if lb {
		return invalid("Invalid value for field '%s': '%s'. A load balancer's external IPv6 address must be from the second half (%s) of subnetwork '%s''s external IPv6 range (%s).", field, want, half, str(sub, "name"), base)
	}
	return invalid("Invalid value for field '%s': '%s'. A VM's external IPv6 address must be from the first half (%s) of subnetwork '%s''s external IPv6 range (%s).", field, want, half, str(sub, "name"), base)
}

// freeV6Locked is the first free /96 of a subnet's /64 for the purpose
// (lb: load balancing, else a VM): of its half on an external range.
func (s *Server) freeV6Locked(sub obj, base *net.IPNet, lb bool) (string, error) {
	used := s.usedV6Locked()
	lo, hi := v6Span(sub, lb)
	for i := lo; i < hi; i++ {
		if a := v6Add(base.IP, i, 32).String(); !used[a] {
			return a, nil
		}
	}
	return "", errf(http.StatusBadRequest, "ipSpaceExhausted", "IPv6 space of '%s' is exhausted.", str(sub, "name"))
}

// wantV6Locked is the IPv6 address a resource of the purpose (lb: load
// balancing, else a VM) gets on sub: want when given (a RESERVED static
// address of the subnet, whose name it returns, or a free /96 of the
// purpose's part of its range), else the first free /96 of that part.
func (s *Server) wantV6Locked(sub obj, base *net.IPNet, want, field string, lb bool) (string, string, error) {
	if want == "" {
		a, err := s.freeV6Locked(sub, base, lb)
		return a, "", err
	}
	ip := net.ParseIP(want)
	if ip == nil || ip.To4() != nil {
		return "", "", invalid("Invalid value for field '%s': '%s'. Must be a valid IPv6 address.", field, want)
	}
	want = ip.String()
	for k, a := range s.res {
		if !strings.Contains(k, "/addresses/") || str(a, "ipVersion") != "IPV6" || str(a, "address") != want {
			continue
		}
		if str(a, "subnetwork") != str(sub, "selfLink") {
			return "", "", invalid("Invalid value for field '%s': '%s'. The address '%s' is not of subnetwork '%s'.", field, want, str(a, "name"), str(sub, "name"))
		}
		if str(a, "status") != "RESERVED" {
			return "", "", invalid("Invalid value for field '%s': '%s'. The IP address '%s' is already being used by another resource.", field, want, want)
		}
		return want, k, nil
	}
	if !base.Contains(ip) {
		return "", "", invalid("Invalid value for field '%s': '%s'. The address is not within the IPv6 range of subnetwork '%s' (%s).", field, want, str(sub, "name"), base)
	}
	if err := v6HalfError(sub, base, ip, lb, field, want); err != nil {
		return "", "", err
	}
	if s.usedV6Locked()[want] {
		return "", "", invalid("Invalid value for field '%s': '%s'. The IP address '%s' is already being used by another resource.", field, want, want)
	}
	return want, "", nil
}

// regionalIPv6Locked fills o, a new static regional IPv6 address
// (vpc/docs/reserve-static-internal-ip-address#reserve_a_static_internal_ipv6_address,
// compute/docs/ip-addresses/configure-ipv6-address, read 2026-11-22): of a
// dual-stack subnet whose IPv6 access type is the address type's
// (INTERNAL, or EXTERNAL in the Premium tier), a /96 of its range, given
// or chosen.
func (s *Server) regionalIPv6Locked(project, region, typ string, b, o obj) error {
	sub := Rel(str(b, "subnetwork"), project)
	if sub == "" && typ == "EXTERNAL" && str(b, "address") != "" {
		// A given external /96 names its subnetwork (#2516: ingress-gce
		// leaves the subnetwork out of an external IPv6 address it
		// reserves by its address, pkg/l4/address/manager.go).
		sub = s.subnetOfV6Locked(project, region, str(b, "address"))
	}
	if sub == "" {
		return required("resource.subnetwork")
	}
	if !strings.Contains(sub, "/") {
		sub = subnetRel(project, region, sub)
	}
	so, ok := s.res[sub]
	if !ok {
		return notFound(sub)
	}
	if lastSeg(str(so, "region")) != region {
		return invalid("Invalid value for field 'resource.subnetwork': '%s'. The subnetwork must be in region '%s'.", sub, region)
	}
	if (str(so, "stackType") != "IPV4_IPV6" && str(so, "stackType") != "IPV6_ONLY") || str(so, "ipv6AccessType") != typ {
		return invalid("Invalid value for field 'resource.subnetwork': '%s'. An %s IPv6 address needs a dual-stack subnetwork whose IPv6 access type is %s.", sub, typ, typ)
	}
	if v, ok := b["prefixLength"].(float64); ok && v != 0 && v != 96 {
		return invalid("Invalid value for field 'resource.prefixLength': '%v'. An IPv6 address of a VM is a /96.", v)
	}
	if p := str(b, "purpose"); p != "" && p != "GCE_ENDPOINT" {
		return unimplemented("purpose %s for an IPv6 address", p)
	}
	if t := str(b, "networkTier"); typ == "EXTERNAL" && t != "" && t != "PREMIUM" {
		return invalid("Invalid value for field 'resource.networkTier': '%s'. External IPv6 addresses are in the Premium tier.", t)
	}
	// ipv6EndpointType (compute/docs/reference/rest/v1/addresses, re-read
	// 2026-12-05: "The endpoint type of this address, which should be VM
	// or NETLB. This is used for deciding which type of endpoint this
	// address can be used after the external IPv6 address reservation"),
	// VM when unset (#2518). It is an external address's alone
	// (vpc/docs/reserve-static-external-ip-address, re-read 2026-12-05:
	// "for regional external IPv6 addresses, specify the endpoint type,
	// either VM or NETLB"; vpc/docs/reserve-static-internal-ip-address
	// names none), so an internal address records none (#2542).
	et := str(b, "ipv6EndpointType")
	switch et {
	case "":
		et = "VM"
	case "VM", "NETLB":
	default:
		return invalid("Invalid value for field 'resource.ipv6EndpointType': '%s'. Must be one of [NETLB, VM]", et)
	}
	_, base, err := net.ParseCIDR(str(so, "ipv6CidrRange"))
	if err != nil {
		return invalid("Invalid value for field 'resource.subnetwork': the subnetwork has no IPv6 range.")
	}
	if str(b, "address") != "" {
		// Promoting a forwarding rule's ephemeral /96, as ingress-gce's
		// address.Manager does on each sync of a load balancer's IPv6
		// rule ("promoting an existing load balancer IPv6 address to
		// static", pkg/l4/address/manager.go, master 3b16d969d): an
		// external rule's since #2518, an internal one's since #2542
		// (vpc/docs/reserve-static-internal-ip-address, re-read
		// 2026-12-05, promotes an ephemeral internal IPv6 address with
		// prefixLength 96). The address is IN_USE by the rule; an
		// external one is a NETLB address. UNVERIFIED (re-read 2026-12-05
		// compute/docs/reference/rest/v1/addresses): the promoted
		// external address's ipv6EndpointType, which no page states.
		if ip := net.ParseIP(str(b, "address")); ip != nil {
			if fr := s.ephemeralV6RuleLocked(project, region, ip.String()+"/96", typ == "INTERNAL"); fr != "" {
				if typ == "INTERNAL" && str(s.res[fr], "subnetwork") != sub {
					return invalid("Invalid value for field 'resource.subnetwork': '%s'. The address '%s' is of subnetwork '%s'.", sub, ip, lastSeg(str(s.res[fr], "subnetwork")))
				}
				if typ == "EXTERNAL" && et != "NETLB" && str(b, "ipv6EndpointType") != "" {
					return endpointTypeError("resource.ipv6EndpointType", et, et, "NETLB", "the address is forwarding rule '"+lastSeg(fr)+"''s")
				}
				o["address"], o["ipVersion"], o["prefixLength"] = ip.String(), "IPV6", 96.0
				o["subnetwork"], o["_network"] = sub, str(so, "network")
				if typ == "INTERNAL" {
					o["purpose"] = "GCE_ENDPOINT"
				} else {
					o["ipv6EndpointType"], o["networkTier"] = "NETLB", "PREMIUM"
				}
				o["status"], o["users"], o["_promote"] = "IN_USE", []any{fr}, fr
				return nil
			}
		}
	}
	addr, static, err := s.wantV6Locked(so, base, str(b, "address"), "resource.address", typ == "EXTERNAL" && et == "NETLB")
	if err != nil {
		return err
	}
	if static != "" {
		return invalid("Invalid value for field 'resource.address': '%s'. The IP address is already reserved.", addr)
	}
	o["address"], o["ipVersion"], o["prefixLength"] = addr, "IPV6", 96.0
	o["subnetwork"], o["_network"] = sub, str(so, "network") // addressNetwork
	if typ == "INTERNAL" {
		o["purpose"] = "GCE_ENDPOINT"
	} else {
		o["networkTier"], o["ipv6EndpointType"] = "PREMIUM", et
	}
	return nil
}

// ephemeralV6RuleLocked is the region's IPv6 forwarding rule, internal
// or external, whose ephemeral (unreserved) address is cidr (address/96),
// "" for none.
func (s *Server) ephemeralV6RuleLocked(project, region, cidr string, internal bool) string {
	prefix := "projects/" + project + "/regions/" + region + "/forwardingRules/"
	for k, fr := range s.res {
		if strings.HasPrefix(k, prefix) && str(fr, "ipVersion") == "IPV6" && str(fr, "_address") == "" &&
			str(fr, "IPAddress") == cidr && strings.HasPrefix(str(fr, "loadBalancingScheme"), "INTERNAL") == internal {
			return k
		}
	}
	return ""
}

// endpointTypeError refuses an external IPv6 address of endpoint type
// has where want is needed (#2542): a NETLB address on a VM's interface,
// or a VM address on a forwarding rule. The reference says only that the
// type decides "which type of endpoint this address can be used"
// (compute/docs/reference/rest/v1/addresses), and
// vpc/docs/reserve-static-external-ip-address and
// kubernetes-engine/docs/concepts/service-load-balancer-parameters
// (re-read 2026-12-05) reserve a load balancer's address with
// --endpoint-type=NETLB. UNVERIFIED 2026-12-05: Compute Engine's text,
// without a captured response.
func endpointTypeError(field, value, has, want, why string) error {
	return invalid("Invalid value for field '%s': '%s'. The external IPv6 address's endpoint type is %s; %s, which needs endpoint type %s.", field, value, has, why, want)
}

// globalIPv6Locked fills o, a new global external IPv6 address
// (vpc/docs/reserve-static-external-ip-address, read 2026-11-22: "--global
// --ip-version=IPV6", a /64 of Google's pool, for global load balancers
// only): a free /64 of globalV6Pool, its first address the address. No
// address can be given and it is in the Premium tier; there are no global
// internal IPv6 addresses.
func (s *Server) globalIPv6Locked(typ string, b, o obj) error {
	if typ != "EXTERNAL" {
		return invalid("Invalid value for field 'resource.addressType': '%s'. A global IPv6 address is external.", typ)
	}
	if a := str(b, "address"); a != "" {
		return invalid("Invalid value for field 'resource.address': '%s'. A global IPv6 address is chosen from Google's pool and cannot be given.", a)
	}
	if t := str(b, "networkTier"); t != "" && t != "PREMIUM" {
		return invalid("Invalid value for field 'resource.networkTier': '%s'. A global address must be in the Premium network tier.", t)
	}
	if p := str(b, "purpose"); p != "" {
		return invalid("Invalid value for field 'resource.purpose': '%s'. Purpose is set only for internal addresses.", p)
	}
	a, err := s.freeGlobalV6Locked(str(o, "selfLink"))
	if err != nil {
		return err
	}
	o["address"], o["ipVersion"], o["networkTier"] = a, "IPV6", "PREMIUM"
	return nil
}

// freeGlobalV6Locked is the first address of a free /64 of globalV6Pool,
// starting at seed's hash.
func (s *Server) freeGlobalV6Locked(seed string) (string, error) {
	used := s.usedV6Locked()
	for k, o := range s.res {
		if strings.Contains(k, "/forwardingRules/") && str(o, "ipVersion") == "IPV6" {
			used[str(o, "IPAddress")] = true
		}
	}
	start := hashIndex(seed, 32)
	for i := uint64(0); i < 1<<20; i++ {
		if n := v6Block(globalV6Pool, (start+i)&(1<<32-1), 64); !used[n.IP.String()] {
			return n.IP.String(), nil
		}
	}
	return "", errf(http.StatusBadRequest, "ipSpaceExhausted", "No free global IPv6 address.")
}

// subnetOfV6Locked is the region's dual-stack subnetwork whose external
// IPv6 range holds addr, "" when none does.
func (s *Server) subnetOfV6Locked(project, region, addr string) string {
	ip := net.ParseIP(addr)
	if ip == nil {
		return ""
	}
	prefix := "projects/" + project + "/regions/" + region + "/subnetworks/"
	for k, so := range s.res {
		if !strings.HasPrefix(k, prefix) || str(so, "ipv6AccessType") != "EXTERNAL" {
			continue
		}
		if _, n, err := net.ParseCIDR(str(so, "ipv6CidrRange")); err == nil && n.Contains(ip) {
			return k
		}
	}
	return ""
}
