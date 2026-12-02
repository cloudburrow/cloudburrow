package compute

import (
	"net/http"
	"strings"
)

// The permissions a forwarding rule's Service Directory registration asks
// of its caller under IAM enforcement (#2357 round 3), beside the rule's
// own Compute Engine permission, as these pages list them (read
// 2026-12-02):
//
//   - A load balancer's rule (configuring-ilb-in-sd, configuring-netlb-in-sd):
//     "servicedirectory.endpoints.create" and
//     "servicedirectory.endpoints.delete"; here create on the registered
//     service when the rule is made, delete on it when the rule is deleted.
//   - A Private Service Connect endpoint, for Google APIs
//     (configure-private-service-connect-apis) or a published service
//     (configure-private-service-connect-services): "To create, view, and
//     delete endpoints" servicedirectory.namespaces.create, .delete,
//     servicedirectory.services.create and .delete, and "To configure DNS
//     entries" dns.managedZones.create, .delete,
//     dns.networks.bindPrivateDNSZone and
//     servicedirectory.namespaces.associatePrivateZone, all "on your
//     project". Here a create checks namespaces.create when the namespace
//     is made, services.create on the namespace, and the four DNS ones
//     when the automatic zone is made; a delete checks services.delete on
//     each service it removes, and namespaces.delete and
//     dns.managedZones.delete when the network's last endpoint for Google
//     APIs takes the namespace and its zone.
//
// Each Service Directory permission is checked on the resource the
// Service Directory API itself checks it on (a create on its parent),
// which holds the project's grants and the namespace's and service's own
// policies. Which of the listed permissions Google checks when (namespace
// creation only when it is made, the DNS ones only with the automatic
// zone) and the denial's wording are UNVERIFIED (re-read 2026-12-02): the pages
// list the permissions for the task, not per call.

// SDCheck is one permission a forwarding rule's call needs on resource.
type SDCheck struct {
	Permission, Resource string
}

// SDAuthorizer checks a call's SDChecks for its request r: true to go
// on, else it has written the denial to w.
type SDAuthorizer func(w http.ResponseWriter, r *http.Request, checks []SDCheck) bool

// UseSDAuthorizer has every forwarding rule insert and delete that
// registers in Service Directory checked by auth first (IAM enforcement).
func (s *Server) UseSDAuthorizer(auth SDAuthorizer) {
	s.mu.Lock()
	s.sdAuth = auth
	s.mu.Unlock()
}

// authorizeSD checks c's Service Directory permissions, when an
// authorizer is set: false when it has answered a denial.
func (s *Server) authorizeSD(w http.ResponseWriter, r *http.Request, c call) bool {
	s.mu.Lock()
	auth := s.sdAuth
	var checks []SDCheck
	if auth != nil {
		checks = s.sdChecksLocked(c)
	}
	s.mu.Unlock()
	if len(checks) == 0 {
		return true
	}
	return auth(w, r, checks)
}

// sdChecksLocked are the Service Directory and Cloud DNS permissions c
// needs: none for a call that registers nothing.
func (s *Server) sdChecksLocked(c call) []SDCheck {
	if s.sd == nil {
		return nil
	}
	p := c.parts
	region := ""
	switch {
	case len(p) >= 2 && p[0] == "global" && p[1] == "forwardingRules":
		p = p[2:]
	case len(p) >= 3 && p[0] == "regions" && p[2] == "forwardingRules":
		region, p = p[1], p[3:]
	default:
		return nil
	}
	project := c.project
	scope := "global"
	if region != "" {
		scope = "regions/" + region
	}
	switch {
	case len(p) == 0 && c.method == http.MethodPost:
		return s.sdInsertChecksLocked(project, region, c.body)
	case len(p) == 1 && c.method == http.MethodDelete:
		rel := "projects/" + project + "/" + scope + "/forwardingRules/" + p[0]
		if o, ok := s.res[rel]; ok {
			return s.sdDeleteChecksLocked(project, region, rel, o)
		}
	}
	return nil
}

// sdInsertChecksLocked are an insert's checks, for the rule b asks for.
func (s *Server) sdInsertChecksLocked(project, region string, b obj) []SDCheck {
	if b["_automated"] == true {
		return nil
	}
	reg, given, err := sdRegs(b)
	if err != nil {
		return nil // the insert refuses it
	}
	if reg == nil {
		reg = obj{}
	}
	target := str(b, "target")
	pscAPIs := region == "" && (target == "all-apis" || target == "vpc-sc")
	pscService := region != "" && strings.Contains(Rel(target, project), "/serviceAttachments/")
	switch {
	case !pscAPIs && !pscService:
		// A load balancer's rule: endpoints.create on its service.
		if !given || region == "" || str(reg, "namespace") == "" || str(reg, "service") == "" {
			return nil
		}
		ns, _, err := sdNamespaceID(str(reg, "namespace"), project, region)
		if err != nil {
			return nil
		}
		return []SDCheck{{"servicedirectory.endpoints.create",
			"projects/" + project + "/locations/" + region + "/namespaces/" + ns + "/services/" + str(reg, "service")}}
	}
	nw, _ := NetworkName(str(b, "network"), project)
	if _, ok := s.res[nw]; !ok || str(reg, "service") != "" {
		return nil
	}
	var ns string
	zone := false
	if pscAPIs {
		var peer obj
		ns, _, _, peer, err = s.pscAPIsNamespaceLocked(project, "", nw, reg)
		if err != nil {
			return nil
		}
		zone = peer == nil && b["noAutomateDnsZone"] != true
	} else {
		if v := str(reg, "serviceDirectoryRegion"); v != "" && v != region {
			return nil
		}
		nsID := pscDefaultNamespace
		if v := str(reg, "namespace"); v != "" {
			if nsID, _, err = sdNamespaceID(v, project, region); err != nil {
				return nil
			}
		}
		ns = "projects/" + project + "/locations/" + region + "/namespaces/" + nsID
		if a, ok := s.res[Rel(target, project)]; ok && len(strs(a, "domainNames")) > 0 && b["noAutomateDnsZone"] != true {
			z := nsID + "--" + region
			zone = len(z) <= 63 && !s.sd.ZoneExists(project, z)
		}
	}
	var out []SDCheck
	if !s.sd.NamespaceExists(ns) {
		out = append(out, SDCheck{"servicedirectory.namespaces.create", ns[:strings.Index(ns, "/namespaces/")]})
	}
	out = append(out, SDCheck{"servicedirectory.services.create", ns})
	if zone {
		out = append(out, SDCheck{"servicedirectory.namespaces.associatePrivateZone", ns},
			SDCheck{"dns.managedZones.create", "projects/" + project},
			SDCheck{"dns.networks.bindPrivateDNSZone", nw})
	}
	return out
}

// sdDeleteChecksLocked are the deletion of rule rel's (o) checks.
func (s *Server) sdDeleteChecksLocked(project, region, rel string, o obj) []SDCheck {
	regs := sliceOf(o["serviceDirectoryRegistrations"])
	if len(regs) == 0 || s.automated[rel] {
		return nil
	}
	reg, _ := regs[0].(map[string]any)
	if o["_lb"] == true {
		if region == "" || str(reg, "namespace") == "" || str(reg, "service") == "" {
			return nil
		}
		return []SDCheck{{"servicedirectory.endpoints.delete",
			"projects/" + project + "/locations/" + region + "/namespaces/" + str(reg, "namespace") + "/services/" + str(reg, "service")}}
	}
	var out []SDCheck
	if ns := str(o, "_sdNamespace"); ns != "" {
		// An endpoint for Google APIs: its services, and with the
		// network's last, the namespace and its zone.
		for _, api := range pscGoogleAPIs {
			out = append(out, SDCheck{"servicedirectory.services.delete", ns + "/services/" + api + "-" + str(o, "name")})
		}
		network := str(o, "network")
		for k, e := range s.res {
			if k != rel && strings.Contains(k, "/global/forwardingRules/") && str(e, "network") == network && str(e, "_sdNamespace") != "" {
				return out
			}
		}
		out = append(out, SDCheck{"servicedirectory.namespaces.delete", ns})
		if str(o, "_sdZone") != "" {
			out = append(out, SDCheck{"dns.managedZones.delete", "projects/" + project})
		}
		return out
	}
	if region == "" || str(reg, "namespace") == "" {
		return nil
	}
	return []SDCheck{{"servicedirectory.services.delete",
		"projects/" + project + "/locations/" + region + "/namespaces/" + str(reg, "namespace") + "/services/" + str(o, "name")}}
}
