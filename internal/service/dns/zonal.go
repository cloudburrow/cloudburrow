package dns

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	dnsv1 "google.golang.org/api/dns/v1"

	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// Zonal Cloud DNS (#2350, round 7): the v2 API's
// projects/P/locations/ZONE/... resources, a Cloud DNS service of each
// Google Cloud zone. "Zonal Cloud DNS lets you create private DNS zones
// that are scoped to a Google Cloud zone only", and "any resource created
// in a zonal service is only visible to that Google Cloud zone" (re-read
// 2026-12-02: https://docs.cloud.google.com/dns/docs/zones/zones-overview#zonal_zones,
// https://docs.cloud.google.com/dns/docs/zones/configure-zonal-cluster-scopes):
//
//   - supported: managed private zones scoped to GKE clusters, forwarding
//     zones scoped to GKE clusters, response policies scoped to GKE
//     clusters, and their rules, record sets and changes;
//   - not supported: public zones, network-scoped private zones, peering,
//     managed reverse lookup and Service Directory zones, DNS server
//     policies and network-scoped response policies.
//
// Each zone's service is a Server of its own, with its own state file
// beside the global one, made when the zone is first named. Cloud DNS for
// GKE's cluster scope keeps its zones there ("1 private zone per cluster
// per Compute Engine zone"), and a cluster's pods resolve the zonal
// resources of their node's zone (resolver.go). The location global of
// the v2 API is the global service, the v1 API's.

// v2Path matches a v2 path below a location: project, location, rest.
var v2Path = regexp.MustCompile(`^(?:/dns/v1)?/dns/v2/projects/([^/]+)/locations/([^/]+)/(.+)$`)

// isZonalLocation is whether loc is a Compute Engine zone.
func isZonalLocation(loc string) bool {
	i := strings.LastIndex(loc, "-")
	if i <= 0 || !locations.IsComputeRegion(loc[:i]) {
		return false
	}
	for _, z := range locations.Zones(loc[:i]) {
		if z == loc {
			return true
		}
	}
	return false
}

// Location is the Google Cloud zone of a zonal service, "" for the global
// one.
func (s *Server) Location() string { return s.location }

// zonalState is the state file of location loc's service, beside main.
func zonalState(main, loc string) string {
	if main == "" {
		return ""
	}
	return strings.TrimSuffix(main, filepath.Ext(main)) + "-zonal-" + loc + filepath.Ext(main)
}

// Zonal is the service of Google Cloud zone loc, made on first use; nil
// and an error for a location that is not a zone. Only the global Server
// has zonal ones.
func (s *Server) Zonal(loc string) (*Server, error) {
	if s.location != "" {
		return nil, errf(http.StatusBadRequest, "invalid", "A zonal service has no zonal services.")
	}
	if !isZonalLocation(loc) {
		// UNVERIFIED (re-read 2026-12-02: zones-overview gives no
		// message for a location that is not a zone).
		return nil, errf(http.StatusBadRequest, "invalid", "Invalid value for 'location': '%s'", loc)
	}
	s.zonalMu.Lock()
	defer s.zonalMu.Unlock()
	if z := s.zonal[loc]; z != nil {
		return z, nil
	}
	opts := s.opts
	opts.State = zonalState(s.opts.State, loc)
	opts.Changed = s.changed
	// Other services' records and Service Directory zones are the global
	// service's alone.
	opts.Automated, opts.ServiceDirectory, opts.ServiceNetworking = nil, nil, nil
	z, err := New(opts)
	if err != nil {
		return nil, err
	}
	z.location = loc
	if s.zonal == nil {
		s.zonal = map[string]*Server{}
	}
	s.zonal[loc] = z
	return z, nil
}

// zonalIfAny is location loc's service, nil when it was never made.
func (s *Server) zonalIfAny(loc string) *Server {
	s.zonalMu.Lock()
	defer s.zonalMu.Unlock()
	return s.zonal[loc]
}

// ZonalServers are the zonal services made so far, by location.
func (s *Server) ZonalServers() map[string]*Server {
	s.zonalMu.Lock()
	defer s.zonalMu.Unlock()
	out := make(map[string]*Server, len(s.zonal))
	for k, v := range s.zonal {
		out[k] = v
	}
	return out
}

// loadZonal restores the zonal services whose state files are beside the
// global one's.
func (s *Server) loadZonal() error {
	if s.opts.State == "" {
		return nil
	}
	pattern := zonalState(s.opts.State, "*")
	files, _ := filepath.Glob(pattern)
	sort.Strings(files)
	prefix := strings.TrimSuffix(pattern, "*"+filepath.Ext(pattern))
	for _, f := range files {
		loc := strings.TrimSuffix(strings.TrimPrefix(f, prefix), filepath.Ext(f))
		if !isZonalLocation(loc) {
			continue
		}
		if _, err := os.Stat(f); err != nil {
			continue
		}
		if _, err := s.Zonal(loc); err != nil {
			return err
		}
	}
	return nil
}

// zonalUnsupported is the refusal of what zonal Cloud DNS does not
// support (UNVERIFIED, re-read 2026-12-02: zones-overview lists what is
// unsupported, not the error).
func zonalUnsupported(field, what string) error {
	return errf(http.StatusBadRequest, "invalid", "Invalid value for '%s': %s is not supported by zonal Cloud DNS.", field, what)
}

// checkZonalZone refuses a zone zonal Cloud DNS does not support: only a
// private zone scoped to Kubernetes Engine clusters (forwarding or not)
// is, with each cluster in the service's zone or its region.
func (s *Server) checkZonalZone(field string, mz *dnsv1.ManagedZone) error {
	if s.location == "" {
		return nil
	}
	switch {
	case mz.Visibility != "private":
		return zonalUnsupported(field+".visibility", "a public zone")
	case mz.PeeringConfig != nil:
		return zonalUnsupported(field+".peeringConfig", "a peering zone")
	case mz.ReverseLookupConfig != nil:
		return zonalUnsupported(field+".reverseLookupConfig", "a managed reverse lookup zone")
	case mz.ServiceDirectoryConfig != nil:
		return zonalUnsupported(field+".serviceDirectoryConfig", "a Service Directory zone")
	case mz.PrivateVisibilityConfig != nil && len(mz.PrivateVisibilityConfig.Networks) > 0:
		return zonalUnsupported(field+".privateVisibilityConfig.networks", "a network-scoped private zone")
	case mz.PrivateVisibilityConfig == nil || len(mz.PrivateVisibilityConfig.GkeClusters) == 0:
		return required(field + ".privateVisibilityConfig.gkeClusters")
	}
	for i, c := range mz.PrivateVisibilityConfig.GkeClusters {
		if c != nil && !s.clusterInLocation(c.GkeClusterName) {
			return invalidValue(field+".privateVisibilityConfig.gkeClusters["+strconv.Itoa(i)+"].gkeClusterName", c.GkeClusterName)
		}
	}
	return nil
}

// checkZonalResponsePolicy refuses a response policy zonal Cloud DNS does
// not support: only one scoped to Kubernetes Engine clusters is.
func (s *Server) checkZonalResponsePolicy(field string, p *dnsv1.ResponsePolicy) error {
	if s.location == "" {
		return nil
	}
	if len(p.Networks) > 0 {
		return zonalUnsupported(field+".networks", "a network-scoped response policy")
	}
	if len(p.GkeClusters) == 0 {
		return required(field + ".gkeClusters")
	}
	for i, c := range p.GkeClusters {
		if c != nil && !s.clusterInLocation(c.GkeClusterName) {
			return invalidValue(field+".gkeClusters["+strconv.Itoa(i)+"].gkeClusterName", c.GkeClusterName)
		}
	}
	return nil
}

// clusterInLocation is whether a cluster (projects/P/locations/L/
// clusters/C, or a URL ending so) is of the service's region: a zonal
// cluster of any zone of it, or a regional cluster of it, as Cloud DNS
// for GKE makes a cluster's zone "in each Compute Engine zone of the
// region that the cluster belongs to" (about-cloud-dns). UNVERIFIED
// (re-read 2026-12-02: configure-zonal-cluster-scopes names the
// cluster's zone as LOCATION, and no error for another region's).
func (s *Server) clusterInLocation(name string) bool {
	i := strings.Index(name, "projects/")
	if i < 0 {
		return false
	}
	p := strings.Split(name[i:], "/")
	if len(p) < 6 || p[2] != "locations" || p[4] != "clusters" {
		return false
	}
	return regionOf(p[3]) == regionOf(s.location)
}
