package servicedirectory

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

// GKEOwnerPrefix marks what Service Directory for GKE registers (#2357
// round 5). A service it makes has this owner, shared by the clusters of
// the fleet that register it (Service.GKEMembers), and an endpoint has
// GKEOwnerPrefix and its cluster's membership,
// projects/FLEET/locations/REGION/memberships/CLUSTER. "You can not
// modify the Service Directory entities registered using this
// integration. You must make all changes to the GKE service resources
// themselves so that they propagate to Service Directory" (read
// 2026-12-02: https://docs.cloud.google.com/service-directory/docs/configuring-sd-for-gke):
// its services and endpoints are refused to the API's updates and deletes,
// as a forwarding rule's are, and the namespace holding them cannot be
// deleted.
const GKEOwnerPrefix = "gke:"

// ownerDesc names an owner in a refusal.
func ownerDesc(owner string) string {
	if m, ok := strings.CutPrefix(owner, GKEOwnerPrefix); ok {
		if m == "" {
			return "Service Directory for GKE"
		}
		return "Service Directory for GKE (fleet membership " + m + ")"
	}
	return "forwarding rule " + owner
}

// GKEMemberships are the memberships with endpoints or services
// registered by Service Directory for GKE.
func (s *Server) GKEMemberships() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	for _, v := range s.services {
		for _, m := range v.GKEMembers {
			seen[m] = true
		}
	}
	for _, e := range s.endpoints {
		if m, ok := strings.CutPrefix(e.Owner, GKEOwnerPrefix); ok && m != "" {
			seen[m] = true
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// GKERegistration is one service a cluster registers.
type GKERegistration struct {
	// Namespace is projects/FLEET/locations/REGION/namespaces/N.
	Namespace string
	// Service is the service's ID.
	Service string
	// Endpoints are the cluster's endpoints of the service, by ID (Name).
	Endpoints []Endpoint
}

// SyncGKE makes what membership's cluster registers regs and nothing
// else: its endpoints not in regs go, as do the services no cluster
// registers any longer; those in regs are made or brought in step; a
// missing namespace is made (an ordinary one, kept after). A reg that
// cannot be registered (a service of that name made otherwise, an
// invalid name) is left out and described in problems; the others are
// registered.
func (s *Server) SyncGKE(membership string, regs []GKERegistration) (problems []string, err error) {
	owner := GKEOwnerPrefix + membership
	s.mu.Lock()
	changed := false
	now := s.now()
	want := map[string]GKERegistration{}
	for _, r := range regs {
		m := namespaceRE.FindStringSubmatch(r.Namespace)
		if m == nil || !validLocation(m[2]) {
			problems = append(problems, fmt.Sprintf("namespace %q is not projects/*/locations/REGION/namespaces/*", r.Namespace))
			continue
		}
		if e := checkID("namespace", m[3]); e != nil {
			problems = append(problems, fmt.Sprintf("Kubernetes namespace %q cannot be a Service Directory namespace: %v", m[3], e))
			continue
		}
		if e := checkID("service", r.Service); e != nil {
			problems = append(problems, fmt.Sprintf("service %q cannot be a Service Directory service: %v", r.Service, e))
			continue
		}
		svc := s.canonicalLocked(r.Namespace) + "/services/" + r.Service
		if v, ok := s.services[svc]; ok && v.Owner != GKEOwnerPrefix {
			who := "through the API"
			if v.Owner != "" {
				who = "by " + ownerDesc(v.Owner)
			}
			problems = append(problems, fmt.Sprintf("service %s already exists, made %s", svc, who))
			continue
		}
		bad := false
		for _, e := range r.Endpoints {
			if er := firstErr(checkID("endpoint", e.Name), checkAddress(e.Address), checkPort(e.Port), checkNetwork(e.Network),
				checkAnnotations("endpoint.annotations", e.Annotations, MaxEndpointAnnotationChars)); er != nil {
				problems = append(problems, fmt.Sprintf("endpoint %s of %s: %v", e.Name, svc, er))
				bad = true
				break
			}
			if o := s.endpoints[svc+"/endpoints/"+e.Name]; o != nil && o.Owner != owner {
				problems = append(problems, fmt.Sprintf("endpoint %s of %s is another cluster's", e.Name, svc))
				bad = true
				break
			}
		}
		if bad {
			continue
		}
		want[svc] = r
	}
	// The endpoints the cluster no longer registers.
	for k, e := range s.endpoints {
		if e.Owner != owner {
			continue
		}
		svc := k[:strings.Index(k, "/endpoints/")]
		keep := false
		if r, ok := want[svc]; ok {
			for _, d := range r.Endpoints {
				keep = keep || svc+"/endpoints/"+d.Name == k
			}
		}
		if !keep {
			delete(s.endpoints, k)
			changed = true
		}
	}
	// The services it no longer registers, gone with their last cluster.
	for k, v := range s.services {
		if v.Owner != GKEOwnerPrefix || !slices.Contains(v.GKEMembers, membership) {
			continue
		}
		if _, ok := want[k]; ok {
			continue
		}
		v.GKEMembers = slices.DeleteFunc(v.GKEMembers, func(m string) bool { return m == membership })
		changed = true
		if len(v.GKEMembers) == 0 {
			delete(s.services, k)
			delete(s.policies, k)
			dropPrefix(s.endpoints, k+"/endpoints/")
		}
	}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, svc := range keys {
		r := want[svc]
		ns := svc[:strings.Index(svc, "/services/")]
		if _, ok := s.namespaces[ns]; !ok {
			s.namespaces[ns] = &Namespace{Name: ns, UID: newUID(), Create: now, Update: now}
			delete(s.deleted, ns)
			changed = true
		}
		v, ok := s.services[svc]
		if !ok {
			v = &Service{Name: svc, UID: newUID(), Create: now, Update: now, Owner: GKEOwnerPrefix}
			s.services[svc] = v
			changed = true
		}
		if !slices.Contains(v.GKEMembers, membership) {
			v.GKEMembers = append(v.GKEMembers, membership)
			sort.Strings(v.GKEMembers)
			changed = true
		}
		for _, d := range r.Endpoints {
			k := svc + "/endpoints/" + d.Name
			e, ok := s.endpoints[k]
			if !ok {
				s.endpoints[k] = &Endpoint{Name: k, Address: d.Address, Port: d.Port, Network: d.Network,
					Annotations: copyMap(d.Annotations), UID: newUID(), Create: now, Update: now, Owner: owner}
				changed = true
				continue
			}
			if e.Address != d.Address || e.Port != d.Port || e.Network != d.Network || !maps.Equal(e.Annotations, d.Annotations) {
				e.Address, e.Port, e.Network, e.Annotations, e.Update = d.Address, d.Port, d.Network, copyMap(d.Annotations), now
				changed = true
			}
		}
	}
	if changed {
		err = s.saveLocked()
	}
	s.mu.Unlock()
	if changed && err == nil {
		s.changed()
	}
	return problems, err
}
