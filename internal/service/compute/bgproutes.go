package compute

import (
	"fmt"
	"net"
	"strconv"
)

// routers.listBgpRoutes (#2383, round 4): the routes one BGP session of a
// Cloud Router learned (routeType LEARNED) or advertises (ADVERTISED), as
// Google documents it (compute/docs/reference/rest/v1/routers/
// listBgpRoutes, read 2026-12-03): peer, addressFamily and routeType are
// required; destinationPrefix keeps the routes whose prefix falls within
// it; policyApplied (default true) picks the routes after or before the
// router's route policies; maxResults (0 to 500, default 500), pageToken
// and filter page and filter the result.
//
// The routes are the session's own, as its speaker's gobgpd holds them
// (bgpspeakers.go, cmd/cloudburrow/computebgp.go): LEARNED is the peer's
// Adj-RIB-In, ADVERTISED the Adj-RIB-Out after the export policy that
// sets the advertisedRoutePriority as the MED, each with the attributes
// on the wire (AS path, origin, MED, communities). Route policies are
// not applied to routes here (docs/gaps.md), so the routes before and
// after them are the same. A session that is not established has no
// routes. Sessions run over IPv4 only, so IPV6 lists nothing.

// bgpOrigins are BGP ORIGIN values (RFC 4271) as BgpRoute.origin names them.
var bgpOrigins = map[int]string{0: "BGP_ORIGIN_IGP", 1: "BGP_ORIGIN_EGP", 2: "BGP_ORIGIN_INCOMPLETE"}

// bgpRouteObj is a session's route as listBgpRoutes lists it.
func bgpRouteObj(r BGPRoute) obj {
	o := obj{"destination": obj{"prefix": r.Prefix}}
	if len(r.ASPath) > 0 {
		var asns []any
		for _, a := range r.ASPath {
			asns = append(asns, float64(a))
		}
		o["asPaths"] = []any{obj{"type": "AS_PATH_TYPE_SEQUENCE", "asns": asns, "asns32": asns}}
	}
	if v, ok := bgpOrigins[r.Origin]; ok {
		o["origin"] = v
	}
	if r.MED >= 0 {
		o["med"] = float64(r.MED)
	}
	if len(r.Communities) > 0 {
		var cs []any
		for _, c := range r.Communities {
			cs = append(cs, fmt.Sprintf("%d:%d", c>>16, c&0xffff))
		}
		o["communities"] = cs
	}
	return o
}

// listBgpRoutes serves routers.listBgpRoutes.
func (s *Server) listBgpRoutes(c call, region, name string) (obj, error) {
	r, rel, err := s.routerOf(c.project, region, name)
	if err != nil {
		return nil, err
	}
	peerName, family, kind := first(c.query, "peer"), first(c.query, "addressFamily"), first(c.query, "routeType")
	// The refusals' wording is UNVERIFIED (re-read 2026-12-03, routers/listBgpRoutes): Google documents
	// the three as required but not its errors.
	if peerName == "" {
		return nil, invalid("Invalid value for field 'peer': ''. Must be the name of a BGP peer of the router.")
	}
	switch family {
	case "IPV4", "IPV6":
	default:
		return nil, invalid("Invalid value for field 'addressFamily': '%s'. Must be IPV4 or IPV6.", family)
	}
	switch kind {
	case "LEARNED", "ADVERTISED":
	default:
		return nil, invalid("Invalid value for field 'routeType': '%s'. Must be LEARNED or ADVERTISED.", kind)
	}
	if v := first(c.query, "policyApplied"); v != "" {
		if _, err := strconv.ParseBool(v); err != nil {
			return nil, invalid("Invalid value for field 'policyApplied': '%s'. Must be true or false.", v)
		}
	}
	var within *net.IPNet
	if d := first(c.query, "destinationPrefix"); d != "" {
		_, n, err := net.ParseCIDR(d)
		if err != nil {
			return nil, invalid("Invalid value for field 'destinationPrefix': '%s'. Must be a CIDR range.", d)
		}
		within = n
	}
	var peer map[string]any
	for _, e := range sliceOf(r["bgpPeers"]) {
		if m := objOf(e); str(m, "name") == peerName {
			peer = m
		}
	}
	if peer == nil {
		return nil, invalid("Invalid value for field 'peer': '%s'. The router %s has no BGP peer of that name.", peerName, name)
	}
	f, err := parseFilter(first(c.query, "filter"))
	if err != nil {
		return nil, err
	}
	var all []obj
	if family == "IPV4" && str(peer, "enable") != "FALSE" {
		if n, ok := s.bgpNeighborLocked(peerSpeakerKey(rel, r, peer), str(peer, "peerIpAddress")); ok && n.State == 6 {
			routes := n.Learned
			if kind == "ADVERTISED" {
				routes = n.Advertised
			}
			for _, rt := range routes {
				ip, pn, err := net.ParseCIDR(rt.Prefix)
				if err != nil || ip.To4() == nil {
					continue
				}
				if within != nil {
					ones, _ := pn.Mask.Size()
					if wo, _ := within.Mask.Size(); wo > ones || !within.Contains(pn.IP) {
						continue
					}
				}
				if o := bgpRouteObj(rt); f.match(o) {
					all = append(all, o)
				}
			}
		}
	}
	items, next, err := page(all, c.query)
	if err != nil {
		return nil, err
	}
	out := obj{"kind": "compute#routersListBgpRoutes", "id": str(r, "id"), "selfLink": rel + "/listBgpRoutes", "result": items}
	if items == nil {
		out["result"] = []obj{}
	}
	if next != "" {
		out["nextPageToken"] = next
	}
	return out, nil
}
