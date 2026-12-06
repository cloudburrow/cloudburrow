package networkconnectivity

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Network Connectivity Center hubs (#2400): HubService
// (https://docs.cloud.google.com/network-connectivity/docs/reference/networkconnectivity/rest/v1/projects.locations.global.hubs,
// .../hubs.groups, .../hubs.routeTables, .../hubs.routeTables.routes and
// projects.locations.spokes, re-read 2026-12-02), as
// network-connectivity/docs/network-connectivity-center/how-to/
// working-with-hubs-spokes and concepts/connectivity-topologies describe
// it. A hub is global; its preset topology, MESH (the default) or STAR, is
// fixed at creation, and makes its groups and their route tables: default
// for a mesh, center and edge for a star (UNVERIFIED, re-read 2026-12-02:
// the pages name the groups, not the route tables, whose names here are
// the groups'). A hub with spokes cannot be deleted ("Before you can
// delete a hub, you must delete its spokes").

// hubs is the hubs' collection.
const hubsColl = "hubs"

var (
	globalParentRE = regexp.MustCompile(`^projects/([^/]+)/locations/global$`)
	hubNameRE      = regexp.MustCompile(`^projects/([^/]+)/locations/global/hubs/([^/]+)$`)
	groupNameRE    = regexp.MustCompile(`^(projects/[^/]+/locations/global/hubs/[^/]+)/groups/([^/]+)$`)
	tableNameRE    = regexp.MustCompile(`^(projects/[^/]+/locations/global/hubs/[^/]+)/routeTables/([^/]+)$`)
	routeNameRE    = regexp.MustCompile(`^(projects/[^/]+/locations/global/hubs/[^/]+/routeTables/[^/]+)/routes/([^/]+)$`)
)

// routeMeta keeps a route's UID and creation time while it exists.
type routeMeta struct {
	UID     string    `json:"uid"`
	Created time.Time `json:"created"`
}

// globalParent splits projects/P/locations/global.
func globalParent(field, name string) (string, error) {
	m := globalParentRE.FindStringSubmatch(name)
	if m == nil {
		if parentRE.MatchString(name) {
			return "", apierror.InvalidArgument("%s %q: hubs are global; use projects/{project}/locations/global", field, name)
		}
		return "", apierror.InvalidArgument("%s %q must be projects/{project}/locations/global", field, name)
	}
	return m[1], nil
}

// hubRel is a hub reference as its name: a URL or
// //networkconnectivity.googleapis.com/ name loses its prefix.
func hubRel(ref string) string {
	ref = strings.TrimSpace(ref)
	if i := strings.Index(ref, "projects/"); i > 0 {
		ref = ref[i:]
	}
	return ref
}

func (s *Server) hubNotFound(name string) error {
	return apierror.NotFound("Resource '%s' was not found", name)
}

// groupsOf are a topology's groups.
func groupsOf(t ncpb.PresetTopology) []string {
	if t == ncpb.PresetTopology_STAR {
		return []string{"center", "edge"}
	}
	return []string{"default"}
}

func (s *Server) CreateHub(_ context.Context, req *ncpb.CreateHubRequest) (*longrunningpb.Operation, error) {
	if _, err := globalParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	if err := checkID("hub_id", req.GetHubId()); err != nil {
		return nil, err
	}
	in := req.GetHub()
	if in == nil {
		return nil, apierror.InvalidArgument("hub is required")
	}
	h := clone(in)
	h.Name = req.GetParent() + "/hubs/" + req.GetHubId()
	switch h.GetPresetTopology() {
	case ncpb.PresetTopology_PRESET_TOPOLOGY_UNSPECIFIED:
		h.PresetTopology = ncpb.PresetTopology_MESH
	case ncpb.PresetTopology_MESH, ncpb.PresetTopology_STAR:
	default:
		return nil, apierror.InvalidArgument("hub.preset_topology %s is not supported: use MESH or STAR", h.GetPresetTopology())
	}
	if h.GetPolicyMode() == ncpb.PolicyMode_POLICY_MODE_UNSPECIFIED {
		h.PolicyMode = ncpb.PolicyMode_PRESET
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.hubs[h.Name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", h.Name)
	}
	if err := s.checkHubQuotaLocked(segment(h.Name, 1)); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.now())
	h.CreateTime, h.UpdateTime = now, now
	h.UniqueId = newUUID()
	h.State = ncpb.State_ACTIVE
	h.RoutingVpcs, h.RouteTables, h.SpokeSummary = nil, nil, nil
	for _, g := range groupsOf(h.GetPresetTopology()) {
		table := h.Name + "/routeTables/" + g
		s.groups[h.Name+"/groups/"+g] = &ncpb.Group{Name: h.Name + "/groups/" + g, CreateTime: now, UpdateTime: now,
			Uid: newUUID(), State: ncpb.State_ACTIVE, RouteTable: table}
		s.routeTables[table] = &ncpb.RouteTable{Name: table, CreateTime: now, UpdateTime: now, Uid: newUUID(), State: ncpb.State_ACTIVE}
	}
	s.hubs[h.Name] = h
	return s.opLocked(req.GetParent(), h.Name, "create", s.hubOutLocked(h))
}

// hubOutLocked is h as it is read: its route tables, routing VPCs and
// spoke summary filled in.
func (s *Server) hubOutLocked(h *ncpb.Hub) *ncpb.Hub {
	out := clone(h)
	out.RouteTables = nil
	for _, g := range groupsOf(h.GetPresetTopology()) {
		out.RouteTables = append(out.RouteTables, h.Name+"/routeTables/"+g)
	}
	types := map[ncpb.SpokeType]int64{}
	states := map[ncpb.State]int64{}
	reasons := map[ncpb.Spoke_StateReason_Code]int64{}
	routing := map[string]bool{}
	for _, sp := range s.hubSpokesLocked(h.Name) {
		types[sp.GetSpokeType()]++
		states[sp.GetState()]++
		for _, r := range sp.GetReasons() {
			reasons[r.GetCode()]++
		}
		if n, _, _, s2s := hybridOf(sp); n != "" && s2s {
			routing[n] = true
		}
	}
	if len(types) > 0 {
		sum := &ncpb.SpokeSummary{}
		for _, t := range []ncpb.SpokeType{ncpb.SpokeType_VPN_TUNNEL, ncpb.SpokeType_INTERCONNECT_ATTACHMENT, ncpb.SpokeType_ROUTER_APPLIANCE,
			ncpb.SpokeType_VPC_NETWORK, ncpb.SpokeType_PRODUCER_VPC_NETWORK} {
			if types[t] > 0 {
				sum.SpokeTypeCounts = append(sum.SpokeTypeCounts, &ncpb.SpokeSummary_SpokeTypeCount{SpokeType: t, Count: types[t]})
			}
		}
		for _, st := range []ncpb.State{ncpb.State_ACTIVE, ncpb.State_INACTIVE, ncpb.State_CREATING, ncpb.State_DELETING, ncpb.State_UPDATING} {
			if states[st] > 0 {
				sum.SpokeStateCounts = append(sum.SpokeStateCounts, &ncpb.SpokeSummary_SpokeStateCount{State: st, Count: states[st]})
			}
		}
		for _, c := range []ncpb.Spoke_StateReason_Code{ncpb.Spoke_StateReason_PENDING_REVIEW, ncpb.Spoke_StateReason_REJECTED,
			ncpb.Spoke_StateReason_UPDATE_PENDING_REVIEW, ncpb.Spoke_StateReason_UPDATE_REJECTED} {
			if reasons[c] > 0 {
				sum.SpokeStateReasonCounts = append(sum.SpokeStateReasonCounts, &ncpb.SpokeSummary_SpokeStateReasonCount{StateReasonCode: c, Count: reasons[c]})
			}
		}
		out.SpokeSummary = sum
	}
	var rv []string
	for n := range routing {
		rv = append(rv, n)
	}
	sort.Strings(rv)
	for _, n := range rv {
		out.RoutingVpcs = append(out.RoutingVpcs, &ncpb.RoutingVPC{Uri: n})
	}
	return out
}

func (s *Server) GetHub(_ context.Context, req *ncpb.GetHubRequest) (*ncpb.Hub, error) {
	if !hubNameRE.MatchString(req.GetName()) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/global/hubs/{hub}", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.hubs[req.GetName()]
	if !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	return s.hubOutLocked(h), nil
}

func (s *Server) ListHubs(_ context.Context, req *ncpb.ListHubsRequest) (*ncpb.ListHubsResponse, error) {
	if _, err := globalParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	all := []*ncpb.Hub{}
	for _, k := range sortedKeys(s.hubs, req.GetParent()+"/hubs/") {
		all = append(all, s.hubOutLocked(s.hubs[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("hubs:"+req.GetParent(), all, req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func(h *ncpb.Hub) string { return h.GetName() })
	if err != nil {
		return nil, err
	}
	return &ncpb.ListHubsResponse{Hubs: out, NextPageToken: next}, nil
}

func (s *Server) UpdateHub(_ context.Context, req *ncpb.UpdateHubRequest) (*longrunningpb.Operation, error) {
	in := req.GetHub()
	if in == nil {
		return nil, apierror.InvalidArgument("hub is required")
	}
	m := hubNameRE.FindStringSubmatch(in.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("hub.name %q must be projects/{project}/locations/global/hubs/{hub}", in.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.hubs[in.GetName()]
	if !ok {
		return nil, s.hubNotFound(in.GetName())
	}
	next := clone(cur)
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"description", "labels"}
	}
	for _, p := range paths {
		switch p {
		case "description":
			next.Description = in.GetDescription()
		case "labels":
			next.Labels = in.GetLabels()
		case "export_psc", "exportPsc":
			next.ExportPsc = in.ExportPsc
		case "preset_topology", "presetTopology":
			return nil, apierror.InvalidArgument("preset_topology cannot be updated: a hub's topology is fixed when it is created")
		case "policy_mode", "policyMode":
			return nil, apierror.InvalidArgument("policy_mode cannot be updated")
		default:
			return nil, apierror.InvalidArgument("update_mask path %q is not a field of Hub that can be updated", p)
		}
	}
	next.UpdateTime = timestamppb.New(s.now())
	s.hubs[next.Name] = next
	return s.opLocked("projects/"+m[1]+"/locations/global", next.Name, "update", s.hubOutLocked(next))
}

func (s *Server) DeleteHub(_ context.Context, req *ncpb.DeleteHubRequest) (*longrunningpb.Operation, error) {
	m := hubNameRE.FindStringSubmatch(req.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/global/hubs/{hub}", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.hubs[req.GetName()]; !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	if sp := s.hubSpokesLocked(req.GetName()); len(sp) > 0 {
		return nil, apierror.FailedPrecondition("The hub %s has %d spoke(s): delete its spokes before deleting it", req.GetName(), len(sp))
	}
	delete(s.hubs, req.GetName())
	for k := range s.groups {
		if strings.HasPrefix(k, req.GetName()+"/") {
			delete(s.groups, k)
		}
	}
	for k := range s.routeTables {
		if strings.HasPrefix(k, req.GetName()+"/") {
			delete(s.routeTables, k)
		}
	}
	for k := range s.routeMeta {
		if strings.HasPrefix(k, req.GetName()+"/") {
			delete(s.routeMeta, k)
		}
	}
	s.syncLocked()
	return s.opLocked("projects/"+m[1]+"/locations/global", req.GetName(), "delete", nil)
}

// ListHubSpokes lists the hub's spokes, in any project, filtered by
// spoke_locations; the BASIC view (the default) has each spoke's name,
// unique ID, type, state and reasons, the DETAILED view all of it.
func (s *Server) ListHubSpokes(_ context.Context, req *ncpb.ListHubSpokesRequest) (*ncpb.ListHubSpokesResponse, error) {
	if !hubNameRE.MatchString(req.GetName()) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/global/hubs/{hub}", req.GetName())
	}
	s.mu.Lock()
	if _, ok := s.hubs[req.GetName()]; !ok {
		s.mu.Unlock()
		return nil, s.hubNotFound(req.GetName())
	}
	all := []*ncpb.Spoke{}
	for _, sp := range s.hubSpokesLocked(req.GetName()) {
		loc := strings.Split(sp.GetName(), "/")[3]
		if len(req.GetSpokeLocations()) > 0 && !hasString(req.GetSpokeLocations(), loc) {
			continue
		}
		out := clone(sp)
		if req.GetView() != ncpb.ListHubSpokesRequest_DETAILED {
			out = &ncpb.Spoke{Name: sp.GetName(), UniqueId: sp.GetUniqueId(), SpokeType: sp.GetSpokeType(), State: sp.GetState(),
				Reasons: sp.GetReasons(), Group: sp.GetGroup(), Hub: sp.GetHub()}
		}
		all = append(all, out)
	}
	s.mu.Unlock()
	out, next, err := listPage("hubspokes:"+req.GetName(), all, req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func(sp *ncpb.Spoke) string { return sp.GetName() })
	if err != nil {
		return nil, err
	}
	return &ncpb.ListHubSpokesResponse{Spokes: out, NextPageToken: next}, nil
}

// QueryHubStatus reports the hub's Private Service Connect connection
// propagation. Propagation (export_psc) is not built (docs/gaps.md), so a
// hub has no entries; group_by is still checked.
func (s *Server) QueryHubStatus(_ context.Context, req *ncpb.QueryHubStatusRequest) (*ncpb.QueryHubStatusResponse, error) {
	if !hubNameRE.MatchString(req.GetName()) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/global/hubs/{hub}", req.GetName())
	}
	for _, g := range strings.Split(req.GetGroupBy(), ",") {
		switch strings.TrimSpace(g) {
		case "", "psc_propagation_status.source_spoke", "psc_propagation_status.source_group", "psc_propagation_status.source_forwarding_rule",
			"psc_propagation_status.target_spoke", "psc_propagation_status.target_group", "psc_propagation_status.code":
		default:
			return nil, apierror.InvalidArgument("group_by field %q is not supported", strings.TrimSpace(g))
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.hubs[req.GetName()]; !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	return &ncpb.QueryHubStatusResponse{}, nil
}

// Groups.

func (s *Server) GetGroup(_ context.Context, req *ncpb.GetGroupRequest) (*ncpb.Group, error) {
	if !groupNameRE.MatchString(req.GetName()) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/global/hubs/{hub}/groups/{group}", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.groups[req.GetName()]
	if !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	return clone(g), nil
}

func (s *Server) ListGroups(_ context.Context, req *ncpb.ListGroupsRequest) (*ncpb.ListGroupsResponse, error) {
	if !hubNameRE.MatchString(req.GetParent()) {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/global/hubs/{hub}", req.GetParent())
	}
	s.mu.Lock()
	if _, ok := s.hubs[req.GetParent()]; !ok {
		s.mu.Unlock()
		return nil, s.hubNotFound(req.GetParent())
	}
	all := []*ncpb.Group{}
	for _, k := range sortedKeys(s.groups, req.GetParent()+"/groups/") {
		all = append(all, clone(s.groups[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("groups:"+req.GetParent(), all, req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func(g *ncpb.Group) string { return g.GetName() })
	if err != nil {
		return nil, err
	}
	return &ncpb.ListGroupsResponse{Groups: out, NextPageToken: next}, nil
}

// UpdateGroup updates a group's description, labels and auto-accept
// projects: a spoke of one of those projects is accepted at once.
func (s *Server) UpdateGroup(_ context.Context, req *ncpb.UpdateGroupRequest) (*longrunningpb.Operation, error) {
	in := req.GetGroup()
	if in == nil {
		return nil, apierror.InvalidArgument("group is required")
	}
	m := groupNameRE.FindStringSubmatch(in.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("group.name %q must be projects/{project}/locations/global/hubs/{hub}/groups/{group}", in.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.groups[in.GetName()]
	if !ok {
		return nil, s.hubNotFound(in.GetName())
	}
	next := clone(cur)
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"description", "labels", "auto_accept"}
	}
	for _, p := range paths {
		switch p {
		case "description":
			next.Description = in.GetDescription()
		case "labels":
			next.Labels = in.GetLabels()
		case "auto_accept", "autoAccept", "auto_accept.auto_accept_projects", "autoAccept.autoAcceptProjects":
			next.AutoAccept = clone(in.GetAutoAccept())
			if len(next.GetAutoAccept().GetAutoAcceptProjects()) == 0 {
				next.AutoAccept = nil
			}
		default:
			return nil, apierror.InvalidArgument("update_mask path %q is not a field of Group that can be updated", p)
		}
	}
	next.UpdateTime = timestamppb.New(s.now())
	s.groups[next.Name] = next
	project := strings.Split(m[1], "/")[1]
	return s.opLocked("projects/"+project+"/locations/global", next.Name, "update", clone(next))
}

// Route tables and routes.

func (s *Server) GetRouteTable(_ context.Context, req *ncpb.GetRouteTableRequest) (*ncpb.RouteTable, error) {
	if !tableNameRE.MatchString(req.GetName()) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/global/hubs/{hub}/routeTables/{route_table}", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.routeTables[req.GetName()]
	if !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	return clone(t), nil
}

func (s *Server) ListRouteTables(_ context.Context, req *ncpb.ListRouteTablesRequest) (*ncpb.ListRouteTablesResponse, error) {
	if !hubNameRE.MatchString(req.GetParent()) {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/global/hubs/{hub}", req.GetParent())
	}
	s.mu.Lock()
	if _, ok := s.hubs[req.GetParent()]; !ok {
		s.mu.Unlock()
		return nil, s.hubNotFound(req.GetParent())
	}
	all := []*ncpb.RouteTable{}
	for _, k := range sortedKeys(s.routeTables, req.GetParent()+"/routeTables/") {
		all = append(all, clone(s.routeTables[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("tables:"+req.GetParent(), all, req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func(t *ncpb.RouteTable) string { return t.GetName() })
	if err != nil {
		return nil, err
	}
	return &ncpb.ListRouteTablesResponse{RouteTables: out, NextPageToken: next}, nil
}

// routesLocked are table's routes now.
func (s *Server) routesLocked(table string) []*ncpb.Route {
	m := tableNameRE.FindStringSubmatch(table)
	if m == nil {
		return nil
	}
	group := m[1] + "/groups/" + m[2]
	out := []*ncpb.Route{}
	live := map[string]bool{}
	for _, r := range s.tableRoutesLocked(m[1], group) {
		rt := s.routeOf(table, r)
		if live[rt.Name] {
			continue
		}
		live[rt.Name] = true
		out = append(out, rt)
	}
	for k := range s.routeMeta {
		if strings.HasPrefix(k, table+"/routes/") && !live[k] {
			delete(s.routeMeta, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	return out
}

func (s *Server) GetRoute(_ context.Context, req *ncpb.GetRouteRequest) (*ncpb.Route, error) {
	m := routeNameRE.FindStringSubmatch(req.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/global/hubs/{hub}/routeTables/{route_table}/routes/{route}", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.routeTables[m[1]]; !ok {
		return nil, s.hubNotFound(m[1])
	}
	for _, r := range s.routesLocked(m[1]) {
		if r.GetName() == req.GetName() {
			return r, nil
		}
	}
	return nil, s.hubNotFound(req.GetName())
}

func (s *Server) ListRoutes(_ context.Context, req *ncpb.ListRoutesRequest) (*ncpb.ListRoutesResponse, error) {
	if !tableNameRE.MatchString(req.GetParent()) {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/global/hubs/{hub}/routeTables/{route_table}", req.GetParent())
	}
	s.mu.Lock()
	if _, ok := s.routeTables[req.GetParent()]; !ok {
		s.mu.Unlock()
		return nil, s.hubNotFound(req.GetParent())
	}
	all := s.routesLocked(req.GetParent())
	s.mu.Unlock()
	out, next, err := listPage("routes:"+req.GetParent(), all, req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func(r *ncpb.Route) string { return r.GetName() })
	if err != nil {
		return nil, err
	}
	return &ncpb.ListRoutesResponse{Routes: out, NextPageToken: next}, nil
}
