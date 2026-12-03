package compute

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// Cloud Interconnect (#2383): Interconnect connections (interconnects),
// VLAN attachments (interconnectAttachments) and the colocation facilities
// they are ordered in (interconnectLocations), as the compute/v1 REST
// references and network-connectivity/docs/interconnect (concepts/
// overview, how-to/dedicated/creating-vlan-attachments, how-to/partner/
// activating-connections, quotas; read 2026-12-02) describe them.
//
// Nothing physical exists on this machine, so:
//   - a Dedicated Interconnect connection is ordered and stays
//     UNPROVISIONED (OS_UNPROVISIONED, no provisioned links): Google's
//     provisioning (the LOA-CFA, the cross connects, its tests) cannot
//     happen locally (docs/gaps.md). Its VLAN attachments are made, with
//     their VLAN tag and link-local addresses, and stay UNPROVISIONED.
//   - a Partner Interconnect attachment is made by its customer (PARTNER,
//     PENDING_PARTNER, with a pairing key) and completed by a service
//     provider through the same API (a PARTNER_PROVIDER attachment given
//     the pairing key, in any project of this instance: the simulated
//     provider), which takes it to PENDING_CUSTOMER (the provider's
//     PARTNER_REQUEST_RECEIVED), and the customer's adminEnabled to ACTIVE
//     (the provider's too); pre-activated (adminEnabled at creation), it
//     goes ACTIVE at once. A Layer 3 provider (partnerAsn set) has Google
//     configure the Cloud Router's interface and BGP peer
//     (MANAGED_BY_ATTACHMENT). No traffic crosses an attachment: there is
//     no provider network behind it (docs/gaps.md).

// Interconnect fixed limits (interconnect/quotas, read 2026-12-02).
const (
	maxInterconnectLinks = 8
	pairingKeyLifetime   = 28 * 24 * time.Hour
)

// interconnectLocation is one colocation facility of the local catalog.
type interconnectLocation struct {
	name, city, continent, region string
}

// interconnectLocations are the facilities an Interconnect connection can
// be ordered in here. The names follow Google's (metro code, edge
// availability zone, facility number); the catalog is a local stand-in
// for Google's, whose full list and facility details are UNVERIFIED (re-read 2026-12-02)
// (2026-12-02): `gcloud compute interconnects locations list` on Google
// is the reference.
var interconnectLocations = []interconnectLocation{
	{"iad-zone1-1", "Ashburn", "C_NORTH_AMERICA", "us-east4"},
	{"iad-zone2-1", "Ashburn", "C_NORTH_AMERICA", "us-east4"},
	{"ord-zone1-7", "Chicago", "C_NORTH_AMERICA", "us-central1"},
	{"ord-zone2-7", "Chicago", "C_NORTH_AMERICA", "us-central1"},
	{"lax-zone1-8", "Los Angeles", "C_NORTH_AMERICA", "us-west2"},
	{"lax-zone2-8", "Los Angeles", "C_NORTH_AMERICA", "us-west2"},
	{"fra-zone1-52", "Frankfurt", "C_EUROPE", "europe-west3"},
	{"fra-zone2-52", "Frankfurt", "C_EUROPE", "europe-west3"},
}

func interconnectLocationObj(project, name string) obj {
	for _, l := range interconnectLocations {
		if l.name != name {
			continue
		}
		zone := "ZONE_1"
		if strings.Contains(name, "-zone2-") {
			zone = "ZONE_2"
		}
		return obj{"kind": "compute#interconnectLocation", "id": stableID("icl-" + name), "name": name,
			"creationTimestamp": "1969-12-31T16:00:00.000-08:00", "selfLink": "projects/" + project + "/global/interconnectLocations/" + name,
			"description": l.city + " " + strings.ToUpper(name[:3]), "city": l.city, "continent": l.continent, "availabilityZone": zone,
			"status": "AVAILABLE", "supportsPzs": false,
			"availableLinkTypes": []any{"LINK_TYPE_ETHERNET_10G_LR", "LINK_TYPE_ETHERNET_100G_LR"},
			"regionInfos":        []any{obj{"region": "projects/" + project + "/regions/" + l.region, "locationPresence": "LOCAL_REGION", "expectedRttMs": "1"}}}
	}
	return nil
}

// interconnectLocationsCall serves interconnectLocations' get and list.
func (s *Server) interconnectLocationsCall(c call) (obj, error) {
	p := c.parts
	if c.method != http.MethodGet {
		return nil, unimplemented("%s on interconnectLocations: they are read-only", c.method)
	}
	if len(p) == 2 {
		var names []string
		for _, l := range interconnectLocations {
			names = append(names, l.name)
		}
		return s.listFixed("compute#interconnectLocationList", c, names, interconnectLocationObj)
	}
	if o := interconnectLocationObj(c.project, p[2]); o != nil {
		return o, nil
	}
	return nil, notFound("projects/" + c.project + "/global/interconnectLocations/" + p[2])
}

func init() {
	setLabels := map[string]func(*Server, lbCtx, obj, obj) (obj, error){"setLabels": setVPNLabels}
	registerLB(&lbColl{coll: "interconnects", kind: "compute#interconnect", global: true, patch: true,
		build: buildInterconnect, decorate: decorateInterconnect, noun: "interconnect", post: setLabels,
		get: map[string]func(*Server, lbCtx, obj, call) (obj, error){"getDiagnostics": interconnectDiagnostics}})
	registerLB(&lbColl{coll: "interconnectAttachments", kind: "compute#interconnectAttachment", regional: true, patch: true,
		build: buildAttachment, decorate: decorateAttachment, noun: "interconnectAttachment", post: setLabels, deleted: attachmentDeleted})
}

var linkTypes = []string{"LINK_TYPE_ETHERNET_100G_LR", "LINK_TYPE_ETHERNET_10G_LR", "LINK_TYPE_ETHERNET_400G_LR4"}

func buildInterconnect(s *Server, x lbCtx, b, old obj) (obj, error) {
	o := obj{}
	if old != nil {
		for k, v := range old {
			if !lbFixed[k] && k != "name" && k != "kind" && k != "description" {
				o[k] = deepCopy(v)
			}
		}
		for _, k := range []string{"location", "linkType", "interconnectType", "customerName"} {
			if v := str(b, k); v != "" && v != str(old, k) {
				// UNVERIFIED wording (re-read 2026-12-02).
				return nil, invalid("Invalid value for field 'resource.%s': '%s'. It cannot be changed.", k, v)
			}
		}
	} else {
		loc := str(b, "location")
		if loc == "" {
			return nil, required("resource.location")
		}
		ln := lastSeg(Rel(loc, x.project))
		if interconnectLocationObj(x.project, ln) == nil {
			return nil, notFound("projects/" + x.project + "/global/interconnectLocations/" + ln)
		}
		o["location"] = "projects/" + x.project + "/global/interconnectLocations/" + ln
		lt := str(b, "linkType")
		if lt == "" {
			return nil, required("resource.linkType")
		}
		lt, err := oneOf("resource.linkType", lt, "", linkTypes...)
		if err != nil {
			return nil, err
		}
		it, err := oneOf("resource.interconnectType", str(b, "interconnectType"), "DEDICATED", "DEDICATED", "IT_PRIVATE", "PARTNER")
		if err != nil {
			return nil, err
		}
		if str(b, "customerName") == "" && it == "DEDICATED" {
			return nil, required("resource.customerName")
		}
		o["linkType"], o["interconnectType"], o["customerName"] = lt, it, str(b, "customerName")
		o["state"], o["operationalStatus"], o["provisionedLinkCount"] = "UNPROVISIONED", "OS_UNPROVISIONED", 0.0
		o["googleReferenceId"] = stableID("gref-" + x.rel)
		o["satisfiesPzs"], o["macsecEnabled"] = false, false
		o["adminEnabled"] = true
		if err := vpnLabels(o, b); err != nil {
			return nil, err
		}
	}
	n, ok := num(b, "requestedLinkCount")
	if !ok && old == nil {
		return nil, required("resource.requestedLinkCount")
	}
	if ok {
		if n < 1 || n > maxInterconnectLinks {
			return nil, invalid("Invalid value for field 'resource.requestedLinkCount': '%v'. Must be between 1 and %d.", n, maxInterconnectLinks)
		}
		o["requestedLinkCount"] = n
	}
	if v, ok := b["adminEnabled"].(bool); ok {
		o["adminEnabled"] = v
	}
	if e := str(b, "nocContactEmail"); e != "" {
		o["nocContactEmail"] = e
	}
	if v, ok := b["macsecEnabled"].(bool); ok && v {
		return nil, unimplemented("macsecEnabled: MACsec for Cloud Interconnect is not served (#2383)")
	}
	return o, nil
}

// decorateInterconnect adds the attachments that use the connection.
func decorateInterconnect(s *Server, o obj) obj {
	rel := str(o, "selfLink")
	var l []string
	for _, k := range s.sortedKeysLocked("/interconnectAttachments/") {
		if str(s.res[k], "interconnect") == rel {
			l = append(l, k)
		}
	}
	if len(l) > 0 {
		o["interconnectAttachments"] = toAny(l)
	}
	// Provisioned by an on-premises site's cross-connect (#2383, round 3,
	// interconnectpath.go).
	s.provisionedInterconnect(o)
	return o
}

// interconnectDiagnostics is getDiagnostics: a connection no on-premises
// site is cross-connected to has no link to report and its bundle is
// down; a provisioned one reports its links (interconnectpath.go).
func interconnectDiagnostics(s *Server, x lbCtx, o obj, c call) (obj, error) {
	if s.interconnectProvisionedLocked(str(o, "selfLink")) {
		return obj{"result": s.interconnectLinkDiagnostics(o)}, nil
	}
	return obj{"result": obj{"links": []any{}, "bundleOperationalStatus": "BUNDLE_OPERATIONAL_STATUS_DOWN",
		"bundleAggregationType": "BUNDLE_AGGREGATION_TYPE_LACP"}}, nil
}

var bandwidths = []string{"BPS_50M", "BPS_100M", "BPS_200M", "BPS_300M", "BPS_400M", "BPS_500M", "BPS_1G", "BPS_2G", "BPS_5G",
	"BPS_10G", "BPS_20G", "BPS_50G", "BPS_100G", "BPS_400G"}

// attachmentAddrsLocked are a VLAN attachment's Cloud Router and
// customer router addresses: the first two of a /29 (or /30) of the
// candidate subnets (169.254.0.0/16 when none is given) that no other
// attachment of the region uses.
func (s *Server) attachmentAddrsLocked(region string, candidates []string, length int) (string, string, error) {
	used := map[uint32]bool{}
	for _, k := range s.sortedKeysLocked("/regions/" + region + "/interconnectAttachments/") {
		if n, ok := ParseCIDR(cidrOfAddr(str(s.res[k], "cloudRouterIpAddress"))); ok {
			used[ip4(n.IP)] = true
		}
	}
	if len(candidates) == 0 {
		candidates = []string{"169.254.0.0/16"}
	}
	step := uint32(1) << (32 - length)
	for i, c := range candidates {
		n, ok := ParseCIDR(c)
		if !ok || !linkLocal.Contains(n.IP) || maskBits(n) > 29 {
			return "", "", invalid("Invalid value for field 'resource.candidateSubnets[%d]': '%s'. Must be a prefix of 169.254.0.0/16 of length 29 or shorter.", i, c)
		}
		lo := ip4(n.IP)
		for v := lo; v+step <= lo+rangeSize(n); v += step {
			if !used[v] && fromU32(v)[2] != 169 {
				return fmt.Sprintf("%s/%d", fromU32(v+1), length), fmt.Sprintf("%s/%d", fromU32(v+2), length), nil
			}
		}
	}
	// UNVERIFIED wording (re-read 2026-12-02).
	return "", "", invalid("Invalid value for field 'resource.candidateSubnets': no free /%d is left in the candidate subnets.", length)
}

// cidrOfAddr is the network of "ADDR/LEN".
func cidrOfAddr(a string) string {
	if _, n, err := net.ParseCIDR(a); err == nil {
		return n.String()
	}
	return ""
}

func buildAttachment(s *Server, x lbCtx, b, old obj) (obj, error) {
	if old != nil {
		return patchAttachment(s, x, b, old)
	}
	typ, err := oneOf("resource.type", str(b, "type"), "DEDICATED", "DEDICATED", "PARTNER", "PARTNER_PROVIDER", "L2_DEDICATED")
	if err != nil {
		return nil, err
	}
	if typ == "L2_DEDICATED" {
		return nil, unimplemented("an L2_DEDICATED VLAN attachment is not served (#2383)")
	}
	enc, err := oneOf("resource.encryption", str(b, "encryption"), "NONE", "NONE", "IPSEC")
	if err != nil {
		return nil, err
	}
	if enc == "IPSEC" && typ == "PARTNER_PROVIDER" {
		// "Can only be specified at attachment creation for PARTNER or
		// DEDICATED attachments" (rest/v1/interconnectAttachments, read
		// 2026-12-03); UNVERIFIED wording (re-read 2026-12-03).
		return nil, invalid("Invalid value for field 'resource.encryption': 'IPSEC'. Encryption is set only on a DEDICATED or PARTNER attachment.")
	}
	mtu := numOr(b, "mtu", 1440)
	if mtu != 1440 && mtu != 1460 && mtu != 1500 && mtu != 8896 {
		return nil, invalid("Invalid value for field 'resource.mtu': '%v'. Must be one of 1440, 1460, 1500 or 8896.", mtu)
	}
	length := int(numOr(b, "subnetLength", 29))
	if length != 29 && length != 30 {
		return nil, invalid("Invalid value for field 'resource.subnetLength': '%d'. Must be 29 or 30.", length)
	}
	o := obj{"type": typ, "mtu": mtu, "encryption": enc, "stackType": "IPV4_ONLY", "satisfiesPzs": false, "dataplaneVersion": 2.0,
		"_created": s.opts.Now().UnixMilli()}
	if err := vpnLabels(o, b); err != nil {
		return nil, err
	}
	routerFor := func() error {
		rt := str(b, "router")
		if rt == "" {
			return required("resource.router")
		}
		rel, _, err := s.lbRef(x, "resource.router", rt, "routers")
		if err != nil {
			return err
		}
		if scopeOf(rel) != x.scope {
			return invalid("Invalid value for field 'resource.router': '%s'. The router must be in the attachment's region.", rt)
		}
		o["router"] = rel
		// HA VPN over Cloud Interconnect (#2419, interconnectipsec.go).
		return s.checkAttachmentEncryptionLocked(x, b, o)
	}
	switch typ {
	case "DEDICATED":
		if err := routerFor(); err != nil {
			return nil, err
		}
		ic := str(b, "interconnect")
		if ic == "" {
			return nil, required("resource.interconnect")
		}
		irel, io, err := s.lbRef(lbCtx{project: x.project, scope: "global"}, "resource.interconnect", ic, "interconnects")
		if err != nil {
			return nil, err
		}
		o["interconnect"] = irel
		bw, err := oneOf("resource.bandwidth", str(b, "bandwidth"), "BPS_10G", bandwidths...)
		if err != nil {
			return nil, err
		}
		o["bandwidth"] = bw
		tag := numOr(b, "vlanTag8021q", 0)
		used := map[float64]bool{}
		for _, k := range s.sortedKeysLocked("/interconnectAttachments/") {
			if str(s.res[k], "interconnect") == irel {
				used[numOr(s.res[k], "vlanTag8021q", 0)] = true
			}
		}
		if tag == 0 {
			for t := 2.0; t <= 4093; t++ {
				if !used[t] {
					tag = t
					break
				}
			}
		} else if tag < 2 || tag > 4093 {
			return nil, invalid("Invalid value for field 'resource.vlanTag8021q': '%v'. Must be between 2 and 4093.", tag)
		} else if used[tag] {
			return nil, invalid("Invalid value for field 'resource.vlanTag8021q': '%v'. The VLAN ID is already used on interconnect '%s'.", tag, lastSeg(irel))
		}
		o["vlanTag8021q"], o["privateInterconnectInfo"] = tag, obj{"tag8021q": tag}
		cr, cu, err := s.attachmentAddrsLocked(x.region, strsAny(b["candidateSubnets"]), length)
		if err != nil {
			return nil, err
		}
		o["cloudRouterIpAddress"], o["customerRouterIpAddress"] = cr, cu
		o["adminEnabled"] = true
		if v, ok := b["adminEnabled"].(bool); ok {
			o["adminEnabled"] = v
		}
		o["state"], o["operationalStatus"] = "UNPROVISIONED", "OS_UNPROVISIONED"
		if str(io, "state") == "ACTIVE" && o["adminEnabled"] == true {
			o["state"] = "ACTIVE"
		}
	case "PARTNER":
		if err := routerFor(); err != nil {
			return nil, err
		}
		// "The Cloud Router must have a BGP ASN of 16550" (how-to/partner/
		// creating-vlan-attachments, read 2026-12-02; wording UNVERIFIED,
		// re-read 2026-12-02).
		if b, _ := s.res[str(o, "router")]["bgp"].(map[string]any); numOr(b, "asn", 0) != 16550 {
			return nil, invalid("Invalid value for field 'resource.router': '%s'. A Partner Interconnect VLAN attachment's Cloud Router must have the BGP ASN 16550.", str(o, "router"))
		}
		if b["bandwidth"] != nil || b["vlanTag8021q"] != nil || str(b, "interconnect") != "" {
			// The provider sets them (how-to/partner/creating-vlan-attachments).
			return nil, invalid("Invalid value for field 'resource': a PARTNER attachment's bandwidth, VLAN tag and interconnect are set by the service provider.")
		}
		dom, err := oneOf("resource.edgeAvailabilityDomain", str(b, "edgeAvailabilityDomain"), "AVAILABILITY_DOMAIN_ANY",
			"AVAILABILITY_DOMAIN_ANY", "AVAILABILITY_DOMAIN_1", "AVAILABILITY_DOMAIN_2")
		if err != nil {
			return nil, err
		}
		o["edgeAvailabilityDomain"] = dom
		d := "any"
		switch dom {
		case "AVAILABILITY_DOMAIN_1":
			d = "1"
		case "AVAILABILITY_DOMAIN_2":
			d = "2"
		}
		o["pairingKey"] = newUUID() + "/" + x.region + "/" + d
		o["adminEnabled"] = b["adminEnabled"] == true
		o["state"], o["operationalStatus"] = "PENDING_PARTNER", "OS_UNPROVISIONED"
		o["_candidates"], o["_subnetLength"] = b["candidateSubnets"], float64(length)
	case "PARTNER_PROVIDER":
		if str(b, "router") != "" {
			return nil, invalid("Invalid value for field 'resource.router': a PARTNER_PROVIDER attachment has no Cloud Router.")
		}
		key := str(b, "pairingKey")
		if key == "" {
			return nil, required("resource.pairingKey")
		}
		var cust string
		for _, k := range s.sortedKeysLocked("/interconnectAttachments/") {
			if a := s.res[k]; str(a, "type") == "PARTNER" && str(a, "pairingKey") == key {
				cust = k
			}
		}
		parts := strings.Split(key, "/")
		if cust == "" || len(parts) != 3 {
			// UNVERIFIED wording (re-read 2026-12-02).
			return nil, invalid("Invalid value for field 'resource.pairingKey': '%s'. No VLAN attachment has this pairing key.", key)
		}
		ca := s.res[cust]
		if parts[1] != x.region {
			return nil, invalid("Invalid value for field 'resource.pairingKey': '%s'. The pairing key is for region '%s'.", key, parts[1])
		}
		if str(ca, "state") != "PENDING_PARTNER" {
			return nil, invalid("Invalid value for field 'resource.pairingKey': '%s'. The pairing key has already been used.", key)
		}
		if created, ok := num(ca, "_created"); ok && s.opts.Now().Sub(time.UnixMilli(int64(created))) > pairingKeyLifetime {
			return nil, invalid("Invalid value for field 'resource.pairingKey': '%s'. The pairing key has expired: it is valid for 28 days.", key)
		}
		bw := str(b, "bandwidth")
		if bw == "" {
			return nil, required("resource.bandwidth")
		}
		bw, err := oneOf("resource.bandwidth", bw, "", bandwidths[:13]...)
		if err != nil {
			return nil, err
		}
		pm := objOf(b["partnerMetadata"])
		for _, k := range []string{"partnerName", "interconnectName", "portalUrl"} {
			if str(pm, k) == "" {
				return nil, required("resource.partnerMetadata." + k)
			}
		}
		if ic := str(b, "interconnect"); ic != "" {
			irel, _, err := s.lbRef(lbCtx{project: x.project, scope: "global"}, "resource.interconnect", ic, "interconnects")
			if err != nil {
				return nil, err
			}
			o["interconnect"] = irel
		}
		cr, cu, err := s.attachmentAddrsLocked(x.region, strsAny(ca["_candidates"]), int(numOr(ca, "_subnetLength", 29)))
		if err != nil {
			return nil, err
		}
		tag := 2.0
		if v := numOr(b, "vlanTag8021q", 0); v != 0 {
			if v < 2 || v > 4093 {
				return nil, invalid("Invalid value for field 'resource.vlanTag8021q': '%v'. Must be between 2 and 4093.", v)
			}
			tag = v
		}
		o["pairingKey"], o["bandwidth"], o["partnerMetadata"], o["vlanTag8021q"] = key, bw, pm, tag
		o["cloudRouterIpAddress"], o["customerRouterIpAddress"] = cr, cu
		o["_customer"] = pairRef(cust)
		asn := str(b, "partnerAsn")
		if asn != "" {
			o["partnerAsn"] = asn
		}
		// The customer's attachment is completed (activating-connections):
		// PENDING_CUSTOMER until its owner activates it, ACTIVE when
		// pre-activated.
		ca["bandwidth"], ca["partnerMetadata"], ca["vlanTag8021q"] = bw, pm, tag
		ca["cloudRouterIpAddress"], ca["customerRouterIpAddress"] = cr, cu
		ca["_provider"] = pairRef(x.rel)
		if asn != "" {
			ca["partnerAsn"] = asn
		}
		o["state"], ca["state"] = "PARTNER_REQUEST_RECEIVED", "PENDING_CUSTOMER"
		if ca["adminEnabled"] == true {
			o["state"], ca["state"], ca["operationalStatus"] = "ACTIVE", "ACTIVE", "OS_ACTIVE"
		}
		o["operationalStatus"] = ca["operationalStatus"]
		s.attachRouterLocked(cust, ca)
	}
	return o, nil
}

// patchAttachment applies a patch: its description, adminEnabled, mtu
// and (a provider's) bandwidth; activating a PENDING_CUSTOMER Partner
// attachment makes it, and its provider's, ACTIVE.
func patchAttachment(s *Server, x lbCtx, b, old obj) (obj, error) {
	o := obj{}
	for k, v := range old {
		if !lbFixed[k] && k != "name" && k != "kind" && k != "description" {
			o[k] = deepCopy(v)
		}
	}
	for _, k := range []string{"type", "router", "interconnect", "pairingKey", "vlanTag8021q", "edgeAvailabilityDomain", "encryption"} {
		if v, ok := b[k]; ok && v != nil && fmt.Sprint(v) != fmt.Sprint(old[k]) {
			// UNVERIFIED wording (re-read 2026-12-02).
			return nil, invalid("Invalid value for field 'resource.%s': it cannot be changed after the attachment is made.", k)
		}
	}
	if l := strsAny(b["ipsecInternalAddresses"]); len(l) > 0 && fmt.Sprint(l) != fmt.Sprint(strsAny(old["ipsecInternalAddresses"])) {
		// UNVERIFIED wording (re-read 2026-12-03).
		return nil, invalid("Invalid value for field 'resource.ipsecInternalAddresses': they cannot be changed after the attachment is made.")
	}
	if v, ok := b["mtu"].(float64); ok && str(old, "encryption") == "IPSEC" && v != 1440 {
		return nil, invalid("Invalid value for field 'resource.mtu': '%v'. An encrypted VLAN attachment's MTU is 1440.", v)
	}
	if v, ok := b["mtu"].(float64); ok {
		if v != 1440 && v != 1460 && v != 1500 && v != 8896 {
			return nil, invalid("Invalid value for field 'resource.mtu': '%v'. Must be one of 1440, 1460, 1500 or 8896.", v)
		}
		o["mtu"] = v
	}
	if bw := str(b, "bandwidth"); bw != "" && bw != str(old, "bandwidth") {
		if str(old, "type") == "PARTNER" {
			return nil, invalid("Invalid value for field 'resource.bandwidth': a PARTNER attachment's bandwidth is set by the service provider.")
		}
		if _, err := oneOf("resource.bandwidth", bw, "", bandwidths...); err != nil {
			return nil, err
		}
		o["bandwidth"] = bw
		if c := s.res[pairRel(str(old, "_customer"))]; c != nil {
			c["bandwidth"] = bw
		}
	}
	if v, ok := b["adminEnabled"].(bool); ok && str(old, "type") != "PARTNER_PROVIDER" {
		o["adminEnabled"] = v
		if str(old, "type") == "PARTNER" {
			prov := s.res[pairRel(str(old, "_provider"))]
			switch {
			case v && prov != nil:
				o["state"], o["operationalStatus"] = "ACTIVE", "OS_ACTIVE"
				prov["state"], prov["operationalStatus"] = "ACTIVE", "OS_ACTIVE"
			case !v && prov != nil:
				o["state"], o["operationalStatus"] = "PENDING_CUSTOMER", "OS_UNPROVISIONED"
				prov["state"], prov["operationalStatus"] = "PARTNER_REQUEST_RECEIVED", "OS_UNPROVISIONED"
			}
		}
	}
	return o, nil
}

// attachRouterLocked gives a Layer 3 Partner attachment's Cloud Router
// the interface and BGP peer Google configures for it
// (how-to/partner/activating-connections: "Google automatically
// configures the BGP session"; their auto-ia- names are UNVERIFIED (re-read 2026-12-02),
// 2026-12-02), managed by the attachment.
func (s *Server) attachRouterLocked(rel string, a obj) {
	r, ok := s.res[str(a, "router")]
	if !ok {
		return
	}
	name := lastSeg(rel)
	sfx := randHex(3)
	ifName := "auto-ia-if-" + name + "-" + sfx
	if len(ifName) > 63 {
		ifName = ifName[:63]
	}
	r["interfaces"] = append(sliceOf(r["interfaces"]), map[string]any{"name": ifName, "linkedInterconnectAttachment": rel,
		"ipRange": str(a, "cloudRouterIpAddress"), "ipVersion": "IPV4", "managementType": "MANAGED_BY_ATTACHMENT"})
	asn := str(a, "partnerAsn")
	if asn == "" {
		return
	}
	var pa float64
	fmt.Sscanf(asn, "%g", &pa)
	peerName := "auto-ia-bgp-" + name + "-" + sfx
	if len(peerName) > 63 {
		peerName = peerName[:63]
	}
	ip, peer := strings.Split(str(a, "cloudRouterIpAddress"), "/")[0], strings.Split(str(a, "customerRouterIpAddress"), "/")[0]
	r["bgpPeers"] = append(sliceOf(r["bgpPeers"]), map[string]any{"name": peerName, "interfaceName": ifName, "ipAddress": ip,
		"peerIpAddress": peer, "peerAsn": pa, "advertisedRoutePriority": float64(bgpDefaultPrio), "advertiseMode": "DEFAULT",
		"managementType": "MANAGED_BY_ATTACHMENT", "enable": "TRUE", "enableIpv4": true, "enableIpv6": false})
}

// attachmentDeleted ends the other side of a Partner attachment (its
// state DEFUNCT; UNVERIFIED, re-read 2026-12-02) and takes the interfaces and BGP
// peers its attachment manages off the router.
func attachmentDeleted(s *Server, o obj) {
	rel := str(o, "selfLink")
	for _, k := range []string{"_customer", "_provider"} {
		if other := s.res[pairRel(str(o, k))]; other != nil {
			other["state"], other["operationalStatus"] = "DEFUNCT", "OS_UNPROVISIONED"
		}
	}
	for _, rk := range s.sortedKeysLocked("/routers/") {
		r := s.res[rk]
		var ifs, peers []any
		gone := map[string]bool{}
		for _, e := range sliceOf(r["interfaces"]) {
			if str(objOf(e), "linkedInterconnectAttachment") == rel && str(objOf(e), "managementType") == "MANAGED_BY_ATTACHMENT" {
				gone[str(objOf(e), "name")] = true
				continue
			}
			ifs = append(ifs, e)
		}
		if len(gone) == 0 {
			continue
		}
		for _, e := range sliceOf(r["bgpPeers"]) {
			if !gone[str(objOf(e), "interfaceName")] {
				peers = append(peers, e)
			}
		}
		r["interfaces"], r["bgpPeers"] = ifs, peers
		if len(ifs) == 0 {
			delete(r, "interfaces")
		}
		if len(peers) == 0 {
			delete(r, "bgpPeers")
		}
	}
}

// newUUID is a random version 4 UUID, as a pairing key's first part.
func newUUID() string {
	h := randHex(16)
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

// pairRef is how a Partner attachment keeps the other side's name: not as
// a link, which would make each one "in use" by the other (lb.go).
func pairRef(rel string) string { return "pair:" + rel }

func pairRel(ref string) string { return strings.TrimPrefix(ref, "pair:") }
