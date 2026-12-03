// Package dns serves Cloud DNS (dns.googleapis.com, #2350) on the Compute
// Engine port, under /dns/v1/, beside the other networking APIs: managed
// zones, public and private (bound to VPC networks and Kubernetes Engine
// clusters), resource record sets of every standard type, and changes,
// which apply atomically and fail when a deletion does not match the
// record set exactly.
//
// Its zones are answered by a DNS server of its own (resolver.go): a
// public zone authoritatively on the instance's Cloud DNS port, so
// `dig @127.0.0.1 -p PORT` works; a private zone to the VMs and Kubernetes
// Engine pods of the networks and clusters it is bound to, through their
// cluster's own CoreDNS, which forwards the zone's names here.
//
// Read from Google's documentation on 2026-11-30: the v1 reference
// (https://docs.cloud.google.com/dns/docs/reference/rest/v1), its
// discovery document (google.golang.org/api/dns/v1), the error messages
// (https://docs.cloud.google.com/dns/docs/error-messages), quotas and
// limits (https://docs.cloud.google.com/dns/quotas), the supported record
// types (https://docs.cloud.google.com/dns/docs/records-overview) and the
// key terms (https://docs.cloud.google.com/dns/docs/key-terms), which say
// the SOA serial is increased by gcloud's transactions, not by the API.
//
// Round 2 added forwarding and peering zones, DNS server policies,
// response policies and query logging; round 3 DNSSEC and its keys
// (dnssec.go), routing policies and ALIAS records (routing.go), managed
// reverse lookup zones and Compute Engine's internal names in the
// resolution order (internal.go), IAM on zones (iam.go), DNS64, and the
// v1 locations' outbound endpoints and operations (outbound.go). Service
// Directory zones answer from the instance's Service Directory (#2357,
// servicedirectory.go).
package dns

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	dnsv1 "google.golang.org/api/dns/v1"

	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
)

// Prefix is the API's path on the port that serves it.
const Prefix = "/dns/v1/"

// Options configure a Server.
type Options struct {
	// State is the JSON file the records are kept in; empty keeps them in
	// memory only.
	State string
	// Now is time.Now when nil.
	Now func() time.Time
	// Networks checks a private zone's networks: it is given the network's
	// URL and the zone's project and returns its relative name
	// (projects/P/global/networks/N), or false when it names no network.
	// Nil, Compute Engine not served, refuses every network.
	Networks func(url, project string) (string, bool)
	// Clusters checks a private zone's Kubernetes Engine clusters
	// (projects/P/locations/L/clusters/C); nil refuses every cluster.
	Clusters func(name string) bool
	// ProjectNumber is a project's number, for projects.get; nil uses 0.
	ProjectNumber func(project string) string
	// Changed is called, outside the lock, after the zones' set or their
	// bindings change, so the clusters' resolvers can be told.
	Changed func()
	// HealthChecks checks a routing policy's health check (routing.go);
	// nil refuses every one.
	HealthChecks HealthChecks
	// Subnetworks checks an outbound endpoint's network and subnetwork
	// (outbound.go): their relative names, the subnetwork's region and
	// purpose, and whether ip is a free address of it ("" picks one,
	// returned). Nil refuses every one.
	Subnetworks func(network, subnetwork, project, ip string) (SubnetInfo, error)
	// Regions are the regions the v1 locations list; nil uses Compute
	// Engine's.
	Regions func() []string
	// Automated are the records other services keep in networks' DNS
	// (automated.go, #2350 round 4): Cloud SQL's DNS automation for its
	// Private Service Connect endpoints. Called without the Server's lock;
	// nil has none.
	Automated func() []AutoRecord
	// ServiceNetworking are the zones Service Networking keeps
	// (servicenetworking.go, #2487 and #2502): peered DNS domains and
	// producers' DNS zones. Called without the Server's lock; nil has none.
	ServiceNetworking func() []ServiceNetworkingZone
	// ServiceDirectory is the instance's Service Directory, which a
	// Service Directory zone answers from (#2357); nil refuses such zones
	// 501.
	ServiceDirectory ServiceDirectory
	// Organization is the organization a project is in ("" for a
	// project with none), ok false for a project the instance does not
	// keep: cross-project binding's "same organization" (bind.go). Nil
	// checks nothing.
	Organization func(project string) (org string, ok bool)
}

// Server is the Cloud DNS API.
type Server struct {
	opts Options

	mu    sync.Mutex
	zones map[string]*zone // by project/name
	// zoneOps are each zone's update operations, by project/name.
	zoneOps map[string][]*dnsv1.Operation
	// policies are the DNS server policies, respPolicies the response
	// policies, by project/name.
	policies     map[string]*policyEntry
	respPolicies map[string]*responsePolicyEntry
	// gen counts the changes, so the resolver's snapshot is remade only
	// after one; snap is the last snapshot, of snapGen.
	gen, snapGen uint64
	snap         *snapshot
	snapAt       time.Time
	// endpoints are the outbound endpoints, by name; ops the v1
	// locations' long-running operations, by name (outbound.go).
	endpoints map[string]*dnsv1.OutboundEndpoint
	ops       map[string]*dnsv1.GoogleLongrunningOperation
	opSeq     int

	// location is a zonal service's Google Cloud zone, "" for the global
	// service (zonal.go); zonal are the global service's zonal ones.
	location string
	zonalMu  sync.Mutex
	zonal    map[string]*Server
}

// zone is a managed zone and what the API keeps beside it.
type zone struct {
	Zone    *dnsv1.ManagedZone `json:"zone"`
	Project string             `json:"project"`
	// Rrsets are the zone's record sets, by lowercase name and type.
	Rrsets map[string]*dnsv1.ResourceRecordSet `json:"rrsets"`
	// Changes are the zone's changes, in sequence: change 0 is the zone's
	// creation, which added its NS and SOA record sets.
	Changes []*dnsv1.Change `json:"changes"`
	// NextOp numbers the zone's operations.
	NextOp int `json:"nextOp"`
	// Keys are a DNSSEC zone's keys (dnssec.go); NextKey numbers them;
	// Salt is its NSEC3 salt, hex.
	Keys    []*dnssecKey `json:"keys,omitempty"`
	NextKey int          `json:"nextKey,omitempty"`
	Salt    string       `json:"salt,omitempty"`
	// Policy is the zone's IAM allow policy (iam.go), nil for none.
	Policy *iampolicy.Stored `json:"policy,omitempty"`
	// GKECluster is the Kubernetes Engine cluster whose Cloud DNS for GKE
	// zone this is (gke.go), "" for any other zone.
	GKECluster string `json:"gkeCluster,omitempty"`
}

// state is the persisted form.
type state struct {
	Zones             map[string]*zone                             `json:"zones"`
	ZoneOps           map[string][]*dnsv1.Operation                `json:"zoneOps,omitempty"`
	Policies          map[string]*policyEntry                      `json:"policies,omitempty"`
	ResponsePolicies  map[string]*responsePolicyEntry              `json:"responsePolicies,omitempty"`
	OutboundEndpoints map[string]*dnsv1.OutboundEndpoint           `json:"outboundEndpoints,omitempty"`
	Operations        map[string]*dnsv1.GoogleLongrunningOperation `json:"operations,omitempty"`
	OpSeq             int                                          `json:"opSeq,omitempty"`
}

// New returns a Server with its records restored from opts.State.
func New(opts Options) (*Server, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{opts: opts, zones: map[string]*zone{}, zoneOps: map[string][]*dnsv1.Operation{},
		policies: map[string]*policyEntry{}, respPolicies: map[string]*responsePolicyEntry{},
		endpoints: map[string]*dnsv1.OutboundEndpoint{}, ops: map[string]*dnsv1.GoogleLongrunningOperation{}}
	if opts.State == "" {
		return s, nil
	}
	b, err := os.ReadFile(opts.State)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dns: %w", err)
	}
	var st state
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("dns: %s: %w", opts.State, err)
	}
	if st.Zones != nil {
		s.zones = st.Zones
	}
	if st.ZoneOps != nil {
		s.zoneOps = st.ZoneOps
	}
	if st.Policies != nil {
		s.policies = st.Policies
	}
	if st.ResponsePolicies != nil {
		s.respPolicies = st.ResponsePolicies
	}
	if st.OutboundEndpoints != nil {
		s.endpoints = st.OutboundEndpoints
	}
	if st.Operations != nil {
		s.ops = st.Operations
	}
	s.opSeq = st.OpSeq
	for _, e := range s.respPolicies {
		if e.Rules == nil {
			e.Rules = map[string]*dnsv1.ResponsePolicyRule{}
		}
	}
	for _, z := range s.zones {
		if z.Rrsets == nil {
			z.Rrsets = map[string]*dnsv1.ResourceRecordSet{}
		}
	}
	if !strings.Contains(filepath.Base(opts.State), "-zonal-") {
		if err := s.loadZonal(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Server) saveLocked() error {
	s.gen++
	if s.opts.State == "" {
		return nil
	}
	b, err := json.MarshalIndent(state{Zones: s.zones, ZoneOps: s.zoneOps, Policies: s.policies, ResponsePolicies: s.respPolicies,
		OutboundEndpoints: s.endpoints, Operations: s.ops, OpSeq: s.opSeq}, "", "  ")
	if err != nil {
		return fmt.Errorf("dns: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.opts.State), 0o700); err != nil {
		return fmt.Errorf("dns: %w", err)
	}
	tmp := s.opts.State + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("dns: %w", err)
	}
	if err := os.Rename(tmp, s.opts.State); err != nil {
		return fmt.Errorf("dns: %w", err)
	}
	return nil
}

// changed tells opts.Changed, outside the lock.
func (s *Server) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
}

// ResetProject deletes every zone of project, or of every project when it
// is empty.
func (s *Server) ResetProject(project string) error {
	s.mu.Lock()
	for k, z := range s.zones {
		if project == "" || z.Project == project {
			delete(s.zones, k)
			delete(s.zoneOps, k)
		}
	}
	for k, e := range s.policies {
		if project == "" || e.Project == project {
			delete(s.policies, k)
		}
	}
	for k, e := range s.respPolicies {
		if project == "" || e.Project == project {
			delete(s.respPolicies, k)
		}
	}
	for k := range s.endpoints {
		if project == "" || projectOf(k) == project {
			delete(s.endpoints, k)
		}
	}
	for k := range s.ops {
		if project == "" || projectOf(k) == project {
			delete(s.ops, k)
		}
	}
	err := s.saveLocked()
	s.mu.Unlock()
	s.changed()
	return err
}

// apiError is an error in Cloud DNS's JSON shape: the legacy v1 errors
// with a domain and reason, as the v1 API answers.
type apiError struct {
	code   int
	reason string
	msg    string
}

func (e *apiError) Error() string { return e.msg }

// Status is the error's HTTP status and reason.
func (e *apiError) Status() (int, string) { return e.code, e.reason }

func errf(code int, reason, format string, args ...any) error {
	return &apiError{code: code, reason: reason, msg: fmt.Sprintf(format, args...)}
}

// invalidValue is "Invalid value for 'FIELD': 'VALUE'", the generic
// invalid argument of the v1 API.
func invalidValue(field string, value any) error {
	return errf(http.StatusBadRequest, "invalid", "Invalid value for '%s': '%v'", field, value)
}

// required is a missing required field.
func required(field string) error {
	return errf(http.StatusBadRequest, "required", "Required field '%s' not specified", field)
}

// notFound is "The 'FIELD' resource named 'NAME' does not exist."
func notFound(field, name string) error {
	return errf(http.StatusNotFound, "notFound", "The '%s' resource named '%s' does not exist.", field, name)
}

// unimplemented is a feature a later round builds.
func unimplemented(format string, args ...any) error {
	return errf(http.StatusNotImplemented, "notImplemented", "Not available locally: "+format, args...)
}

// ErrorStatus is err's HTTP status, for callers in process (the console).
func ErrorStatus(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.code
	}
	return http.StatusInternalServerError
}

// ErrorReason is err's v1 reason, for callers in process.
func ErrorReason(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.reason
	}
	return "backendError"
}

func writeError(w http.ResponseWriter, err error) {
	var ae *apiError
	if !errors.As(err, &ae) {
		ae = &apiError{code: http.StatusInternalServerError, reason: "backendError", msg: err.Error()}
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(ae.code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": ae.code, "message": ae.msg,
		"errors": []map[string]string{{"domain": "global", "reason": ae.reason, "message": ae.msg}}}})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_ = json.NewEncoder(w).Encode(v)
}

// newID is a zone's numeric ID.
func newID() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	// Below 2^53, as Google's are, so a JavaScript client reads it whole.
	return binary.BigEndian.Uint64(b[:]) >> 11
}

// stamp is an RFC 3339 time with milliseconds, in UTC, as Cloud DNS
// writes creationTime and startTime.
func (s *Server) stamp() string {
	return s.opts.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func zoneKey(project, name string) string { return project + "/" + name }

// rrKey is a record set's key in its zone: its lowercase name and type.
func rrKey(name, typ string) string { return strings.ToLower(name) + "\x00" + strings.ToUpper(typ) }

// sortedRrsets are z's record sets, by name in DNS order (the apex first,
// each name before the names below it) and then by type.
func (z *zone) sortedRrsets() []*dnsv1.ResourceRecordSet {
	out := make([]*dnsv1.ResourceRecordSet, 0, len(z.Rrsets))
	for _, r := range z.Rrsets {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := canonicalOrder(out[i].Name), canonicalOrder(out[j].Name)
		if a != b {
			return a < b
		}
		return out[i].Type < out[j].Type
	})
	return out
}

// canonicalOrder is a name's sort key: its labels reversed, so a zone's
// names list apex first and each subtree together.
func canonicalOrder(name string) string {
	labels := strings.Split(strings.TrimSuffix(strings.ToLower(name), "."), ".")
	for i, j := 0, len(labels)-1; i < j; i, j = i+1, j-1 {
		labels[i], labels[j] = labels[j], labels[i]
	}
	return strings.Join(labels, "\x01")
}
