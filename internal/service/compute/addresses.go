package compute

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
)

// Addresses (https://docs.cloud.google.com/compute/docs/reference/rest/v1/addresses,
// .../globalAddresses and https://docs.cloud.google.com/vpc/docs/ip-addresses,
// re-read 2026-11-19), reserved as Google reserves them:
//
//   - a regional INTERNAL address is in its subnetwork's primary range,
//     never one of the four addresses Google keeps there nor an address
//     already reserved; unset, the first free one is chosen;
//   - a global INTERNAL address of purpose VPC_PEERING is an allocated
//     range (address/prefixLength) for private services access, which no
//     subnet range of its network may overlap; of purpose
//     PRIVATE_SERVICE_CONNECT, one address in its network;
//   - an EXTERNAL address is chosen from documentation ranges
//     (203.0.113.0/24 regional, 198.51.100.0/24 global), since no address
//     here is reachable from the internet; a given external address is a
//     VM's or a forwarding rule's ephemeral one promoted (natip.go), any
//     other is not the project's: no project here has a bring your own
//     IP prefix (#2518).

var (
	regionalPool = cidrs("203.0.113.0/24")[0]
	globalPool   = cidrs("198.51.100.0/24")[0]
)

func (s *Server) insertAddress(project, region string, b obj) (obj, error) {
	name := str(b, "name")
	if err := checkName("resource.name", name); err != nil {
		return nil, err
	}
	scope := "global"
	if region != "" {
		scope = "regions/" + region
	}
	rel := "projects/" + project + "/" + scope + "/addresses/" + name
	if _, ok := s.res[rel]; ok {
		return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' already exists", rel)
	}
	typ := str(b, "addressType")
	switch typ {
	case "":
		typ = "EXTERNAL"
	case "EXTERNAL", "INTERNAL":
	default:
		return nil, invalid("Invalid value for field 'resource.addressType': '%s'. Must be one of [EXTERNAL, INTERNAL]", typ)
	}
	v6 := false
	switch v := str(b, "ipVersion"); v {
	case "":
		// A given IPv6 address is an IPv6 address's (#2516: ingress-gce's
		// address.Manager reserves a load balancer's /96 by its address
		// and prefixLength 96 alone, pkg/l4/address/manager.go).
		v6 = region != "" && strings.Contains(str(b, "address"), ":")
	case "IPV4":
	case "IPV6":
		v6 = true
	default:
		return nil, invalid("Invalid value for field 'resource.ipVersion': '%s'. Must be one of [IPV4, IPV6]", v)
	}
	tier := str(b, "networkTier")
	o := obj{"kind": "compute#address", "name": name, "selfLink": rel, "addressType": typ, "status": "RESERVED"}
	if d := str(b, "description"); d != "" {
		o["description"] = d
	}
	if region != "" {
		o["region"] = "projects/" + project + "/regions/" + region
	} else if !v6 {
		o["ipVersion"] = "IPV4"
	}
	if l, ok := b["labels"].(map[string]any); ok && len(l) > 0 {
		o["labels"] = l
	}
	o["labelFingerprint"] = labelFingerprint(o["labels"])
	purpose := str(b, "purpose")
	addr := str(b, "address")
	if v6 && region == "" {
		if err := s.globalIPv6Locked(typ, b, o); err != nil {
			return nil, err
		}
		typ = "IPV6"
	} else if v6 {
		if err := s.regionalIPv6Locked(project, region, typ, b, o); err != nil {
			return nil, err
		}
		typ = "IPV6" // filled: neither IPv4 case below applies
	}
	switch typ {
	case "EXTERNAL":
		switch tier {
		case "":
			tier = "PREMIUM"
		case "PREMIUM":
		case "STANDARD":
			if region == "" {
				return nil, invalid("Invalid value for field 'resource.networkTier': 'STANDARD'. A global address must be in the Premium network tier.")
			}
		default:
			return nil, invalid("Invalid value for field 'resource.networkTier': '%s'.", tier)
		}
		o["networkTier"] = tier
		if purpose != "" {
			return nil, invalid("Invalid value for field 'resource.purpose': '%s'. Purpose is set only for internal addresses.", purpose)
		}
		if addr != "" {
			// An address already reserved is the 400 address.Manager
			// takes for "reserved by an external address"
			// (kubernetes/ingress-gce pkg/l4/address/manager.go
			// ensureAddressReservation, read 2026-12-03; #2510). UNVERIFIED
			// (re-read 2026-12-03,
			// https://docs.cloud.google.com/vpc/docs/reserve-static-external-ip-address):
			// the text, without a captured response.
			if other := s.addressOfIPLocked(project, scope, addr); other != "" {
				return nil, invalid("Invalid value for field 'resource.address': '%s'. Specified IP address is already reserved by address '%s'.", addr, other)
			}
			// Promoting a regional forwarding rule's ephemeral external
			// address (#2510), as vpc/docs/reserve-static-external-ip-address
			// "Promote an ephemeral external IP address" does for a
			// forwarding rule's.
			if region != "" {
				if fr := s.ephemeralRuleOfIPLocked(project, region, addr, false); fr != "" {
					at := vpcOrStr(str(s.res[fr], "networkTier"), "PREMIUM")
					if str(b, "networkTier") != "" && str(b, "networkTier") != at {
						return nil, tierMismatch(at)
					}
					o["address"], o["networkTier"], o["status"], o["users"], o["_promote"] = addr, at, "IN_USE", []any{fr}, fr
					break
				}
			}
			// Promoting an instance's ephemeral external address (natip.go).
			ok, err := s.promoteExternalLocked(project, region, addr, str(b, "networkTier"), o)
			if err != nil {
				return nil, err
			}
			if !ok {
				// No resource of the project holds it, as when a
				// forwarding rule that had it ephemerally is gone
				// (ingress-gce's network tier change, #2518): the text
				// is ingress-gce's InsertAddressNotAllocatedToProjectErrorHook
				// (kubernetes/ingress-gce master 3b16d969d,
				// pkg/test/gcehooks.go). UNVERIFIED (re-read 2026-12-05,
				// vpc/docs/reserve-static-external-ip-address: "You can't
				// include a specific IP address during the reservation
				// process unless you Bring your own IP addresses"): the
				// answer, without a captured response.
				return nil, invalid("Specified IP address is not allocated to the project or does not belong to the specified scope.")
			}
			break
		}
		pool := regionalPool
		if region == "" {
			pool = globalPool
		}
		ip, err := s.freeExternalLocked(pool)
		if err != nil {
			return nil, err
		}
		o["address"] = ip
	case "INTERNAL":
		var err error
		if region != "" {
			err = s.regionalInternal(project, region, b, o, purpose, addr)
		} else {
			err = s.globalInternal(project, b, o, purpose, addr)
		}
		if err != nil {
			return nil, err
		}
	}
	promote := str(o, "_promote")
	delete(o, "_promote")
	o["id"], o["creationTimestamp"] = newID(), s.stamp()
	s.res[rel] = norm(o)
	if fr, ok := s.res[promote]; ok {
		// The promoted rule holds its address now (#2510).
		fr["_address"] = rel
	}
	return s.done(project, scope, "insert", rel, s.res[rel]["id"])
}

// tierMismatch is Compute Engine's answer to promoting an ephemeral
// external address, of tier at, to a static address of the other tier:
// the text ingress-gce's address manager matches
// (l4utils.IsNetworkTierMismatchGCEError, pkg/l4/utils/errors.go,
// kubernetes/ingress-gce master 3b16d969d; #2518).
func tierMismatch(at string) error {
	return invalid("The network tier of external IP is %s, that of Address must be the same.", at)
}

// addressOfIPLocked is the name of the address of scope holding ip, ""
// for none.
func (s *Server) addressOfIPLocked(project, scope, ip string) string {
	prefix := "projects/" + project + "/" + scope + "/addresses/"
	for k, a := range s.res {
		if strings.HasPrefix(k, prefix) && str(a, "address") == ip {
			return lastSeg(k)
		}
	}
	return ""
}

// ephemeralRuleOfIPLocked is the regional forwarding rule of region whose
// ephemeral (unreserved) address is ip, internal or external, "" for none.
func (s *Server) ephemeralRuleOfIPLocked(project, region, ip string, internal bool) string {
	prefix := "projects/" + project + "/regions/" + region + "/forwardingRules/"
	for k, fr := range s.res {
		if strings.HasPrefix(k, prefix) && str(fr, "_address") == "" && str(fr, "IPAddress") == ip &&
			strings.HasPrefix(str(fr, "loadBalancingScheme"), "INTERNAL") == internal {
			return k
		}
	}
	return ""
}

func (s *Server) regionalInternal(project, region string, b, o obj, purpose, addr string) error {
	switch purpose {
	case "":
		purpose = "GCE_ENDPOINT"
	case "GCE_ENDPOINT", "SHARED_LOADBALANCER_VIP", "DNS_RESOLVER":
	case "IPSEC_INTERCONNECT":
		// A range reserved for an encrypted VLAN attachment's HA VPN
		// gateways (#2419, interconnectipsec.go).
		return s.ipsecInterconnectRangeLocked(project, region, b, o, addr)
	case "VPC_PEERING", "PRIVATE_SERVICE_CONNECT":
		return invalid("Invalid value for field 'resource.purpose': '%s'. This purpose is for global addresses.", purpose)
	default:
		return unimplemented("purpose %s for a regional internal address", purpose)
	}
	o["purpose"] = purpose
	sub := str(b, "subnetwork")
	if sub == "" {
		// The default network's subnet in the region, when there is one.
		sub = subnetRel(project, region, "default")
		if _, ok := s.res[sub]; !ok {
			return required("resource.subnetwork")
		}
	}
	sub = Rel(sub, project)
	if !strings.Contains(sub, "/") {
		sub = subnetRel(project, region, sub)
	}
	so, ok := s.res[sub]
	if !ok {
		return notFound(sub)
	}
	// A subnet of another project only through Shared VPC (#2140).
	if err := s.checkSharedSubnetLocked(project, sub, "resource.subnetwork"); err != nil {
		return err
	}
	if lastSeg(str(so, "region")) != region {
		return invalid("Invalid value for field 'resource.subnetwork': '%s'. The subnetwork must be in region '%s'.", sub, region)
	}
	if str(so, "stackType") == "IPV6_ONLY" {
		return invalid("Invalid value for field 'resource.subnetwork': '%s'. The subnetwork is IPv6-only: it has no IPv4 addresses (use stackType IPV6_ONLY for an interface, ipVersion IPV6 for an address).", sub)
	}
	// network is the global VPC_PEERING and PRIVATE_SERVICE_CONNECT
	// addresses' field (the Address reference): a regional internal one
	// answers its subnetwork alone, so its network is kept hidden
	// (addressNetwork). Terraform's google_compute_address, which reads
	// network back, replaced the address on every plan otherwise (#1578).
	o["subnetwork"], o["_network"] = sub, str(so, "network")
	n, _ := ParseCIDR(str(so, "ipCidrRange"))
	used := s.usedInSubnetLocked(sub)
	if v, ok := b["prefixLength"].(float64); ok && v != 0 && v != 32 {
		return invalid("Invalid value for field 'resource.prefixLength': '%v'. A regional internal address is one address.", v)
	}
	if addr != "" {
		ip := net.ParseIP(addr).To4()
		if ip == nil {
			return invalid("Invalid value for field 'resource.address': '%s'. Must be a valid IPv4 address.", addr)
		}
		if !n.Contains(ip) {
			return invalid("Invalid value for field 'resource.address': '%s'. The specified IP address is not within the IP range of subnetwork '%s' (%s).", addr, lastSeg(sub), n)
		}
		if reservedAddr(n, ip) {
			return invalid("Invalid value for field 'resource.address': '%s'. The address is reserved by Google Cloud in subnetwork '%s'.", addr, lastSeg(sub))
		}
		if u := used[ip.String()]; u != "" {
			switch {
			case str(o, "kind") == "compute#address" && strings.Contains(u, "/instances/"):
				// Promoting an instance's ephemeral internal address to a
				// static one (vpc/docs/reserve-static-internal-ip-address,
				// "Promote an ephemeral internal IP address", read
				// 2026-11-22): the address is reserved IN_USE by it (#2140).
				o["status"], o["users"] = "IN_USE", []any{u}
			case str(o, "kind") == "compute#address" && strings.Contains(u, "/forwardingRules/") && str(s.res[u], "_address") == "" &&
				strings.HasPrefix(str(s.res[u], "loadBalancingScheme"), "INTERNAL"):
				// Promoting an internal forwarding rule's ephemeral address
				// (vpc/docs/reserve-static-internal-ip-address, "Promote an
				// ephemeral internal IP address", re-read 2026-12-03), as
				// ingress-gce's address.Manager does on each sync (#2510).
				o["status"], o["users"], o["_promote"] = "IN_USE", []any{u}, u
			case str(o, "kind") != "compute#address" && strings.Contains(u, "/addresses/") && str(s.res[u], "status") == "RESERVED" &&
				str(s.res[u], "purpose") == "GCE_ENDPOINT":
				// An instance given a reserved static internal address as
				// its networkIP takes it (#2140); insertInstance marks it
				// IN_USE.
				o["_static"] = u
			default:
				return errf(http.StatusBadRequest, "invalid", "IP address '%s' is already being used by another resource.", ip)
			}
		}
		o["address"] = ip.String()
		return nil
	}
	lo := ip4(n.IP)
	for v := lo + 2; v < lo+rangeSize(n)-2; v++ {
		if used[fromU32(v).String()] == "" {
			o["address"] = fromU32(v).String()
			return nil
		}
	}
	// Google's text, as ingress-gce's IsIPSpaceExhaustedError matches it
	// (pkg/l4/utils/errors_test.go, read 2026-12-03; #2503).
	return errf(http.StatusBadRequest, "ipSpaceExhausted", "IP_SPACE_EXHAUSTED_WITH_DETAILS - IP space of '%s' is exhausted. Insufficient free IP addresses in the IP range '%s'.", sub, n)
}

func (s *Server) usedInSubnetLocked(sub string) map[string]string {
	used := map[string]string{}
	for k, a := range s.res {
		if strings.Contains(k, "/addresses/") && str(a, "subnetwork") == sub {
			used[str(a, "address")] = k
		}
		if strings.Contains(k, "/forwardingRules/") && str(a, "subnetwork") == sub && str(a, "_address") == "" {
			// A Private Service Connect endpoint's chosen address (#2140).
			used[str(a, "IPAddress")] = k
		}
		if strings.Contains(k, "/instances/") {
			nics, _ := a["networkInterfaces"].([]any)
			for _, e := range nics {
				if nic, ok := e.(map[string]any); ok && str(nic, "subnetwork") == sub {
					used[str(nic, "networkIP")] = k
				}
			}
		}
		if strings.Contains(k, "/routers/") {
			// A Cloud Router interface's address, where its BGP speaker is
			// (bgpspeakers.go).
			for _, e := range sliceOf(a["interfaces"]) {
				if i := objOf(e); str(i, "subnetwork") == sub && str(i, "privateIpAddress") != "" {
					used[str(i, "privateIpAddress")] = k
				}
			}
		}
	}
	// Kubernetes Engine's nodes' addresses (gkenodes.go) and private
	// endpoints' (gkemasters.go).
	for rel, n := range s.gkeNodes {
		if n.Subnetwork == sub {
			used[n.IP] = rel
		}
	}
	s.gkeReservedInLocked(sub, used)
	// Private Service Connect interfaces' addresses (#2257).
	s.attachmentEndpointsInLocked(sub, used)
	// Other services' endpoints (Options.ReservedAddresses).
	if s.opts.ReservedAddresses != nil {
		for ip, by := range s.opts.ReservedAddresses(sub) {
			if used[ip] == "" {
				used[ip] = by
			}
		}
	}
	return used
}

func (s *Server) globalInternal(project string, b, o obj, purpose, addr string) error {
	nw := str(b, "network")
	if nw == "" {
		return required("resource.network")
	}
	nw = Rel(nw, project)
	if !strings.Contains(nw, "/") {
		nw = networkRel(project, nw)
	}
	if _, ok := s.res[nw]; !ok {
		return notFound(nw)
	}
	o["network"] = nw
	switch purpose {
	case "VPC_PEERING":
		o["purpose"] = purpose
		pl, _ := b["prefixLength"].(float64)
		if pl == 0 {
			return required("resource.prefixLength")
		}
		if pl < 8 || pl > 29 {
			return invalid("Invalid value for field 'resource.prefixLength': '%v'. Must be between 8 and 29.", pl)
		}
		o["prefixLength"] = pl
		ranges := s.rangesLocked(nw, "")
		if addr != "" {
			n, ok := ParseCIDR(fmt.Sprintf("%s/%d", addr, int(pl)))
			if !ok {
				return invalid("Invalid value for field 'resource.address': '%s'. The address must be the first address of a /%d range.", addr, int(pl))
			}
			if _, err := checkSubnetRange("resource.address", n.String()); err != nil {
				return err
			}
			if err := checkFree(n, ranges); err != nil {
				return err
			}
			o["address"] = n.IP.String()
			return nil
		}
		// Google picks a free block of the private ranges; here, the first
		// one in 10.0.0.0/8 outside 10.128.0.0/9.
		size := uint32(1) << (32 - int(pl))
		base := ip4(net.IPv4(10, 0, 0, 0))
		for v := base; v < base+(1<<24); v += size {
			n := &net.IPNet{IP: fromU32(v), Mask: net.CIDRMask(int(pl), 32)}
			if Overlaps(n, autoBlock) || checkFree(n, ranges) != nil {
				continue
			}
			o["address"] = n.IP.String()
			return nil
		}
		return errf(http.StatusBadRequest, "ipSpaceExhausted", "No free /%d range for network '%s'.", int(pl), lastSeg(nw))
	case "PRIVATE_SERVICE_CONNECT":
		o["purpose"] = purpose
		if addr == "" {
			return required("resource.address")
		}
		ip := net.ParseIP(addr).To4()
		if ip == nil {
			return invalid("Invalid value for field 'resource.address': '%s'. Must be a valid IPv4 address.", addr)
		}
		for _, r := range s.rangesLocked(nw, "") {
			if r.n.Contains(ip) {
				return invalid("Invalid value for field 'resource.address': '%s'. The address conflicts with %s of '%s'.", addr, r.n, lastSeg(r.holder))
			}
		}
		o["address"] = ip.String()
		return nil
	case "":
		return required("resource.purpose")
	}
	return invalid("Invalid value for field 'resource.purpose': '%s'. A global internal address is VPC_PEERING or PRIVATE_SERVICE_CONNECT.", purpose)
}

func (s *Server) freeExternalLocked(pool *net.IPNet) (string, error) {
	// Cloud NAT's AUTO_ONLY addresses (routers.go) are taken too.
	used := s.natAutoIPsLocked()
	for k, a := range s.res {
		if strings.Contains(k, "/addresses/") {
			used[str(a, "address")] = true
		}
		// A forwarding rule's ephemeral address (lbrules.go) is taken
		// while the rule holds it.
		if strings.Contains(k, "/forwardingRules/") {
			used[str(a, "IPAddress")] = true
		}
	}
	lo := ip4(pool.IP)
	for v := lo + 1; v < lo+rangeSize(pool)-1; v++ {
		if ip := fromU32(v).String(); !used[ip] {
			return ip, nil
		}
	}
	return "", errf(http.StatusForbidden, "quotaExceeded", "Quota 'STATIC_ADDRESSES' exceeded: every local external address of %s is reserved.", pool)
}

func labelFingerprint(v any) string {
	m, _ := v.(map[string]any)
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%v;", k, m[k])
	}
	return base64.StdEncoding.EncodeToString(h.Sum(nil)[:8])
}

// setLabels replaces an address's labels under its label fingerprint.
func (s *Server) setLabels(project, scope, rel string, b obj) (obj, error) {
	o, ok := s.res[rel]
	if !ok {
		return nil, notFound(rel)
	}
	if fp := str(b, "labelFingerprint"); fp != str(o, "labelFingerprint") {
		return nil, errf(http.StatusPreconditionFailed, "conditionNotMet",
			"Labels fingerprint either invalid or resource labels have changed")
	}
	l, _ := b["labels"].(map[string]any)
	if err := checkLabels("labels", l); err != nil {
		return nil, err
	}
	if len(l) == 0 {
		delete(o, "labels")
	} else {
		o["labels"] = l
	}
	o["labelFingerprint"] = labelFingerprint(o["labels"])
	return s.done(project, scope, "setLabels", rel, o["id"])
}

// addressNetwork is an address's network: the network field of a global
// one, the hidden _network of a regional internal one, which answers only
// its subnetwork.
func addressNetwork(a obj) string {
	if n := str(a, "network"); n != "" {
		return n
	}
	return str(a, "_network")
}
