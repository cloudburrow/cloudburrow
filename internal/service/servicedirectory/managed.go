package servicedirectory

import (
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Registrations other services make for themselves (#2357): Compute
// Engine's forwarding rules with serviceDirectoryRegistrations, as
// https://docs.cloud.google.com/service-directory/docs/configuring-ilb-in-sd,
// configuring-netlb-in-sd and vpc/docs/configure-private-service-connect-apis
// and -services describe them (read 2026-12-01):
//
//   - a load balancer's forwarding rule registers an endpoint per port in
//     an existing service; "You cannot modify or delete the endpoint using
//     the public Service Directory API", it goes when the rule does, and
//     "You cannot delete the service or namespace while the forwarding
//     rule exists";
//   - a Private Service Connect endpoint's registration makes its own
//     service (and the namespace when it does not exist), which the
//     endpoint's deletion removes.
//
// The refusals' wording and code (FAILED_PRECONDITION) are UNVERIFIED
// (re-read 2026-12-02: the pages quote no error).

// ownedError is the refusal of a change to what a forwarding rule
// registered.
func ownedError(name, owner string) error {
	if strings.HasPrefix(owner, GKEOwnerPrefix) {
		return apierror.FailedPrecondition("%s is registered by %s: it changes only with the GKE service it was imported from", name, ownerDesc(owner))
	}
	return apierror.FailedPrecondition("%s is registered by forwarding rule %s: it changes only with the forwarding rule", name, owner)
}

// ownedInLocked refuses a delete of the names under prefix when a
// forwarding rule registered any of them.
func (s *Server) ownedInLocked(prefix string) error {
	for k, e := range s.endpoints {
		if strings.HasPrefix(k, prefix) && e.Owner != "" {
			return ownedError(k, e.Owner)
		}
	}
	for k, v := range s.services {
		if strings.HasPrefix(k, prefix) && v.Owner != "" {
			return ownedError(k, v.Owner)
		}
	}
	return nil
}

// Registration is one service's part of what a forwarding rule registers.
type Registration struct {
	// Namespace is the namespace's name (projects/P/locations/L/namespaces/N).
	Namespace string
	// CreateNamespace makes the namespace when it does not exist, owned by
	// NamespaceOwner (empty: an ordinary namespace).
	CreateNamespace bool
	NamespaceOwner  string
	// Service is the service's ID. With OwnService the registration makes
	// it, and it must not exist; otherwise it must.
	Service    string
	OwnService bool
	// Endpoints are the endpoints made in the service, by ID (Name).
	Endpoints []Endpoint
}

// RegisterOwned makes regs for owner, all or none of them.
func (s *Server) RegisterOwned(owner string, regs []Registration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	newNS := map[string]bool{}
	newSvc := map[string]bool{}
	for _, r := range regs {
		if !namespaceRE.MatchString(r.Namespace) {
			return apierror.InvalidArgument("namespace %q must be projects/*/locations/*/namespaces/*", r.Namespace)
		}
		m := namespaceRE.FindStringSubmatch(r.Namespace)
		if !validLocation(m[2]) {
			return apierror.InvalidArgument("location %q is not a Service Directory region", m[2])
		}
		if err := checkID("namespace", m[3]); err != nil {
			return err
		}
		ns := s.canonicalLocked(r.Namespace)
		if _, ok := s.namespaces[ns]; !ok && !newNS[ns] {
			if !r.CreateNamespace {
				return apierror.NotFound("Namespace %s not found", r.Namespace)
			}
			newNS[ns] = true
		}
		if err := checkID("service", r.Service); err != nil {
			return err
		}
		svc := ns + "/services/" + r.Service
		_, exists := s.services[svc]
		switch {
		case r.OwnService && (exists || newSvc[svc]):
			return apierror.AlreadyExists("Service %s already exists", svc)
		case !r.OwnService && !exists:
			return apierror.NotFound("Service %s not found", svc)
		}
		if r.OwnService {
			newSvc[svc] = true
		}
		for _, e := range r.Endpoints {
			if err := firstErr(checkID("endpoint", e.Name), checkAddress(e.Address), checkPort(e.Port), checkNetwork(e.Network)); err != nil {
				return err
			}
			if _, ok := s.endpoints[svc+"/endpoints/"+e.Name]; ok {
				return apierror.AlreadyExists("Endpoint %s already exists", svc+"/endpoints/"+e.Name)
			}
		}
	}
	now := s.now()
	for _, r := range regs {
		ns := s.canonicalLocked(r.Namespace)
		if _, ok := s.namespaces[ns]; !ok {
			s.namespaces[ns] = &Namespace{Name: ns, UID: newUID(), Create: now, Update: now, Owner: r.NamespaceOwner}
			delete(s.deleted, ns)
		}
		svc := ns + "/services/" + r.Service
		if r.OwnService {
			s.services[svc] = &Service{Name: svc, UID: newUID(), Create: now, Update: now, Owner: owner}
		}
		for _, e := range r.Endpoints {
			name := svc + "/endpoints/" + e.Name
			s.endpoints[name] = &Endpoint{Name: name, Address: e.Address, Port: e.Port, Network: e.Network,
				Annotations: copyMap(e.Annotations), UID: newUID(), Create: now, Update: now, Owner: owner}
		}
	}
	return s.saveLocked()
}

// UnregisterOwned removes what owner registered: its endpoints, and the
// services it made with theirs.
func (s *Server) UnregisterOwned(owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.services {
		if v.Owner == owner {
			delete(s.services, k)
			delete(s.policies, k)
			for e := range s.endpoints {
				if strings.HasPrefix(e, k+"/endpoints/") {
					delete(s.endpoints, e)
				}
			}
		}
	}
	for k, e := range s.endpoints {
		if e.Owner == owner {
			delete(s.endpoints, k)
		}
	}
	return s.saveLocked()
}

// OwnedNamespace is the namespace owner made (Registration.NamespaceOwner)
// and still has, by name.
func (s *Server) OwnedNamespace(owner string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, n := range s.namespaces {
		if n.Owner == owner {
			return k, true
		}
	}
	return "", false
}

// DropNamespace deletes the namespace owner made, with what is left in
// it, as a Private Service Connect network's last endpoint for Google
// APIs takes "the associated Service Directory configuration" with it.
func (s *Server) DropNamespace(owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, n := range s.namespaces {
		if n.Owner != owner {
			continue
		}
		delete(s.namespaces, k)
		delete(s.policies, k)
		dropPrefix(s.services, k+"/services/")
		dropPrefix(s.policies, k+"/services/")
		dropPrefix(s.endpoints, k+"/services/")
		s.deleted[k] = s.now()
	}
	return s.saveLocked()
}

// NamespaceServices are the namespace's services' owners, by service ID
// ("" for one made through the API): whether it holds anything else than
// a forwarding rule's registrations.
func (s *Server) NamespaceServices(namespace string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	ns := s.canonicalLocked(namespace)
	for k, v := range s.services {
		if strings.HasPrefix(k, ns+"/services/") {
			out[k[len(ns)+len("/services/"):]] = v.Owner
		}
	}
	return out
}
