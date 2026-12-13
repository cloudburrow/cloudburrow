package compute

import (
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
)

// Load-balancing forwarding rules (#2153), as
// https://docs.cloud.google.com/load-balancing/docs/forwarding-rule-concepts
// and the forwardingRules and globalForwardingRules REST references
// describe them (read 2026-11-22): a rule with a load balancing scheme
// sends its address and ports to a target proxy, a target pool, a target
// instance, or (a passthrough Network Load Balancer) a regional backend
// service.
//
// Private Service Connect forwarding rules (no scheme; a service
// attachment or a Google API bundle as target) are not handled here: the
// Private Service Connect code serves them (psc.go), and this file takes
// only requests that are load balancing's, and records it made (_lb), so
// both live in the one forwardingRules collection.
//
// Here a rule's address is CloudBurrow's networking model's: an external
// proxy rule's ephemeral IPAddress is 127.0.0.1, as a VM's external IP is
// (a reserved address keeps its own); a regional external passthrough
// rule's is an address of its own from the regional external pool
// (203.0.113.0/24, #2365 round 5); an internal rule's is chosen in its
// subnetwork. Each port of the rule is listened on at 127.0.0.1, on a port
// this machine chooses, named in cloudburrowAddress (the first port) and
// cloudburrowAddresses (every port, PORT=HOST:PORT), as an instance's SSH
// port is in cloudburrowSshAddress.

var lbTargetColls = []string{"targetHttpProxies", "targetHttpsProxies", "targetTcpProxies", "targetSslProxies", "targetPools",
	"targetInstances", "targetGrpcProxies", "targetVpnGateways"}

// maxRulePorts is how many ports of one rule are listened on.
const maxRulePorts = 64

// isLBRuleBody is whether an insert is load balancing's.
func isLBRuleBody(b obj) bool {
	if str(b, "loadBalancingScheme") != "" || str(b, "backendService") != "" {
		return true
	}
	t := Rel(str(b, "target"), "")
	for _, c := range lbTargetColls {
		if strings.Contains(t, "/"+c+"/") {
			return true
		}
	}
	return false
}

// lbForwardingRules takes the forwardingRules calls that are load
// balancing's; ok is false for the rest (Private Service Connect).
func (s *Server) lbForwardingRules(c call, x lbCtx, rest []string) (obj, error, bool) {
	coll := x.collRel()
	switch {
	case len(rest) == 1 && c.method == http.MethodPost && isLBRuleBody(c.body):
		out, err := s.insertLBRule(x, norm(c.body))
		return out, err, true
	case len(rest) >= 2:
		x.rel = coll + "/" + rest[1]
		o, ok := s.res[x.rel]
		// A Private Service Connect endpoint's calls, its patch and
		// setTarget among them, are pscupdate.go's (#2140).
		if !ok || o["_lb"] != true {
			return nil, nil, false
		}
		switch {
		case len(rest) == 2 && c.method == http.MethodDelete:
			out, err := s.deleteLBRule(x, o)
			return out, err, true
		case len(rest) == 2 && c.method == http.MethodPatch:
			out, err := s.patchLBRule(x, o, norm(c.body))
			return out, err, true
		case len(rest) == 3 && c.method == http.MethodPost && rest[2] == "setTarget":
			out, err := s.setLBRuleTarget(x, o, norm(c.body))
			return out, err, true
		}
	}
	return nil, nil, false
}

// ruleTarget checks a rule's target (or backendService) against its scope
// and scheme, and returns its relative name.
func (s *Server) ruleTargetLocked(x lbCtx, scheme string, b obj) (target, bs string, err error) {
	t, svc := str(b, "target"), str(b, "backendService")
	if (t == "") == (svc == "") {
		return "", "", invalid("Invalid value for field 'resource': ''. Exactly one of target or backendService must be set.")
	}
	if svc != "" {
		if x.region == "" {
			return "", "", invalid("Invalid value for field 'resource.backendService': '%s'. Only a regional forwarding rule can have a backend service.", svc)
		}
		rel, o, err := s.lbRef(x, "resource.backendService", svc, "backendServices")
		if err != nil {
			return "", "", err
		}
		if scopeOf(rel) != x.scope {
			return "", "", invalid("Invalid value for field 'resource.backendService': '%s'. The backend service must be in region '%s'.", svc, x.region)
		}
		if bsc := str(o, "loadBalancingScheme"); bsc != scheme || (scheme != "INTERNAL" && scheme != "EXTERNAL") {
			return "", "", invalid("Invalid value for field 'resource.backendService': '%s'. A forwarding rule of scheme %s cannot use a backend service of scheme %s.", svc, scheme, bsc)
		}
		return "", rel, nil
	}
	rel := Rel(t, x.project)
	if !strings.HasPrefix(rel, "projects/") {
		return "", "", invalid("Invalid value for field 'resource.target': '%s'. The URL is malformed.", t)
	}
	parts := strings.Split(rel, "/")
	coll := parts[len(parts)-2]
	switch coll {
	case "targetGrpcProxies":
		if x.region != "" || scheme != "INTERNAL_SELF_MANAGED" {
			return "", "", invalid("Invalid value for field 'resource.target': '%s'. A target gRPC proxy is the target of a global forwarding rule of the INTERNAL_SELF_MANAGED load balancing scheme.", t)
		}
		to, ok := s.res[rel]
		if !ok {
			return "", "", notFound(rel)
		}
		if err := s.checkRuleSchemesLocked(rel, scheme, str(to, "urlMap")); err != nil {
			return "", "", err
		}
		return rel, "", nil
	case "targetVpnGateways":
		// Classic VPN's ESP, UDP 500 and UDP 4500 rules (#2383, vpn.go):
		// regional, EXTERNAL, of the gateway's region.
		if _, ok := s.res[rel]; !ok {
			return "", "", notFound(rel)
		}
		if x.region == "" || regionOfScope(scopeOf(rel)) != x.region {
			return "", "", invalid("Invalid value for field 'resource.target': '%s'. The target VPN gateway must be in the forwarding rule's region.", t)
		}
		if scheme != "EXTERNAL" {
			return "", "", invalid("Invalid value for field 'resource.loadBalancingScheme': '%s'. A target VPN gateway's forwarding rule is EXTERNAL.", scheme)
		}
		if str(b, "IPAddress") == "" {
			// Its three rules share the gateway's reserved static address
			// (vpn/docs/how-to/creating-static-vpns; UNVERIFIED wording,
			// re-read 2026-12-02).
			return "", "", required("resource.IPAddress")
		}
		return rel, "", nil
	}
	to, ok := s.res[rel]
	if !ok {
		return "", "", notFound(rel)
	}
	tscope := scopeOf(rel)
	switch coll {
	case "targetInstances":
		if x.region == "" || regionOfScope(tscope) != x.region {
			return "", "", invalid("Invalid value for field 'resource.target': '%s'. The target instance must be in region '%s'.", t, x.region)
		}
		if scheme != "EXTERNAL" && scheme != "INTERNAL" {
			return "", "", invalid("Invalid value for field 'resource.loadBalancingScheme': '%s'. A target instance's forwarding rule is EXTERNAL or INTERNAL.", scheme)
		}
		return rel, "", nil
	case "targetPools":
		if tscope != x.scope {
			return "", "", invalid("Invalid value for field 'resource.target': '%s'. The target pool must be in region '%s'.", t, x.region)
		}
		if scheme != "EXTERNAL" {
			return "", "", invalid("Invalid value for field 'resource.loadBalancingScheme': '%s'. A target pool's forwarding rule is EXTERNAL.", scheme)
		}
		return rel, "", nil
	}
	if tscope != x.scope {
		return "", "", invalid("Invalid value for field 'resource.target': '%s'. The target proxy must be in the forwarding rule's scope (%s).", t, x.scope)
	}
	if err := s.checkRuleSchemesLocked(rel, scheme, str(to, "urlMap")); err != nil {
		return "", "", err
	}
	if svc := str(to, "service"); svc != "" {
		if bsc := str(s.res[svc], "loadBalancingScheme"); bsc != scheme {
			return "", "", invalid("Invalid value for field 'resource.target': '%s'. A forwarding rule of scheme %s cannot use a backend service of scheme %s.", t, scheme, bsc)
		}
	}
	return rel, "", nil
}

// checkRuleSchemesLocked checks that a URL map's backend services have
// the scheme of the rules that use proxy (scheme "", every rule that
// targets proxy).
func (s *Server) checkRuleSchemesLocked(proxy, scheme, urlMap string) error {
	if urlMap == "" {
		return nil
	}
	schemes := []string{scheme}
	if scheme == "" {
		schemes = nil
		for _, o := range s.res {
			if o["_lb"] == true && str(o, "target") == proxy {
				schemes = append(schemes, str(o, "loadBalancingScheme"))
			}
		}
	}
	for _, svc := range urlMapServices(s.res[urlMap]) {
		bo := s.res[svc]
		if str(bo, "kind") == "compute#backendBucket" {
			for _, sc := range schemes {
				if sc != "EXTERNAL" && sc != "EXTERNAL_MANAGED" {
					return invalid("Invalid value for field 'resource.target': '%s'. A backend bucket serves only external Application Load Balancers.", proxy)
				}
			}
			continue
		}
		for _, sc := range schemes {
			if bsc := str(bo, "loadBalancingScheme"); bsc != sc {
				return invalid("Invalid value for field 'resource.target': '%s'. A forwarding rule of scheme %s cannot use backend service '%s' of scheme %s.", proxy, sc, svc, bsc)
			}
		}
	}
	return nil
}

// parseRulePorts are a rule's ports, from portRange or ports; nil for
// every port.
func parseRulePorts(b obj) ([]int, string, error) {
	pr, ports := str(b, "portRange"), strs(b, "ports")
	if pr != "" && len(ports) > 0 {
		return nil, "", invalid("Invalid value for field 'resource.ports': ''. Only one of portRange and ports can be set.")
	}
	if b["allPorts"] == true {
		if pr != "" || len(ports) > 0 {
			return nil, "", invalid("Invalid value for field 'resource.allPorts': 'true'. allPorts cannot be set with portRange or ports.")
		}
		return nil, "", nil
	}
	parse := func(field, v string) (int, error) {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			return 0, invalid("Invalid value for field '%s': '%s'. Must be a port between 1 and 65535.", field, v)
		}
		return n, nil
	}
	if pr != "" {
		lo, hi := pr, pr
		if i := strings.Index(pr, "-"); i >= 0 {
			lo, hi = pr[:i], pr[i+1:]
		}
		a, err := parse("resource.portRange", lo)
		if err != nil {
			return nil, "", err
		}
		z, err := parse("resource.portRange", hi)
		if err != nil {
			return nil, "", err
		}
		if z < a {
			return nil, "", invalid("Invalid value for field 'resource.portRange': '%s'. The range is empty.", pr)
		}
		var out []int
		for p := a; p <= z; p++ {
			out = append(out, p)
		}
		return out, strconv.Itoa(a) + "-" + strconv.Itoa(z), nil
	}
	if len(ports) > 5 {
		return nil, "", invalid("Invalid value for field 'resource.ports': ''. At most 5 ports can be given; use portRange or allPorts.")
	}
	var out []int
	for i, v := range ports {
		n, err := parse("resource.ports["+strconv.Itoa(i)+"]", v)
		if err != nil {
			return nil, "", err
		}
		out = append(out, n)
	}
	return out, "", nil
}

func (s *Server) insertLBRule(x lbCtx, b obj) (obj, error) {
	name := str(b, "name")
	if err := checkName("resource.name", name); err != nil {
		return nil, err
	}
	x.rel = x.collRel() + "/" + name
	if _, ok := s.res[x.rel]; ok {
		return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' already exists", x.rel)
	}
	scheme, err := oneOf("resource.loadBalancingScheme", str(b, "loadBalancingScheme"), "EXTERNAL", bsSchemes...)
	if err != nil {
		return nil, err
	}
	if x.region == "" && scheme == "INTERNAL" {
		return nil, invalid("Invalid value for field 'resource.loadBalancingScheme': 'INTERNAL'. A global forwarding rule cannot have the INTERNAL load balancing scheme.")
	}
	target, bs, err := s.ruleTargetLocked(x, scheme, b)
	if err != nil {
		return nil, err
	}
	o := obj{"kind": "compute#forwardingRule", "name": name, "selfLink": x.rel, "loadBalancingScheme": scheme, "_lb": true,
		"fingerprint": newFingerprint()}
	if target != "" {
		o["target"] = target
	} else {
		o["backendService"] = bs
	}
	proxy := target != "" && (strings.Contains(target, "/targetHttp") || strings.Contains(target, "/targetTcpProxies/") || strings.Contains(target, "/targetSslProxies/"))
	proto := str(b, "IPProtocol")
	if proto == "" {
		proto = "TCP"
	}
	proto, err = oneOf("resource.IPProtocol", proto, "TCP", "TCP", "UDP", "ESP", "AH", "SCTP", "ICMP", "L3_DEFAULT")
	if err != nil {
		return nil, err
	}
	if proxy && proto != "TCP" {
		return nil, invalid("Invalid value for field 'resource.IPProtocol': '%s'. A forwarding rule of a proxy load balancer uses TCP.", proto)
	}
	o["IPProtocol"] = proto
	ports, pr, err := parseRulePorts(b)
	if err != nil {
		return nil, err
	}
	if proxy {
		if len(ports) == 0 {
			return nil, invalid("Invalid value for field 'resource.portRange': ''. A forwarding rule of a proxy load balancer needs a port.")
		}
		if len(ports) != 1 {
			return nil, invalid("Invalid value for field 'resource.portRange': '%s'. A forwarding rule of a proxy load balancer has a single port.", pr)
		}
	}
	switch {
	case pr != "":
		o["portRange"] = pr
	case len(ports) > 0:
		var l []any
		for _, p := range ports {
			l = append(l, strconv.Itoa(p))
		}
		o["ports"] = l
	case b["allPorts"] == true:
		o["allPorts"] = true
	}
	tier, err := oneOf("resource.networkTier", str(b, "networkTier"), "PREMIUM", "PREMIUM", "STANDARD")
	if err != nil {
		return nil, err
	}
	if tier == "STANDARD" && x.region == "" {
		return nil, invalid("Invalid value for field 'resource.networkTier': 'STANDARD'. A global forwarding rule must be in the Premium network tier.")
	}
	internal := strings.HasPrefix(scheme, "INTERNAL")
	if !internal {
		o["networkTier"] = tier
	}
	if x.region != "" {
		o["region"] = "projects/" + x.project + "/regions/" + x.region
	}
	// The network, and for regional managed proxies the proxy-only subnet
	// (load-balancing/docs/proxy-only-subnets: "you must create a
	// proxy-only subnet ... before you create the forwarding rule").
	if nw := str(b, "network"); nw != "" || internal || (x.region != "" && scheme == "EXTERNAL_MANAGED") {
		if nw == "" {
			nw = "global/networks/default"
		}
		rel, _ := NetworkName(nw, x.project)
		if _, ok := s.res[rel]; !ok {
			return nil, notFound(rel)
		}
		o["network"] = rel
		if x.region != "" && (scheme == "INTERNAL_MANAGED" || scheme == "EXTERNAL_MANAGED") && !s.hasProxyOnlySubnetLocked(rel, x.region) {
			return nil, invalid("Invalid value for field 'resource.target': '%s'. An active proxy-only subnetwork (purpose REGIONAL_MANAGED_PROXY) is required in the same region and VPC network as the forwarding rule.", str(b, "target"))
		}
	}
	if scheme == "INTERNAL" {
		if err := s.internalRuleQuotaLocked(x.project, str(o, "network")); err != nil {
			return nil, err
		}
	}
	if v, ok := b["allowGlobalAccess"].(bool); ok && v {
		if !internal {
			return nil, invalid("Invalid value for field 'resource.allowGlobalAccess': 'true'. Global access is for internal load balancers.")
		}
		o["allowGlobalAccess"] = true
	}
	if v, ok := b["isMirroringCollector"].(bool); ok && v {
		// Packet Mirroring's collector (#2562): "an internal forwarding
		// rule (loadBalancingScheme=INTERNAL)" of a backend service; it
		// takes mirrored traffic only.
		if scheme != "INTERNAL" || bs == "" {
			return nil, invalid("Invalid value for field 'resource.isMirroringCollector': 'true'. Only an internal passthrough load balancer's forwarding rule (loadBalancingScheme INTERNAL, with a backend service) can be a packet mirroring collector.")
		}
		o["isMirroringCollector"] = true
	}
	copyFields(o, b, "sourceIpRanges", "description", "metadataFilters")
	if l, ok := b["labels"].(map[string]any); ok && len(l) > 0 {
		o["labels"] = l
	}
	o["labelFingerprint"] = labelFingerprint(o["labels"])
	if err := s.ruleIPVersionLocked(x, b, o, internal); err != nil {
		return nil, err
	}
	if err := s.ruleAddressLocked(x, b, o, internal, ports); err != nil {
		return nil, err
	}
	if sl := str(b, "serviceLabel"); sl != "" {
		if !internal || x.region == "" {
			return nil, invalid("Invalid value for field 'resource.serviceLabel': '%s'. A service label is for regional internal forwarding rules.", sl)
		}
		if !namedPortRE.MatchString(sl) {
			return nil, invalid("Invalid value for field 'resource.serviceLabel': '%s'. Must be a match of regex '[a-z]([-a-z0-9]{0,61}[a-z0-9])?'", sl)
		}
		layer := "il4"
		if scheme == "INTERNAL_MANAGED" {
			layer = "il7"
		}
		o["serviceLabel"] = sl
		o["serviceName"] = sl + "." + name + "." + layer + "." + x.region + ".lb." + x.project + ".internal"
	}
	// Service Directory (#2357, sdregister.go), at the rule's address.
	if err := s.lbRegisterLocked(x, b, o); err != nil {
		return nil, err
	}
	o["id"], o["creationTimestamp"] = newID(), s.stamp()
	s.res[x.rel] = norm(o)
	if a, ok := s.res[str(o, "_address")]; ok {
		a["status"] = "IN_USE"
		a["users"] = toAny(append(strs(a, "users"), x.rel))
	}
	s.lbListenLocked(x.rel)
	return s.done(x.project, x.scope, "insert", x.rel, s.res[x.rel]["id"])
}

// hasProxyOnlySubnetLocked is whether network has an active proxy-only
// subnet in region.
func (s *Server) hasProxyOnlySubnetLocked(network, region string) bool {
	for k, o := range s.res {
		if strings.Contains(k, "/regions/"+region+"/subnetworks/") && str(o, "network") == network &&
			str(o, "purpose") == "REGIONAL_MANAGED_PROXY" && str(o, "role") != "BACKUP" {
			return true
		}
	}
	return false
}

// ruleAddressLocked sets a rule's IPAddress: a reserved address (its IP,
// name or link), or an ephemeral one.
func (s *Server) ruleAddressLocked(x lbCtx, b, o obj, internal bool, ports []int) error {
	if x.region != "" && str(o, "ipVersion") == "IPV6" {
		return s.ruleIPv6Locked(x, b, o, internal, ports)
	}
	ref := str(b, "IPAddress")
	scope := x.scope
	if str(o, "loadBalancingScheme") == "INTERNAL_SELF_MANAGED" && strings.Contains(str(o, "target"), "/targetGrpcProxies/") {
		// Proxyless gRPC's rule: 0.0.0.0, its clients' xDS matching by
		// port alone (proxyless-overview).
		if ref != "" && ref != "0.0.0.0" {
			return invalid("Invalid value for field 'resource.IPAddress': '%s'. A forwarding rule of a target gRPC proxy must have the address 0.0.0.0.", ref)
		}
		o["IPAddress"] = "0.0.0.0"
		return nil
	}
	var addrRel string
	if ref != "" && net.ParseIP(ref) == nil {
		addrRel = Rel(ref, x.project)
		if !strings.Contains(addrRel, "/") {
			addrRel = "projects/" + x.project + "/" + scope + "/addresses/" + ref
		}
		if _, ok := s.res[addrRel]; !ok {
			return notFound(addrRel)
		}
	} else if ref != "" {
		for k, a := range s.res {
			if strings.HasPrefix(k, "projects/"+x.project+"/"+scope+"/addresses/") && str(a, "address") == ref {
				addrRel = k
			}
		}
		// An internal rule may name any free address of its subnet
		// (#2510), below.
		if addrRel == "" && !internal && ref != "127.0.0.1" {
			return invalid("Invalid value for field 'resource.IPAddress': '%s'. The address must be reserved first, or left unset for an ephemeral one.", ref)
		}
	}
	if addrRel != "" {
		a := s.res[addrRel]
		if scopeOf(addrRel) != scope {
			return invalid("Invalid value for field 'resource.IPAddress': '%s'. The address must be in the forwarding rule's scope (%s).", ref, scope)
		}
		if typ := str(a, "addressType"); (typ == "INTERNAL") != internal {
			return invalid("Invalid value for field 'resource.IPAddress': '%s'. A forwarding rule of this scheme needs an %s address.", ref, map[bool]string{true: "INTERNAL", false: "EXTERNAL"}[internal])
		}
		// An address may be shared by rules of other ports (an internal
		// one only with purpose SHARED_LOADBALANCER_VIP).
		// The texts are the ones ingress-gce's L4 controllers match to
		// tell the user's error (#2503; kubernetes/ingress-gce
		// pkg/l4/resources/forwarding_rules.go, read 2026-12-03): an
		// internal address in use is 409 IP_IN_USE_BY_ANOTHER_RESOURCE,
		// an external one 400 "Specified IP address is in-use and would
		// result in a conflict.", and a shared internal address's ports
		// "Forwarding rule's port range is conflicting with forwarding
		// rule". UNVERIFIED (re-read 2026-12-03,
		// https://docs.cloud.google.com/load-balancing/docs/forwarding-rule-concepts):
		// the rest of each text, without a captured response.
		for _, u := range strs(a, "users") {
			other := s.res[u]
			if internal && str(a, "purpose") != "SHARED_LOADBALANCER_VIP" {
				return errf(http.StatusConflict, "resourceInUseByAnotherResource", "IP_IN_USE_BY_ANOTHER_RESOURCE - IP '%s' is already being used by another resource.", str(a, "address"))
			}
			if portsOverlap(other, ports) && str(other, "IPProtocol") == str(o, "IPProtocol") {
				if internal {
					return invalid("Invalid value for field 'resource.IPAddress': '%s'. Forwarding rule's port range is conflicting with forwarding rule '%s'.", str(a, "address"), u)
				}
				return invalid("Invalid value for field 'resource.IPAddress': '%s'. Specified IP address is in-use and would result in a conflict.", str(a, "address"))
			}
		}
		if v6 := str(a, "ipVersion") == "IPV6"; v6 != (str(o, "ipVersion") == "IPV6") {
			return invalid("Invalid value for field 'resource.IPAddress': '%s'. The address's IP version (%s) is not the forwarding rule's ipVersion.", ref, map[bool]string{true: "IPV6", false: "IPV4"}[v6])
		}
		o["IPAddress"], o["_address"] = str(a, "address"), addrRel
		if internal {
			o["subnetwork"] = str(a, "subnetwork")
		}
		return nil
	}
	if !internal && str(o, "ipVersion") == "IPV6" {
		// An ephemeral global IPv6 address, as a reserved one is chosen.
		a, err := s.freeGlobalV6Locked(x.rel)
		if err != nil {
			return err
		}
		o["IPAddress"] = a
		return nil
	}
	if !internal && x.region != "" && str(o, "loadBalancingScheme") == "EXTERNAL" &&
		(str(o, "backendService") != "" || strings.Contains(str(o, "target"), "/targetPools/") || strings.Contains(str(o, "target"), "/targetInstances/")) {
		// A passthrough Network Load Balancer's ephemeral address (#2365,
		// round 5): an address of its own, as Google gives each rule one
		// from its pool, so the firewall rules naming one rule's address
		// (destinationRanges) admit its clients only. This machine still
		// reaches the rule at its listeners (cloudburrowAddresses); VMs
		// and Kubernetes Engine nodes reach it at this address through
		// their relays.
		a, err := s.freeExternalLocked(regionalPool)
		if err != nil {
			return err
		}
		o["IPAddress"] = a
		return nil
	}
	if !internal {
		o["IPAddress"] = "127.0.0.1"
		return nil
	}
	if x.region == "" {
		return unimplemented("an ephemeral address for a global internal forwarding rule: reserve a global internal address first (#2153)")
	}
	tmp := obj{}
	sub := str(b, "subnetwork")
	if sub == "" {
		// Google: the subnetwork "is optional" in an auto mode network,
		// whose subnet in the region is named after it, and "must be
		// specified" in a custom mode one (forwardingRules, subnetwork).
		net := str(o, "network")
		no, ok := s.res[net]
		if !ok {
			return notFound(net)
		}
		if a, _ := no["autoCreateSubnetworks"].(bool); !a {
			return invalid("Invalid value for field 'resource.subnetwork': ''. Subnetwork should be specified for custom subnetmode network")
		}
		sub = subnetRel(strings.Split(net, "/")[1], x.region, lastSeg(net))
	}
	if ref != "" {
		// An unreserved address of the subnet (forwarding-rule-concepts:
		// an internal rule's IP address is "an address from the subnet's
		// primary IP range", reserved or not; #2510). One outside it is
		// Google's 400, as ingress-gce's IsIPOutOfRangeError matches it
		// (pkg/l4/utils/errors_test.go, kubernetes/ingress-gce master
		// 3b16d969d, read 2026-12-03), and one in use the 409 of an
		// address in use.
		subRel := Rel(sub, x.project)
		if !strings.Contains(subRel, "/") {
			subRel = subnetRel(x.project, x.region, subRel)
		}
		so, ok := s.res[subRel]
		if !ok {
			return notFound(subRel)
		}
		n, _ := ParseCIDR(str(so, "ipCidrRange"))
		ip := net.ParseIP(ref).To4()
		if ip == nil || n == nil || !n.Contains(ip) {
			return invalid("Invalid value for field 'resource.ipAddress': '%s'. Requested internal IP address is outside the network/subnetwork range.", ref)
		}
		if reservedAddr(n, ip) {
			return invalid("Invalid value for field 'resource.ipAddress': '%s'. The address is reserved by Google Cloud in subnetwork '%s'.", ref, lastSeg(subRel))
		}
		if u := s.usedInSubnetLocked(subRel)[ip.String()]; u != "" {
			return errf(http.StatusConflict, "resourceInUseByAnotherResource", "IP_IN_USE_BY_ANOTHER_RESOURCE - IP '%s' is already being used by another resource.", ip)
		}
		if str(so, "network") != str(o, "network") {
			return invalid("Invalid value for field 'resource.subnetwork': '%s'. The subnetwork is not in network '%s'.", sub, lastSeg(str(o, "network")))
		}
		o["IPAddress"], o["subnetwork"] = ip.String(), subRel
		return nil
	}
	if err := s.regionalInternal(x.project, x.region, obj{"subnetwork": sub}, tmp, "", ""); err != nil {
		return err
	}
	if addressNetwork(tmp) != str(o, "network") {
		return invalid("Invalid value for field 'resource.subnetwork': '%s'. The subnetwork is not in network '%s'.", sub, lastSeg(str(o, "network")))
	}
	o["IPAddress"], o["subnetwork"] = tmp["address"], tmp["subnetwork"]
	return nil
}

// rulePorts are a stored rule's ports, nil for every port.
func rulePorts(o obj) []int {
	ports, _, _ := parseRulePorts(obj{"portRange": o["portRange"], "ports": o["ports"], "allPorts": o["allPorts"]})
	return ports
}

func portsOverlap(o obj, ports []int) bool {
	have := rulePorts(o)
	if have == nil || ports == nil {
		return true
	}
	for _, a := range have {
		for _, b := range ports {
			if a == b {
				return true
			}
		}
	}
	return false
}

func (s *Server) deleteLBRule(x lbCtx, o obj) (obj, error) {
	if users := s.lbUsersLocked(x.rel); len(users) > 0 {
		return nil, inUse("forwardingRule", x.rel, users[0])
	}
	if users := s.pmUsersLocked(x.rel); len(users) > 0 {
		// A packet mirroring policy's collector (#2562).
		return nil, inUse("forwardingRule", x.rel, users[0])
	}
	if a, ok := s.res[str(o, "_address")]; ok {
		var keep []string
		for _, u := range strs(a, "users") {
			if u != x.rel {
				keep = append(keep, u)
			}
		}
		if len(keep) == 0 {
			a["status"] = "RESERVED"
			delete(a, "users")
		} else {
			a["users"] = toAny(keep)
		}
	}
	s.sdUnregisterLocked(x.rel, o)
	delete(s.res, x.rel)
	s.lbChangedLocked()
	return s.done(x.project, x.scope, "delete", x.rel, o["id"])
}

// patchLBRule is forwardingRules.patch: the fields Google lets a rule
// change in place (allowGlobalAccess, and the network tier of a rule of an
// external passthrough load balancer).
func (s *Server) patchLBRule(x lbCtx, o, b obj) (obj, error) {
	if fp := str(b, "fingerprint"); fp != "" && !sameFingerprint(fp, str(o, "fingerprint")) {
		return nil, errf(http.StatusPreconditionFailed, "conditionNotMet", "Supplied fingerprint does not match current metadata fingerprint.")
	}
	for k := range b {
		switch k {
		case "allowGlobalAccess", "allowPscGlobalAccess", "fingerprint", "name", "networkTier", "sourceIpRanges":
		default:
			return nil, invalid("Invalid value for field 'resource.%s': ''. The field cannot be patched.", k)
		}
	}
	return s.lbSet(x, o, "patch", func(o obj) error {
		if v, ok := b["allowGlobalAccess"].(bool); ok {
			if !strings.HasPrefix(str(o, "loadBalancingScheme"), "INTERNAL") {
				return invalid("Invalid value for field 'resource.allowGlobalAccess': '%v'. Global access is for internal load balancers.", v)
			}
			o["allowGlobalAccess"] = v
		}
		if t := str(b, "networkTier"); t != "" {
			if x.region == "" && t != "PREMIUM" {
				return invalid("Invalid value for field 'resource.networkTier': '%s'. A global forwarding rule must be in the Premium network tier.", t)
			}
			if _, err := oneOf("resource.networkTier", t, "", "PREMIUM", "STANDARD"); err != nil {
				return err
			}
			o["networkTier"] = t
		}
		if v, ok := b["allowPscGlobalAccess"].(bool); ok {
			if o["_lb"] == true {
				return invalid("Invalid value for field 'resource.allowPscGlobalAccess': '%v'. Only a Private Service Connect endpoint has global access to its service.", v)
			}
			o["allowPscGlobalAccess"] = v
		}
		if v, ok := b["sourceIpRanges"]; ok {
			o["sourceIpRanges"] = v
		}
		return nil
	})
}

// setLBRuleTarget is setTarget: another target of the same kind and scope.
func (s *Server) setLBRuleTarget(x lbCtx, o, b obj) (obj, error) {
	if str(o, "target") == "" {
		return nil, invalid("Invalid value for field 'targetReference.target': ''. A forwarding rule with a backend service has no target to set.")
	}
	t, _, err := s.ruleTargetLocked(x, str(o, "loadBalancingScheme"), obj{"target": str(b, "target")})
	if err != nil {
		return nil, err
	}
	kind := func(rel string) string { p := strings.Split(rel, "/"); return p[len(p)-2] }
	oldK, newK := kind(str(o, "target")), kind(t)
	proxyKinds := map[string]bool{"targetHttpProxies": true, "targetHttpsProxies": true}
	if oldK != newK && !(proxyKinds[oldK] && proxyKinds[newK]) {
		return nil, invalid("Invalid value for field 'targetReference.target': '%s'. The new target must be of the same type (%s).", str(b, "target"), oldK)
	}
	return s.lbSet(x, o, "setTarget", func(o obj) error { o["target"] = t; return nil })
}

// ruleIPVersionLocked sets a rule's ipVersion (IPV4 or IPV6): given, or
// IPV6 when its IPAddress is an IPv6 address or a reserved global IPv6
// one (vpc/docs/reserve-static-external-ip-address). A global IPv6 rule
// is on a global IPv6 address (ipv6.go); a regional one, external or
// internal, on a /96 of a dual-stack or IPv6-only subnet's range
// (ruleIPv6Locked). Their traffic arrives at their listeners as every
// rule's does (lbplane.go); VMs reach an internal one through their
// relay6 (vpcservices.go).
func (s *Server) ruleIPVersionLocked(x lbCtx, b, o obj, internal bool) error {
	v := str(b, "ipVersion")
	if v == "" {
		ref := strings.TrimSuffix(str(b, "IPAddress"), "/96")
		if ip := net.ParseIP(ref); ip != nil && ip.To4() == nil {
			v = "IPV6"
		} else if ref != "" && ip == nil {
			rel := Rel(ref, x.project)
			if !strings.Contains(rel, "/") {
				rel = "projects/" + x.project + "/" + x.scope + "/addresses/" + ref
			}
			if str(s.res[rel], "ipVersion") == "IPV6" {
				v = "IPV6"
			}
		}
	}
	switch v {
	case "":
		return nil
	case "IPV4":
	case "IPV6":
		// load-balancing/docs/forwarding-rule-concepts: "Only the backend
		// service-based regional external passthrough Network Load
		// Balancers can handle IPv6 traffic."
		if strings.Contains(str(o, "target"), "/targetPools/") {
			return invalid("Invalid value for field 'resource.ipVersion': 'IPV6'. A target pool-based external passthrough Network Load Balancer is IPv4 only; use a backend service.")
		}
	default:
		return invalid("Invalid value for field 'resource.ipVersion': '%s'. Must be one of [IPV4, IPV6].", v)
	}
	o["ipVersion"] = v
	return nil
}

// ruleIPv6Locked sets a regional IPv6 forwarding rule's IPAddress, a /96
// as Google gives it ("IPv6 address range, as in 2600:1234::/96",
// compute/docs/reference/rest/v1/forwardingRules): a reserved regional
// IPv6 address of the rule's type (by name, link or address), or an
// ephemeral /96 of its subnetwork, which an IPv6 rule must name
// ("required ... when creating an external forwarding rule with IPv6")
// and whose IPv6 access type must be the rule's: INTERNAL for an internal
// load balancer, EXTERNAL (Premium Tier) for an external one
// (load-balancing/docs/forwarding-rule-concepts).
func (s *Server) ruleIPv6Locked(x lbCtx, b, o obj, internal bool, ports []int) error {
	typ := "EXTERNAL"
	if internal {
		typ = "INTERNAL"
	} else if str(o, "networkTier") != "PREMIUM" {
		return invalid("Invalid value for field 'resource.networkTier': '%s'. External IPv6 forwarding rules are in the Premium Tier.", str(o, "networkTier"))
	}
	ref := strings.TrimSuffix(str(b, "IPAddress"), "/96")
	var addrRel string
	if ip := net.ParseIP(ref); ref != "" && ip == nil {
		addrRel = Rel(ref, x.project)
		if !strings.Contains(addrRel, "/") {
			addrRel = "projects/" + x.project + "/" + x.scope + "/addresses/" + ref
		}
		if _, ok := s.res[addrRel]; !ok {
			return notFound(addrRel)
		}
	} else if ip != nil {
		if ip.To4() != nil {
			return invalid("Invalid value for field 'resource.IPAddress': '%s'. The address's IP version (IPV4) is not the forwarding rule's ipVersion.", ref)
		}
		ref = ip.String()
		for k, a := range s.res {
			if strings.HasPrefix(k, "projects/"+x.project+"/"+x.scope+"/addresses/") && str(a, "address") == ref {
				addrRel = k
			}
		}
	}
	if addrRel != "" {
		a := s.res[addrRel]
		if scopeOf(addrRel) != x.scope {
			return invalid("Invalid value for field 'resource.IPAddress': '%s'. The address must be in the forwarding rule's scope (%s).", ref, x.scope)
		}
		if str(a, "ipVersion") != "IPV6" {
			return invalid("Invalid value for field 'resource.IPAddress': '%s'. The address's IP version (IPV4) is not the forwarding rule's ipVersion.", ref)
		}
		if str(a, "addressType") != typ {
			return invalid("Invalid value for field 'resource.IPAddress': '%s'. A forwarding rule of this scheme needs an %s address.", ref, typ)
		}
		if et := vpcOrStr(str(a, "ipv6EndpointType"), "VM"); typ == "EXTERNAL" && et != "NETLB" {
			// A VM address on a forwarding rule (#2542, endpointTypeError).
			return endpointTypeError("resource.IPAddress", ref, et, "NETLB", "a forwarding rule")
		}
		for _, u := range strs(a, "users") {
			if other := s.res[u]; portsOverlap(other, ports) && str(other, "IPProtocol") == str(o, "IPProtocol") {
				return errf(http.StatusBadRequest, "invalid", "IP address '%s' and port are already being used by forwarding rule '%s'.", str(a, "address"), u)
			}
		}
		o["IPAddress"], o["_address"], o["subnetwork"] = str(a, "address")+"/96", addrRel, str(a, "subnetwork")
		return nil
	}
	sub := Rel(str(b, "subnetwork"), x.project)
	if sub == "" {
		return required("resource.subnetwork")
	}
	if !strings.Contains(sub, "/") {
		sub = subnetRel(x.project, x.region, sub)
	}
	so, ok := s.res[sub]
	if !ok {
		return notFound(sub)
	}
	if lastSeg(str(so, "region")) != x.region {
		return invalid("Invalid value for field 'resource.subnetwork': '%s'. The subnetwork must be in region '%s'.", sub, x.region)
	}
	if nw := str(o, "network"); nw != "" && str(so, "network") != nw {
		return invalid("Invalid value for field 'resource.subnetwork': '%s'. The subnetwork is not in network '%s'.", sub, lastSeg(nw))
	}
	if (str(so, "stackType") != "IPV4_IPV6" && str(so, "stackType") != "IPV6_ONLY") || str(so, "ipv6AccessType") != typ {
		return invalid("Invalid value for field 'resource.subnetwork': '%s'. An IPv6 forwarding rule of this scheme needs a dual-stack or IPv6-only subnetwork whose IPv6 access type is %s.", sub, typ)
	}
	_, base, err := net.ParseCIDR(str(so, "ipv6CidrRange"))
	if err != nil {
		return invalid("Invalid value for field 'resource.subnetwork': '%s'. The subnetwork has no IPv6 range.", sub)
	}
	addr, static, err := s.wantV6Locked(so, base, ref, "resource.IPAddress", true)
	if err != nil {
		return err
	}
	if static != "" {
		o["_address"] = static
	}
	o["IPAddress"], o["subnetwork"] = addr+"/96", sub
	if internal && str(o, "network") == "" {
		o["network"] = str(so, "network")
	}
	return nil
}

// The internal passthrough Network Load Balancer forwarding rules quota
// (#2511, #2517): INTERNAL_FORWARDING_RULES_PER_NETWORK, "a per-network
// quota defining the maximum number of forwarding rules for internal
// passthrough Network Load Balancers", in aggregate across all regions of
// a VPC network (load-balancing/docs/quotas, re-read 2026-12-03, metric
// compute.googleapis.com/quota/internal_lb_forwarding_rules_per_vpc_network).
// Neither that page nor vpc/docs/quota (re-read 2026-12-03: its per-network
// tables list no default, and 300 and 600 appear only in its
// effective-limits example) gives a default: 500 and the error's text are
// the ones ingress-gce's tests capture ("QUOTA_EXCEEDED - Quota
// 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded.  Limit: 500.0
// globally.", 403; pkg/l4/utils/errors_test.go, kubernetes/ingress-gce
// master 3b16d969d, read 2026-12-03). UNVERIFIED 2026-12-03: the default.
// A Cloud Quotas preference changes it per network, by Compute Engine's
// network_id dimension (docs/quotas/terminology, read 2026-12-03, names
// network_id as Compute Engine's service-specific dimension; the network's
// numeric ID), or for every network without one (quotalimit).
const (
	InternalRulesQuotaID      = "INTERNAL-FORWARDING-RULES-PER-NETWORK-per-project"
	InternalRulesQuotaDefault = 500
)

// internalRuleQuotaLocked refuses one more INTERNAL forwarding rule on
// network past its quota.
func (s *Server) internalRuleQuotaLocked(project, network string) error {
	limit := quotalimit.Limit(project, "compute.googleapis.com", InternalRulesQuotaID,
		map[string]string{"network_id": str(s.res[Rel(network, project)], "id")}, InternalRulesQuotaDefault)
	if s.internalRulesLocked(network) < limit {
		return nil
	}
	return errf(http.StatusForbidden, "quotaExceeded", "QUOTA_EXCEEDED - Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded.  Limit: %d.0 globally.", limit)
}

// InternalRulesQuotaUsage is project's usage of the quota (#2517), for
// Cloud Quotas' QUOTA_DECREASE_BELOW_USAGE check: the INTERNAL forwarding
// rules of the network whose ID dims' network_id is, or, with none, of
// the project's network that has the most (a preference without the
// dimension sets every network's value).
func (s *Server) InternalRulesQuotaUsage(project string, dims map[string]string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	project = strings.TrimPrefix(project, "projects/")
	var most int64
	for k, o := range s.res {
		if !strings.HasPrefix(k, "projects/"+project+"/global/networks/") || strings.Count(k, "/") != 4 {
			continue
		}
		if id := dims["network_id"]; id != "" && str(o, "id") != id {
			continue
		}
		if n := s.internalRulesLocked(k); n > most {
			most = n
		}
	}
	return most
}

// internalRulesLocked counts the INTERNAL forwarding rules on network, in
// every region.
func (s *Server) internalRulesLocked(network string) int64 {
	var n int64
	for k, o := range s.res {
		if strings.Contains(k, "/forwardingRules/") && str(o, "loadBalancingScheme") == "INTERNAL" && str(o, "network") == network {
			n++
		}
	}
	return n
}
