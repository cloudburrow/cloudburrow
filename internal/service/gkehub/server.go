// Package gkehub serves the part of the GKE Hub (fleet) API,
// gkehub.googleapis.com, that Service Directory for GKE needs (#2357
// round 5): a project's fleet memberships, which are its Kubernetes Engine
// clusters registered to it (Cluster.fleet), and the servicedirectory
// fleet feature, with their long-running operations. It is served with
// Kubernetes Engine, on its port, under /gkehub/ (JSON only).
//
// Google's sources, read 2026-12-02: the gkehub v1 REST reference and
// discovery document (google.golang.org/api/gkehub/v1), "Configure Service
// Directory for GKE" (https://docs.cloud.google.com/service-directory/docs/configuring-sd-for-gke),
// "Register a GKE cluster to your fleet" and gcloud's fleet feature
// commands (googlecloudsdk/command_lib/container/fleet/features).
package gkehub

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// Prefix is the JSON API's path prefix on the Kubernetes Engine port.
const Prefix = "/gkehub/"

// ServiceDirectory is the Service Directory fleet feature's ID.
const ServiceDirectory = "servicedirectory"

// knownFeatures are the fleet features gcloud knows (its
// features/info.py), which are not served: each is refused UNIMPLEMENTED
// naming it, and any other ID is not a feature.
var knownFeatures = map[string]string{
	"anthosobservability": "Anthos Observability", "appdevexperience": "CloudRun", "authorizer": "Authorizer",
	"cloudbuild": "Cloud Build", "clouddeploy": "Cloud Deploy", "clusterupgrade": "Cluster Upgrade",
	"configdeliveryargocd": "Config Delivery Argo CD", "configmanagement": "Config Management",
	"fleetobservability": "Fleet Observability", "identityservice": "Identity Service", "metering": "Metering",
	"multiclusteringress": "Multi-cluster Ingress", "multiclusterservicediscovery": "Multi-cluster Service Discovery",
	"policycontroller": "Policy Controller", "servicemesh": "Service Mesh", "namespaceactuation": "Namespace Actuation",
	"workloadidentity": "Workload Identity", "rbacrolebindingactuation": "RBAC Role Binding Actuation",
}

// Options configure a Server.
type Options struct {
	// State is the JSON file the features are kept in; empty keeps them
	// in memory only.
	State string
	// Members are the clusters registered to a fleet (Kubernetes Engine's
	// FleetMembers); nil is none.
	Members func() []gke.FleetMember
	// Regions are the membership locations besides global.
	Regions func() []string
	// Changed is called after a feature is made, changed or deleted, with
	// the server locked: it must not block or call back.
	Changed func()
	// Now is time.Now when nil.
	Now func() time.Time
}

// MemberState is a membership's state in a feature, as the feature's
// controller reports it.
type MemberState struct {
	// Code is OK, WARNING or ERROR.
	Code        string `json:"code"`
	Description string `json:"description,omitempty"`
	Update      string `json:"updateTime,omitempty"`
}

// feature is a fleet feature, kept by projects/NUMBER/locations/L/features/ID.
type feature struct {
	ID       string            `json:"id"`
	Project  string            `json:"project"`
	Location string            `json:"location"`
	Labels   map[string]string `json:"labels,omitempty"`
	Create   string            `json:"createTime"`
	Update   string            `json:"updateTime"`
	// States are the memberships' states, by
	// projects/NUMBER/locations/R/memberships/M (not kept).
	States map[string]MemberState `json:"-"`
}

// operation is a finished long-running operation.
type operation struct {
	Name     string          `json:"name"`
	Metadata json.RawMessage `json:"metadata"`
	Response json.RawMessage `json:"response,omitempty"`
}

// Server is the fleet API.
type Server struct {
	opts Options

	mu       sync.Mutex
	features map[string]*feature
	ops      map[string]*operation
	opOrder  []string
}

// New makes a Server, reading its state when there is one.
func New(opts Options) (*Server, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{opts: opts, features: map[string]*feature{}, ops: map[string]*operation{}}
	if opts.State != "" {
		b, err := os.ReadFile(opts.State)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return nil, err
		default:
			var st struct {
				Features []*feature `json:"features"`
			}
			if err := json.Unmarshal(b, &st); err != nil {
				return nil, err
			}
			for _, f := range st.Features {
				s.features[featureKey(f.Project, f.Location, f.ID)] = f
			}
		}
	}
	return s, nil
}

func (s *Server) saveLocked() error {
	if s.opts.State == "" {
		return nil
	}
	var st struct {
		Features []*feature `json:"features"`
	}
	keys := make([]string, 0, len(s.features))
	for k := range s.features {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		st.Features = append(st.Features, s.features[k])
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.opts.State), 0o755); err != nil {
		return err
	}
	tmp := s.opts.State + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.opts.State)
}

// number is a project's number, as the API's keys name it.
func number(project string) string {
	if _, err := strconv.ParseInt(project, 10, 64); err == nil {
		return project
	}
	return strconv.FormatInt(resource.ProjectNumber(project), 10)
}

func featureKey(project, location, id string) string {
	return "projects/" + number(project) + "/locations/" + location + "/features/" + id
}

func (s *Server) stamp() string { return s.opts.Now().UTC().Format(time.RFC3339Nano) }

func (s *Server) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
}

// Enabled are the fleet projects (by number) whose servicedirectory
// feature exists.
func (s *Server) Enabled(id string) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	for _, f := range s.features {
		if f.ID == id {
			out[number(f.Project)] = true
		}
	}
	return out
}

// SetMemberStates replaces the membership states of the feature id of the
// fleet project (a number), by membership
// (projects/NUMBER/locations/R/memberships/M).
func (s *Server) SetMemberStates(project, id string, states map[string]MemberState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.features[featureKey(project, "global", id)]
	if f == nil {
		return
	}
	now := s.stamp()
	next := map[string]MemberState{}
	for k, v := range states {
		if old, ok := f.States[k]; ok && old.Code == v.Code && old.Description == v.Description {
			v.Update = old.Update
		} else {
			v.Update = now
		}
		next[k] = v
	}
	f.States = next
}

// Members are the fleet's memberships (all locations when location is
// "-"), sorted by name.
func (s *Server) Members(project, location string) []gke.FleetMember {
	if s.opts.Members == nil {
		return nil
	}
	var out []gke.FleetMember
	for _, m := range s.opts.Members() {
		if number(m.FleetProject) != number(project) || (location != "-" && m.Region != location) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// validLocation is global or a region.
func (s *Server) validLocation(l string) bool {
	if l == "global" {
		return true
	}
	if s.opts.Regions == nil {
		return false
	}
	for _, r := range s.opts.Regions() {
		if r == l {
			return true
		}
	}
	return false
}

// newOpLocked records a finished operation of verb on target, whose
// response is a Feature, or Empty when feature is nil.
func (s *Server) newOpLocked(version, project, location, verb, target string, feature map[string]any) (*operation, error) {
	now := s.stamp()
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	name := "projects/" + project + "/locations/" + location + "/operations/operation-" +
		strconv.FormatInt(s.opts.Now().UnixMilli(), 10) + "-" + hex.EncodeToString(b)
	meta, _ := json.Marshal(map[string]any{
		"@type":      "type.googleapis.com/google.cloud.gkehub." + version + ".OperationMetadata",
		"createTime": now, "endTime": now, "target": target, "verb": verb, "apiVersion": version,
	})
	op := &operation{Name: name, Metadata: meta}
	m := map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"}
	if feature != nil {
		m = map[string]any{"@type": "type.googleapis.com/google.cloud.gkehub." + version + ".Feature"}
		for k, v := range feature {
			m[k] = v
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	op.Response = raw
	s.ops[name] = op
	s.opOrder = append(s.opOrder, name)
	// Keep the latest 1,000.
	if len(s.opOrder) > 1000 {
		delete(s.ops, s.opOrder[0])
		s.opOrder = s.opOrder[1:]
	}
	return op, nil
}

// opJSON is an operation as the API answers it: done, with its response.
func opJSON(op *operation) map[string]any {
	out := map[string]any{"name": op.Name, "metadata": op.Metadata, "done": true}
	if op.Response != nil {
		out["response"] = op.Response
	}
	return out
}

// checkLabels applies Google's label rules (keys and values of at most 63
// characters, at most 64 labels).
func checkLabels(l map[string]string) error {
	if len(l) > 64 {
		return apierror.InvalidArgument("A Feature may have at most 64 labels.")
	}
	for k, v := range l {
		if k == "" || len(k) > 63 || len(v) > 63 || strings.ToLower(k) != k || strings.ToLower(v) != v {
			return apierror.InvalidArgument("Label %q=%q is invalid: keys and values are lowercase, of at most 63 characters, and keys are not empty.", k, v)
		}
	}
	return nil
}

// ResetProject deletes project's features ("" every project's).
func (s *Server) ResetProject(project string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, f := range s.features {
		if project == "" || number(f.Project) == number(project) {
			delete(s.features, k)
		}
	}
	return s.saveLocked()
}
