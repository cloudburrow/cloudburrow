package backupdr

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Management servers (#1524), as the v1 reference and google/cloud/
// backupdr/v1/backupdr.proto describe them (re-read 2026-12-01:
// https://docs.cloud.google.com/backup-disaster-recovery/docs/reference/rest/v1/projects.locations.managementServers):
// create (managementServerId, requestId), get, list (a location or "-"),
// delete, and the resource's IAM policy. A management server is
// type BACKUP_RESTORE ("Instance for backup and restore management (i.e.,
// AGM)"); its networks are optional ("optional if MS is created without
// PSA"), at most one ("For this version, only a single network is
// supported"), peered by PRIVATE_SERVICE_ACCESS ("only
// PRIVATE_SERVICE_ACCESS is supported"); its description is "2048
// characters or less". When this instance serves Compute Engine, the
// network must exist.
//
// What is not run: the management console itself, Google's AGM (Actifio
// Global Manager) web UI and API on a Google-managed VM, which Google does
// not distribute. The record's managementUri names this service's /agm/
// paths, which answer UNIMPLEMENTED with that reason, rather than a URL of
// Google's that no client could reach; oauth2ClientId and baProxyUri,
// which only the AGM uses, are left out.
//
// UNVERIFIED (re-read 2026-12-01, the reference and the deployment guide
// quote no error): a second management server in a project is
// ALREADY_EXISTS ("Each Backup and DR deployment includes a single
// appliance management console"), one in a multi-region is
// INVALID_ARGUMENT (the console "can be activated only in" listed
// regions), and each refusal's wording.

type managementServer struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Type        string            `json:"type"`
	Networks    []msNetwork       `json:"networks,omitempty"`
	CreateTime  string            `json:"createTime"`
	UpdateTime  string            `json:"updateTime"`
	UID         string            `json:"uid"`
}

type msNetwork struct {
	Network     string `json:"network"`
	PeeringMode string `json:"peeringMode"`
}

// msNetworkRE is a network's relative name, as the reference's sample
// gives it.
var msNetworkRE = regexp.MustCompile(`^projects/([^/]+)/global/networks/([a-z]([-a-z0-9]{0,61}[a-z0-9])?)$`)

// uuidRE is a request ID: "a valid UUID with the exception that zero UUID
// is not supported".
var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func checkRequestID(id string) error {
	if id == "" {
		return nil
	}
	if !uuidRE.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" {
		return invalid("requestId %q must be a valid UUID other than the zero UUID.", id)
	}
	return nil
}

// agmWhy is why the management console's own UI and API are refused.
const agmWhy = "the management server's console is Google's AGM (Actifio Global Manager) web UI and API, run by Google on a " +
	"Google-managed VM peered with your network; Google does not distribute it, so CloudBurrow keeps the management server's " +
	"record and runs no console; protect resources with backup vaults and backup plans, which need none (docs/backupdr.md)"

func (s *Server) msJSON(m *managementServer) map[string]any {
	out := map[string]any{"name": m.Name, "type": m.Type, "state": "READY", "createTime": m.CreateTime, "updateTime": m.UpdateTime,
		"etag": strconv.Quote(m.UpdateTime), "satisfiesPzs": false, "satisfiesPzi": false}
	base := "http://" + s.Addr() + "/agm/" + m.Name
	out["managementUri"] = map[string]any{"webUi": base + "/ui", "api": base + "/api"}
	if m.Description != "" {
		out["description"] = m.Description
	}
	if len(m.Labels) > 0 {
		out["labels"] = m.Labels
	}
	if len(m.Networks) > 0 {
		var nets []any
		for _, n := range m.Networks {
			nets = append(nets, map[string]any{"network": n.Network, "peeringMode": n.PeeringMode})
		}
		out["networks"] = nets
	}
	return out
}

// managementServers routes .../managementServers[/{id}][:verb].
func (s *Server) managementServers(r *http.Request, project, location string, rest []string, verb string) (string, any, error) {
	const pre = "backupdr.projects.locations.managementServers."
	loc := "projects/" + project + "/locations/" + location
	get, post, del := r.Method == http.MethodGet, r.Method == http.MethodPost, r.Method == http.MethodDelete
	switch {
	case len(rest) == 1 && get && verb == "":
		out, err := s.listManagementServers(project, location)
		return pre + "list", out, err
	case len(rest) == 1 && post && verb == "":
		out, err := s.createManagementServer(r, project, location)
		return pre + "create", out, err
	case len(rest) == 2 && get && verb == "":
		out, err := s.getManagementServer(loc + "/managementServers/" + rest[1])
		return pre + "get", out, err
	case len(rest) == 2 && del && verb == "":
		out, err := s.deleteManagementServer(r, loc, loc+"/managementServers/"+rest[1])
		return pre + "delete", out, err
	case len(rest) == 2 && get && verb == "getIamPolicy":
		out, err := s.msGetPolicy(loc + "/managementServers/" + rest[1])
		return pre + "getIamPolicy", out, err
	case len(rest) == 2 && post && verb == "setIamPolicy":
		out, err := s.msSetPolicy(r, loc+"/managementServers/"+rest[1])
		return pre + "setIamPolicy", out, err
	case len(rest) == 2 && post && verb == "testIamPermissions":
		out, err := s.msTestPermissions(r, loc+"/managementServers/"+rest[1])
		return pre + "testIamPermissions", out, err
	}
	what := strings.Join(rest, "/")
	if verb != "" {
		what += ":" + verb
	}
	return "backupdr.projects.locations.managementServers", nil, notFound("%s %s is not a Backup and DR API v1 method", r.Method, what)
}

func (s *Server) createManagementServer(r *http.Request, project, location string) (any, error) {
	id := param(r, "managementServerId")
	if err := checkID("managementServerId", id); err != nil {
		return nil, err
	}
	if err := checkRequestID(param(r, "requestId")); err != nil {
		return nil, err
	}
	if location == "-" || IsMultiRegion(location) || !isRegion(location) {
		return nil, invalid("A management server is created in a region where Backup and DR is available (%s), not %q.",
			strings.Join(Regions, ", "), location)
	}
	var body struct {
		Description string            `json:"description"`
		Labels      map[string]string `json:"labels"`
		Type        string            `json:"type"`
		Networks    []msNetwork       `json:"networks"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	if len(body.Description) > 2048 {
		return nil, invalid("managementServer.description must be 2048 characters or less.")
	}
	switch body.Type {
	case "", "INSTANCE_TYPE_UNSPECIFIED":
		body.Type = "BACKUP_RESTORE"
	case "BACKUP_RESTORE":
	default:
		return nil, invalid("managementServer.type %q is not BACKUP_RESTORE.", body.Type)
	}
	if len(body.Networks) > 1 {
		return nil, invalid("managementServer.networks: only a single network is supported, not %d.", len(body.Networks))
	}
	for i := range body.Networks {
		n := &body.Networks[i]
		switch n.PeeringMode {
		case "", "PEERING_MODE_UNSPECIFIED":
			n.PeeringMode = "PRIVATE_SERVICE_ACCESS"
		case "PRIVATE_SERVICE_ACCESS":
		default:
			return nil, invalid("managementServer.networks[%d].peeringMode %q: only PRIVATE_SERVICE_ACCESS is supported.", i, n.PeeringMode)
		}
		m := msNetworkRE.FindStringSubmatch(n.Network)
		if m == nil {
			return nil, invalid("managementServer.networks[%d].network must be projects/{project}/global/networks/{network}, not %q.", i, n.Network)
		}
		if err := s.checkNetwork(m[1], m[2]); err != nil {
			return nil, err
		}
	}
	loc := "projects/" + project + "/locations/" + location
	name := loc + "/managementServers/" + id
	s.mu.Lock()
	if s.st.ManagementServers == nil {
		s.st.ManagementServers = map[string]*managementServer{}
	}
	if s.st.ManagementServers[name] != nil {
		s.mu.Unlock()
		return nil, errorf(http.StatusConflict, "ALREADY_EXISTS", "Management server %s already exists.", name)
	}
	for n := range s.st.ManagementServers {
		if strings.HasPrefix(n, "projects/"+project+"/") {
			s.mu.Unlock()
			return nil, errorf(http.StatusConflict, "ALREADY_EXISTS",
				"Project %s already has the management server %s: a Backup and DR deployment has a single management console.", project, n)
		}
	}
	now := s.stamp()
	m := &managementServer{Name: name, Description: body.Description, Labels: body.Labels, Type: body.Type, Networks: body.Networks,
		CreateTime: now, UpdateTime: now, UID: newID()}
	s.st.ManagementServers[name] = m
	err := s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.opDone(loc, "create", name, s.msJSON(m), "google.cloud.backupdr.v1.ManagementServer", nil), nil
}

func isRegion(loc string) bool {
	for _, r := range Regions {
		if r == loc {
			return true
		}
	}
	return false
}

// checkNetwork checks a VPC network exists, when Compute Engine is served.
func (s *Server) checkNetwork(project, network string) error {
	s.mu.Lock()
	f := s.compute
	s.mu.Unlock()
	if f == nil {
		return nil
	}
	c := f()
	if c == nil {
		return nil
	}
	if _, err := c.Call(http.MethodGet, project, "global/networks/"+network, nil, nil); err != nil {
		if isNotFound(err) {
			return invalid("managementServer.networks: network projects/%s/global/networks/%s does not exist.", project, network)
		}
		return computeError(err)
	}
	// PRIVATE_SERVICE_ACCESS peers the management server through the
	// network's Service Networking connection (#2488): "Connect using
	// Private Service Access to the Management Server. Private services
	// access provides an IP address range for multiple Google Cloud
	// services" (NetworkConfig.PeeringMode, the v1 reference), so a
	// network with no connection has no range to peer it into, as Cloud
	// SQL, AlloyDB, Memorystore and Filestore refuse one (#2476, #2482).
	// The refusal's code and wording are UNVERIFIED (re-read 2026-12-03: the
	// reference, the deployment plan and the preparation pages quote no
	// error: docs.cloud.google.com/backup-disaster-recovery/docs/deployment/
	// deployment-plan and deployment-prep).
	if psa, ok := c.(PrivateServicesAccess); ok {
		rel := "projects/" + project + "/global/networks/" + network
		if r, ok := psa.ResolveNetwork(rel, ""); ok {
			rel = r
		}
		if len(psa.ConnectedRanges(rel)) == 0 {
			return precondition("managementServer.networks: network %s has no private services access connection: allocate an IP range "+
				"on it (a global address with purpose VPC_PEERING) and connect it to servicenetworking.googleapis.com before creating a "+
				"management server with peering mode PRIVATE_SERVICE_ACCESS.", rel)
		}
	}
	return nil
}

// PrivateServicesAccess is the Compute Engine side of private services
// access: a network's ranges that its Service Networking connection
// reserves (none without a connection). A Compute that implements it
// makes management servers need the connection (#2488).
type PrivateServicesAccess interface {
	ResolveNetwork(ref, project string) (string, bool)
	ConnectedRanges(network string) map[string]*net.IPNet
}

func (s *Server) getManagementServer(name string) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.st.ManagementServers[name]
	if m == nil {
		return nil, notFound("Management server %s does not exist.", name)
	}
	return s.msJSON(m), nil
}

func (s *Server) listManagementServers(project, location string) (any, error) {
	if location != "-" && !isRegion(location) && !IsMultiRegion(location) {
		return nil, invalid("Location %q is not a Backup and DR location.", location)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for n := range s.st.ManagementServers {
		if (location == "-" && strings.HasPrefix(n, "projects/"+project+"/locations/")) ||
			strings.HasPrefix(n, "projects/"+project+"/locations/"+location+"/") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := []any{}
	for _, n := range names {
		out = append(out, s.msJSON(s.st.ManagementServers[n]))
	}
	return map[string]any{"managementServers": out}, nil
}

func (s *Server) deleteManagementServer(r *http.Request, loc, name string) (any, error) {
	if err := checkRequestID(param(r, "requestId")); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.st.ManagementServers[name] == nil {
		s.mu.Unlock()
		return nil, notFound("Management server %s does not exist.", name)
	}
	delete(s.st.ManagementServers, name)
	delete(s.st.Policies, name)
	err := s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.opDone(loc, "delete", name, nil, "", nil), nil
}

// policyEtag is a policy's etag: a hash of its bindings, base64 as the
// IAM API's bytes field.
func policyEtag(p map[string]any) string {
	cp := map[string]any{}
	for k, v := range p {
		if k != "etag" {
			cp[k] = v
		}
	}
	b, _ := json.Marshal(cp)
	h := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(h[:8])
}

func (s *Server) msPolicyLocked(name string) map[string]any {
	p := s.st.Policies[name]
	if p == nil {
		p = map[string]any{"version": 1}
	}
	out := copyMap(p)
	out["etag"] = policyEtag(p)
	return out
}

func (s *Server) msGetPolicy(name string) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.ManagementServers[name] == nil {
		return nil, notFound("Management server %s does not exist.", name)
	}
	return s.msPolicyLocked(name), nil
}

func (s *Server) msSetPolicy(r *http.Request, name string) (any, error) {
	var body struct {
		Policy map[string]any `json:"policy"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	if body.Policy == nil {
		return nil, invalid("policy is required.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.ManagementServers[name] == nil {
		return nil, notFound("Management server %s does not exist.", name)
	}
	if e, _ := body.Policy["etag"].(string); e != "" && e != s.msPolicyLocked(name)["etag"] {
		return nil, errorf(http.StatusConflict, "ABORTED", "The policy's etag %q is not the current one: read the policy again.", e)
	}
	p := copyMap(body.Policy)
	delete(p, "etag")
	if _, ok := p["version"]; !ok {
		p["version"] = 1
	}
	if s.st.Policies == nil {
		s.st.Policies = map[string]map[string]any{}
	}
	s.st.Policies[name] = p
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s.msPolicyLocked(name), nil
}

// msTestPermissions answers the permissions asked that are the
// management server's: CloudBurrow enforces no policy on it, and a
// missing one answers "an empty set of permissions, not a NOT_FOUND
// error", as the reference says.
func (s *Server) msTestPermissions(r *http.Request, name string) (any, error) {
	var body struct {
		Permissions []string `json:"permissions"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	s.mu.Lock()
	exists := s.st.ManagementServers[name] != nil
	s.mu.Unlock()
	out := map[string]any{}
	if !exists {
		return out, nil
	}
	var perms []string
	for _, p := range body.Permissions {
		if strings.HasPrefix(p, "backupdr.managementServers.") {
			perms = append(perms, p)
		}
	}
	if len(perms) > 0 {
		out["permissions"] = perms
	}
	return out, nil
}

// serveAGM answers the management console's UI and API paths that a
// management server's managementUri names.
func (s *Server) serveAGM(w http.ResponseWriter, r *http.Request) {
	s.fail(w, "backupdr.agm", unimplemented("the management console at "+r.URL.Path, agmWhy))
}
