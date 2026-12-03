package dns

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/googleapi"

	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// Outbound endpoints and the v1 locations and operations (#2350, round
// 3), as Google documents them (Preview; read 2026-12-01):
//   - https://docs.cloud.google.com/dns/docs/outbound-endpoints-overview:
//     an outbound endpoint is an address of a regional proxy-only subnet
//     that Cloud DNS sends a forwarding zone's or server policy's queries
//     from, "up to 10 outbound endpoints per project per region", at most
//     100 on a zone or policy, its targets private; "the highest-ranked
//     outbound endpoint" is used first;
//   - https://docs.cloud.google.com/dns/docs/create-update-outbound-endpoints:
//     create (network, subnetwork, endpointIp, description, with
//     outboundEndpointId), update of the description, list, describe,
//     delete;
//   - https://docs.cloud.google.com/dns/docs/reference/rest/v1: the
//     collections projects.locations.outboundEndpoints (create, delete and
//     patch return a long-running Operation), projects.locations (get,
//     list) and projects.locations.operations (get, list, cancel, delete).
//
// Each change is done when it returns; its operation is kept. The
// operation's metadata type, the locations listed (Compute Engine's
// regions here), the endpoint's ID rules and the refusals' texts are
// UNVERIFIED (re-read 2026-12-01: the pages above).

// SubnetInfo is an outbound endpoint's subnetwork, as Compute Engine has
// it.
type SubnetInfo struct {
	Network, Subnetwork, Region, Purpose, IP string
}

// MaxEndpointsPerRegion is "up to 10 outbound endpoints per project per
// region".
const MaxEndpointsPerRegion = 10

var endpointIDRE = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// aipError is an error of the v1 locations' collections, in
// google.rpc.Status's JSON shape.
type aipError struct {
	code   int
	status string
	msg    string
}

func (e *aipError) Error() string { return e.msg }

func aipf(code int, status, format string, args ...any) error {
	return &aipError{code: code, status: status, msg: fmt.Sprintf(format, args...)}
}

func writeAIP(w http.ResponseWriter, err error) {
	var ae *aipError
	if !errors.As(err, &ae) {
		var le *apiError
		if errors.As(err, &le) {
			st := map[int]string{400: "INVALID_ARGUMENT", 404: "NOT_FOUND", 409: "ALREADY_EXISTS", 413: "RESOURCE_EXHAUSTED", 501: "UNIMPLEMENTED"}[le.code]
			if st == "" {
				st = "INTERNAL"
			}
			ae = &aipError{code: le.code, status: st, msg: le.msg}
		} else {
			ae = &aipError{code: http.StatusInternalServerError, status: "INTERNAL", msg: err.Error()}
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(ae.code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": ae.code, "message": ae.msg, "status": ae.status}})
}

func (s *Server) regions() []string {
	if s.opts.Regions != nil {
		return s.opts.Regions()
	}
	return locations.ComputeRegions()
}

// Regions are the v1 locations' regions, sorted.
func (s *Server) Regions() []string {
	out := append([]string(nil), s.regions()...)
	sort.Strings(out)
	return out
}

func (s *Server) isRegion(r string) bool {
	for _, x := range s.regions() {
		if x == r {
			return true
		}
	}
	return false
}

// serveLocations serves projects/P/locations and what is under it; rest
// follows "locations".
func (s *Server) serveLocations(w http.ResponseWriter, r *http.Request, project string, rest []string) {
	err := s.serveLocations1(w, r, project, rest)
	if err != nil {
		writeAIP(w, err)
	}
}

func (s *Server) serveLocations1(w http.ResponseWriter, r *http.Request, project string, rest []string) error {
	q := r.URL.Query()
	size := 0
	if v := q.Get("pageSize"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return aipf(400, "INVALID_ARGUMENT", "Invalid value for page_size: %s", v)
		}
		size = n
	}
	tok := q.Get("pageToken")
	notFoundPath := func() error {
		return aipf(404, "NOT_FOUND", "The requested URL %s was not found on this server.", r.URL.Path)
	}
	switch {
	case len(rest) == 0:
		if r.Method != http.MethodGet {
			return notFoundPath()
		}
		regions := append([]string(nil), s.regions()...)
		sort.Strings(regions)
		page, next, err := pageOf("locations/"+project, regions, tok, size)
		if err != nil {
			return aipf(400, "INVALID_ARGUMENT", "Invalid page token: %s", tok)
		}
		out := &dnsv1.ListLocationsResponse{NextPageToken: next, Locations: []*dnsv1.Location{}}
		for _, l := range page {
			out.Locations = append(out.Locations, location(project, l))
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 1:
		if r.Method != http.MethodGet {
			return notFoundPath()
		}
		if !s.isRegion(rest[0]) {
			return aipf(404, "NOT_FOUND", "Location %s not found.", "projects/"+project+"/locations/"+rest[0])
		}
		writeJSON(w, location(project, rest[0]))
		return nil
	}
	loc := rest[0]
	if !s.isRegion(loc) {
		return aipf(404, "NOT_FOUND", "Location %s not found.", "projects/"+project+"/locations/"+loc)
	}
	parent := "projects/" + project + "/locations/" + loc
	switch rest[1] {
	case "outboundEndpoints":
		return s.serveEndpoints(w, r, parent, loc, rest[2:], size, tok)
	case "operations":
		return s.serveOperations(w, r, parent, rest[2:], size, tok)
	}
	return notFoundPath()
}

func location(project, region string) *dnsv1.Location {
	return &dnsv1.Location{Name: "projects/" + project + "/locations/" + region, LocationId: region}
}

func (s *Server) serveEndpoints(w http.ResponseWriter, r *http.Request, parent, region string, rest []string, size int, tok string) error {
	q := r.URL.Query()
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		out, err := s.ListOutboundEndpoints(parent, size, tok)
		if err != nil {
			return err
		}
		writeJSON(w, out)
		return nil
	case len(rest) == 0 && r.Method == http.MethodPost:
		var e dnsv1.OutboundEndpoint
		if _, err := decode(r, "outbound_endpoint", &e); err != nil {
			return err
		}
		op, err := s.CreateOutboundEndpoint(parent, region, q.Get("outboundEndpointId"), &e)
		if err != nil {
			return err
		}
		writeJSON(w, op)
		return nil
	case len(rest) == 1:
		name := parent + "/outboundEndpoints/" + rest[0]
		switch r.Method {
		case http.MethodGet:
			out, err := s.GetOutboundEndpoint(name)
			if err != nil {
				return err
			}
			writeJSON(w, out)
			return nil
		case http.MethodDelete:
			op, err := s.DeleteOutboundEndpoint(name)
			if err != nil {
				return err
			}
			writeJSON(w, op)
			return nil
		case http.MethodPatch:
			var e dnsv1.OutboundEndpoint
			present, err := decode(r, "outbound_endpoint", &e)
			if err != nil {
				return err
			}
			op, err := s.PatchOutboundEndpoint(name, &e, present, q.Get("updateMask"))
			if err != nil {
				return err
			}
			writeJSON(w, op)
			return nil
		}
	}
	return aipf(404, "NOT_FOUND", "The requested URL %s was not found on this server.", r.URL.Path)
}

func copyEndpoint(e *dnsv1.OutboundEndpoint) *dnsv1.OutboundEndpoint {
	raw, _ := json.Marshal(e)
	var out dnsv1.OutboundEndpoint
	_ = json.Unmarshal(raw, &out)
	return &out
}

// opLocked records a done operation of verb on target, with response
// (nil for a deletion's google.protobuf.Empty).
func (s *Server) opLocked(parent, verb, target string, response any) *dnsv1.GoogleLongrunningOperation {
	s.opSeq++
	name := fmt.Sprintf("%s/operations/operation-%d-%d", parent, s.opts.Now().UnixMilli(), s.opSeq)
	now := s.stamp()
	meta, _ := json.Marshal(map[string]any{"@type": "type.googleapis.com/google.cloud.dns.v1.OperationMetadata",
		"createTime": now, "endTime": now, "target": target, "verb": verb, "apiVersion": "v1"})
	var resp []byte
	if response == nil {
		resp, _ = json.Marshal(map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"})
	} else {
		raw, _ := json.Marshal(response)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["@type"] = "type.googleapis.com/google.cloud.dns.v1.OutboundEndpoint"
		resp, _ = json.Marshal(m)
	}
	op := &dnsv1.GoogleLongrunningOperation{Name: name, Done: true, Metadata: googleapi.RawMessage(meta), Response: googleapi.RawMessage(resp)}
	s.ops[name] = op
	return op
}

// CreateOutboundEndpoint is outboundEndpoints.create.
func (s *Server) CreateOutboundEndpoint(parent, region, id string, e *dnsv1.OutboundEndpoint) (*dnsv1.GoogleLongrunningOperation, error) {
	if id == "" {
		return nil, aipf(400, "INVALID_ARGUMENT", "outbound_endpoint_id is required.")
	}
	if !endpointIDRE.MatchString(id) {
		return nil, aipf(400, "INVALID_ARGUMENT", "Invalid outbound_endpoint_id %q.", id)
	}
	if e.Network == "" {
		return nil, aipf(400, "INVALID_ARGUMENT", "outbound_endpoint.network is required.")
	}
	if e.Subnetwork == "" {
		return nil, aipf(400, "INVALID_ARGUMENT", "outbound_endpoint.subnetwork is required.")
	}
	if len(e.Description) > 1024 {
		return nil, aipf(400, "INVALID_ARGUMENT", "outbound_endpoint.description is longer than 1024 characters.")
	}
	if err := checkLabels("outbound_endpoint.labels", e.Labels); err != nil {
		return nil, err
	}
	project := projectOf(parent)
	if s.opts.Subnetworks == nil {
		return nil, aipf(400, "INVALID_ARGUMENT", "Invalid outbound_endpoint.subnetwork %q.", e.Subnetwork)
	}
	info, err := s.opts.Subnetworks(e.Network, e.Subnetwork, project, e.EndpointIp)
	if err != nil {
		return nil, aipf(400, "INVALID_ARGUMENT", "%v", err)
	}
	if info.Region != region {
		return nil, aipf(400, "INVALID_ARGUMENT", "The subnetwork %s is not in %s.", info.Subnetwork, region)
	}
	if info.Purpose != "REGIONAL_MANAGED_PROXY" {
		// "The source IP addresses ... come from the regional proxy-only
		// subnet".
		return nil, aipf(400, "INVALID_ARGUMENT", "The subnetwork %s is not a proxy-only subnet (purpose REGIONAL_MANAGED_PROXY).", info.Subnetwork)
	}
	name := parent + "/outboundEndpoints/" + id
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.endpoints[name]; ok {
		return nil, aipf(409, "ALREADY_EXISTS", "Resource '%s' already exists", name)
	}
	n := 0
	for k, x := range s.endpoints {
		if strings.HasPrefix(k, parent+"/") {
			n++
		}
		if x.EndpointIp == info.IP && x.Subnetwork == computeURL+info.Subnetwork {
			return nil, aipf(400, "INVALID_ARGUMENT", "The address %s is in use by %s.", info.IP, k)
		}
	}
	if n >= MaxEndpointsPerRegion {
		return nil, aipf(429, "RESOURCE_EXHAUSTED", "Quota exceeded: at most %d outbound endpoints per project per region.", MaxEndpointsPerRegion)
	}
	now := s.stamp()
	out := &dnsv1.OutboundEndpoint{Name: name, Network: computeURL + info.Network, Subnetwork: computeURL + info.Subnetwork,
		EndpointIp: info.IP, Description: e.Description, Labels: e.Labels, Annotations: e.Annotations, CreateTime: now, UpdateTime: now}
	s.endpoints[name] = out
	op := s.opLocked(parent, "create", name, out)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return op, nil
}

// GetOutboundEndpoint is outboundEndpoints.get.
func (s *Server) GetOutboundEndpoint(name string) (*dnsv1.OutboundEndpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.endpoints[name]
	if !ok {
		return nil, aipf(404, "NOT_FOUND", "Resource '%s' was not found", name)
	}
	return copyEndpoint(e), nil
}

// ListOutboundEndpoints is outboundEndpoints.list, by name.
func (s *Server) ListOutboundEndpoints(parent string, size int, tok string) (*dnsv1.ListOutboundEndpointsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for k := range s.endpoints {
		if strings.HasPrefix(k, parent+"/outboundEndpoints/") {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	page, next, err := pageOf("endpoints/"+parent, names, tok, size)
	if err != nil {
		return nil, aipf(400, "INVALID_ARGUMENT", "Invalid page token: %s", tok)
	}
	out := &dnsv1.ListOutboundEndpointsResponse{NextPageToken: next}
	for _, n := range page {
		out.OutboundEndpoints = append(out.OutboundEndpoints, copyEndpoint(s.endpoints[n]))
	}
	return out, nil
}

// endpointUsersLocked are the zones and policies that use endpoint name.
func (s *Server) endpointUsersLocked(name string) []string {
	var out []string
	for _, z := range s.zones {
		if fc := z.Zone.ForwardingConfig; fc != nil {
			for _, e := range fc.OutboundEndpoints {
				if strings.TrimPrefix(e.Name, "//dns.googleapis.com/") == name {
					out = append(out, "projects/"+z.Project+"/managedZones/"+z.Zone.Name)
				}
			}
		}
	}
	for _, p := range s.policies {
		if c := p.Policy.AlternativeNameServerConfig; c != nil {
			for _, e := range c.OutboundEndpoints {
				if strings.TrimPrefix(e.Name, "//dns.googleapis.com/") == name {
					out = append(out, "projects/"+p.Project+"/policies/"+p.Policy.Name)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// DeleteOutboundEndpoint is outboundEndpoints.delete, refused while a zone
// or policy uses the endpoint.
func (s *Server) DeleteOutboundEndpoint(name string) (*dnsv1.GoogleLongrunningOperation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.endpoints[name]; !ok {
		return nil, aipf(404, "NOT_FOUND", "Resource '%s' was not found", name)
	}
	if users := s.endpointUsersLocked(name); len(users) > 0 {
		return nil, aipf(400, "FAILED_PRECONDITION", "The outbound endpoint %s is in use by %s.", name, strings.Join(users, ", "))
	}
	delete(s.endpoints, name)
	op := s.opLocked(name[:strings.Index(name, "/outboundEndpoints/")], "delete", name, nil)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	s.gen++
	return op, nil
}

// PatchOutboundEndpoint is outboundEndpoints.patch: its description,
// labels and annotations change ("Immutable" network, subnetwork and
// endpointIp).
func (s *Server) PatchOutboundEndpoint(name string, e *dnsv1.OutboundEndpoint, present map[string]bool, mask string) (*dnsv1.GoogleLongrunningOperation, error) {
	fields := map[string]bool{}
	if mask == "" {
		for k := range present {
			fields[k] = true
		}
	} else {
		for _, f := range strings.Split(mask, ",") {
			f = strings.TrimSpace(f)
			switch f {
			case "description", "labels", "annotations":
				fields[f] = true
			case "network", "subnetwork", "endpoint_ip", "endpointIp":
				return nil, aipf(400, "INVALID_ARGUMENT", "The field %s is immutable.", f)
			default:
				return nil, aipf(400, "INVALID_ARGUMENT", "Invalid update_mask path %q.", f)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.endpoints[name]
	if !ok {
		return nil, aipf(404, "NOT_FOUND", "Resource '%s' was not found", name)
	}
	next := copyEndpoint(cur)
	for f := range fields {
		switch f {
		case "description":
			if len(e.Description) > 1024 {
				return nil, aipf(400, "INVALID_ARGUMENT", "outbound_endpoint.description is longer than 1024 characters.")
			}
			next.Description = e.Description
		case "labels":
			if err := checkLabels("outbound_endpoint.labels", e.Labels); err != nil {
				return nil, err
			}
			next.Labels = e.Labels
		case "annotations":
			next.Annotations = e.Annotations
		case "network", "subnetwork", "endpointIp":
			if (f == "network" && e.Network != "" && strings.TrimPrefix(e.Network, computeURL) != strings.TrimPrefix(cur.Network, computeURL)) ||
				(f == "subnetwork" && e.Subnetwork != "" && strings.TrimPrefix(e.Subnetwork, computeURL) != strings.TrimPrefix(cur.Subnetwork, computeURL)) ||
				(f == "endpointIp" && e.EndpointIp != "" && e.EndpointIp != cur.EndpointIp) {
				return nil, aipf(400, "INVALID_ARGUMENT", "The field %s is immutable.", f)
			}
		}
	}
	next.UpdateTime = s.stamp()
	s.endpoints[name] = next
	op := s.opLocked(name[:strings.Index(name, "/outboundEndpoints/")], "update", name, next)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return op, nil
}

func (s *Server) serveOperations(w http.ResponseWriter, r *http.Request, parent string, rest []string, size int, tok string) error {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		s.mu.Lock()
		var names []string
		for k := range s.ops {
			if strings.HasPrefix(k, parent+"/operations/") {
				names = append(names, k)
			}
		}
		sort.Strings(names)
		page, next, err := pageOf("ops/"+parent, names, tok, size)
		if err != nil {
			s.mu.Unlock()
			return aipf(400, "INVALID_ARGUMENT", "Invalid page token: %s", tok)
		}
		out := &dnsv1.GoogleLongrunningListOperationsResponse{NextPageToken: next}
		for _, n := range page {
			out.Operations = append(out.Operations, s.ops[n])
		}
		s.mu.Unlock()
		writeJSON(w, out)
		return nil
	case len(rest) == 1:
		id, verb, _ := strings.Cut(rest[0], ":")
		name := parent + "/operations/" + id
		s.mu.Lock()
		defer s.mu.Unlock()
		op, ok := s.ops[name]
		if !ok {
			return aipf(404, "NOT_FOUND", "Operation '%s' was not found", name)
		}
		switch {
		case verb == "" && r.Method == http.MethodGet:
			writeJSON(w, op)
			return nil
		case verb == "cancel" && r.Method == http.MethodPost:
			// Every operation is done when it is returned: nothing is
			// left to cancel.
			writeJSON(w, struct{}{})
			return nil
		case verb == "" && r.Method == http.MethodDelete:
			delete(s.ops, name)
			if err := s.saveLocked(); err != nil {
				return err
			}
			writeJSON(w, struct{}{})
			return nil
		}
	}
	return aipf(404, "NOT_FOUND", "The requested URL %s was not found on this server.", r.URL.Path)
}

// EndpointAddrs are the outbound endpoints' addresses and networks, by
// name, for Compute Engine to keep them in use.
func (s *Server) EndpointAddrs() map[string]SubnetInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]SubnetInfo{}
	for n, e := range s.endpoints {
		out[n] = SubnetInfo{Network: strings.TrimPrefix(e.Network, computeURL), Subnetwork: strings.TrimPrefix(e.Subnetwork, computeURL), IP: e.EndpointIp}
	}
	return out
}
