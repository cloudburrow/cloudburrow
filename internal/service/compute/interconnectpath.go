package compute

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// Cloud Interconnect's data path (#2383, round 3). Google's Interconnect
// carries a VPC network's traffic over VLAN attachments: 802.1Q VLANs on
// a physical link (Dedicated: the customer's own cross-connect in a
// colocation facility; Partner: a service provider's), with BGP between
// the attachment's Cloud Router interface (cloudRouterIpAddress) and the
// on-premises router (customerRouterIpAddress). Here the on-premises side
// is one of CloudBurrow's on-premises sites (cmd/cloudburrow/onprem.go):
//
//   - a Dedicated connection is provisioned when a running site declares
//     the cross-connect to it (its spec's crossConnects): the connection
//     is then ACTIVE (OS_ACTIVE, its requested links provisioned, each
//     with a circuit), getDiagnostics reports the links up with LACP, and
//     its attachments are ACTIVE. Without the site, it is UNPROVISIONED
//     again: no cross-connect, no links.
//   - an attachment carries packets when it is ACTIVE and enabled
//     (adminEnabled, and its connection's for a Dedicated one), and a
//     running site names it (its spec's attachments) with its VLAN ID:
//     the site's router is then the customer router at
//     customerRouterIpAddress.
//
// The link between the attachment and the site is the emulated cross
// connect: an endpoint pod on the network's VXLAN segment, as a Cloud VPN
// tunnel's (vpnpath.go, vpnipsec.go), whose cbvpnd reaches the site's
// router over the kind network with ESP in UDP, keyed by the attachment
// and its VLAN ID (AttachmentLinkKey): a site configured with another
// VLAN ID shares no key with it, so nothing crosses, as a VLAN mismatch
// on a real link drops the frames. vpn0, the endpoint's side of the link,
// holds cloudRouterIpAddress; gobgpd speaks for the router's BGP peers on
// the interface linking the attachment; what they learn becomes the
// network's dynamic routes through the endpoint, as over a tunnel, with
// the attachment as nextHopInterconnectAttachment. The link carries at
// most 1400-byte packets (TCP's MSS is clamped to it) whatever the
// attachment's mtu says: the cross-connect runs over the machine's own
// 1500-byte network (docs/gaps.md).

// AttachmentLinkKey is the key of attachment rel's emulated cross-connect
// at VLAN ID vlan: the attachment's endpoint and the site's router both
// derive it, the site from the attachment and VLAN ID its administrator
// gives (cmd/cloudburrow/onprem.go). It is not a secret: it only makes a
// VLAN mismatch carry nothing.
func AttachmentLinkKey(rel string, vlan int) string {
	h := sha256.Sum256([]byte("cloudburrow interconnect cross-connect|" + rel + "|" + strconv.Itoa(vlan)))
	return hex.EncodeToString(h[:16])
}

// interconnectSiteLocked is the running on-premises site cross-connected
// to Dedicated Interconnect connection rel.
func (s *Server) interconnectSiteLocked(rel string) (OnPremSite, bool) {
	if s.onPremSites == nil {
		return OnPremSite{}, false
	}
	for _, site := range s.onPremSites() {
		if site.Addr != "" && hasStr(site.CrossConnects, rel) {
			return site, true
		}
	}
	return OnPremSite{}, false
}

// interconnectProvisionedLocked is whether connection rel is provisioned:
// a running site is cross-connected to it.
func (s *Server) interconnectProvisionedLocked(rel string) bool {
	_, ok := s.interconnectSiteLocked(rel)
	return ok
}

// carriesAttachment is whether attachment a may carry packets as its own
// records say: ACTIVE and enabled, a customer's (Dedicated or Partner).
func carriesAttachment(a obj) bool {
	t := str(a, "type")
	return (t == "DEDICATED" || t == "PARTNER") && a["adminEnabled"] == true
}

// attachmentStateLocked is attachment a's state and operationalStatus as
// read: a Dedicated one follows its connection's provisioning.
func (s *Server) attachmentStateLocked(a obj) (string, string) {
	if str(a, "type") != "DEDICATED" {
		return str(a, "state"), str(a, "operationalStatus")
	}
	if s.interconnectProvisionedLocked(str(a, "interconnect")) {
		return "ACTIVE", "OS_ACTIVE"
	}
	return "UNPROVISIONED", "OS_UNPROVISIONED"
}

// attachmentSiteLocked is the site at the other end of attachment rel's
// link, when the attachment can carry packets now: it is ACTIVE and
// enabled (and so is its connection, for a Dedicated one), and a running
// site names it (and, for a Dedicated one, is cross-connected to its
// connection).
func (s *Server) attachmentSiteLocked(rel string, a obj) (OnPremSite, bool) {
	if s.onPremSites == nil || !carriesAttachment(a) {
		return OnPremSite{}, false
	}
	if st, _ := s.attachmentStateLocked(a); st != "ACTIVE" {
		return OnPremSite{}, false
	}
	ic := str(a, "interconnect")
	if str(a, "type") == "DEDICATED" && s.res[ic]["adminEnabled"] == false {
		return OnPremSite{}, false
	}
	for _, site := range s.onPremSites() {
		if site.Addr == "" || !hasStr(site.Attachments, rel) {
			continue
		}
		if str(a, "type") == "DEDICATED" && !hasStr(site.CrossConnects, ic) {
			continue
		}
		return site, true
	}
	return OnPremSite{}, false
}

// linkAttachmentsLocked are the customers' attachments (the ones that can
// have a link), sorted.
func (s *Server) linkAttachmentsLocked() []string {
	var out []string
	for _, k := range s.sortedKeysLocked("/interconnectAttachments/") {
		if t := str(s.res[k], "type"); t == "DEDICATED" || t == "PARTNER" {
			out = append(out, k)
		}
	}
	return out
}

// linkNetworkLocked is the network of a tunnel's or attachment's endpoint.
func (s *Server) linkNetworkLocked(rel string) string {
	if strings.Contains(rel, "/interconnectAttachments/") {
		return str(s.res[str(s.res[rel], "router")], "network")
	}
	return s.tunnelNetworkLocked(s.res[rel])
}

// isAttachment is whether a link's name is a VLAN attachment's.
func isAttachment(rel string) bool { return strings.Contains(rel, "/interconnectAttachments/") }

// attachmentInterfaceLocked is the router interface linking attachment rel.
func (s *Server) attachmentInterfaceLocked(rel string, a obj) obj {
	for _, e := range sliceOf(s.res[str(a, "router")]["interfaces"]) {
		if m := objOf(e); str(m, "linkedInterconnectAttachment") == rel {
			return m
		}
	}
	return nil
}

// attachmentSpeakersLocked are the endpoints of the attachments that carry
// packets now, as BGP speakers: each with its router's BGP peers on the
// interface linking it.
func (s *Server) attachmentSpeakersLocked(hops map[string]string) []BGPSpeaker {
	var out []BGPSpeaker
	for _, k := range s.linkAttachmentsLocked() {
		a := s.res[k]
		site, ok := s.attachmentSiteLocked(k, a)
		r := s.res[str(a, "router")]
		if !ok || r == nil || hops[k] == "" || str(a, "cloudRouterIpAddress") == "" {
			continue
		}
		sp := BGPSpeaker{Key: k, Tunnel: k, Network: str(r, "network"), Region: regionOfScope(scopeOf(k)), IP: hops[k],
			Token: bgpToken(k), ASN: 64512, Peers: map[string]string{}, Site: site.Name, IPsec: true, Attachment: true,
			Local: str(a, "cloudRouterIpAddress")}
		if ip, _, err := net.ParseCIDR(sp.Local); err == nil {
			sp.NextHop = ip.String()
		}
		if b, ok := r["bgp"].(map[string]any); ok {
			if asn, _ := b["asn"].(float64); asn > 0 {
				sp.ASN = uint32(asn)
			}
		}
		keys := map[string]string{}
		for _, e := range sliceOf(r["md5AuthenticationKeys"]) {
			keys[str(objOf(e), "name")] = str(objOf(e), "_key")
		}
		var peers []obj
		if iface := s.attachmentInterfaceLocked(k, a); iface != nil {
			sp.Router, sp.Interface = str(a, "router"), str(iface, "name")
			for _, pe := range sliceOf(r["bgpPeers"]) {
				if p := objOf(pe); str(p, "interfaceName") == sp.Interface && str(p, "peerIpAddress") != "" {
					peers = append(peers, p)
				}
			}
		}
		sp.Config, sp.Advertise = gobgpdConfig(sp, r, peers, keys, s.advertisedLocked(r))
		sp.Config = fmt.Sprintf("# VLAN attachment %s (VLAN %d, on-premises site %s, vpn0 %s)\n", k, int(numOr(a, "vlanTag8021q", 0)), site.Name, sp.Local) + sp.Config
		for _, p := range peers {
			sp.Peers[str(p, "name")] = str(p, "peerIpAddress")
		}
		out = append(out, sp)
	}
	return out
}

// attachmentIKEConfigLocked is cbvpnd's configuration of attachment
// endpoint sp's link, and the site's address it reaches.
func (s *Server) attachmentIKEConfigLocked(sp BGPSpeaker) (ikeTunnelConfig, string) {
	a := s.res[sp.Tunnel]
	ip := func(k string) string { v, _, _ := strings.Cut(str(a, k), "/"); return v }
	tc := ikeTunnelConfig{Name: lastSeg(sp.Tunnel), Initiator: true, LocalID: ip("cloudRouterIpAddress"), RemoteID: ip("customerRouterIpAddress"),
		PSK: AttachmentLinkKey(sp.Tunnel, int(numOr(a, "vlanTag8021q", 0))), Device: "vpn0", MTU: vpnTunnelMTU}
	site, _ := s.attachmentSiteLocked(sp.Tunnel, a)
	tc.Remote = site.Addr
	return tc, site.Addr
}

// attachmentLinkUpLocked is whether attachment rel's link is up: its
// endpoint's cbvpnd has its SAs with the site.
func (s *Server) attachmentLinkUpLocked(rel string) bool {
	if _, ok := s.attachmentSiteLocked(rel, s.res[rel]); !ok {
		return false
	}
	st, ok := s.ikeStateLocked(rel)
	return ok && st.Status == "ESTABLISHED"
}

// decorateAttachment sets a Dedicated attachment's state from its
// connection's provisioning.
func decorateAttachment(s *Server, o obj) obj {
	if str(o, "type") == "DEDICATED" {
		o["state"], o["operationalStatus"] = s.attachmentStateLocked(o)
	}
	return o
}

// stableMAC is a locally administered MAC address derived from seed.
func stableMAC(seed string) string {
	h := sha256.Sum256([]byte("mac:" + seed))
	return fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", h[0], h[1], h[2], h[3], h[4])
}

// circuitInfos are a provisioned connection's circuits, one per link.
func circuitInfos(rel string, links int) []any {
	var out []any
	for i := 0; i < links; i++ {
		h := sha256.Sum256([]byte(rel + "|" + strconv.Itoa(i)))
		out = append(out, obj{"googleCircuitId": "GCP-" + strings.ToUpper(hex.EncodeToString(h[:4])),
			"googleDemarcId": "CB-DEMARC-" + strings.ToUpper(hex.EncodeToString(h[4:7]))})
	}
	return out
}

// provisionedInterconnect sets connection o's provisioning fields when a
// running site is cross-connected to it.
func (s *Server) provisionedInterconnect(o obj) {
	rel := str(o, "selfLink")
	if !s.interconnectProvisionedLocked(rel) {
		o["state"], o["operationalStatus"], o["provisionedLinkCount"] = "UNPROVISIONED", "OS_UNPROVISIONED", 0.0
		delete(o, "circuitInfos")
		return
	}
	n := int(numOr(o, "requestedLinkCount", 1))
	o["state"], o["operationalStatus"], o["provisionedLinkCount"] = "ACTIVE", "OS_ACTIVE", float64(n)
	o["circuitInfos"] = circuitInfos(rel, n)
	o["expectedOutages"] = []any{}
}

// interconnectLinkDiagnostics is getDiagnostics for a provisioned
// connection: each link up (down when the connection is disabled) in an
// LACP bundle, with the ARP entries of the customer routers of its
// attachments whose links are up. The optical power levels are nominal
// values: there is no light on this machine (docs/gaps.md).
func (s *Server) interconnectLinkDiagnostics(o obj) obj {
	rel := str(o, "selfLink")
	up := o["adminEnabled"] != false
	status, lacp, bundle := "LINK_OPERATIONAL_STATUS_UP", "ACTIVE", "BUNDLE_OPERATIONAL_STATUS_UP"
	if !up {
		status, lacp, bundle = "LINK_OPERATIONAL_STATUS_DOWN", "DETACHED", "BUNDLE_OPERATIONAL_STATUS_DOWN"
	}
	googleMAC := stableMAC("google:" + rel)
	var links []any
	for i, c := range circuitInfos(rel, int(numOr(o, "requestedLinkCount", 1))) {
		ci := objOf(c)
		links = append(links, obj{"circuitId": str(ci, "googleCircuitId"), "googleDemarc": str(ci, "googleDemarcId"),
			"operationalStatus": status, "arpCaches": []any{},
			"lacpStatus":               obj{"state": lacp, "googleSystemId": googleMAC, "neighborSystemId": stableMAC("customer:" + rel)},
			"receivingOpticalPower":    obj{"value": -2.1 - 0.1*float64(i), "state": "OK"},
			"transmittingOpticalPower": obj{"value": -1.8 - 0.1*float64(i), "state": "OK"}})
	}
	var arp []any
	for _, k := range s.linkAttachmentsLocked() {
		a := s.res[k]
		if str(a, "interconnect") != rel || !up || !s.attachmentLinkUpLocked(k) {
			continue
		}
		ip, _, _ := strings.Cut(str(a, "customerRouterIpAddress"), "/")
		arp = append(arp, obj{"ipAddress": ip, "macAddress": stableMAC("customer:" + k)})
	}
	if arp == nil {
		arp = []any{}
	}
	return obj{"links": links, "arpCaches": arp, "macAddress": googleMAC, "bundleOperationalStatus": bundle,
		"bundleAggregationType": "BUNDLE_AGGREGATION_TYPE_LACP"}
}
