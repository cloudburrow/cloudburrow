package gkehub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/fleet"
)

// Handles is whether r is the fleet API's.
func Handles(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, Prefix) }

// Authorize checks the caller of r holds permission on resource (IAM
// enforcement); nil allows every call.
type Authorize func(r *http.Request, permission, resource string) error

// versions are the API versions served. v1beta1 has memberships only.
var versions = map[string]bool{"v1": true, "v1beta": true, "v1alpha": true, "v1beta1": true}

// NewRESTHandler serves the JSON API under Prefix.
func NewRESTHandler(s *Server, authorize Authorize) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out, err := s.serve(r, authorize)
		if err != nil {
			apierror.WriteJSON(w, apierror.NameMethod(err, methodID(r)))
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		_ = json.NewEncoder(w).Encode(out)
	})
}

// Call is one v1 request, path relative to /gkehub/v1/ (such as
// "projects/p/locations/global/features"), served as the JSON API serves
// it, without IAM checks: the console's (#2357 round 5). Its answer is the
// response's JSON object.
func (s *Server) Call(method, path string, body any) (map[string]any, error) {
	var rd io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = strings.NewReader(string(b))
	}
	r, err := http.NewRequest(method, "http://local"+Prefix+"v1/"+path, rd)
	if err != nil {
		return nil, err
	}
	out, err := s.serve(r, nil)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// methodID is the discovery ID of the method a request names
// (gkehub.projects.locations.scopes.list), which every 501 names (#2623).
func methodID(r *http.Request) string {
	_, rest, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, Prefix), "/") // less the version
	if !ok {
		return ""
	}
	return apierror.DiscoveryID("gkehub", r.Method, rest)
}

func notFoundURL(r *http.Request) error {
	return apierror.NotFound("The requested URL %s was not found on this server.", r.URL.Path)
}

func (s *Server) serve(r *http.Request, authorize Authorize) (any, error) {
	check := func(permission, res string) error {
		if authorize == nil {
			return nil
		}
		return authorize(r, permission, res)
	}
	rest := strings.TrimPrefix(r.URL.Path, Prefix)
	// A custom method (":cancel", ":generateConnectManifest"...).
	verbSuffix := ""
	if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		verbSuffix = rest[i+1:]
		rest = rest[:i]
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	for i, p := range parts {
		u, err := url.PathUnescape(p)
		if err != nil {
			return nil, apierror.InvalidArgument("Invalid path segment %q.", p)
		}
		parts[i] = u
	}
	if len(parts) >= 3 && versions[parts[0]] && parts[1] == "organizations" {
		// organizations.locations.fleets.list: a fleet is a project's here.
		return nil, apierror.Unimplemented("Not available locally: an organization's fleets are not served here; only memberships, the servicedirectory feature and their operations are (docs/gkehub.md).")
	}
	if len(parts) < 3 || !versions[parts[0]] || parts[1] != "projects" || parts[2] == "" {
		return nil, notFoundURL(r)
	}
	version, project := parts[0], parts[2]
	parts = parts[3:]
	q := r.URL.Query()
	if len(parts) == 0 || parts[0] != "locations" {
		return nil, notFoundURL(r)
	}
	parent := "projects/" + project
	if len(parts) == 1 {
		if r.Method != http.MethodGet || verbSuffix != "" {
			return nil, notFoundURL(r)
		}
		if err := check("gkehub.locations.list", parent); err != nil {
			return nil, err
		}
		return s.listLocations(project), nil
	}
	location := parts[1]
	parent += "/locations/" + location
	if len(parts) == 2 {
		if r.Method != http.MethodGet || verbSuffix != "" {
			return nil, notFoundURL(r)
		}
		if err := check("gkehub.locations.get", parent); err != nil {
			return nil, err
		}
		if !s.validLocation(location) {
			return nil, apierror.NotFound("Location %s was not found.", parent)
		}
		return locationJSON(project, location), nil
	}
	coll := parts[2]
	if version == "v1beta1" && coll != "memberships" {
		return nil, notFoundURL(r)
	}
	id := ""
	if len(parts) >= 4 {
		id = parts[3]
	}
	if len(parts) > 4 {
		return nil, apierror.Unimplemented("Not available locally: %s is not served by the GKE Hub API here; only memberships, the servicedirectory feature and their operations are (docs/gkehub.md).", strings.Join(parts[2:], "/"))
	}
	switch coll {
	case "features":
		return s.serveFeatures(r, check, version, project, location, id, verbSuffix, q)
	case "memberships":
		return s.serveMemberships(r, check, project, location, id, verbSuffix, q)
	case "operations":
		return s.serveOperations(r, check, project, location, id, verbSuffix, q)
	}
	return nil, apierror.Unimplemented("Not available locally: GKE Hub's %s are not served here; only memberships, the servicedirectory feature and their operations are (docs/gkehub.md).", coll)
}

func (s *Server) listLocations(project string) any {
	locs := []any{locationJSON(project, "global")}
	if s.opts.Regions != nil {
		rs := append([]string(nil), s.opts.Regions()...)
		sort.Strings(rs)
		for _, l := range rs {
			locs = append(locs, locationJSON(project, l))
		}
	}
	return map[string]any{"locations": locs}
}

func locationJSON(project, location string) map[string]any {
	return map[string]any{"name": "projects/" + project + "/locations/" + location, "locationId": location}
}

// page cuts items by pageSize and pageToken (an offset).
func page[T any](items []T, q url.Values) ([]T, string, error) {
	off := 0
	if t := q.Get("pageToken"); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil || n < 0 || n > len(items) {
			return nil, "", apierror.InvalidArgument("Invalid page token %q.", t)
		}
		off = n
	}
	size := 0
	if v := q.Get("pageSize"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, "", apierror.InvalidArgument("Invalid page size %q.", v)
		}
		size = n
	}
	items = items[off:]
	next := ""
	if size > 0 && len(items) > size {
		items = items[:size]
		next = strconv.Itoa(off + size)
	}
	return items, next, nil
}

// --- Features ---

func (s *Server) serveFeatures(r *http.Request, check func(string, string) error, version, project, location, id, verb string, q url.Values) (any, error) {
	parent := "projects/" + project + "/locations/" + location
	if verb != "" {
		// getIamPolicy, setIamPolicy, testIamPermissions.
		return nil, apierror.Unimplemented("Not available locally: a feature's %s (docs/gkehub.md).", verb)
	}
	if id == "" {
		switch r.Method {
		case http.MethodGet:
			if err := check("gkehub.features.list", parent); err != nil {
				return nil, err
			}
			return s.listFeatures(project, location, q)
		case http.MethodPost:
			fid := q.Get("featureId")
			if err := check("gkehub.features.create", parent); err != nil {
				return nil, err
			}
			return s.createFeature(r, version, project, location, fid, q.Get("requestId"))
		}
		return nil, notFoundURL(r)
	}
	name := parent + "/features/" + id
	switch r.Method {
	case http.MethodGet:
		if err := check("gkehub.features.get", name); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		f := s.features[featureKey(project, location, id)]
		if f == nil {
			return nil, featureNotFound(name)
		}
		return s.featureJSON(f, project), nil
	case http.MethodPatch:
		if err := check("gkehub.features.update", name); err != nil {
			return nil, err
		}
		return s.patchFeature(r, version, project, location, id, q.Get("updateMask"))
	case http.MethodDelete:
		if err := check("gkehub.features.delete", name); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		k := featureKey(project, location, id)
		if s.features[k] == nil {
			return nil, featureNotFound(name)
		}
		delete(s.features, k)
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		op, err := s.newOpLocked(version, project, location, "delete", name, nil)
		if err != nil {
			return nil, err
		}
		defer s.changed()
		return opJSON(op), nil
	}
	return nil, notFoundURL(r)
}

func featureNotFound(name string) error {
	return apierror.NotFound("Resource '%s' was not found", name)
}

// checkFeatureID refuses a feature this API does not serve.
func checkFeatureID(id string) error {
	if id == ServiceDirectory {
		return nil
	}
	if id == "" {
		return apierror.InvalidArgument("featureId is required.")
	}
	if d, ok := knownFeatures[id]; ok {
		return apierror.Unimplemented("Not available locally: the %s fleet feature (%s); only servicedirectory is served (docs/gkehub.md).", d, id)
	}
	return apierror.InvalidArgument("Feature %q is not a fleet feature.", id)
}

// featureBody is what a create or patch may set. Spec,
// fleetDefaultMemberConfig, membershipSpecs and scopeSpecs configure other
// features: Service Directory's has none.
type featureBody struct {
	Labels                   map[string]string `json:"labels"`
	Spec                     json.RawMessage   `json:"spec"`
	MembershipSpecs          json.RawMessage   `json:"membershipSpecs"`
	FleetDefaultMemberConfig json.RawMessage   `json:"fleetDefaultMemberConfig"`
	ScopeSpecs               json.RawMessage   `json:"scopeSpecs"`
}

func emptyJSON(raw json.RawMessage) bool {
	t := strings.TrimSpace(string(raw))
	return t == "" || t == "null" || t == "{}"
}

func readFeature(r *http.Request) (featureBody, error) {
	var in featureBody
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return in, apierror.InvalidArgument("Reading the request body: %v", err)
	}
	if strings.TrimSpace(string(b)) == "" {
		return in, nil
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return in, apierror.InvalidArgument("Invalid JSON payload received. %v", err)
	}
	for field, raw := range map[string]json.RawMessage{"spec": in.Spec, "membershipSpecs": in.MembershipSpecs,
		"fleetDefaultMemberConfig": in.FleetDefaultMemberConfig, "scopeSpecs": in.ScopeSpecs} {
		if !emptyJSON(raw) {
			return in, apierror.InvalidArgument("The servicedirectory feature takes no %s: Service Directory for GKE is configured by each namespace's ServiceDirectoryRegistrationPolicy.", field)
		}
	}
	return in, checkLabels(in.Labels)
}

func (s *Server) createFeature(r *http.Request, version, project, location, id, _ string) (any, error) {
	if err := checkFeatureID(id); err != nil {
		return nil, err
	}
	if location != "global" {
		return nil, apierror.InvalidArgument("The servicedirectory feature is global: its location must be global, not %q.", location)
	}
	in, err := readFeature(r)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := featureKey(project, location, id)
	name := "projects/" + project + "/locations/" + location + "/features/" + id
	if s.features[k] != nil {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	now := s.stamp()
	f := &feature{ID: id, Project: project, Location: location, Labels: in.Labels, Create: now, Update: now}
	s.features[k] = f
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(version, project, location, "create", name, s.featureJSON(f, project))
	if err != nil {
		return nil, err
	}
	defer s.changed()
	return opJSON(op), nil
}

func (s *Server) patchFeature(r *http.Request, version, project, location, id, mask string) (any, error) {
	in, err := readFeature(r)
	if err != nil {
		return nil, err
	}
	paths := []string{}
	for _, p := range strings.Split(mask, ",") {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name := "projects/" + project + "/locations/" + location + "/features/" + id
	f := s.features[featureKey(project, location, id)]
	if f == nil {
		return nil, featureNotFound(name)
	}
	for _, p := range paths {
		switch {
		case p == "labels":
			f.Labels = in.Labels
		case strings.HasPrefix(p, "labels."):
			k := strings.TrimPrefix(p, "labels.")
			if v, ok := in.Labels[k]; ok {
				if f.Labels == nil {
					f.Labels = map[string]string{}
				}
				f.Labels[k] = v
			} else {
				delete(f.Labels, k)
			}
		case p == "spec" || p == "membership_specs" || p == "membershipSpecs" || p == "fleet_default_member_config" ||
			p == "fleetDefaultMemberConfig" || p == "scope_specs" || p == "scopeSpecs":
			// Clearing what the feature does not have.
		default:
			return nil, apierror.InvalidArgument("update_mask path %q is not a field of Feature that can be updated.", p)
		}
	}
	f.Update = s.stamp()
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(version, project, location, "update", name, s.featureJSON(f, project))
	if err != nil {
		return nil, err
	}
	defer s.changed()
	return opJSON(op), nil
}

func (s *Server) listFeatures(project, location string, q url.Values) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []any
	var keys []string
	for k, f := range s.features {
		if number(f.Project) == number(project) && (location == "-" || f.Location == location) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, s.featureJSON(s.features[k], project))
	}
	items, next, err := page(out, q)
	if err != nil {
		return nil, err
	}
	resp := map[string]any{"resources": items}
	if next != "" {
		resp["nextPageToken"] = next
	}
	return resp, nil
}

// featureJSON is the Feature as the API answers it.
func (s *Server) featureJSON(f *feature, project string) map[string]any {
	out := map[string]any{
		"name":          "projects/" + project + "/locations/" + f.Location + "/features/" + f.ID,
		"resourceState": map[string]any{"state": "ACTIVE"},
		"createTime":    f.Create,
		"updateTime":    f.Update,
	}
	if len(f.Labels) > 0 {
		out["labels"] = f.Labels
	}
	if len(f.States) > 0 {
		ms := map[string]any{}
		for k, v := range f.States {
			ms[k] = map[string]any{"state": v}
		}
		out["membershipStates"] = ms
	}
	return out
}

// --- Memberships ---

func (s *Server) serveMemberships(r *http.Request, check func(string, string) error, project, location, id, verb string, q url.Values) (any, error) {
	parent := "projects/" + project + "/locations/" + location
	refuse := apierror.Unimplemented("Not available locally: memberships are made and removed by registering a Kubernetes Engine cluster to the fleet " +
		"(its fleet.project: gcloud container clusters create --enable-fleet or --fleet-project, clusters update --fleet-project or --clear-fleet-project, " +
		"Terraform's google_container_cluster fleet block), not through the GKE Hub API (docs/gkehub.md).")
	if verb != "" || (r.Method != http.MethodGet) {
		return nil, refuse
	}
	if id == "" {
		if err := check("gkehub.memberships.list", parent); err != nil {
			return nil, err
		}
		var out []any
		for _, m := range s.Members(project, location) {
			out = append(out, membershipJSON(project, m))
		}
		items, next, err := page(out, q)
		if err != nil {
			return nil, err
		}
		resp := map[string]any{"resources": items}
		if next != "" {
			resp["nextPageToken"] = next
		}
		return resp, nil
	}
	name := parent + "/memberships/" + id
	if err := check("gkehub.memberships.get", name); err != nil {
		return nil, err
	}
	for _, m := range s.Members(project, location) {
		if strings.HasSuffix(m.Membership, "/memberships/"+id) {
			return membershipJSON(project, m), nil
		}
	}
	return nil, apierror.NotFound("Resource '%s' was not found", name)
}

// membershipJSON is a registered cluster's Membership.
func membershipJSON(project string, m fleet.Member) map[string]any {
	sum := sha256.Sum256([]byte(m.Cluster + "/" + m.ClusterID))
	h := hex.EncodeToString(sum[:16])
	out := map[string]any{
		"name": "projects/" + project + "/locations/" + m.Region + "/memberships/" + m.Membership[strings.LastIndex(m.Membership, "/")+1:],
		"endpoint": map[string]any{"gkeCluster": map[string]any{
			"resourceLink": "//container.googleapis.com/" + m.Cluster}},
		"state":      map[string]any{"code": "READY"},
		"createTime": m.Created,
		"updateTime": m.Created,
		"uniqueId":   h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32],
	}
	if m.Lightweight {
		out["membershipType"] = "LIGHTWEIGHT"
	}
	return out
}

// --- Operations ---

func (s *Server) serveOperations(r *http.Request, check func(string, string) error, project, location, id, verb string, q url.Values) (any, error) {
	parent := "projects/" + project + "/locations/" + location
	if verb != "" || (r.Method != http.MethodGet) {
		return nil, apierror.Unimplemented("Not available locally: every operation here is done when it is returned, so there is nothing to cancel or delete (docs/gkehub.md).")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" {
		if err := check("gkehub.operations.list", parent); err != nil {
			return nil, err
		}
		var out []any
		for i := len(s.opOrder) - 1; i >= 0; i-- {
			op := s.ops[s.opOrder[i]]
			if opProject(op.Name) == number(project) && (location == "-" || strings.Contains(op.Name, "/locations/"+location+"/")) {
				out = append(out, opJSON(op))
			}
		}
		items, next, err := page(out, q)
		if err != nil {
			return nil, err
		}
		resp := map[string]any{"operations": items}
		if next != "" {
			resp["nextPageToken"] = next
		}
		return resp, nil
	}
	name := parent + "/operations/" + id
	if err := check("gkehub.operations.get", name); err != nil {
		return nil, err
	}
	for _, op := range s.ops {
		if opProject(op.Name) == number(project) && strings.HasSuffix(op.Name, "/locations/"+location+"/operations/"+id) {
			return opJSON(op), nil
		}
	}
	return nil, apierror.NotFound("Operation %s was not found.", name)
}

// opProject is an operation name's project, by number.
func opProject(name string) string {
	parts := strings.Split(name, "/")
	if len(parts) < 2 {
		return ""
	}
	return number(parts[1])
}
