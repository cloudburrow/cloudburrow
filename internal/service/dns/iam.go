package dns

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
)

// IAM on managed zones (#2350, round 3): managedZones.getIamPolicy,
// setIamPolicy and testIamPermissions on
// projects/{project}/managedZones/{managedZone}, as
// https://docs.cloud.google.com/dns/docs/reference/rest/v1/managedZones/getIamPolicy
// and https://docs.cloud.google.com/dns/docs/zones/iam-per-resource-zones
// describe them (read 2026-12-01): "Cloud DNS supports IAM permissions at
// the project level and individual DNS zone level"; DNS Administrator and
// DNS Reader may be granted on a managed zone. The policy is kept with
// the zone and goes with it. With --iam-enforcement=on,
// internal/iameval reads it (Policy) beside the project's.
//
// Google does not say whether a zone's policy takes conditions; it is
// stored with IAM's version rules (internal/iampolicy), which take them
// (UNVERIFIED, re-read 2026-12-01: the pages above).

// zonePermissions are the permissions testIamPermissions answers for a
// managed zone: the dns.* permissions of DNS Administrator's that apply
// to a zone and what is in it.
var zonePermissions = map[string]bool{
	"dns.changes.create": true, "dns.changes.get": true, "dns.changes.list": true,
	"dns.dnsKeys.get": true, "dns.dnsKeys.list": true,
	"dns.managedZoneOperations.get": true, "dns.managedZoneOperations.list": true,
	"dns.managedZones.delete": true, "dns.managedZones.get": true, "dns.managedZones.getIamPolicy": true,
	"dns.managedZones.list": true, "dns.managedZones.setIamPolicy": true, "dns.managedZones.update": true,
	"dns.resourceRecordSets.create": true, "dns.resourceRecordSets.delete": true, "dns.resourceRecordSets.get": true,
	"dns.resourceRecordSets.list": true, "dns.resourceRecordSets.update": true,
}

// serveZoneIAM serves zoneRef:verb.
func (s *Server) serveZoneIAM(w http.ResponseWriter, r *http.Request, project, zoneRef, verb string) error {
	if r.Method != http.MethodPost {
		return methodNotAllowed(r)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}")
	}
	switch verb {
	case "getIamPolicy":
		req := &iampb.GetIamPolicyRequest{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(body, req); err != nil {
			return errf(http.StatusBadRequest, "parseError", "Invalid JSON payload received. %v", err)
		}
		p, err := s.GetZoneIAMPolicy(project, zoneRef, req.GetOptions())
		if err != nil {
			return err
		}
		return writePolicy(w, p)
	case "setIamPolicy":
		req := &iampb.SetIamPolicyRequest{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(body, req); err != nil {
			return errf(http.StatusBadRequest, "parseError", "Invalid JSON payload received. %v", err)
		}
		p, err := s.SetZoneIAMPolicy(project, zoneRef, req)
		if err != nil {
			return err
		}
		return writePolicy(w, p)
	case "testIamPermissions":
		var req struct {
			Permissions []string `json:"permissions"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return errf(http.StatusBadRequest, "parseError", "Invalid JSON payload received. %v", err)
		}
		out, err := s.TestZoneIAMPermissions(project, zoneRef, req.Permissions)
		if err != nil {
			return err
		}
		resp := map[string]any{}
		if len(out) > 0 {
			resp["permissions"] = out
		}
		writeJSON(w, resp)
		return nil
	}
	return errf(http.StatusNotFound, "notFound", "The requested URL %s was not found on this server.", r.URL.Path)
}

func writePolicy(w http.ResponseWriter, p *iampb.Policy) error {
	b, err := protojson.Marshal(p)
	if err != nil {
		return err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return err
	}
	if _, ok := out["version"]; !ok {
		out["version"] = 1
	}
	writeJSON(w, out)
	return nil
}

// iamError is an iampolicy refusal in the v1 API's error shape.
func iamError(err error) error {
	var ae *apierror.Error
	if !errors.As(err, &ae) {
		return err
	}
	reason := ae.Reason
	if reason == "" {
		reason = "invalid"
	}
	return errf(ae.HTTPStatus(), reason, "%s", ae.Message)
}

// GetZoneIAMPolicy is managedZones.getIamPolicy.
func (s *Server) GetZoneIAMPolicy(project, ref string, opts *iampb.GetPolicyOptions) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	p, err := iampolicy.Get(z.Policy, opts)
	if err != nil {
		return nil, iamError(err)
	}
	return p, nil
}

// SetZoneIAMPolicy is managedZones.setIamPolicy: a stale etag is 409, as
// IAM's policy concurrency documents.
func (s *Server) SetZoneIAMPolicy(project, ref string, req *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	if req.GetPolicy() == nil {
		return nil, required("policy")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(project, ref)
	if err != nil {
		return nil, err
	}
	next, err := iampolicy.SetConditional(z.Policy, req)
	if err != nil {
		return nil, iamError(err)
	}
	z.Policy = &next
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return next.Proto(), nil
}

// TestZoneIAMPermissions is managedZones.testIamPermissions: the
// requested permissions that apply to a managed zone. With enforcement
// on, internal/iameval keeps only those the caller holds.
func (s *Server) TestZoneIAMPermissions(project, ref string, perms []string) ([]string, error) {
	for _, p := range perms {
		if strings.Contains(p, "*") {
			return nil, invalidValue("permissions", p)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.zoneLocked(project, ref); err != nil {
		return nil, err
	}
	var out []string
	for _, p := range perms {
		if zonePermissions[p] {
			out = append(out, p)
		}
	}
	return out, nil
}

// Policy is the allow policy of a managed zone
// (projects/P/managedZones/Z, its name or ID), nil when it has none or
// does not exist.
func (s *Server) Policy(resource string) *iampolicy.Stored {
	parts := strings.Split(resource, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "managedZones" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z, err := s.zoneLocked(parts[1], parts[3])
	if err != nil || z.Policy == nil {
		return nil
	}
	c := *z.Policy
	return &c
}

// PolicyResourceNames are the managed zones of project that keep a
// policy, for Cloud Asset's analysis.
func (s *Server) PolicyResourceNames(project string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, z := range s.zones {
		if z.Project == project && z.Policy != nil {
			out = append(out, "projects/"+z.Project+"/managedZones/"+z.Zone.Name)
		}
	}
	sort.Strings(out)
	return out
}

// RewriteMember rewrites a principal in every zone's policy (a deleted
// and undeleted service account's), as the other services' policies are.
func (s *Server) RewriteMember(from, to string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, z := range s.zones {
		if z.Policy != nil && z.Policy.RewriteMember(from, to) {
			changed = true
		}
	}
	if changed {
		_ = s.saveLocked()
	}
	return changed
}
