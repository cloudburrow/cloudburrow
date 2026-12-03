package compute

import (
	"fmt"
	"net"
	"sort"
	"strings"
)

// HA VPN over Cloud Interconnect (#2419), as network-connectivity/docs/
// interconnect's concepts/ha-vpn-interconnect, how-to/ha-vpn-interconnect-
// deploy-process, how-to/configure-ha-vpn-interconnect and how-to/
// ha-vpn-interconnect-internal-ips, and the compute/v1 REST references of
// interconnectAttachments, vpnGateways, routers and addresses describe it
// (read 2026-12-03):
//
//   - the Cloud Interconnect tier: VLAN attachments made with encryption
//     IPSEC ("You cannot add encryption to an existing attachment at a
//     later time"), on a Cloud Router "used exclusively with encrypted
//     VLAN attachments" (encryptedInterconnectRouter), which cannot serve
//     "any unencrypted VLAN attachments or ... any VPN tunnels"; the router
//     exchanges the VPN gateways' prefixes only, and "VMs cannot directly
//     send traffic to, or receive traffic from, such a VLAN attachment".
//     An encrypted attachment takes no custom MTU: it is 1440.
//   - optionally, a regional internal range (purpose IPSEC_INTERCONNECT,
//     RFC 1918, a /26 to /29 that overlaps no subnet and no other range)
//     per attachment (ipsecInternalAddresses), from which the gateways'
//     interfaces take their addresses; without it, "Google Cloud selects
//     two regional external IP addresses from its address pool", and both
//     attachments of a gateway must be of one kind.
//   - the HA VPN tier: a gateway whose interface 0 and 1 are bound to an
//     encrypted attachment each (vpnInterfaces[].interconnectAttachment),
//     in its region and network; tunnels from it to the on-premises VPN
//     device's addresses, on another Cloud Router.
//
// The data path nests two cbvpnd links: a tunnel endpoint's IKE and ESP
// in UDP (vpnipsec.go) leave from its gateway interface's address (on its
// lo) through the attachment's endpoint, which carries them in the
// attachment's own emulated cross-connect (interconnectpath.go) to the
// site's router, whose VPN device's address (one of its interfaces) ends
// the tunnel. The attachment's endpoint forwards nothing else.

// vpnOverInterconnectMTU is the MTU of a tunnel over an encrypted
// attachment: Google's payload MTU "between 1354 to 1386 bytes, depending
// on the cipher used" (concepts/ha-vpn-interconnect, read 2026-12-03),
// the smallest, so every cipher's ESP-in-UDP datagram fits the
// attachment's 1440 whole.
const vpnOverInterconnectMTU = 1354

// ipsecInterconnectRangeLocked reserves a regional IPSEC_INTERCONNECT
// range: address (its first address) and prefixLength (26 to 29) in
// network ("You cannot modify the size of this range later").
func (s *Server) ipsecInterconnectRangeLocked(project, region string, b, o obj, addr string) error {
	nw := str(b, "network")
	if nw == "" {
		return required("resource.network")
	}
	nwRel, ok := NetworkName(nw, project)
	if !ok {
		return invalid("Invalid value for field 'resource.network': '%s'. The URL is malformed.", nw)
	}
	if _, ok := s.res[nwRel]; !ok {
		return notFound(nwRel)
	}
	if str(b, "subnetwork") != "" {
		return invalid("Invalid value for field 'resource.subnetwork': '%s'. An IPSEC_INTERCONNECT address names its network, not a subnetwork.", str(b, "subnetwork"))
	}
	pl, _ := b["prefixLength"].(float64)
	if pl == 0 {
		return required("resource.prefixLength")
	}
	if pl < 26 || pl > 29 {
		// "must be set between 26 and 29" (how-to/ha-vpn-interconnect-
		// internal-ips); the wording is UNVERIFIED (re-read 2026-12-03).
		return invalid("Invalid value for field 'resource.prefixLength': '%v'. An IPSEC_INTERCONNECT range's prefix length must be between 26 and 29.", pl)
	}
	if addr == "" {
		return required("resource.address")
	}
	ip := net.ParseIP(addr).To4()
	if ip == nil {
		return invalid("Invalid value for field 'resource.address': '%s'. Must be a valid IPv4 address.", addr)
	}
	n := &net.IPNet{IP: ip.Mask(net.CIDRMask(int(pl), 32)), Mask: net.CIDRMask(int(pl), 32)}
	if !n.IP.Equal(ip) {
		return invalid("Invalid value for field 'resource.address': '%s'. It must be the first address of its /%d.", addr, int(pl))
	}
	private := false
	for _, r := range rfc1918 { // clouddns3.go
		if r.Contains(ip) {
			private = true
		}
	}
	if !private {
		return invalid("Invalid value for field 'resource.address': '%s'. An IPSEC_INTERCONNECT range must be within RFC 1918 (10.0.0.0/8, 172.16.0.0/12 or 192.168.0.0/16).", addr)
	}
	for k, x := range s.res {
		var other string
		switch {
		case strings.Contains(k, "/subnetworks/") && str(x, "network") == nwRel:
			other = str(x, "ipCidrRange")
		case strings.Contains(k, "/addresses/") && str(x, "purpose") == "IPSEC_INTERCONNECT" && str(x, "network") == nwRel:
			other = fmt.Sprintf("%s/%v", str(x, "address"), x["prefixLength"])
		default:
			continue
		}
		if on, ok := ParseCIDR(other); ok && (on.Contains(n.IP) || n.Contains(on.IP)) {
			return invalid("Invalid value for field 'resource.address': '%s/%d'. It overlaps %s (%s) in network '%s'.", addr, int(pl), lastSeg(k), other, lastSeg(nwRel))
		}
	}
	o["purpose"], o["network"], o["address"], o["prefixLength"] = "IPSEC_INTERCONNECT", nwRel, ip.String(), pl
	return nil
}

// encryptedRouter is whether router r is an encrypted attachments' one.
func encryptedRouter(r obj) bool { return r["encryptedInterconnectRouter"] == true }

// checkAttachmentEncryptionLocked applies an attachment's encryption rules
// to o, being built from body b on router o["router"]: IPSEC only on an
// encrypted router (and none other on one), with the default MTU, and its
// ipsecInternalAddresses (at most one range, IPSEC_INTERCONNECT, of the
// router's network and region, no other attachment's).
func (s *Server) checkAttachmentEncryptionLocked(x lbCtx, b, o obj) error {
	enc := str(o, "encryption")
	r := s.res[str(o, "router")]
	if enc != "IPSEC" {
		if r != nil && encryptedRouter(r) {
			// "cannot be used ... for any unencrypted VLAN attachments"
			// (how-to/ha-vpn-interconnect-deploy-process); UNVERIFIED wording (re-read 2026-12-03).
			return invalid("Invalid value for field 'resource.router': '%s'. The router is dedicated to encrypted VLAN attachments: an attachment on it must have encryption IPSEC.", str(o, "router"))
		}
		if len(sliceOf(b["ipsecInternalAddresses"])) > 0 {
			return invalid("Invalid value for field 'resource.ipsecInternalAddresses': only a VLAN attachment with encryption IPSEC takes them.")
		}
		return nil
	}
	if r == nil || !encryptedRouter(r) {
		return invalid("Invalid value for field 'resource.router': '%s'. A VLAN attachment with encryption IPSEC needs a Cloud Router made with encryptedInterconnectRouter.", str(b, "router"))
	}
	if v, ok := b["mtu"].(float64); ok && v != 1440 {
		// "You can't set a custom MTU (--mtu) with encrypted VLAN
		// attachments"; UNVERIFIED wording (re-read 2026-12-03).
		return invalid("Invalid value for field 'resource.mtu': '%v'. An encrypted VLAN attachment's MTU is 1440.", v)
	}
	l := sliceOf(b["ipsecInternalAddresses"])
	if len(l) > 1 {
		return invalid("Invalid value for field 'resource.ipsecInternalAddresses': a VLAN attachment takes one IPSEC_INTERCONNECT range.")
	}
	var out []any
	for i, e := range l {
		f := fmt.Sprintf("resource.ipsecInternalAddresses[%d]", i)
		ref, _ := e.(string)
		rel, a, err := s.lbRef(x, f, ref, "addresses")
		if err != nil {
			return err
		}
		if str(a, "purpose") != "IPSEC_INTERCONNECT" {
			return invalid("Invalid value for field '%s': '%s'. The address's purpose must be IPSEC_INTERCONNECT.", f, ref)
		}
		if scopeOf(rel) != x.scope || str(a, "network") != str(r, "network") {
			return invalid("Invalid value for field '%s': '%s'. The range must be in the attachment's region and its router's network.", f, ref)
		}
		for _, k := range s.sortedKeysLocked("/interconnectAttachments/") {
			if hasStr(strsAny(s.res[k]["ipsecInternalAddresses"]), rel) {
				return invalid("Invalid value for field '%s': '%s'. The range is already used by VLAN attachment '%s'.", f, ref, lastSeg(k))
			}
		}
		out = append(out, rel)
	}
	if len(out) > 0 {
		o["ipsecInternalAddresses"] = out
	}
	return nil
}

// overInterconnectInterfacesLocked builds an HA VPN gateway's interfaces
// bound to encrypted attachments (in network nw and the gateway's region):
// interface 0's address from the first attachment's range, 1's from the
// second's, or both from the external pool.
func (s *Server) overInterconnectInterfacesLocked(x lbCtx, nw string, l []any) ([]any, error) {
	if len(l) != 2 {
		return nil, invalid("Invalid value for field 'resource.vpnInterfaces': an HA VPN gateway over Cloud Interconnect has two interfaces, each with an interconnectAttachment.")
	}
	atts := make([]string, 2)
	ranges := 0
	for i, e := range l {
		m := objOf(e)
		id := int(numOr(m, "id", float64(i)))
		f := fmt.Sprintf("resource.vpnInterfaces[%d].interconnectAttachment", i)
		if id != 0 && id != 1 || atts[id] != "" {
			return nil, invalid("Invalid value for field 'resource.vpnInterfaces[%d].id': '%d'. The interfaces are 0 and 1, each once.", i, id)
		}
		ref := str(m, "interconnectAttachment")
		if ref == "" {
			return nil, required(f)
		}
		rel, a, err := s.lbRef(x, f, ref, "interconnectAttachments")
		if err != nil {
			return nil, err
		}
		if scopeOf(rel) != x.scope {
			return nil, invalid("Invalid value for field '%s': '%s'. The VLAN attachment must be in the gateway's region '%s'.", f, ref, x.region)
		}
		if str(a, "encryption") != "IPSEC" {
			return nil, invalid("Invalid value for field '%s': '%s'. The VLAN attachment must have encryption IPSEC.", f, ref)
		}
		if str(s.res[str(a, "router")], "network") != nw {
			return nil, invalid("Invalid value for field '%s': '%s'. The VLAN attachment must be in the gateway's network.", f, ref)
		}
		if len(sliceOf(a["ipsecInternalAddresses"])) > 0 {
			ranges++
		}
		atts[id] = rel
	}
	if ranges == 1 {
		// "can't use regional external IP addresses" for one and internal
		// for the other (how-to/ha-vpn-interconnect-internal-ips).
		return nil, invalid("Invalid value for field 'resource.vpnInterfaces': both VLAN attachments must have ipsecInternalAddresses, or neither.")
	}
	var ips []string
	if ranges == 0 {
		var err error
		if ips, err = s.freeExternalNLocked(2); err != nil {
			return nil, err
		}
	} else {
		used := s.vpnGatewayIPsLocked()
		for _, att := range atts {
			ip, err := s.freeInRangeLocked(strsAny(s.res[att]["ipsecInternalAddresses"])[0], used)
			if err != nil {
				return nil, err
			}
			used[ip] = true
			ips = append(ips, ip)
		}
	}
	return []any{obj{"id": 0.0, "ipAddress": ips[0], "interconnectAttachment": atts[0]},
		obj{"id": 1.0, "ipAddress": ips[1], "interconnectAttachment": atts[1]}}, nil
}

// freeInRangeLocked is the lowest address of IPSEC_INTERCONNECT range
// addr not in used. Google sizes a range at one address per gateway
// ("Number of IP addresses to reserve" by attachment capacity, how-to/
// ha-vpn-interconnect-internal-ips) but does not say which it gives:
// UNVERIFIED (re-read 2026-12-03), here every one of them, from the first.
func (s *Server) freeInRangeLocked(addr string, used map[string]bool) (string, error) {
	a := s.res[addr]
	n, ok := ParseCIDR(fmt.Sprintf("%s/%v", str(a, "address"), a["prefixLength"]))
	if !ok {
		return "", notFound(addr)
	}
	lo := ip4(n.IP)
	for v := lo; v < lo+rangeSize(n); v++ {
		if ip := fromU32(v).String(); !used[ip] {
			return ip, nil
		}
	}
	// UNVERIFIED wording (re-read 2026-12-03).
	return "", errf(400, "ipSpaceExhausted", "IP space of '%s' is exhausted.", addr)
}

// encryptedAdvertisedLocked is what encrypted router r advertises: its
// attachments' gateways' prefixes only ("used exclusively to exchange VPN
// gateway prefixes", concepts/ha-vpn-interconnect): each attachment's
// IPSEC_INTERCONNECT range, or the external addresses of the gateway
// interfaces bound to it when it has none.
func (s *Server) encryptedAdvertisedLocked(r obj) []string {
	rel := str(r, "selfLink")
	seen := map[string]bool{}
	var out []string
	add := func(c string) {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	for _, k := range s.sortedKeysLocked("/interconnectAttachments/") {
		a := s.res[k]
		if str(a, "router") != rel || str(a, "encryption") != "IPSEC" {
			continue
		}
		if l := strsAny(a["ipsecInternalAddresses"]); len(l) > 0 {
			ad := s.res[l[0]]
			add(fmt.Sprintf("%s/%v", str(ad, "address"), ad["prefixLength"]))
			continue
		}
		for _, ip := range s.attachmentGatewayIPsLocked(k) {
			add(ip + "/32")
		}
	}
	sort.Strings(out)
	return out
}

// attachmentGatewayIPsLocked are the addresses of the gateway interfaces
// bound to attachment rel.
func (s *Server) attachmentGatewayIPsLocked(rel string) []string {
	var out []string
	for _, k := range s.sortedKeysLocked("/vpnGateways/") {
		for _, e := range sliceOf(s.res[k]["vpnInterfaces"]) {
			if m := objOf(e); str(m, "interconnectAttachment") == rel {
				out = append(out, str(m, "ipAddress"))
			}
		}
	}
	return out
}

// tunnelAttachmentLocked is the encrypted attachment HA VPN tunnel t's
// gateway interface is bound to, "" for a tunnel over the internet.
func (s *Server) tunnelAttachmentLocked(t obj) string {
	want := numOr(t, "vpnGatewayInterface", 0)
	for _, e := range sliceOf(s.res[str(t, "vpnGateway")]["vpnInterfaces"]) {
		if m := objOf(e); numOr(m, "id", 0) == want {
			return str(m, "interconnectAttachment")
		}
	}
	return ""
}

// encryptedAttachment is whether attachment a is encrypted.
func encryptedAttachment(a obj) bool { return str(a, "encryption") == "IPSEC" }

// encryptedLinkRoutesLocked are the routevia lines of attachment
// endpoint sp to the endpoints of the tunnels over the encrypted
// attachments of its router, for their gateway interfaces' addresses (the
// first tunnel of each address, and a routefrom line per tunnel for its
// peer's packets to that address), and those addresses: the router
// advertises every one of its attachments' ranges on each session, so the
// site may answer a tunnel over either attachment.
func (s *Server) encryptedLinkRoutesLocked(sp BGPSpeaker, hops map[string]string) (string, []string) {
	var b strings.Builder
	var ips []string
	done := map[string]bool{}
	router := str(s.res[sp.Tunnel], "router")
	mine := map[string]bool{}
	for _, k := range s.sortedKeysLocked("/interconnectAttachments/") {
		if a := s.res[k]; encryptedAttachment(a) && str(a, "router") == router {
			mine[k] = true
		}
	}
	for _, k := range s.sortedKeysLocked("/vpnTunnels/") {
		t := s.res[k]
		if !mine[s.tunnelAttachmentLocked(t)] || hops[k] == "" {
			continue
		}
		ip := s.tunnelLocalIDLocked(t)
		if ip == "" {
			continue
		}
		// Several tunnels on one gateway interface (#2451, "multiple
		// tunnels to each interface ... as long as there are interfaces on
		// the peer VPN gateway that have not yet been mapped",
		// concepts/ha-vpn-interconnect, read 2026-12-03) share its
		// address: each pair of peer and gateway address goes to its own
		// tunnel's endpoint by a routing rule; the plain route is the
		// first tunnel's.
		if peer := str(t, "peerIp"); peer != "" {
			fmt.Fprintf(&b, "routefrom %s %s %s\n", peer, ip, hops[k])
		}
		if done[ip] {
			continue
		}
		done[ip] = true
		ips = append(ips, ip)
		fmt.Fprintf(&b, "routevia %s %s\n", ip, hops[k]) // bare: see ipsecEndpointConfigLocked
	}
	for k := range mine {
		for _, ip := range s.attachmentGatewayIPsLocked(k) {
			if !done[ip] {
				done[ip] = true
				ips = append(ips, ip)
			}
		}
	}
	sort.Strings(ips)
	return b.String(), ips
}
