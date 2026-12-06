package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// A Cloud Router BGP session's routes (#2412), over routers.listBgpRoutes.
//
// Google's console shows them as network-connectivity/docs/router/how-to/
// list-routes and viewing-router-details have it (read 2026-12-03): "On
// the Cloud Router page, click the BGP sessions tab", "Select the BGP
// session peer" (or click the session under BGP sessions on the Router
// details page), and "The BGP session details page is displayed",
// where "Advertised routes are listed in the Advertised routes section".
// The docs name no columns, filters or policy toggle for the console
// (gcloud and the API alone take --policy-applied, the route direction
// and the address family), and send learned routes to the VPC Routes
// page's Dynamic tab. So the page here has the session's details, its
// Advertised routes, and beside them its Learned routes (the session's
// own, LEARNED, which the VPC Routes page cannot tell apart by session);
// the routes' columns are BgpRoute's fields (destination, AS path, origin,
// MED, communities), each table with the console's usual filter. The
// columns, the Learned routes section and the tab's path are UNVERIFIED
// (re-read 2026-12-03: the same pages).

// bgpSessionsTab is the path segment of a session's page under its
// router's: /hybrid/routers/list/REGION/ROUTER/bgpSessions/PEER.
const bgpSessionsTab = "bgpSessions"

// bgpSessionHref is the console's link to a session's page.
func bgpSessionHref(project, region, router, peer string) string {
	return "/hybrid/routers/list/" + url.PathEscape(region) + "/" + url.PathEscape(router) + "/" + bgpSessionsTab + "/" +
		url.PathEscape(peer) + "?project=" + url.QueryEscape(project)
}

// bgpSessionStatus is a session's status as the console words it.
func bgpSessionStatus(peer, ps map[string]any) string {
	switch {
	case vpcStr(peer, "enable") == "FALSE":
		return "Disabled"
	case vpcStr(ps, "status") == "UP":
		return "Up"
	}
	return "Down"
}

// bgpRouteColumns are a session's routes' columns, after the destination.
func bgpRouteColumns() []string { return []string{"AS path", "Origin", "MED", "Communities"} }

// bgpASPath is a route's AS path: sequences as their ASNs, sets in braces.
func bgpASPath(r map[string]any) string {
	var parts []string
	for _, seg := range vmMaps(r, "asPaths") {
		asns := bgpASNs(seg, "asns32")
		if len(asns) == 0 {
			asns = bgpASNs(seg, "asns")
		}
		if vpcStr(seg, "type") == "AS_PATH_TYPE_SET" {
			parts = append(parts, "{"+strings.Join(asns, ",")+"}")
			continue
		}
		parts = append(parts, asns...)
	}
	return vpcDash(strings.Join(parts, " "))
}

// bgpASNs are an AS path segment's ASNs, numbers in the JSON.
func bgpASNs(seg map[string]any, k string) []string {
	l, _ := seg[k].([]any)
	var out []string
	for _, e := range l {
		switch v := e.(type) {
		case float64:
			out = append(out, strconv.FormatFloat(v, 'f', -1, 64))
		case string:
			out = append(out, v)
		}
	}
	return out
}

// bgpOriginText is BgpRoute.origin as the console shows it: IGP, EGP or
// Incomplete.
func bgpOriginText(o string) string {
	switch o {
	case "BGP_ORIGIN_IGP":
		return "IGP"
	case "BGP_ORIGIN_EGP":
		return "EGP"
	case "BGP_ORIGIN_INCOMPLETE":
		return "Incomplete"
	}
	return vpcDash(o)
}

// bgpRouteRow is one route of a session.
func bgpRouteRow(r map[string]any) console.Resource {
	dest, _ := r["destination"].(map[string]any)
	return console.Resource{Name: vpcStr(dest, "prefix"), Fields: map[string]string{
		"AS path": bgpASPath(r), "Origin": bgpOriginText(vpcStr(r, "origin")), "MED": vpcDash(vpcStr(r, "med")),
		"Communities": vpcDash(strings.Join(vpcStrs(r, "communities"), ", "))}}
}

// bgpRoutes are the routes of kind (LEARNED or ADVERTISED) of the
// session peer of the router at path ([region, router]), every page.
func (p computeRoutersProvider) bgpRoutes(project string, path []string, peer, kind string) ([]map[string]any, error) {
	var out []map[string]any
	token := ""
	for i := 0; i < 100; i++ {
		q := url.Values{"peer": {peer}, "addressFamily": {"IPV4"}, "routeType": {kind}}
		if token != "" {
			q.Set("pageToken", token)
		}
		m, err := p.call("GET", project, "regions/"+path[0]+"/routers/"+path[1]+"/listBgpRoutes", q, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, vmMaps(m, "result")...)
		if token = vpcStr(m, "nextPageToken"); token == "" {
			break
		}
	}
	return out, nil
}

// bgpRoutesSection is the session's Advertised routes or Learned routes.
func (p computeRoutersProvider) bgpRoutesSection(project string, path []string, peer, kind string) console.Section {
	id, label, noun := "advertised", "Advertised routes", "advertised routes"
	note := "The routes the Cloud Router advertises to this peer, after its export policy, with the advertised route priority as the MED."
	if kind == "LEARNED" {
		id, label, noun = "learned", "Learned routes", "learned routes"
		note = "The routes this peer advertises to the Cloud Router, as received."
	}
	l := console.Listing{NameColumn: "Destination prefix", Columns: bgpRouteColumns(), Noun: noun,
		Note: note + " A session that is not established has none."}
	routes, err := p.bgpRoutes(project, path, peer, kind)
	if err != nil {
		return console.Section{ID: id, Label: label, Unavailable: err.Error()}
	}
	for _, r := range routes {
		l.Items = append(l.Items, bgpRouteRow(r))
	}
	l.Total = len(l.Items)
	return console.Section{ID: id, Label: label, Listing: l}
}

// bgpSessionDetail is the BGP session details page of the session at path
// ([region, router, bgpSessions, peer]).
func (p computeRoutersProvider) bgpSessionDetail(project string, path []string) (console.Detail, error) {
	r, err := p.router(project, path[:2])
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	var peer map[string]any
	for _, pe := range vmMaps(r, "bgpPeers") {
		if vpcStr(pe, "name") == path[3] {
			peer = pe
		}
	}
	if peer == nil {
		return console.Detail{Unavailable: fmt.Sprintf("The Cloud Router %s has no BGP session %s.", path[1], path[3])}, nil
	}
	status, _ := p.call("GET", project, "regions/"+path[0]+"/routers/"+path[1]+"/getRouterStatus", nil, nil)
	result, _ := status["result"].(map[string]any)
	var ps map[string]any
	for _, s := range vmMaps(result, "bgpPeerStatus") {
		if vpcStr(s, "name") == path[3] {
			ps = s
		}
	}
	bfd, _ := peer["bfd"].(map[string]any)
	priority := vpcStr(peer, "advertisedRoutePriority")
	if priority == "" {
		priority = "100"
	}
	props := []console.Property{
		{Label: "Name", Value: path[3]},
		{Label: "Cloud Router", Value: path[1], Link: "/hybrid/routers/list/" + url.PathEscape(path[0]) + "/" + url.PathEscape(path[1]) + "?project=" + url.QueryEscape(project)},
		{Label: "Region", Value: path[0]},
		{Label: "Interface", Value: vpcDash(vpcStr(peer, "interfaceName"))},
		{Label: "BGP session status", Value: bgpSessionStatus(peer, ps)},
		{Label: "Peer ASN", Value: vpcDash(vpcStr(peer, "peerAsn"))},
		{Label: "Cloud Router BGP IP", Value: vpcDash(vpcStr(peer, "ipAddress"))},
		{Label: "BGP peer IP", Value: vpcDash(vpcStr(peer, "peerIpAddress"))},
		{Label: "Advertised route priority (MED)", Value: priority},
		{Label: "Learned routes", Value: vpcOr(vpcStr(ps, "numLearnedRoutes"), "0")},
		{Label: "BFD", Value: vpcTitle(strings.ToLower(vpcOr(vpcStr(bfd, "sessionInitializationMode"), "DISABLED")))},
		{Label: "MD5 authentication", Value: vpcOnOff(vpcStr(peer, "md5AuthenticationKeyName") != "")},
	}
	return console.Detail{Title: path[3], Heading: "BGP session details",
		Sections: []console.Section{
			{ID: "details", Label: "BGP session details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
			p.bgpRoutesSection(project, path[:2], path[3], "ADVERTISED"),
			p.bgpRoutesSection(project, path[:2], path[3], "LEARNED"),
		}}, nil
}

// --- The Cloud Router page's BGP sessions tab ------------------------------

type computeBGPSessionsProvider struct{ computeScreen }

func (computeBGPSessionsProvider) ID() string    { return "hybrid-router-bgp-sessions" }
func (computeBGPSessionsProvider) Title() string { return "Cloud Routers" }

// bgpSessionColumns are the BGP sessions tab's columns (UNVERIFIED,
// re-read 2026-12-03: list-routes names the tab, not its columns).
func bgpSessionColumns() []string {
	return []string{"BGP session status", "Cloud Router", "Region", "Network", "Peer ASN", "Cloud Router BGP IP", "BGP peer IP"}
}

func (p computeBGPSessionsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: bgpSessionColumns(), Noun: "BGP sessions",
		Note: "Select a session to see its BGP session details: the routes the Cloud Router advertises to its peer, and the routes it learns from it."}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "BGP sessions are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	routers := computeRoutersProvider(p)
	rs, err := routers.routers(project)
	if err != nil {
		return listing, err
	}
	for _, r := range rs {
		peers := vmMaps(r, "bgpPeers")
		if len(peers) == 0 {
			continue
		}
		region, name := vpcLast(vpcStr(r, "region")), vpcStr(r, "name")
		status, _ := p.call("GET", project, "regions/"+region+"/routers/"+name+"/getRouterStatus", nil, nil)
		result, _ := status["result"].(map[string]any)
		byName := map[string]map[string]any{}
		for _, s := range vmMaps(result, "bgpPeerStatus") {
			byName[vpcStr(s, "name")] = s
		}
		for _, peer := range peers {
			pn := vpcStr(peer, "name")
			st := bgpSessionStatus(peer, byName[pn])
			listing.Items = append(listing.Items, console.Resource{Name: pn, Link: bgpSessionHref(project, region, name, pn),
				Fields: map[string]string{"BGP session status": st, "Cloud Router": name, "Region": region,
					"Network": vpcLast(vpcStr(r, "network")), "Peer ASN": vpcDash(vpcStr(peer, "peerAsn")),
					"Cloud Router BGP IP": vpcDash(vpcStr(peer, "ipAddress")), "BGP peer IP": vpcDash(vpcStr(peer, "peerIpAddress"))}})
		}
	}
	listing.Total = len(listing.Items)
	return listing, nil
}
