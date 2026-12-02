package dns

import (
	"encoding/json"
	"net/http"
	"regexp"

	dnsv1 "google.golang.org/api/dns/v1"
)

// The permissions binding a zone or policy to networks and clusters asks
// of its caller under IAM enforcement (#2350, round 5), beside the
// method's own, as https://docs.cloud.google.com/dns/docs/access-control,
// .../zones/cross-project-binding, .../zones/peering-zones and
// https://docs.cloud.google.com/service-directory/docs/configuring-service-directory-zone
// list them (read 2026-12-02):
//
//   - managedZones.create and update: a private zone's networks need
//     dns.networks.bindPrivateDNSZone "on the project that owns the VPC
//     network", its Kubernetes Engine clusters
//     dns.gkeClusters.bindPrivateDNSZone, and a peering zone's target
//     network dns.networks.targetWithPeeringZone "in the project that
//     contains the producer VPC network" (roles/dns.peer holds only it);
//     a Service Directory zone needs
//     servicedirectory.namespaces.associatePrivateZone, checked here on
//     its namespace.
//   - policies.create and update: dns.networks.bindPrivateDNSPolicy "for
//     each project containing each VPC network".
//   - responsePolicies.create and update: dns.networks.bindDNSResponsePolicy
//     for its networks, dns.gkeClusters.bindDNSResponsePolicy for its
//     clusters.
//
// Each is checked on the network's or cluster's project, the project of
// its name, so a zone of one project bound to a Shared VPC host
// project's network, or peering with another project's network, needs the
// permission in that project. A patch is checked for the networks and
// clusters it names. The access-control table names the clusters'
// permissions and dns.networks.bindDNSResponsePolicy without their
// project, and also lists dns.networks.targetWithPeeringZone beside
// bindPrivateDNSZone for every private zone's networks; the peering page's
// narrower rule (the producer network's project, for a peering zone) is
// the one applied here. Both choices are UNVERIFIED (re-read 2026-12-02:
// the pages above).

// BindCheck is one permission a call needs beyond its method's own.
type BindCheck struct {
	// Permission is a dns.* or servicedirectory.* permission.
	Permission string
	// Resource is what it is checked on: projects/P, or a Service
	// Directory namespace's name.
	Resource string
}

// bindPath is a zone's, server policy's or response policy's create or
// update: the project, the collection and the resource, "" for a create.
var bindPath = regexp.MustCompile(`^/dns/v1/projects/([^/]+)/(managedZones|policies|responsePolicies)(?:/([^/:]+))?$`)

// BindChecks are the bind permissions of a call (its method, the path
// under the Compute Engine port and its JSON body): none for a call that
// binds nothing, or whose body the method itself refuses.
func (s *Server) BindChecks(method, path string, body []byte) []BindCheck {
	m := bindPath.FindStringSubmatch(path)
	if m == nil {
		return nil
	}
	create := method == http.MethodPost && m[3] == ""
	update := (method == http.MethodPatch || method == http.MethodPut) && m[3] != ""
	if !create && !update {
		return nil
	}
	project := m[1]
	var out []BindCheck
	seen := map[BindCheck]bool{}
	add := func(perm, resource string) {
		c := BindCheck{Permission: perm, Resource: resource}
		if resource != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	network := func(perm, url string) {
		if rel, ok := s.network(url, project); ok {
			add(perm, projectResource(rel))
		}
	}
	cluster := func(perm, name string) {
		if n, ok := s.clusterName(name); ok {
			add(perm, projectResource(n))
		}
	}
	switch m[2] {
	case "managedZones":
		var z dnsv1.ManagedZone
		if json.Unmarshal(body, &z) != nil {
			return nil
		}
		if pvc := z.PrivateVisibilityConfig; pvc != nil && z.Visibility != "public" {
			for _, n := range pvc.Networks {
				if n != nil {
					network("dns.networks.bindPrivateDNSZone", n.NetworkUrl)
				}
			}
			for _, c := range pvc.GkeClusters {
				if c != nil {
					cluster("dns.gkeClusters.bindPrivateDNSZone", c.GkeClusterName)
				}
			}
		}
		if pc := z.PeeringConfig; pc != nil && pc.TargetNetwork != nil {
			network("dns.networks.targetWithPeeringZone", pc.TargetNetwork.NetworkUrl)
		}
		if sd := z.ServiceDirectoryConfig; create && sd != nil && sd.Namespace != nil && s.opts.ServiceDirectory != nil {
			if name, _, ok := s.opts.ServiceDirectory.Namespace(sd.Namespace.NamespaceUrl); ok {
				add("servicedirectory.namespaces.associatePrivateZone", name)
			}
		}
	case "policies":
		var p dnsv1.Policy
		if json.Unmarshal(body, &p) != nil {
			return nil
		}
		for _, n := range p.Networks {
			if n != nil {
				network("dns.networks.bindPrivateDNSPolicy", n.NetworkUrl)
			}
		}
	case "responsePolicies":
		var p dnsv1.ResponsePolicy
		if json.Unmarshal(body, &p) != nil {
			return nil
		}
		for _, n := range p.Networks {
			if n != nil {
				network("dns.networks.bindDNSResponsePolicy", n.NetworkUrl)
			}
		}
		for _, c := range p.GkeClusters {
			if c != nil {
				cluster("dns.gkeClusters.bindDNSResponsePolicy", c.GkeClusterName)
			}
		}
	}
	return out
}

// projectResource is projects/P of a name under projects/P, "" for
// another.
func projectResource(name string) string {
	if p := projectOf(name); p != "" {
		return "projects/" + p
	}
	return ""
}

// checkSameOrganization refuses a private zone's network of another
// project in another organization: cross-project binding needs "Your
// projects need to be in the same organization" and "You cannot associate
// a zone to a VPC network in a project outside the organization"
// (dns/docs/zones/cross-project-binding, read 2026-12-02). A project the
// instance does not keep is not checked; two projects with no
// organization are let through, and the refusal's text is Cloud DNS's
// generic invalid value (both UNVERIFIED, re-read 2026-12-02: the page
// documents no error).
func (s *Server) checkSameOrganization(field, project, network string) error {
	np := projectOf(network)
	if s.opts.Organization == nil || np == "" || np == project {
		return nil
	}
	zo, ok1 := s.opts.Organization(project)
	no, ok2 := s.opts.Organization(np)
	if !ok1 || !ok2 || zo == no {
		return nil
	}
	return errf(http.StatusBadRequest, "invalid",
		"Invalid value for '%s': '%s': the network's project is not in the zone's project's organization.", field, computeURL+network)
}
