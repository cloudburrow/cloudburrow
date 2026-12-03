package compute

import (
	"crypto/sha256"
	"encoding/base64"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// Cloud VPN (#2383): HA VPN gateways (vpnGateways), external (peer) VPN
// gateways, Classic VPN gateways (targetVpnGateways) and VPN tunnels, as
// the compute/v1 REST references of each collection and Cloud VPN's
// documentation (network-connectivity/docs/vpn/concepts/topologies,
// how-to/creating-ha-vpn2, how-to/checking-vpn-status, quotas; read
// 2026-12-02) describe them:
//
//   - an HA VPN gateway is in one region and network and has two
//     interfaces (0 and 1), each with an external IPv4 address Google
//     chooses. getStatus reports, for each peer gateway its tunnels reach,
//     whether the tunnels cover both interfaces (CONNECTION_REDUNDANCY_MET)
//     or not (CONNECTION_REDUNDANCY_NOT_MET, INCOMPLETE_TUNNELS_COVERAGE).
//   - an external VPN gateway is global and has one, two or four
//     interfaces, as its redundancyType says.
//   - a Classic VPN gateway is in one region and network; its address is
//     that of the ESP, UDP 500 and UDP 4500 forwarding rules that target
//     it (lbrules.go), which a tunnel of it needs.
//   - a tunnel is an HA one (vpnGateway, an interface, a peer HA VPN
//     gateway or an external one and its interface, a Cloud Router) or a
//     Classic one (targetVpnGateway, peerIp, traffic selectors), with IKE
//     version 1 or 2 and a shared secret, which is never returned
//     (sharedSecretHash is). Its status is computed whenever it is read
//     (vpnpath.go): two tunnels of this instance that name each other and
//     agree on the secret and the IKE version come up, and carry their
//     networks' traffic.
//
// Quotas (network-connectivity/docs/vpn/quotas, read 2026-12-02) are
// enforced per project and region: VPN_GATEWAYS (HA), TARGET_VPN_GATEWAYS
// (Classic) and VPN_TUNNELS (both kinds together), and EXTERNAL_VPN_GATEWAYS
// per project. Google publishes no default values (the console's Quotas
// page shows them), so the limits below are UNVERIFIED (re-read 2026-12-02).
const (
	quotaVPNGateways         = 15
	quotaTargetVPNGateways   = 15
	quotaVPNTunnels          = 50
	quotaExternalVPNGateways = 15
)

func init() {
	setLabels := map[string]func(*Server, lbCtx, obj, obj) (obj, error){"setLabels": setVPNLabels}
	registerLB(&lbColl{coll: "vpnGateways", kind: "compute#vpnGateway", regional: true, testIam: true,
		build: buildVPNGateway, noun: "vpnGateway", post: setLabels,
		get: map[string]func(*Server, lbCtx, obj, call) (obj, error){"getStatus": vpnGatewayStatus}})
	registerLB(&lbColl{coll: "externalVpnGateways", kind: "compute#externalVpnGateway", global: true, testIam: true,
		build: buildExternalVPNGateway, noun: "externalVpnGateway", post: setLabels})
	registerLB(&lbColl{coll: "targetVpnGateways", kind: "compute#targetVpnGateway", regional: true,
		build: buildTargetVPNGateway, decorate: decorateTargetVPNGateway, noun: "targetVpnGateway", post: setLabels})
	registerLB(&lbColl{coll: "vpnTunnels", kind: "compute#vpnTunnel", regional: true,
		build: buildVPNTunnel, decorate: decorateVPNTunnel, noun: "vpnTunnel", post: setLabels})
	for _, k := range []string{"vpnGateway", "targetVpnGateway", "peerExternalGateway", "peerGcpGateway", "router",
		"linkedVpnTunnel", "linkedInterconnectAttachment", "tunnels", "forwardingRules", "tunnelUrl", "interconnect",
		"interconnectAttachments", "interconnectAttachment", "location"} {
		linkKeys[k] = true
	}
}

// countIn is how many records of coll the scope ("global" or
// "regions/R") of project holds.
func (s *Server) countIn(project, scope, coll string) int {
	prefix := "projects/" + project + "/" + scope + "/" + coll + "/"
	n := 0
	for k := range s.res {
		if strings.HasPrefix(k, prefix) && !strings.Contains(k[len(prefix):], "/") {
			n++
		}
	}
	return n
}

// quotaError is Google's quotaExceeded error of metric in region ("" for
// a project-wide quota).
func quotaError(metric string, limit int, region string) error {
	where := "globally"
	if region != "" {
		where = "in region " + region
	}
	return errf(http.StatusForbidden, "quotaExceeded", "Quota '%s' exceeded.  Limit: %d.0 %s.", metric, limit, where)
}

// vpnLabels copies b's labels into o, checked, with their fingerprint.
func vpnLabels(o, b obj) error {
	if l := objOf(b["labels"]); len(l) > 0 {
		if err := checkLabels("resource.labels", l); err != nil {
			return err
		}
		o["labels"] = l
	}
	o["labelFingerprint"] = labelFingerprint(o["labels"])
	return nil
}

func setVPNLabels(s *Server, x lbCtx, o, b obj) (obj, error) {
	if fp := str(b, "labelFingerprint"); fp != str(o, "labelFingerprint") {
		return nil, errf(http.StatusPreconditionFailed, "conditionNotMet", "Labels fingerprint either invalid or resource labels have changed")
	}
	l := objOf(b["labels"])
	if err := checkLabels("labels", l); err != nil {
		return nil, err
	}
	return s.lbSet(x, o, "setLabels", func(nw obj) error {
		if len(l) > 0 {
			nw["labels"] = l
		} else {
			delete(nw, "labels")
		}
		nw["labelFingerprint"] = labelFingerprint(nw["labels"])
		return nil
	})
}

// vpnNetworkLocked is the network a gateway's body names.
func (s *Server) vpnNetworkLocked(x lbCtx, b obj) (string, error) {
	nw := str(b, "network")
	if nw == "" {
		return "", required("resource.network")
	}
	rel, ok := NetworkName(nw, x.project)
	if !ok {
		return "", invalid("Invalid value for field 'resource.network': '%s'. The URL is malformed.", nw)
	}
	if _, ok := s.res[rel]; !ok {
		return "", notFound(rel)
	}
	return rel, nil
}

// --- HA VPN gateways ---------------------------------------------------------

func buildVPNGateway(s *Server, x lbCtx, b, old obj) (obj, error) {
	if old == nil && s.countIn(x.project, x.scope, "vpnGateways") >= quotaVPNGateways {
		return nil, quotaError("VPN_GATEWAYS", quotaVPNGateways, x.region)
	}
	nw, err := s.vpnNetworkLocked(x, b)
	if err != nil {
		return nil, err
	}
	stack, err := oneOf("resource.stackType", str(b, "stackType"), "IPV4_ONLY", "IPV4_ONLY", "IPV4_IPV6", "IPV6_ONLY")
	if err != nil {
		return nil, err
	}
	ver, err := oneOf("resource.gatewayIpVersion", str(b, "gatewayIpVersion"), "IPV4", "IPV4", "IPV6")
	if err != nil {
		return nil, err
	}
	if stack != "IPV4_ONLY" || ver != "IPV4" {
		return nil, unimplemented("an HA VPN gateway of stack type %s and IP version %s: only IPV4_ONLY gateways are served (#2383)", stack, ver)
	}
	overIC := false
	for _, e := range sliceOf(b["vpnInterfaces"]) {
		if str(objOf(e), "interconnectAttachment") != "" {
			overIC = true
		}
	}
	var ifs []any
	if overIC {
		// HA VPN over Cloud Interconnect (#2419, interconnectipsec.go).
		if ifs, err = s.overInterconnectInterfacesLocked(x, nw, sliceOf(b["vpnInterfaces"])); err != nil {
			return nil, err
		}
	} else {
		ips, err := s.freeExternalNLocked(2)
		if err != nil {
			return nil, err
		}
		ifs = []any{obj{"id": 0.0, "ipAddress": ips[0]}, obj{"id": 1.0, "ipAddress": ips[1]}}
	}
	o := obj{"network": nw, "stackType": stack, "gatewayIpVersion": ver, "vpnInterfaces": ifs}
	if err := vpnLabels(o, b); err != nil {
		return nil, err
	}
	return o, nil
}

// vpnGatewayIPsLocked are the HA VPN gateways' interface addresses.
func (s *Server) vpnGatewayIPsLocked() map[string]bool {
	out := map[string]bool{}
	for k, o := range s.res {
		if strings.Contains(k, "/vpnGateways/") {
			for _, e := range sliceOf(o["vpnInterfaces"]) {
				out[str(objOf(e), "ipAddress")] = true
			}
		}
	}
	return out
}

// freeExternalNLocked are n unused addresses of the regional external pool.
func (s *Server) freeExternalNLocked(n int) ([]string, error) {
	used := s.natAutoIPsLocked()
	for ip := range s.vpnGatewayIPsLocked() {
		used[ip] = true
	}
	for k, a := range s.res {
		if strings.Contains(k, "/addresses/") {
			used[str(a, "address")] = true
		}
	}
	var out []string
	lo := ip4(regionalPool.IP)
	for v := lo + 1; v < lo+rangeSize(regionalPool)-1 && len(out) < n; v++ {
		if ip := fromU32(v).String(); !used[ip] {
			out = append(out, ip)
		}
	}
	if len(out) < n {
		return nil, errf(http.StatusForbidden, "quotaExceeded", "Quota 'IN_USE_ADDRESSES' exceeded: every local external address of %s is in use.", regionalPool)
	}
	return out, nil
}

// vpnGatewayStatus is getStatus: a connection per peer gateway the
// gateway's tunnels reach, its tunnels, and whether they cover both
// interfaces of the gateway and every interface of the peer.
func vpnGatewayStatus(s *Server, x lbCtx, o obj, c call) (obj, error) {
	type conn struct {
		peer     string
		external bool
		tunnels  []any
		local    map[int]bool
		remote   map[int]bool
	}
	conns := map[string]*conn{}
	var keys []string
	for _, k := range s.sortedKeysLocked("/vpnTunnels/") {
		t := s.res[k]
		if str(t, "vpnGateway") != x.rel {
			continue
		}
		peer, external := str(t, "peerGcpGateway"), false
		pi := numOr(t, "vpnGatewayInterface", 0)
		if peer == "" {
			peer, external = str(t, "peerExternalGateway"), true
			pi = numOr(t, "peerExternalGatewayInterface", 0)
		}
		cn := conns[peer]
		if cn == nil {
			cn = &conn{peer: peer, external: external, local: map[int]bool{}, remote: map[int]bool{}}
			conns[peer] = cn
			keys = append(keys, peer)
		}
		li := numOr(t, "vpnGatewayInterface", 0)
		cn.local[int(li)], cn.remote[int(pi)] = true, true
		cn.tunnels = append(cn.tunnels, obj{"localGatewayInterface": li, "peerGatewayInterface": pi, "tunnelUrl": k})
	}
	sort.Strings(keys)
	var out []any
	for _, k := range keys {
		cn := conns[k]
		want := 2
		if cn.external {
			want = len(sliceOf(s.res[cn.peer]["interfaces"]))
		}
		met := cn.local[0] && cn.local[1] && len(cn.remote) >= want
		st := obj{"state": "CONNECTION_REDUNDANCY_MET"}
		if !met {
			st = obj{"state": "CONNECTION_REDUNDANCY_NOT_MET", "unsatisfiedReason": "INCOMPLETE_TUNNELS_COVERAGE"}
		}
		vc := obj{"tunnels": cn.tunnels, "state": st}
		if cn.external {
			vc["peerExternalGateway"] = cn.peer
		} else {
			vc["peerGcpGateway"] = cn.peer
		}
		out = append(out, vc)
	}
	res := obj{}
	if len(out) > 0 {
		res["vpnConnections"] = out
	}
	return obj{"result": res}, nil
}

// sortedKeysLocked are the keys of s.res that contain coll ("/vpnTunnels/"),
// sorted.
func (s *Server) sortedKeysLocked(coll string) []string {
	var out []string
	for k := range s.res {
		if strings.Contains(k, coll) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// --- External VPN gateways ---------------------------------------------------

// externalInterfaces is how many interfaces each redundancy type has.
var externalInterfaces = map[string]int{"SINGLE_IP_INTERNALLY_REDUNDANT": 1, "TWO_IPS_REDUNDANCY": 2, "FOUR_IPS_REDUNDANCY": 4}

func buildExternalVPNGateway(s *Server, x lbCtx, b, old obj) (obj, error) {
	if old == nil && s.countIn(x.project, "global", "externalVpnGateways") >= quotaExternalVPNGateways {
		return nil, quotaError("EXTERNAL_VPN_GATEWAYS", quotaExternalVPNGateways, "")
	}
	rt := str(b, "redundancyType")
	want, ok := externalInterfaces[rt]
	if rt == "" {
		return nil, required("resource.redundancyType")
	}
	if !ok {
		return nil, invalid("Invalid value for field 'resource.redundancyType': '%s'. Must be one of [FOUR_IPS_REDUNDANCY, SINGLE_IP_INTERNALLY_REDUNDANT, TWO_IPS_REDUNDANCY]", rt)
	}
	l := sliceOf(b["interfaces"])
	if len(l) != want {
		// UNVERIFIED wording (re-read 2026-12-02).
		return nil, invalid("Invalid value for field 'resource.interfaces': an external VPN gateway of redundancy type %s has exactly %d interface(s), got %d.", rt, want, len(l))
	}
	var ifs []any
	seen := map[int]bool{}
	for i, e := range l {
		m := objOf(e)
		f := "resource.interfaces[" + strconv.Itoa(i) + "]"
		id := int(numOr(m, "id", 0))
		if id < 0 || id >= want || seen[id] {
			return nil, invalid("Invalid value for field '%s.id': '%d'. Interface IDs are 0 to %d, each used once.", f, id, want-1)
		}
		seen[id] = true
		io := obj{"id": float64(id)}
		ip, ip6 := str(m, "ipAddress"), str(m, "ipv6Address")
		if ip == "" && ip6 == "" {
			return nil, required(f + ".ipAddress")
		}
		if ip != "" {
			p := net.ParseIP(ip)
			if p == nil || p.To4() == nil {
				return nil, invalid("Invalid value for field '%s.ipAddress': '%s'. Must be a valid IPv4 address.", f, ip)
			}
			io["ipAddress"] = p.String()
		}
		if ip6 != "" {
			p := net.ParseIP(ip6)
			if p == nil || p.To4() != nil {
				return nil, invalid("Invalid value for field '%s.ipv6Address': '%s'. Must be a valid IPv6 address.", f, ip6)
			}
			io["ipv6Address"] = p.String()
		}
		ifs = append(ifs, io)
	}
	sort.Slice(ifs, func(i, j int) bool { return numOr(objOf(ifs[i]), "id", 0) < numOr(objOf(ifs[j]), "id", 0) })
	o := obj{"redundancyType": rt, "interfaces": ifs}
	if err := vpnLabels(o, b); err != nil {
		return nil, err
	}
	return o, nil
}

// --- Classic VPN gateways ----------------------------------------------------

func buildTargetVPNGateway(s *Server, x lbCtx, b, old obj) (obj, error) {
	if old == nil && s.countIn(x.project, x.scope, "targetVpnGateways") >= quotaTargetVPNGateways {
		return nil, quotaError("TARGET_VPN_GATEWAYS", quotaTargetVPNGateways, x.region)
	}
	nw, err := s.vpnNetworkLocked(x, b)
	if err != nil {
		return nil, err
	}
	o := obj{"network": nw, "status": "READY"}
	if err := vpnLabels(o, b); err != nil {
		return nil, err
	}
	return o, nil
}

// decorateTargetVPNGateway adds the tunnels and forwarding rules that use
// the gateway.
func decorateTargetVPNGateway(s *Server, o obj) obj {
	rel := str(o, "selfLink")
	var tunnels, rules []string
	for k, v := range s.res {
		switch {
		case strings.Contains(k, "/vpnTunnels/") && str(v, "targetVpnGateway") == rel:
			tunnels = append(tunnels, k)
		case strings.Contains(k, "/forwardingRules/") && Rel(str(v, "target"), "") == rel:
			rules = append(rules, k)
		}
	}
	sort.Strings(tunnels)
	sort.Strings(rules)
	if len(tunnels) > 0 {
		o["tunnels"] = toAny(tunnels)
	}
	if len(rules) > 0 {
		o["forwardingRules"] = toAny(rules)
	}
	return o
}

// classicGatewayIPLocked is a Classic VPN gateway's address: the one its
// ESP, UDP 500 and UDP 4500 forwarding rules share, "" until it has all
// three (network-connectivity/docs/vpn/how-to/creating-static-vpns, read
// 2026-12-02).
func (s *Server) classicGatewayIPLocked(gw string) string {
	have := map[string]map[string]bool{}
	for k, r := range s.res {
		if !strings.Contains(k, "/forwardingRules/") || Rel(str(r, "target"), "") != gw {
			continue
		}
		ip := str(r, "IPAddress")
		if have[ip] == nil {
			have[ip] = map[string]bool{}
		}
		switch p := str(r, "IPProtocol"); {
		case p == "ESP":
			have[ip]["esp"] = true
		case p == "UDP" && ruleHasPort(r, 500):
			have[ip]["500"] = true
		case p == "UDP" && ruleHasPort(r, 4500):
			have[ip]["4500"] = true
		}
	}
	var ips []string
	for ip, m := range have {
		if m["esp"] && m["500"] && m["4500"] {
			ips = append(ips, ip)
		}
	}
	sort.Strings(ips)
	if len(ips) == 0 {
		return ""
	}
	return ips[0]
}

// ruleHasPort is whether a forwarding rule's ports include port.
func ruleHasPort(r obj, port int) bool {
	for _, p := range rulePorts(r) {
		if p == port {
			return true
		}
	}
	return false
}

// --- VPN tunnels -------------------------------------------------------------

// secretHash is a shared secret's sharedSecretHash. Google's hash
// function is not documented (UNVERIFIED, re-read 2026-12-02); this one is
// SHA-256, base64.
func secretHash(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return base64.RawURLEncoding.EncodeToString(h[:18])
}

func buildVPNTunnel(s *Server, x lbCtx, b, old obj) (obj, error) {
	if old == nil && s.countIn(x.project, x.scope, "vpnTunnels") >= quotaVPNTunnels {
		return nil, quotaError("VPN_TUNNELS", quotaVPNTunnels, x.region)
	}
	ha, classic := str(b, "vpnGateway"), str(b, "targetVpnGateway")
	if (ha == "") == (classic == "") {
		return nil, invalid("Invalid value for field 'resource': ''. Exactly one of vpnGateway and targetVpnGateway must be set.")
	}
	secret := str(b, "sharedSecret")
	if secret == "" {
		return nil, required("resource.sharedSecret")
	}
	ike := numOr(b, "ikeVersion", 2)
	if ike != 1 && ike != 2 {
		return nil, invalid("Invalid value for field 'resource.ikeVersion': '%v'. Must be 1 or 2.", b["ikeVersion"])
	}
	o := obj{"ikeVersion": ike, "_sharedSecret": secret, "sharedSecretHash": secretHash(secret)}
	if cs := objOf(b["cipherSuite"]); len(cs) > 0 {
		o["cipherSuite"] = cs
	}
	if err := vpnLabels(o, b); err != nil {
		return nil, err
	}
	var network string
	if ha != "" {
		rel, gw, err := s.lbRef(x, "resource.vpnGateway", ha, "vpnGateways")
		if err != nil {
			return nil, err
		}
		if scopeOf(rel) != x.scope {
			return nil, invalid("Invalid value for field 'resource.vpnGateway': '%s'. The VPN gateway must be in region '%s'.", ha, x.region)
		}
		network = str(gw, "network")
		for _, k := range []string{"peerIp", "localTrafficSelector", "remoteTrafficSelector"} {
			if b[k] != nil && !(k != "peerIp" && len(sliceOf(b[k])) == 0) {
				// UNVERIFIED wording (re-read 2026-12-02): the reference says peerIp
				// is settable only for Classic VPN tunnels and the traffic
				// selectors are output only for HA VPN.
				return nil, invalid("Invalid value for field 'resource.%s': %s is set only on a Classic VPN tunnel.", k, k)
			}
		}
		iface := numOr(b, "vpnGatewayInterface", 0)
		if iface != 0 && iface != 1 {
			return nil, invalid("Invalid value for field 'resource.vpnGatewayInterface': '%v'. Must be 0 or 1.", b["vpnGatewayInterface"])
		}
		o["vpnGateway"], o["vpnGatewayInterface"] = rel, iface
		ext, gcp := str(b, "peerExternalGateway"), str(b, "peerGcpGateway")
		switch {
		case ext != "" && gcp != "":
			return nil, invalid("Invalid value for field 'resource.peerGcpGateway': '%s'. Only one of peerExternalGateway and peerGcpGateway may be set.", gcp)
		case ext == "" && gcp == "":
			return nil, required("resource.peerExternalGateway")
		case ext != "":
			erel := Rel(ext, x.project)
			if !strings.Contains(erel, "/") {
				erel = "projects/" + x.project + "/global/externalVpnGateways/" + erel
			}
			eg, ok := s.res[erel]
			if !ok || !strings.Contains(erel, "/global/externalVpnGateways/") {
				return nil, notFound(erel)
			}
			pi := numOr(b, "peerExternalGatewayInterface", 0)
			n := len(sliceOf(eg["interfaces"]))
			if pi < 0 || int(pi) >= n {
				return nil, invalid("Invalid value for field 'resource.peerExternalGatewayInterface': '%v'. The external VPN gateway has interfaces 0 to %d.", pi, n-1)
			}
			o["peerExternalGateway"], o["peerExternalGatewayInterface"] = erel, pi
			for _, e := range sliceOf(eg["interfaces"]) {
				if numOr(objOf(e), "id", 0) == pi {
					o["peerIp"] = str(objOf(e), "ipAddress")
				}
			}
		default:
			grel := Rel(gcp, x.project)
			if !strings.Contains(grel, "/") {
				grel = "projects/" + x.project + "/" + x.scope + "/vpnGateways/" + grel
			}
			pg, ok := s.res[grel]
			if !ok || !strings.Contains(grel, "/vpnGateways/") {
				return nil, notFound(grel)
			}
			if grel == rel {
				return nil, invalid("Invalid value for field 'resource.peerGcpGateway': '%s'. A tunnel cannot connect a gateway to itself.", gcp)
			}
			o["peerGcpGateway"] = grel
			for _, e := range sliceOf(pg["vpnInterfaces"]) {
				if numOr(objOf(e), "id", 0) == iface {
					o["peerIp"] = str(objOf(e), "ipAddress")
				}
			}
		}
		if str(b, "router") == "" {
			// HA VPN supports dynamic routing only (concepts/topologies).
			return nil, required("resource.router")
		}
		o["localTrafficSelector"], o["remoteTrafficSelector"] = []any{"0.0.0.0/0"}, []any{"0.0.0.0/0"}
	} else {
		rel, gw, err := s.lbRef(x, "resource.targetVpnGateway", classic, "targetVpnGateways")
		if err != nil {
			return nil, err
		}
		if scopeOf(rel) != x.scope {
			return nil, invalid("Invalid value for field 'resource.targetVpnGateway': '%s'. The VPN gateway must be in region '%s'.", classic, x.region)
		}
		network = str(gw, "network")
		for _, k := range []string{"peerExternalGateway", "peerGcpGateway", "vpnGatewayInterface", "peerExternalGatewayInterface"} {
			if b[k] != nil {
				return nil, invalid("Invalid value for field 'resource.%s': %s is set only on an HA VPN tunnel.", k, k)
			}
		}
		o["targetVpnGateway"] = rel
		pip := net.ParseIP(str(b, "peerIp")).To4()
		if str(b, "peerIp") == "" {
			return nil, required("resource.peerIp")
		}
		if pip == nil {
			return nil, invalid("Invalid value for field 'resource.peerIp': '%s'. Must be a valid IPv4 address.", str(b, "peerIp"))
		}
		o["peerIp"] = pip.String()
		for _, k := range []string{"localTrafficSelector", "remoteTrafficSelector"} {
			l := strsAny(b[k])
			if len(l) == 0 {
				// A route-based tunnel's selectors (UNVERIFIED default,
				// re-read 2026-12-02: gcloud sends 0.0.0.0/0).
				l = []string{"0.0.0.0/0"}
			}
			for i, c := range l {
				n, ok := ParseCIDR(c)
				if !ok {
					return nil, invalid("Invalid value for field 'resource.%s[%d]': '%s'. Must be a valid IPv4 CIDR range.", k, i, c)
				}
				l[i] = n.String()
			}
			o[k] = toAny(l)
		}
	}
	if rt := str(b, "router"); rt != "" {
		rrel, r, err := s.lbRef(x, "resource.router", rt, "routers")
		if err != nil {
			return nil, err
		}
		if scopeOf(rrel) != x.scope || str(r, "network") != network {
			return nil, invalid("Invalid value for field 'resource.router': '%s'. The router must be in the tunnel's region and its gateway's network.", rt)
		}
		if encryptedRouter(r) {
			// "You cannot use the encrypted Cloud Router used for the Cloud
			// Interconnect tier" (#2419); UNVERIFIED wording (re-read 2026-12-03).
			return nil, invalid("Invalid value for field 'resource.router': '%s'. The router is dedicated to encrypted VLAN attachments: a VPN tunnel cannot use it.", rt)
		}
		o["router"] = rrel
	}
	o["status"], o["detailedStatus"] = "ALLOCATING_RESOURCES", detailAllocating
	o["_created"] = s.opts.Now().UnixMilli()
	return o, nil
}

// decorateVPNTunnel sets a tunnel's status and detailedStatus as they are
// now (vpnpath.go).
func decorateVPNTunnel(s *Server, o obj) obj {
	st := s.tunnelStateLocked(str(o, "selfLink"), o)
	o["status"], o["detailedStatus"] = st.status, st.detail
	return o
}
