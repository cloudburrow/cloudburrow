// Package servicedirectory serves Service Directory
// (servicedirectory.googleapis.com, #2357), v1 and v1beta1, on the Compute
// Engine port beside the other networking APIs: gRPC there, and JSON under
// /servicedirectory/ (gcloud's endpoint override appends v1/, the
// Terraform provider's base path is .../servicedirectory/v1/).
//
// Namespaces hold services, services hold endpoints; each has the fields
// of Google's protos, a UUID4 uid, and (v1beta1) its create and update
// times. v1's annotations and v1beta1's metadata are one field, as the
// protos say ("They have the same syntax and read/write to the same
// location in Service Directory"). Namespaces and services carry IAM
// policies (GetIamPolicy, SetIamPolicy, TestIamPermissions), kept beside
// them and dropped with them. LookupService.ResolveService answers a
// service with up to max_endpoints of its endpoints, filtered.
//
// Its namespaces back Cloud DNS's Service Directory zones (#2350): a
// private zone whose serviceDirectoryConfig names a namespace answers A,
// AAAA and SRV queries from the namespace's services and endpoints
// (Records, read by internal/service/dns through the interface it
// declares; the two are joined in cmd/cloudburrow).
//
// As Google documents it, read 2026-12-01:
//
//   - a namespace's, service's or endpoint's ID is 1-63 characters matching
//     [a-z](?:[-a-z0-9]{0,61}[a-z0-9])? (RFC 1035; the Create requests);
//   - a namespace has at most 64 labels, keys and values at most 63
//     characters (Namespace.labels);
//   - a service's annotations total at most 2000 characters, an
//     endpoint's 512, and each key is an optional DNS-subdomain prefix and
//     a slash, then a name of at most 63 characters, alphanumeric at both
//     ends with - _ . between (Service.annotations, Endpoint.annotations);
//   - an endpoint's address is an IPv4 or IPv6 address of at most 45
//     characters, never host:port or bracketed; its port is in [0, 65535];
//     its network is projects/<project number>/locations/global/networks/*,
//     a project ID refused, and it cannot change (Endpoint);
//   - a list's page size defaults to 100; its filter is
//     `<field> <operator> <value>` joined by AND, OR and NOT, a field that
//     does not exist matching nothing rather than failing; its order_by
//     is name (and, for endpoints, address and port) asc or desc
//     (ListNamespacesRequest, ListServicesRequest, ListEndpointsRequest);
//   - ResolveService's max_endpoints defaults to 25, at most 100, below one
//     the default (ResolveServiceRequest);
//   - deleting a namespace deletes its services and endpoints, deleting a
//     service its endpoints (DeleteNamespace, DeleteService);
//   - the quotas page (https://docs.cloud.google.com/service-directory/quotas)
//     names namespaces per project per region, services per namespace,
//     endpoints per service and the per-minute registration and lookup
//     requests per region as quotas without stating their values, so each
//     is enforced only at the value a Cloud Quotas preference grants
//     (quota.go; UNVERIFIED defaults, re-read 2026-12-02).
//
// Google publishes none of the API's error messages; the codes are its
// protos' and AIP-193's, the messages say what was wrong.
package servicedirectory

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/locations"
	"github.com/cloudburrow/cloudburrow/internal/ratequota"
)

const (
	// MaxLabels is a namespace's label limit.
	MaxLabels = 64
	// MaxServiceAnnotationChars is a service's annotations' total size.
	MaxServiceAnnotationChars = 2000
	// MaxEndpointAnnotationChars is an endpoint's.
	MaxEndpointAnnotationChars = 512
	// DefaultResolveEndpoints and MaxResolveEndpoints are ResolveService's
	// max_endpoints default and maximum.
	DefaultResolveEndpoints = 25
	MaxResolveEndpoints     = 100
	// DefaultPageSize is the lists' default page size.
	DefaultPageSize = 100
	// URLPrefix is the form a namespace is named in by Cloud DNS's
	// serviceDirectoryConfig.namespace.namespaceUrl.
	URLPrefix = "https://servicedirectory.googleapis.com/v1/"
)

var (
	idRE        = regexp.MustCompile(`^[a-z](?:[-a-z0-9]{0,61}[a-z0-9])?$`)
	parentRE    = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)$`)
	namespaceRE = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/namespaces/([^/]+)$`)
	serviceRE   = regexp.MustCompile(`^(projects/([^/]+)/locations/([^/]+)/namespaces/([^/]+))/services/([^/]+)$`)
	endpointRE  = regexp.MustCompile(`^(projects/([^/]+)/locations/([^/]+)/namespaces/([^/]+)/services/([^/]+))/endpoints/([^/]+)$`)
	workloadRE  = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/namespaces/[^/]+/workloads/[^/]+$`)
	networkRE   = regexp.MustCompile(`^projects/([^/]+)/locations/global/networks/([^/]+)$`)
	// annotationNameRE is a key's name segment.
	annotationNameRE = regexp.MustCompile(`^[A-Za-z0-9](?:[-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$`)
	dnsLabelRE       = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$`)
)

// Options configure a Server.
type Options struct {
	// State is the JSON file the records are kept in; empty keeps them in
	// memory only.
	State string
	// Now is time.Now when nil.
	Now func() time.Time
	// ProjectNumber is a project's number, to match a name given by number
	// to one given by ID; nil matches names as given.
	ProjectNumber func(project string) string
	// Changed is called, outside the lock, after namespaces, services or
	// endpoints change (Cloud DNS's Service Directory zones read them).
	Changed func()
}

// Namespace is a namespace as kept: the fields both API versions show.
type Namespace struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels,omitempty"`
	UID    string            `json:"uid"`
	Create time.Time         `json:"createTime"`
	Update time.Time         `json:"updateTime"`
	// Owner is what made the namespace for itself (managed.go): the
	// network whose endpoints for Google APIs it holds; empty for one made
	// through the API. Never shown by the API.
	Owner string `json:"owner,omitempty"`
}

// Service is a service as kept.
type Service struct {
	Name        string            `json:"name"`
	Annotations map[string]string `json:"annotations,omitempty"`
	UID         string            `json:"uid"`
	Create      time.Time         `json:"createTime"`
	Update      time.Time         `json:"updateTime"`
	// Owner is the forwarding rule that made the service (a Private
	// Service Connect endpoint's, managed.go), or GKEOwnerPrefix for one
	// Service Directory for GKE made (gkesync.go); empty for one made
	// through the API.
	Owner string `json:"owner,omitempty"`
	// GKEMembers are the fleet memberships whose clusters register the
	// service, when Owner is GKEOwnerPrefix: it goes with the last.
	GKEMembers []string `json:"gkeMembers,omitempty"`
}

// Endpoint is an endpoint as kept.
type Endpoint struct {
	Name        string            `json:"name"`
	Address     string            `json:"address,omitempty"`
	Port        int32             `json:"port,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Network     string            `json:"network,omitempty"`
	UID         string            `json:"uid"`
	Create      time.Time         `json:"createTime"`
	Update      time.Time         `json:"updateTime"`
	// Owner is the forwarding rule that registered the endpoint
	// (managed.go), which the API cannot change or delete; empty for one
	// made through the API.
	Owner string `json:"owner,omitempty"`
}

// Server is the Service Directory API's records, shared by both versions.
type Server struct {
	opts Options

	mu         sync.Mutex
	namespaces map[string]*Namespace
	services   map[string]*Service
	endpoints  map[string]*Endpoint
	policies   map[string]*iampolicy.Stored
	// deleted are the namespaces deleted, by name, with when: Cloud DNS
	// shows a Service Directory zone's namespace's deletion time.
	deleted map[string]time.Time

	// rates are the rate quotas' minutes (quota.go).
	rateMu sync.Mutex
	rates  map[rateKey]*ratequota.Window
}

type state struct {
	Namespaces map[string]*Namespace        `json:"namespaces,omitempty"`
	Services   map[string]*Service          `json:"services,omitempty"`
	Endpoints  map[string]*Endpoint         `json:"endpoints,omitempty"`
	Policies   map[string]*iampolicy.Stored `json:"policies,omitempty"`
	Deleted    map[string]time.Time         `json:"deleted,omitempty"`
}

// New returns a Server with its records restored from opts.State.
func New(opts Options) (*Server, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{opts: opts, namespaces: map[string]*Namespace{}, services: map[string]*Service{},
		endpoints: map[string]*Endpoint{}, policies: map[string]*iampolicy.Stored{}, deleted: map[string]time.Time{}}
	if opts.State == "" {
		return s, nil
	}
	b, err := os.ReadFile(opts.State)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("servicedirectory: %w", err)
	}
	var st state
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("servicedirectory: %s: %w", opts.State, err)
	}
	for k, v := range st.Namespaces {
		s.namespaces[k] = v
	}
	for k, v := range st.Services {
		s.services[k] = v
	}
	for k, v := range st.Endpoints {
		s.endpoints[k] = v
	}
	for k, v := range st.Policies {
		s.policies[k] = v
	}
	for k, v := range st.Deleted {
		s.deleted[k] = v
	}
	return s, nil
}

func (s *Server) saveLocked() error {
	if s.opts.State == "" {
		return nil
	}
	b, err := json.Marshal(state{Namespaces: s.namespaces, Services: s.services, Endpoints: s.endpoints,
		Policies: s.policies, Deleted: s.deleted})
	if err != nil {
		return apierror.Internal(err, "servicedirectory: cannot encode its records")
	}
	if err := os.MkdirAll(filepath.Dir(s.opts.State), 0o755); err != nil {
		return apierror.Internal(err, "servicedirectory: cannot save its records")
	}
	tmp := s.opts.State + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return apierror.Internal(err, "servicedirectory: cannot save its records")
	}
	if err := os.Rename(tmp, s.opts.State); err != nil {
		return apierror.Internal(err, "servicedirectory: cannot save its records")
	}
	return nil
}

func (s *Server) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
}

func (s *Server) now() time.Time { return s.opts.Now().UTC() }

// Locations are the regions Service Directory answers; it has no global
// location (namespaces are regional).
func Locations() []string { return locations.ComputeRegions() }

func validLocation(loc string) bool { return locations.IsComputeRegion(loc) }

func newUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// canonical is name with its project given by ID when it was given by a
// number this instance knows, so both forms find one record. The caller
// holds mu.
func (s *Server) canonicalLocked(name string) string {
	rest, ok := strings.CutPrefix(name, "projects/")
	if !ok {
		return name
	}
	project, tail, _ := strings.Cut(rest, "/")
	if _, err := strconv.ParseUint(project, 10, 64); err != nil || s.opts.ProjectNumber == nil {
		return name
	}
	for k := range s.namespaces {
		m := namespaceRE.FindStringSubmatch(k)
		if m != nil && m[1] != project && s.opts.ProjectNumber(m[1]) == project {
			return "projects/" + m[1] + "/" + tail
		}
	}
	return name
}

func checkID(field, id string) error {
	if id == "" {
		return apierror.InvalidArgument("%s is required", field)
	}
	if !idRE.MatchString(id) {
		return apierror.InvalidArgument("%s %q must be 1-63 characters long and match the regular expression [a-z](?:[-a-z0-9]{0,61}[a-z0-9])?", field, id)
	}
	return nil
}

func checkLabels(labels map[string]string) error {
	if len(labels) > MaxLabels {
		return apierror.InvalidArgument("namespace.labels has %d labels: no more than %d user labels can be associated with a resource", len(labels), MaxLabels)
	}
	for k, v := range labels {
		if k == "" || len(k) > 63 {
			return apierror.InvalidArgument("namespace.labels key %q must be 1-63 characters long", k)
		}
		if len(v) > 63 {
			return apierror.InvalidArgument("namespace.labels value for %q must be no longer than 63 characters", k)
		}
	}
	return nil
}

// checkAnnotations applies the annotation (metadata) rules: limit is the
// whole map's size, keys and values together.
func checkAnnotations(field string, m map[string]string, limit int) error {
	total := 0
	for k, v := range m {
		total += len(k) + len(v)
		name := k
		if prefix, n, ok := strings.Cut(k, "/"); ok {
			name = n
			if prefix == "" || len(prefix) > 253 {
				return apierror.InvalidArgument("%s key %q has an invalid prefix: it must be a DNS subdomain of at most 253 characters", field, k)
			}
			for _, l := range strings.Split(prefix, ".") {
				if !dnsLabelRE.MatchString(l) {
					return apierror.InvalidArgument("%s key %q has an invalid prefix: it must be a DNS subdomain of at most 253 characters", field, k)
				}
			}
		}
		if !annotationNameRE.MatchString(name) {
			return apierror.InvalidArgument("%s key %q is invalid: its name must be 63 characters or less, beginning and ending with an alphanumeric character with dashes, underscores, dots and alphanumerics between", field, k)
		}
	}
	if total > limit {
		return apierror.InvalidArgument("%s has %d characters: at most %d are allowed across all keys and values", field, total, limit)
	}
	return nil
}

func checkAddress(addr string) error {
	if addr == "" {
		return nil
	}
	if len(addr) > 45 || net.ParseIP(addr) == nil || strings.ContainsAny(addr, "[]") {
		return apierror.InvalidArgument("endpoint.address %q is not a valid IPv4 or IPv6 address", addr)
	}
	return nil
}

func checkPort(port int32) error {
	if port < 0 || port > 65535 {
		return apierror.InvalidArgument("endpoint.port %d is outside of [0, 65535]", port)
	}
	return nil
}

func checkNetwork(network string) error {
	if network == "" {
		return nil
	}
	m := networkRE.FindStringSubmatch(network)
	if m == nil {
		return apierror.InvalidArgument("endpoint.network %q must be projects/<project number>/locations/global/networks/*", network)
	}
	if _, err := strconv.ParseUint(m[1], 10, 64); err != nil {
		return apierror.InvalidArgument("endpoint.network %q must name its project by project number, not project ID", network)
	}
	return nil
}

func checkParent(parent string) error {
	m := parentRE.FindStringSubmatch(parent)
	if m == nil {
		return apierror.InvalidArgument("parent %q must be projects/*/locations/*", parent)
	}
	if !validLocation(m[2]) {
		return apierror.InvalidArgument("location %q is not a Service Directory location", m[2])
	}
	return nil
}

func copyMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (n *Namespace) clone() *Namespace { c := *n; c.Labels = copyMap(n.Labels); return &c }
func (v *Service) clone() *Service {
	c := *v
	c.Annotations = copyMap(v.Annotations)
	c.GKEMembers = append([]string(nil), v.GKEMembers...)
	return &c
}
func (e *Endpoint) clone() *Endpoint { c := *e; c.Annotations = copyMap(e.Annotations); return &c }

// ---- namespaces ----

// CreateNamespace makes a namespace.
func (s *Server) CreateNamespace(parent, id string, in *Namespace) (*Namespace, error) {
	if err := checkParent(parent); err != nil {
		return nil, err
	}
	if err := checkID("namespace_id", id); err != nil {
		return nil, err
	}
	if in == nil {
		in = &Namespace{}
	}
	if err := checkLabels(in.Labels); err != nil {
		return nil, err
	}
	name := parent + "/namespaces/" + id
	s.mu.Lock()
	name = s.canonicalLocked(name)
	if _, ok := s.namespaces[name]; ok {
		s.mu.Unlock()
		return nil, apierror.AlreadyExists("Namespace %s already exists", name)
	}
	if m := parentRE.FindStringSubmatch(parent); m != nil {
		if err := s.checkCountLocked(QuotaNamespaces, m[1], m[2], s.namespacesInLocked(m[1], m[2])); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	now := s.now()
	n := &Namespace{Name: name, Labels: copyMap(in.Labels), UID: newUID(), Create: now, Update: now}
	s.namespaces[name] = n
	delete(s.deleted, name)
	err := s.saveLocked()
	out := n.clone()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.changed()
	return out, nil
}

func (s *Server) namespaceLocked(name string) (*Namespace, error) {
	if !namespaceRE.MatchString(name) {
		return nil, apierror.InvalidArgument("name %q must be projects/*/locations/*/namespaces/*", name)
	}
	n, ok := s.namespaces[s.canonicalLocked(name)]
	if !ok {
		return nil, apierror.NotFound("Namespace %s not found", name)
	}
	return n, nil
}

// GetNamespace is a namespace.
func (s *Server) GetNamespace(name string) (*Namespace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.namespaceLocked(name)
	if err != nil {
		return nil, err
	}
	return n.clone(), nil
}

// ListNamespaces are parent's namespaces, filtered and ordered, all of
// them: the version's adapter pages them.
func (s *Server) ListNamespaces(parent string) ([]*Namespace, error) {
	if err := checkParent(parent); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	parent = s.canonicalLocked(parent)
	var out []*Namespace
	for k, n := range s.namespaces {
		if strings.HasPrefix(k, parent+"/namespaces/") {
			out = append(out, n.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// UpdateNamespace changes the fields of mask (labels, the only mutable
// one).
func (s *Server) UpdateNamespace(in *Namespace, mask []string) (*Namespace, error) {
	if in == nil {
		return nil, apierror.InvalidArgument("namespace is required")
	}
	if len(mask) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required")
	}
	for _, p := range mask {
		if p != "labels" {
			return nil, apierror.InvalidArgument("update_mask path %q is not a mutable field of a namespace: only labels can be updated", p)
		}
	}
	if err := checkLabels(in.Labels); err != nil {
		return nil, err
	}
	s.mu.Lock()
	n, err := s.namespaceLocked(in.Name)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	n.Labels = copyMap(in.Labels)
	n.Update = s.now()
	err = s.saveLocked()
	out := n.clone()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteNamespace deletes a namespace with its services and endpoints and
// their policies.
func (s *Server) DeleteNamespace(name string) error {
	s.mu.Lock()
	n, err := s.namespaceLocked(name)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	name = n.Name
	if err := s.ownedInLocked(name + "/services/"); err != nil {
		s.mu.Unlock()
		return err
	}
	delete(s.namespaces, name)
	delete(s.policies, name)
	for k := range s.services {
		if strings.HasPrefix(k, name+"/services/") {
			delete(s.services, k)
			delete(s.policies, k)
		}
	}
	for k := range s.endpoints {
		if strings.HasPrefix(k, name+"/services/") {
			delete(s.endpoints, k)
		}
	}
	s.deleted[name] = s.now()
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// ---- services ----

// CreateService makes a service in the namespace parent.
func (s *Server) CreateService(parent, id string, in *Service) (*Service, error) {
	if err := checkID("service_id", id); err != nil {
		return nil, err
	}
	if in == nil {
		in = &Service{}
	}
	if err := checkAnnotations("service.annotations", in.Annotations, MaxServiceAnnotationChars); err != nil {
		return nil, err
	}
	s.mu.Lock()
	ns, err := s.namespaceLocked(parent)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	name := ns.Name + "/services/" + id
	if _, ok := s.services[name]; ok {
		s.mu.Unlock()
		return nil, apierror.AlreadyExists("Service %s already exists", name)
	}
	if m := namespaceRE.FindStringSubmatch(ns.Name); m != nil {
		if err := s.checkCountLocked(QuotaServices, m[1], m[2], s.servicesOfLocked(ns.Name)); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	now := s.now()
	v := &Service{Name: name, Annotations: copyMap(in.Annotations), UID: newUID(), Create: now, Update: now}
	s.services[name] = v
	err = s.saveLocked()
	out := v.clone()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.changed()
	return out, nil
}

func (s *Server) serviceLocked(name string) (*Service, error) {
	if !serviceRE.MatchString(name) {
		return nil, apierror.InvalidArgument("name %q must be projects/*/locations/*/namespaces/*/services/*", name)
	}
	v, ok := s.services[s.canonicalLocked(name)]
	if !ok {
		return nil, apierror.NotFound("Service %s not found", name)
	}
	return v, nil
}

// GetService is a service, without its endpoints.
func (s *Server) GetService(name string) (*Service, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.serviceLocked(name)
	if err != nil {
		return nil, err
	}
	return v.clone(), nil
}

// ListServices are a namespace's services.
func (s *Server) ListServices(parent string) ([]*Service, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns, err := s.namespaceLocked(parent)
	if err != nil {
		return nil, err
	}
	var out []*Service
	for k, v := range s.services {
		if strings.HasPrefix(k, ns.Name+"/services/") {
			out = append(out, v.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// UpdateService changes the fields of mask: annotations (v1beta1 says
// metadata; the adapter maps it).
func (s *Server) UpdateService(in *Service, mask []string) (*Service, error) {
	if in == nil {
		return nil, apierror.InvalidArgument("service is required")
	}
	if len(mask) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required")
	}
	for _, p := range mask {
		if p != "annotations" {
			return nil, apierror.InvalidArgument("update_mask path %q is not a mutable field of a service", p)
		}
	}
	if err := checkAnnotations("service.annotations", in.Annotations, MaxServiceAnnotationChars); err != nil {
		return nil, err
	}
	s.mu.Lock()
	v, err := s.serviceLocked(in.Name)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if strings.HasPrefix(v.Owner, GKEOwnerPrefix) {
		s.mu.Unlock()
		return nil, ownedError(v.Name, v.Owner)
	}
	v.Annotations = copyMap(in.Annotations)
	v.Update = s.now()
	err = s.saveLocked()
	out := v.clone()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteService deletes a service with its endpoints and its policy.
func (s *Server) DeleteService(name string) error {
	s.mu.Lock()
	v, err := s.serviceLocked(name)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if err := s.ownedInLocked(v.Name + "/"); err != nil {
		s.mu.Unlock()
		return err
	}
	delete(s.services, v.Name)
	delete(s.policies, v.Name)
	for k := range s.endpoints {
		if strings.HasPrefix(k, v.Name+"/endpoints/") {
			delete(s.endpoints, k)
		}
	}
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// ---- endpoints ----

// CreateEndpoint makes an endpoint of the service parent.
func (s *Server) CreateEndpoint(parent, id string, in *Endpoint) (*Endpoint, error) {
	if err := checkID("endpoint_id", id); err != nil {
		return nil, err
	}
	if in == nil {
		in = &Endpoint{}
	}
	if err := checkAddress(in.Address); err != nil {
		return nil, err
	}
	if err := checkPort(in.Port); err != nil {
		return nil, err
	}
	if err := checkAnnotations("endpoint.annotations", in.Annotations, MaxEndpointAnnotationChars); err != nil {
		return nil, err
	}
	if err := checkNetwork(in.Network); err != nil {
		return nil, err
	}
	s.mu.Lock()
	v, err := s.serviceLocked(parent)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if v.Owner == GKEOwnerPrefix {
		s.mu.Unlock()
		return nil, ownedError(v.Name, v.Owner)
	}
	name := v.Name + "/endpoints/" + id
	if _, ok := s.endpoints[name]; ok {
		s.mu.Unlock()
		return nil, apierror.AlreadyExists("Endpoint %s already exists", name)
	}
	if m := serviceRE.FindStringSubmatch(v.Name); m != nil {
		if err := s.checkCountLocked(QuotaEndpoints, m[2], m[3], s.endpointsCountLocked(v.Name)); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	now := s.now()
	e := &Endpoint{Name: name, Address: in.Address, Port: in.Port, Annotations: copyMap(in.Annotations), Network: in.Network,
		UID: newUID(), Create: now, Update: now}
	s.endpoints[name] = e
	err = s.saveLocked()
	out := e.clone()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.changed()
	return out, nil
}

func (s *Server) endpointLocked(name string) (*Endpoint, error) {
	if !endpointRE.MatchString(name) {
		return nil, apierror.InvalidArgument("name %q must be projects/*/locations/*/namespaces/*/services/*/endpoints/*", name)
	}
	e, ok := s.endpoints[s.canonicalLocked(name)]
	if !ok {
		return nil, apierror.NotFound("Endpoint %s not found", name)
	}
	return e, nil
}

// GetEndpoint is an endpoint.
func (s *Server) GetEndpoint(name string) (*Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.endpointLocked(name)
	if err != nil {
		return nil, err
	}
	return e.clone(), nil
}

// ListEndpoints are a service's endpoints.
func (s *Server) ListEndpoints(parent string) ([]*Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.serviceLocked(parent)
	if err != nil {
		return nil, err
	}
	return s.endpointsOfLocked(v.Name), nil
}

func (s *Server) endpointsOfLocked(service string) []*Endpoint {
	var out []*Endpoint
	for k, e := range s.endpoints {
		if strings.HasPrefix(k, service+"/endpoints/") {
			out = append(out, e.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// UpdateEndpoint changes the fields of mask: address, port, annotations.
// The network is immutable.
func (s *Server) UpdateEndpoint(in *Endpoint, mask []string) (*Endpoint, error) {
	if in == nil {
		return nil, apierror.InvalidArgument("endpoint is required")
	}
	if len(mask) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required")
	}
	for _, p := range mask {
		switch p {
		case "address", "port", "annotations":
		case "network":
			return nil, apierror.InvalidArgument("endpoint.network is immutable")
		default:
			return nil, apierror.InvalidArgument("update_mask path %q is not a mutable field of an endpoint", p)
		}
	}
	s.mu.Lock()
	e, err := s.endpointLocked(in.Name)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if e.Owner != "" {
		s.mu.Unlock()
		return nil, ownedError(e.Name, e.Owner)
	}
	next := e.clone()
	for _, p := range mask {
		switch p {
		case "address":
			next.Address = in.Address
		case "port":
			next.Port = in.Port
		case "annotations":
			next.Annotations = copyMap(in.Annotations)
		}
	}
	if err := firstErr(checkAddress(next.Address), checkPort(next.Port),
		checkAnnotations("endpoint.annotations", next.Annotations, MaxEndpointAnnotationChars)); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	next.Update = s.now()
	s.endpoints[e.Name] = next
	err = s.saveLocked()
	out := next.clone()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.changed()
	return out, nil
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// DeleteEndpoint deletes an endpoint.
func (s *Server) DeleteEndpoint(name string) error {
	s.mu.Lock()
	e, err := s.endpointLocked(name)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if e.Owner != "" {
		s.mu.Unlock()
		return ownedError(e.Name, e.Owner)
	}
	delete(s.endpoints, e.Name)
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// Resolve is a service and its endpoints, all of them in name order: the
// adapter filters and limits them.
func (s *Server) Resolve(name string) (*Service, []*Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.serviceLocked(name)
	if err != nil {
		return nil, nil, err
	}
	return v.clone(), s.endpointsOfLocked(v.Name), nil
}

// ---- IAM ----

// iamResourceLocked checks resource is a namespace or a service that
// exists, and is its record's name. A workload (v1beta1's) is never found.
func (s *Server) iamResourceLocked(resource string) (string, error) {
	switch {
	case namespaceRE.MatchString(resource):
		n, err := s.namespaceLocked(resource)
		if err != nil {
			return "", err
		}
		return n.Name, nil
	case serviceRE.MatchString(resource):
		v, err := s.serviceLocked(resource)
		if err != nil {
			return "", err
		}
		return v.Name, nil
	case workloadRE.MatchString(resource):
		// v1beta1's workloads have only these three IAM methods: no API
		// creates, lists or gets one (the v1beta1 discovery document,
		// re-read 2026-12-01, has no Workload schema), so none exists to
		// hold a policy.
		return "", apierror.NotFound("Workload %s not found", resource)
	}
	return "", apierror.InvalidArgument("resource %q is not a Service Directory namespace or service", resource)
}

// Policy is resource's IAM policy as stored (nil for none).
func (s *Server) Policy(resource string) (*iampolicy.Stored, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := s.iamResourceLocked(resource)
	if err != nil {
		return nil, err
	}
	return s.policies[name], nil
}

// SetPolicy stores next as resource's IAM policy, through update, which
// is given the current one.
func (s *Server) SetPolicy(resource string, update func(cur *iampolicy.Stored) (iampolicy.Stored, error)) (*iampolicy.Stored, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := s.iamResourceLocked(resource)
	if err != nil {
		return nil, err
	}
	next, err := update(s.policies[name])
	if err != nil {
		return nil, err
	}
	s.policies[name] = &next
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return &next, nil
}

// CheckResource checks resource exists for TestIamPermissions.
func (s *Server) CheckResource(resource string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.iamResourceLocked(resource)
	return err
}

// ---- for the console and the other services ----

// AllNamespaces are every namespace of project, every location, by name.
func (s *Server) AllNamespaces(project string) []*Namespace {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Namespace
	for k, n := range s.namespaces {
		if strings.HasPrefix(k, "projects/"+project+"/") {
			out = append(out, n.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Counts are a namespace's services and endpoints, for the console.
func (s *Server) Counts(namespace string) (services, endpoints int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.services {
		if strings.HasPrefix(k, namespace+"/services/") {
			services++
		}
	}
	for k := range s.endpoints {
		if strings.HasPrefix(k, namespace+"/services/") {
			endpoints++
		}
	}
	return services, endpoints
}

// ResetProject forgets project's records, every project's for "".
func (s *Server) ResetProject(project string) error {
	s.mu.Lock()
	prefix := "projects/" + project + "/"
	if project == "" {
		prefix = "projects/"
	}
	dropPrefix(s.namespaces, prefix)
	dropPrefix(s.services, prefix)
	dropPrefix(s.endpoints, prefix)
	dropPrefix(s.policies, prefix)
	dropPrefix(s.deleted, prefix)
	err := s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

func dropPrefix[V any](m map[string]V, prefix string) {
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			delete(m, k)
		}
	}
}
