package servicedirectory

import (
	"strings"
	"time"
)

// What other services read of the directory: Cloud DNS's Service
// Directory zones (#2357), through cmd/cloudburrow.

// NamespaceName is the relative name of the namespace u names: the name
// itself, or a URL of it under any host whose path is /v1/ or /v1beta1/
// then the name (Google's https://servicedirectory.googleapis.com/v1/...,
// or this instance's own .../servicedirectory/v1/... as the Terraform
// provider builds it from its custom endpoint).
func NamespaceName(u string) (string, bool) {
	rel := u
	if i := strings.Index(u, "://"); i >= 0 {
		path := u[i+3:]
		j := strings.Index(path, "/")
		if j < 0 {
			return "", false
		}
		path = path[j:]
		k := strings.Index(path, "/projects/")
		if k < 0 {
			return "", false
		}
		ver := path[:k]
		if !strings.HasSuffix(ver, "/v1") && !strings.HasSuffix(ver, "/v1beta1") {
			return "", false
		}
		rel = path[k+1:]
	}
	if !namespaceRE.MatchString(rel) {
		return "", false
	}
	return rel, true
}

// LookupNamespace is the namespace u names (see NamespaceName), by its
// record's name, and its project as that name gives it; false when no
// such namespace exists.
func (s *Server) LookupNamespace(u string) (name, project string, ok bool) {
	rel, ok := NamespaceName(u)
	if !ok {
		return "", "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespaceLocked(rel)
	if err != nil {
		return "", "", false
	}
	return n.Name, namespaceRE.FindStringSubmatch(n.Name)[1], true
}

// DeletedAt is when the namespace name was deleted, zero while it exists
// (or when it never did).
func (s *Server) DeletedAt(name string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.namespaces[name]; ok {
		return time.Time{}
	}
	return s.deleted[name]
}

// DirectoryService is a service and its endpoints, by ID.
type DirectoryService struct {
	ID        string
	Endpoints []DirectoryEndpoint
}

// DirectoryEndpoint is an endpoint, by ID.
type DirectoryEndpoint struct {
	ID      string
	Address string
	Port    int32
}

// Directory are the namespace's services and their endpoints, by name.
func (s *Server) Directory(namespace string) []DirectoryService {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []DirectoryService
	byService := map[string]int{}
	for k := range s.services {
		if strings.HasPrefix(k, namespace+"/services/") {
			byService[k] = -1
		}
	}
	names := make([]string, 0, len(byService))
	for k := range byService {
		names = append(names, k)
	}
	sortStrings(names)
	for i, k := range names {
		byService[k] = i
		out = append(out, DirectoryService{ID: k[strings.LastIndex(k, "/")+1:]})
	}
	for _, e := range s.endpoints {
		m := endpointRE.FindStringSubmatch(e.Name)
		if m == nil {
			continue
		}
		i, ok := byService[m[1]]
		if !ok {
			continue
		}
		out[i].Endpoints = append(out[i].Endpoints, DirectoryEndpoint{ID: m[6], Address: e.Address, Port: e.Port})
	}
	for i := range out {
		eps := out[i].Endpoints
		sortBy(eps, func(a, b DirectoryEndpoint) bool { return a.ID < b.ID })
	}
	return out
}
