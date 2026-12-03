package datamigration

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Conversion workspaces (#2257), as Google's reference documents them
// (reference/rest/v1/projects.locations.conversionWorkspaces and
// .mappingRules with their methods' pages, oracle-to-postgresql/about-
// conversion-workspaces, read 2026-11-28): a workspace pairs a source
// engine (Oracle or SQL Server) with a PostgreSQL destination and holds
// three trees of database entities, SOURCE (seeded from the source),
// DRAFT (the source converted with the workspace's mapping rules) and
// DESTINATION (seeded from the destination), its mapping rules and the
// background jobs (seed, convert, apply, import rules) that change them.
// Every change leaves hasUncommittedChanges until commit, which records a
// revision (describeConversionWorkspaceRevisions), and rollback returns to
// the last commit. describeDatabaseEntities answers the latest commit's
// tree unless uncommitted or a commitId asks otherwise.
//
// Here the DESTINATION tree is read from the destination's real server
// (its catalog: schemas, tables with their columns, constraints, indexes
// and triggers, views, materialized views, sequences, functions and
// procedures), and an apply connects to that server. The SOURCE tree
// stays empty: seeding it needs an Oracle or SQL Server server, which runs
// only under a licence or EULA someone must accept (CloudBurrow accepts
// none and creates no Oracle profile), so convert has nothing to convert
// and apply nothing to apply. Mapping rules are kept, validated against
// the scopes the reference lists, and imported from Ora2Pg-style
// conversion mapping files.

var (
	cwRE   = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/conversionWorkspaces/([^/@]+)$`)
	ruleRE = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/conversionWorkspaces/[^/@]+)/mappingRules/([^/@]+)(?:@([0-9a-f]+))?$`)
	// ruleIDRE is a mapping rule's ID (UNVERIFIED: the create page says
	// only "Required. The ID of the rule to create."; resource IDs' usual
	// form, with underscores, which imported rules' IDs do not need).
	// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.conversionWorkspaces.mappingRules/create
	ruleIDRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)
)

// sqlServerEngine is DatabaseEngine SQLSERVER, which Google's v1 has
// (3, gcloud's datamigration_v1 messages) and clouddmspb v1.16.1 lacks.
const sqlServerEngine = dmspb.DatabaseEngine(3)

// cwTrees are a workspace's three entity trees.
type cwTrees struct {
	Source, Draft, Dest []*dmspb.DatabaseEntity
}

func (t cwTrees) clone() cwTrees {
	return cwTrees{Source: cloneAll(t.Source), Draft: cloneAll(t.Draft), Dest: cloneAll(t.Dest)}
}

// cwCommit is a committed revision.
type cwCommit struct {
	ID, Name string
	Time     time.Time
	WS       *dmspb.ConversionWorkspace
	Rules    []*dmspb.MappingRule
	Trees    cwTrees
}

// cwRecord is a conversion workspace with its rules, trees, revisions and
// background jobs.
type cwRecord struct {
	WS      *dmspb.ConversionWorkspace
	Rules   map[string]*dmspb.MappingRule
	Trees   cwTrees
	Commits []*cwCommit
	Jobs    []*dmspb.BackgroundJobLogEntry
	// Running is the background job that runs ("" none).
	Running string
}

func cloneAll[T proto.Message](in []T) []T {
	if in == nil {
		return nil
	}
	out := make([]T, len(in))
	for i, m := range in {
		out[i] = clone(m)
	}
	return out
}

func (r *cwRecord) rules() []*dmspb.MappingRule {
	out := make([]*dmspb.MappingRule, 0, len(r.Rules))
	for _, k := range sortedKeys(r.Rules, "") {
		out = append(out, r.Rules[k])
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].GetRuleOrder() < out[j].GetRuleOrder() })
	return out
}

// ---- persistence ----

type cwDisk struct {
	WS      json.RawMessage   `json:"workspace"`
	Rules   []json.RawMessage `json:"rules,omitempty"`
	Trees   cwTreesDisk       `json:"trees"`
	Commits []cwCommitDisk    `json:"commits,omitempty"`
	Jobs    []json.RawMessage `json:"jobs,omitempty"`
}

type cwTreesDisk struct {
	Source []json.RawMessage `json:"source,omitempty"`
	Draft  []json.RawMessage `json:"draft,omitempty"`
	Dest   []json.RawMessage `json:"destination,omitempty"`
}

type cwCommitDisk struct {
	ID    string            `json:"id"`
	Name  string            `json:"name,omitempty"`
	Time  time.Time         `json:"time"`
	WS    json.RawMessage   `json:"workspace"`
	Rules []json.RawMessage `json:"rules,omitempty"`
	Trees cwTreesDisk       `json:"trees"`
}

func pjAll[T proto.Message](in []T) ([]json.RawMessage, error) {
	var out []json.RawMessage
	for _, m := range in {
		b, err := overlay.Marshal(m)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

func unpjAll[T proto.Message](in []json.RawMessage, mk func() T) ([]T, error) {
	var out []T
	for _, b := range in {
		m := mk()
		if err := overlay.Unmarshal(b, m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func (t cwTrees) disk() (cwTreesDisk, error) {
	var d cwTreesDisk
	var err error
	if d.Source, err = pjAll(t.Source); err != nil {
		return d, err
	}
	if d.Draft, err = pjAll(t.Draft); err != nil {
		return d, err
	}
	d.Dest, err = pjAll(t.Dest)
	return d, err
}

func (d cwTreesDisk) trees() (cwTrees, error) {
	mk := func() *dmspb.DatabaseEntity { return &dmspb.DatabaseEntity{} }
	var t cwTrees
	var err error
	if t.Source, err = unpjAll(d.Source, mk); err != nil {
		return t, err
	}
	if t.Draft, err = unpjAll(d.Draft, mk); err != nil {
		return t, err
	}
	t.Dest, err = unpjAll(d.Dest, mk)
	return t, err
}

func (r *cwRecord) MarshalJSON() ([]byte, error) {
	var d cwDisk
	var err error
	if d.WS, err = overlay.Marshal(r.WS); err != nil {
		return nil, err
	}
	if d.Rules, err = pjAll(r.rules()); err != nil {
		return nil, err
	}
	if d.Trees, err = r.Trees.disk(); err != nil {
		return nil, err
	}
	for _, c := range r.Commits {
		cd := cwCommitDisk{ID: c.ID, Name: c.Name, Time: c.Time}
		if cd.WS, err = overlay.Marshal(c.WS); err != nil {
			return nil, err
		}
		if cd.Rules, err = pjAll(c.Rules); err != nil {
			return nil, err
		}
		if cd.Trees, err = c.Trees.disk(); err != nil {
			return nil, err
		}
		d.Commits = append(d.Commits, cd)
	}
	if d.Jobs, err = pjAll(r.Jobs); err != nil {
		return nil, err
	}
	return json.Marshal(d)
}

func (r *cwRecord) UnmarshalJSON(b []byte) error {
	var d cwDisk
	if err := json.Unmarshal(b, &d); err != nil {
		return err
	}
	r.WS = &dmspb.ConversionWorkspace{}
	if err := overlay.Unmarshal(d.WS, r.WS); err != nil {
		return err
	}
	rules, err := unpjAll(d.Rules, func() *dmspb.MappingRule { return &dmspb.MappingRule{} })
	if err != nil {
		return err
	}
	r.Rules = map[string]*dmspb.MappingRule{}
	for _, m := range rules {
		r.Rules[m.GetName()] = m
	}
	if r.Trees, err = d.Trees.trees(); err != nil {
		return err
	}
	for _, cd := range d.Commits {
		c := &cwCommit{ID: cd.ID, Name: cd.Name, Time: cd.Time, WS: &dmspb.ConversionWorkspace{}}
		if err := overlay.Unmarshal(cd.WS, c.WS); err != nil {
			return err
		}
		if c.Rules, err = unpjAll(cd.Rules, func() *dmspb.MappingRule { return &dmspb.MappingRule{} }); err != nil {
			return err
		}
		if c.Trees, err = cd.Trees.trees(); err != nil {
			return err
		}
		r.Commits = append(r.Commits, c)
	}
	r.Jobs, err = unpjAll(d.Jobs, func() *dmspb.BackgroundJobLogEntry { return &dmspb.BackgroundJobLogEntry{} })
	// A job that ran when the server stopped did not finish.
	for _, j := range r.Jobs {
		if j.GetFinishTime() == nil {
			j.CompletionState = dmspb.BackgroundJobLogEntry_FAILED
			j.CompletionComment = "the job was interrupted: CloudBurrow stopped while it ran"
		}
	}
	return err
}

// ---- workspaces ----

// workspaceLocked is the workspace named name; the caller holds mu.
func (s *Server) workspaceLocked(name string) (*cwRecord, error) {
	if !cwRE.MatchString(name) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/conversionWorkspaces/{conversion_workspace}", name)
	}
	r, ok := s.workspaces[name]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", name)
	}
	return r, nil
}

// touch marks r changed since its last commit; the caller holds mu.
func (s *Server) touch(r *cwRecord) {
	r.WS.HasUncommittedChanges = true
	r.WS.UpdateTime = ts(s.now())
}

// commitLocked records r's revision; the caller holds mu.
func (s *Server) commitLocked(r *cwRecord, name string) {
	now := s.now()
	id := randomHex(4)
	r.WS.LatestCommitId, r.WS.LatestCommitTime, r.WS.HasUncommittedChanges = id, ts(now), false
	r.WS.UpdateTime = ts(now)
	r.Commits = append(r.Commits, &cwCommit{ID: id, Name: name, Time: now, WS: clone(r.WS), Rules: cloneAll(r.rules()), Trees: r.Trees.clone()})
}

func checkEngines(ws *dmspb.ConversionWorkspace) error {
	switch e := ws.GetSource().GetEngine(); e {
	case dmspb.DatabaseEngine_ORACLE, sqlServerEngine:
	case dmspb.DatabaseEngine_DATABASE_ENGINE_UNSPECIFIED:
		return apierror.InvalidArgument("conversion_workspace.source.engine is required")
	default:
		return apierror.InvalidArgument("conversion_workspace.source.engine %s is not a conversion workspace's source: it must be ORACLE or SQLSERVER", e)
	}
	if ws.GetSource().GetVersion() == "" {
		return apierror.InvalidArgument("conversion_workspace.source.version is required")
	}
	switch e := ws.GetDestination().GetEngine(); e {
	case dmspb.DatabaseEngine_POSTGRESQL:
	case dmspb.DatabaseEngine_DATABASE_ENGINE_UNSPECIFIED:
		return apierror.InvalidArgument("conversion_workspace.destination.engine is required")
	default:
		return apierror.InvalidArgument("conversion_workspace.destination.engine %s is not a conversion workspace's destination: it must be POSTGRESQL", e)
	}
	if ws.GetDestination().GetVersion() == "" {
		return apierror.InvalidArgument("conversion_workspace.destination.version is required")
	}
	switch dp := dmspb.DatabaseProvider(enumOfField(ws, "destination_provider")); dp {
	case dmspb.DatabaseProvider_DATABASE_PROVIDER_UNSPECIFIED, dmspb.DatabaseProvider_CLOUDSQL, dmspb.DatabaseProvider_ALLOYDB:
	default:
		return apierror.InvalidArgument("conversion_workspace.destination_provider %s must be CLOUDSQL or ALLOYDB", dp)
	}
	return nil
}

// displayNameRE is gcloud's rule: "letters, numbers, spaces, and
// hyphens, and must start with a letter. The maximum length allowed is
// 60 characters."
var displayNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9 -]{0,59}$`)

func checkDisplayName(field, v string) error {
	if v != "" && !displayNameRE.MatchString(v) {
		return apierror.InvalidArgument("%s %q may contain letters, numbers, spaces and hyphens, must start with a letter and be at most 60 characters", field, v)
	}
	return nil
}

func (s *Server) CreateConversionWorkspace(_ context.Context, req *dmspb.CreateConversionWorkspaceRequest) (*longrunningpb.Operation, error) {
	if _, _, err := checkParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	if err := checkID("conversion_workspace", req.GetConversionWorkspaceId()); err != nil {
		return nil, err
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	ws := clone(req.GetConversionWorkspace())
	if ws == nil {
		return nil, apierror.InvalidArgument("conversion_workspace is required")
	}
	if err := checkEngines(ws); err != nil {
		return nil, err
	}
	if err := checkDisplayName("conversion_workspace.display_name", ws.GetDisplayName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	name := req.GetParent() + "/conversionWorkspaces/" + req.GetConversionWorkspaceId()
	if _, ok := s.workspaces[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	now := ts(s.now())
	ws.Name, ws.CreateTime, ws.UpdateTime = name, now, now
	ws.HasUncommittedChanges, ws.LatestCommitId, ws.LatestCommitTime = false, "", nil
	if enumOfField(ws, "destination_provider") == 0 {
		setEnum(ws, "destination_provider", protoreflect.EnumNumber(dmspb.DatabaseProvider_CLOUDSQL))
	}
	s.workspaces[name] = &cwRecord{WS: ws, Rules: map[string]*dmspb.MappingRule{}}
	return s.done(req.GetParent(), "create", name, req.GetRequestId(), clone(ws))
}

func (s *Server) GetConversionWorkspace(_ context.Context, req *dmspb.GetConversionWorkspaceRequest) (*dmspb.ConversionWorkspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.workspaceLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	return clone(r.WS), nil
}

func (s *Server) ListConversionWorkspaces(_ context.Context, req *dmspb.ListConversionWorkspacesRequest) (*dmspb.ListConversionWorkspacesResponse, error) {
	if _, _, err := checkParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var all []*dmspb.ConversionWorkspace
	for _, k := range sortedKeys(s.workspaces, req.GetParent()+"/conversionWorkspaces/") {
		all = append(all, clone(s.workspaces[k].WS))
	}
	s.mu.Unlock()
	out, next, err := listPage("dms-cw:"+req.GetParent(), req.GetFilter(), "", all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &dmspb.ListConversionWorkspacesResponse{ConversionWorkspaces: out, NextPageToken: next}, nil
}

// UpdateConversionWorkspace changes a workspace's display name, global
// settings and engine versions; its engines and providers are what its
// trees were seeded and converted for, and are kept (UNVERIFIED: the patch
// page lists no immutable field).
// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.conversionWorkspaces/patch
func (s *Server) UpdateConversionWorkspace(_ context.Context, req *dmspb.UpdateConversionWorkspaceRequest) (*longrunningpb.Operation, error) {
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	in := req.GetConversionWorkspace()
	if in == nil {
		return nil, apierror.InvalidArgument("conversion_workspace is required")
	}
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	r, err := s.workspaceLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	next := clone(r.WS)
	for _, p := range paths {
		switch p {
		case "display_name", "displayName":
			if err := checkDisplayName("conversion_workspace.display_name", in.GetDisplayName()); err != nil {
				return nil, err
			}
			next.DisplayName = in.GetDisplayName()
		case "global_settings", "globalSettings":
			next.GlobalSettings = in.GetGlobalSettings()
		case "source.version":
			if in.GetSource().GetVersion() == "" {
				return nil, apierror.InvalidArgument("conversion_workspace.source.version is required")
			}
			next.Source.Version = in.GetSource().GetVersion()
		case "destination.version":
			if in.GetDestination().GetVersion() == "" {
				return nil, apierror.InvalidArgument("conversion_workspace.destination.version is required")
			}
			next.Destination.Version = in.GetDestination().GetVersion()
		default:
			return nil, apierror.InvalidArgument("update_mask path %q cannot be updated: a workspace's display_name, global_settings, source.version and destination.version can", p)
		}
	}
	next.UpdateTime = ts(s.now())
	r.WS = next
	return s.done(parentOf(in.GetName()), "update", in.GetName(), req.GetRequestId(), clone(next))
}

// usingJobs are the migration jobs whose conversionWorkspace names ws;
// the caller holds mu.
func (s *Server) usingJobs(ws string) []string {
	var out []string
	for _, k := range sortedKeys(s.jobs, "") {
		if strings.TrimSuffix(strings.SplitN(s.jobs[k].GetConversionWorkspace().GetName(), "@", 2)[0], "/") == ws {
			out = append(out, k)
		}
	}
	return out
}

func (s *Server) DeleteConversionWorkspace(_ context.Context, req *dmspb.DeleteConversionWorkspaceRequest) (*longrunningpb.Operation, error) {
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	r, err := s.workspaceLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	if r.Running != "" {
		return nil, failedPrecondition("conversion workspace %s has a background job running", req.GetName())
	}
	// "Force delete the conversion workspace, even if there's a running
	// migration that is using the workspace."
	if jobs := s.usingJobs(req.GetName()); len(jobs) > 0 && !req.GetForce() {
		return nil, failedPrecondition("conversion workspace %s is used by migration job %s; delete with force to delete it anyway", req.GetName(), jobs[0])
	}
	delete(s.workspaces, req.GetName())
	delete(s.policies, req.GetName())
	return s.done(parentOf(req.GetName()), "delete", req.GetName(), req.GetRequestId(), &emptypb.Empty{})
}

func (s *Server) CommitConversionWorkspace(_ context.Context, req *dmspb.CommitConversionWorkspaceRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.workspaceLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	if r.Running != "" {
		return nil, failedPrecondition("conversion workspace %s has a background job running", req.GetName())
	}
	s.commitLocked(r, req.GetCommitName())
	return s.done(parentOf(req.GetName()), "commit", req.GetName(), "", clone(r.WS))
}

// RollbackConversionWorkspace "Rolls back a conversion workspace to the
// last committed snapshot." A workspace never committed goes back to how
// it was created: no rules and empty trees (UNVERIFIED).
// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.conversionWorkspaces/rollback
func (s *Server) RollbackConversionWorkspace(_ context.Context, req *dmspb.RollbackConversionWorkspaceRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.workspaceLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	if r.Running != "" {
		return nil, failedPrecondition("conversion workspace %s has a background job running", req.GetName())
	}
	r.Rules, r.Trees = map[string]*dmspb.MappingRule{}, cwTrees{}
	if n := len(r.Commits); n > 0 {
		last := r.Commits[n-1]
		for _, m := range last.Rules {
			r.Rules[m.GetName()] = clone(m)
		}
		r.Trees = last.Trees.clone()
		r.WS.DisplayName, r.WS.GlobalSettings = last.WS.GetDisplayName(), last.WS.GetGlobalSettings()
	}
	r.WS.HasUncommittedChanges = false
	r.WS.UpdateTime = ts(s.now())
	return s.done(parentOf(req.GetName()), "rollback", req.GetName(), "", clone(r.WS))
}

// DescribeConversionWorkspaceRevisions answers the workspace as each
// commit left it, the newest first (UNVERIFIED: the reference does not
// give the order).
// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.conversionWorkspaces/describeConversionWorkspaceRevisions
func (s *Server) DescribeConversionWorkspaceRevisions(_ context.Context, req *dmspb.DescribeConversionWorkspaceRevisionsRequest) (*dmspb.DescribeConversionWorkspaceRevisionsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.workspaceLocked(req.GetConversionWorkspace())
	if err != nil {
		return nil, err
	}
	out := &dmspb.DescribeConversionWorkspaceRevisionsResponse{}
	for i := len(r.Commits) - 1; i >= 0; i-- {
		c := r.Commits[i]
		if req.GetCommitId() != "" && c.ID != req.GetCommitId() {
			continue
		}
		out.Revisions = append(out.Revisions, clone(c.WS))
	}
	if req.GetCommitId() != "" && len(out.Revisions) == 0 {
		return nil, apierror.NotFound("commit %q of conversion workspace %s was not found", req.GetCommitId(), req.GetConversionWorkspace())
	}
	return out, nil
}

// ---- entities ----

func (s *Server) DescribeDatabaseEntities(_ context.Context, req *dmspb.DescribeDatabaseEntitiesRequest) (*dmspb.DescribeDatabaseEntitiesResponse, error) {
	s.mu.Lock()
	r, err := s.workspaceLocked(req.GetConversionWorkspace())
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	var trees cwTrees
	switch {
	case req.GetCommitId() != "":
		found := false
		for _, c := range r.Commits {
			if c.ID == req.GetCommitId() {
				trees, found = c.Trees, true
			}
		}
		if !found {
			s.mu.Unlock()
			return nil, apierror.NotFound("commit %q of conversion workspace %s was not found", req.GetCommitId(), req.GetConversionWorkspace())
		}
	case req.GetUncommitted():
		trees = r.Trees
	case len(r.Commits) > 0:
		// "If not specified, the entities from the latest commit are
		// returned."
		trees = r.Commits[len(r.Commits)-1].Trees
	}
	var tree []*dmspb.DatabaseEntity
	switch req.GetTree() {
	case dmspb.DescribeDatabaseEntitiesRequest_SOURCE_TREE:
		tree = trees.Source
	case dmspb.DescribeDatabaseEntitiesRequest_DRAFT_TREE:
		tree = trees.Draft
	case dmspb.DescribeDatabaseEntitiesRequest_DESTINATION_TREE:
		tree = trees.Dest
	default:
		s.mu.Unlock()
		return nil, apierror.InvalidArgument("tree is required: SOURCE_TREE, DRAFT_TREE or DESTINATION_TREE")
	}
	all := cloneAll(tree)
	s.mu.Unlock()
	filtered, err := aipfilter.List(req.GetFilter(), "", all)
	if err != nil {
		return nil, apierror.InvalidArgument("filter: %v", err)
	}
	switch req.GetView() {
	case dmspb.DatabaseEntityView_DATABASE_ENTITY_VIEW_FULL:
	case dmspb.DatabaseEntityView_DATABASE_ENTITY_VIEW_ROOT_SUMMARY:
		// "only a single page of result is returned and the page_size
		// property of the request is ignored. The returned page will only
		// include the top-most node types."
		return &dmspb.DescribeDatabaseEntitiesResponse{DatabaseEntities: rootSummary(filtered)}, nil
	case fullCompactView:
		// "Returns full entity details except for ddls and schema custom
		// features."
		for _, e := range filtered {
			e.EntityDdl = nil
			if sc := e.GetSchema(); sc != nil {
				sc.CustomFeatures = nil
			}
		}
	default:
		// BASIC, the default: "Does not return DDLs or Issues."
		for _, e := range filtered {
			e.EntityDdl, e.Issues = nil, nil
		}
	}
	out, next, err := aipfilter.Page("dms-entities:"+req.GetConversionWorkspace()+"|"+req.GetTree().String()+"|"+req.GetFilter(), filtered, req.GetPageToken(), int(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &dmspb.DescribeDatabaseEntitiesResponse{DatabaseEntities: out, NextPageToken: next}, nil
}

// fullCompactView is DatabaseEntityView DATABASE_ENTITY_VIEW_FULL_COMPACT
// (4), which Google's v1 REST API has and the Go SDK does not.
const fullCompactView = dmspb.DatabaseEntityView(4)

// rootSummary is the tree's top-most nodes (databases, else schemas),
// each with its descendants' count per entity type in its body's
// custom_features (UNVERIFIED: Google names the summary's contents, "the
// number of entities per type and issues rollups", not its fields).
// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/DatabaseEntityView
func rootSummary(tree []*dmspb.DatabaseEntity) []*dmspb.DatabaseEntity {
	rootType := dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA
	for _, e := range tree {
		if e.GetEntityType() == dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_DATABASE {
			rootType = e.GetEntityType()
		}
	}
	var out []*dmspb.DatabaseEntity
	for _, root := range tree {
		if root.GetEntityType() != rootType {
			continue
		}
		counts := map[string]any{}
		for _, e := range tree {
			if e == root || !strings.HasPrefix(e.GetParentEntity()+".", root.GetShortName()+".") {
				continue
			}
			k := strings.TrimPrefix(e.GetEntityType().String(), "DATABASE_ENTITY_TYPE_")
			n, _ := counts[k].(float64)
			counts[k] = n + 1
		}
		cf, _ := structpb.NewStruct(counts)
		r := clone(root)
		r.EntityDdl, r.Issues, r.Mappings = nil, nil, nil
		if rootType == dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA {
			r.EntityBody = &dmspb.DatabaseEntity_Schema{Schema: &dmspb.SchemaEntity{CustomFeatures: cf}}
		} else {
			r.EntityBody = &dmspb.DatabaseEntity_Database{Database: &dmspb.DatabaseInstanceEntity{CustomFeatures: cf}}
		}
		out = append(out, r)
	}
	return out
}

// ---- background jobs ----

// startJob records a background job of r; the caller holds mu.
func (s *Server) startJob(r *cwRecord, kind dmspb.BackgroundJobType, autoCommit bool) (*dmspb.BackgroundJobLogEntry, error) {
	if r.Running != "" {
		return nil, failedPrecondition("conversion workspace %s has a background job running (%s)", r.WS.GetName(), r.Running)
	}
	j := &dmspb.BackgroundJobLogEntry{Id: randomHex(8), JobType: kind, StartTime: ts(s.now()), RequestAutocommit: autoCommit}
	r.Jobs = append(r.Jobs, j)
	r.Running = j.Id
	return j, nil
}

// endJob ends j; the caller holds mu.
func (s *Server) endJob(r *cwRecord, j *dmspb.BackgroundJobLogEntry, err error) {
	j.FinishTime = ts(s.now())
	if err != nil {
		j.CompletionState, j.CompletionComment = dmspb.BackgroundJobLogEntry_FAILED, apierror.From(err).Message
	} else {
		j.CompletionState = dmspb.BackgroundJobLogEntry_SUCCEEDED
	}
	if r.Running == j.Id {
		r.Running = ""
	}
}

func (s *Server) SearchBackgroundJobs(_ context.Context, req *dmspb.SearchBackgroundJobsRequest) (*dmspb.SearchBackgroundJobsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.workspaceLocked(req.GetConversionWorkspace())
	if err != nil {
		return nil, err
	}
	max := int(req.GetMaxSize())
	if max < 0 {
		return nil, apierror.InvalidArgument("max_size must not be negative")
	}
	// "If unspecified, at most 100 jobs are returned. The maximum value is
	// 100; values above 100 are coerced to 100."
	if max == 0 || max > 100 {
		max = 100
	}
	seen := map[dmspb.BackgroundJobType]bool{}
	out := &dmspb.SearchBackgroundJobsResponse{}
	// The most recent first (UNVERIFIED: the reference gives no order).
	// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.conversionWorkspaces/searchBackgroundJobs
	for i := len(r.Jobs) - 1; i >= 0 && len(out.Jobs) < max; i-- {
		j := r.Jobs[i]
		if until := req.GetCompletedUntilTime(); until != nil {
			// "only returns jobs that completed until (not including) the
			// given timestamp."
			if j.GetFinishTime() == nil || !j.GetFinishTime().AsTime().Before(until.AsTime()) {
				continue
			}
		}
		if req.GetReturnMostRecentPerJobType() {
			if seen[j.GetJobType()] {
				continue
			}
			seen[j.GetJobType()] = true
		}
		out.Jobs = append(out.Jobs, clone(j))
	}
	return out, nil
}

// destinationTarget is a PostgreSQL destination profile's server, for a
// seed or an apply; the caller holds mu.
func (s *Server) destinationTarget(name string) (Target, string, error) {
	p, err := s.profileLocked(name)
	if err != nil {
		return Target{}, "", err
	}
	t, ok := s.targetOf(p)
	if !ok || t.MySQL() || p.GetMysql() != nil {
		return Target{}, "", apierror.InvalidArgument("connection profile %s is not a PostgreSQL destination (a Cloud SQL for PostgreSQL instance or an AlloyDB cluster)", name)
	}
	if p.GetState() != dmspb.ConnectionProfile_READY {
		return Target{}, "", failedPrecondition("connection profile %s is %s, not READY", name, p.GetState())
	}
	if s.opts.Backend == nil {
		return Target{}, "", failedPrecondition("this server runs no destinations")
	}
	if err := s.checkReach(p); err != nil {
		return Target{}, "", err
	}
	if iamAuth(p) {
		t.IAMEmail = p.GetPostgresql().GetUsername()
	}
	db := ""
	if pg := p.GetPostgresql(); pg != nil {
		db = str(pg, "database")
	}
	return t, db, nil
}

func (s *Server) SeedConversionWorkspace(_ context.Context, req *dmspb.SeedConversionWorkspaceRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.workspaceLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	var profile string
	var msSrc *Source
	switch {
	case req.GetSourceConnectionProfile() != "":
		profile = req.GetSourceConnectionProfile()
		p, err := s.profileLocked(profile)
		if err != nil {
			return nil, err
		}
		v, ok := hsSource(p)
		if !ok || r.WS.GetSource().GetEngine() != sqlServerEngine {
			// An Oracle source is not run (docs/gaps.md).
			return nil, apierror.InvalidArgument("connection profile %s is a %s profile, not the workspace's %s source", profile, dmsProfileEngine(p), r.WS.GetSource().GetEngine())
		}
		// A SQL Server source's catalog is the SOURCE tree (#2257 round 7).
		src := hsSourceOf(p, v)
		msSrc = &src
	case req.GetDestinationConnectionProfile() != "":
		profile = req.GetDestinationConnectionProfile()
	default:
		return nil, apierror.InvalidArgument("one of source_connection_profile or destination_connection_profile is required")
	}
	var t Target
	var db string
	if msSrc == nil {
		if t, db, err = s.destinationTarget(profile); err != nil {
			return nil, err
		}
	}
	job, err := s.startJob(r, dmspb.BackgroundJobType_BACKGROUND_JOB_TYPE_SOURCE_SEED, req.GetAutoCommit())
	if err != nil {
		return nil, err
	}
	job.JobDetails = &dmspb.BackgroundJobLogEntry_SeedJobDetails_{SeedJobDetails: &dmspb.BackgroundJobLogEntry_SeedJobDetails{ConnectionProfile: profile}}
	op, err := s.startOp(parentOf(req.GetName()), "seed", req.GetName(), "")
	if err != nil {
		return nil, err
	}
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	name, opName, auto := req.GetName(), op.Name, req.GetAutoCommit()
	s.background(func() {
		ctx, cancel := s.opContext(opName, stepTimeout)
		defer cancel()
		var ents []*dmspb.DatabaseEntity
		var err error
		if msSrc != nil {
			ents, err = s.seedFromSQLServer(ctx, *msSrc)
		} else {
			ents, err = s.readPostgresEntities(ctx, t, db)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := s.workspaces[name]
		if cur == nil {
			s.finishOp(opName, nil, apierror.Aborted("conversion workspace %s was deleted while it was seeded", name))
			_ = s.save()
			return
		}
		err = s.cancelled(opName, err)
		s.endJob(cur, job, err)
		if err != nil {
			s.finishOp(opName, nil, err)
			_ = s.save()
			return
		}
		if msSrc != nil {
			cur.Trees.Source = ents
		} else {
			cur.Trees.Dest = ents
		}
		s.touch(cur)
		if auto {
			s.commitLocked(cur, "")
		}
		s.finishOp(opName, clone(cur.WS), nil)
		_ = s.save()
	})
	return clone(op), nil
}

func dmsProfileEngine(p *dmspb.ConnectionProfile) string {
	switch {
	case p.GetMysql() != nil:
		return "MySQL"
	case p.GetPostgresql() != nil:
		return "PostgreSQL"
	case p.GetCloudsql() != nil:
		return "Cloud SQL"
	case p.GetAlloydb() != nil:
		return "AlloyDB"
	}
	return "connection"
}

// ConvertConversionWorkspace converts the SOURCE tree into the DRAFT tree
// with the workspace's enabled mapping rules: a SQL Server source's
// (mssql.go, #2257 round 7); an Oracle workspace's SOURCE tree is empty
// (its seed needs an Oracle server: docs/gaps.md), so its draft is too.
func (s *Server) ConvertConversionWorkspace(_ context.Context, req *dmspb.ConvertConversionWorkspaceRequest) (*longrunningpb.Operation, error) {
	if _, err := aipfilter.List(req.GetFilter(), "", []*dmspb.DatabaseEntity(nil)); err != nil {
		return nil, apierror.InvalidArgument("filter: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.workspaceLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	job, err := s.startJob(r, dmspb.BackgroundJobType_BACKGROUND_JOB_TYPE_CONVERT, req.GetAutoCommit())
	if err != nil {
		return nil, err
	}
	job.JobDetails = &dmspb.BackgroundJobLogEntry_ConvertJobDetails_{ConvertJobDetails: &dmspb.BackgroundJobLogEntry_ConvertJobDetails{Filter: req.GetFilter()}}
	if err := convertWorkspace(r, req.GetFilter()); err != nil {
		s.endJob(r, job, err)
		return nil, err
	}
	s.endJob(r, job, nil)
	s.touch(r)
	if req.GetAutoCommit() {
		s.commitLocked(r, "")
	}
	return s.done(parentOf(req.GetName()), "convert", req.GetName(), "", clone(r.WS))
}

// ApplyConversionWorkspace applies the DRAFT tree's entities to the
// destination profile's server: it connects to it (an unreachable or
// stopped server fails the job), and with dry_run only checks; otherwise
// it runs the DRAFT entities' DDL there (applyDraft) and reads the
// destination's entities again as the DESTINATION tree.
func (s *Server) ApplyConversionWorkspace(_ context.Context, req *dmspb.ApplyConversionWorkspaceRequest) (*longrunningpb.Operation, error) {
	if _, err := aipfilter.List(req.GetFilter(), "", []*dmspb.DatabaseEntity(nil)); err != nil {
		return nil, apierror.InvalidArgument("filter: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.workspaceLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	profile := req.GetConnectionProfile()
	if profile == "" {
		return nil, apierror.InvalidArgument("connection_profile is required")
	}
	t, db, err := s.destinationTarget(profile)
	if err != nil {
		return nil, err
	}
	job, err := s.startJob(r, dmspb.BackgroundJobType_BACKGROUND_JOB_TYPE_APPLY_DESTINATION, req.GetAutoCommit())
	if err != nil {
		return nil, err
	}
	job.JobDetails = &dmspb.BackgroundJobLogEntry_ApplyJobDetails_{ApplyJobDetails: &dmspb.BackgroundJobLogEntry_ApplyJobDetails{ConnectionProfile: profile, Filter: req.GetFilter()}}
	op, err := s.startOp(parentOf(req.GetName()), "apply", req.GetName(), "")
	if err != nil {
		return nil, err
	}
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	name, opName, auto, dry := req.GetName(), op.Name, req.GetAutoCommit(), req.GetDryRun()
	draft, filter := cloneAll(r.Trees.Draft), req.GetFilter()
	s.background(func() {
		ctx, cancel := s.opContext(opName, stepTimeout)
		defer cancel()
		_, err := s.opts.Backend.QueryTarget(ctx, t, db, "SELECT 1")
		if err != nil {
			err = apierror.FailedPrecondition("the destination %s cannot be reached: %v", t.ID, err)
		}
		var issues map[string][]*dmspb.EntityIssue
		var dest []*dmspb.DatabaseEntity
		if err == nil && !dry && len(draft) > 0 {
			if issues, err = s.applyDraft(ctx, t, db, draft, filter); err == nil {
				dest, err = s.readPostgresEntities(ctx, t, db)
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := s.workspaces[name]
		if cur == nil {
			s.finishOp(opName, nil, apierror.Aborted("conversion workspace %s was deleted while it was applied", name))
			_ = s.save()
			return
		}
		err = s.cancelled(opName, err)
		s.endJob(cur, job, err)
		if err != nil {
			s.finishOp(opName, nil, err)
			_ = s.save()
			return
		}
		if !dry {
			if len(draft) > 0 {
				cur.Trees.Dest = dest
				for _, d := range cur.Trees.Draft {
					var keep []*dmspb.EntityIssue
					for _, i := range d.GetIssues() {
						if i.GetType() != dmspb.EntityIssue_ISSUE_TYPE_APPLY {
							keep = append(keep, i)
						}
					}
					d.Issues = append(keep, issues[fullName(d)]...)
				}
			}
			s.touch(cur)
			if auto {
				s.commitLocked(cur, "")
			}
		}
		s.finishOp(opName, clone(cur.WS), nil)
		_ = s.save()
	})
	return clone(op), nil
}

// ---- mapping rules ----

// scopes are the rule scopes each rule kind takes, and whether its filter
// must name exactly one entity (the MappingRule reference).
var ruleScopes = func() map[string]struct {
	scopes []dmspb.DatabaseEntityType
	single bool
} {
	const (
		db   = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_DATABASE
		sch  = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA
		tab  = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE
		col  = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_COLUMN
		con  = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_CONSTRAINT
		idx  = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_INDEX
		view = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_VIEW
		fn   = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_FUNCTION
		sp   = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_STORED_PROCEDURE
		mv   = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_MATERIALIZED_VIEW
		seq  = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SEQUENCE
		udt  = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_UDT
		syn  = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SYNONYM
		pkg  = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_DATABASE_PACKAGE
		trg  = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TRIGGER
	)
	type sc = struct {
		scopes []dmspb.DatabaseEntityType
		single bool
	}
	return map[string]sc{
		"single_entity_rename":          {[]dmspb.DatabaseEntityType{db, sch, tab, col, con, idx, view, fn, sp, mv, seq, udt, syn}, true},
		"multi_entity_rename":           {[]dmspb.DatabaseEntityType{db, sch, tab, col, con, idx, view, fn, sp, mv, seq, udt}, false},
		"entity_move":                   {[]dmspb.DatabaseEntityType{tab, col, con, idx, view, fn, sp, mv, seq, udt}, false},
		"single_column_change":          {[]dmspb.DatabaseEntityType{col}, true},
		"multi_column_data_type_change": {[]dmspb.DatabaseEntityType{col}, false},
		"conditional_column_set_value":  {[]dmspb.DatabaseEntityType{col}, false},
		"convert_rowid_column":          {[]dmspb.DatabaseEntityType{tab}, false},
		"set_table_primary_key":         {[]dmspb.DatabaseEntityType{tab}, true},
		"single_package_change":         {[]dmspb.DatabaseEntityType{pkg}, true},
		"source_sql_change":             {[]dmspb.DatabaseEntityType{sp, fn, trg, view}, true},
		"filter_table_columns":          {[]dmspb.DatabaseEntityType{tab}, true},
	}
}()

// ruleKind is the name of the details field a rule sets.
func ruleKind(m *dmspb.MappingRule) string {
	od := m.ProtoReflect().Descriptor().Oneofs().ByName("details")
	if fd := m.ProtoReflect().WhichOneof(od); fd != nil {
		return string(fd.Name())
	}
	return ""
}

func checkRule(m *dmspb.MappingRule) error {
	kind := ruleKind(m)
	if kind == "" {
		return apierror.InvalidArgument("mapping_rule must set one rule: single_entity_rename, multi_entity_rename, entity_move, single_column_change, multi_column_data_type_change, conditional_column_set_value, convert_rowid_column, set_table_primary_key, single_package_change, source_sql_change or filter_table_columns")
	}
	if m.GetRuleScope() == dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_UNSPECIFIED {
		return apierror.InvalidArgument("mapping_rule.rule_scope is required")
	}
	sc, ok := ruleScopes[kind]
	if !ok {
		return apierror.InvalidArgument("mapping_rule.%s is not a mapping rule", kind)
	}
	allowed := false
	for _, s := range sc.scopes {
		allowed = allowed || s == m.GetRuleScope()
	}
	if !allowed {
		return apierror.InvalidArgument("mapping_rule.rule_scope %s cannot be used with %s", m.GetRuleScope(), kind)
	}
	f := m.GetFilter()
	if f == nil {
		return apierror.InvalidArgument("mapping_rule.filter is required")
	}
	if sc.single && (len(f.GetEntities()) != 1 || f.GetEntityNamePrefix() != "" || f.GetEntityNameSuffix() != "" || f.GetEntityNameContains() != "") {
		return apierror.InvalidArgument("mapping_rule.filter of a %s rule must name exactly one entity in entities", kind)
	}
	if m.GetRuleOrder() == 0 {
		return apierror.InvalidArgument("mapping_rule.rule_order is required")
	}
	switch kind {
	case "single_entity_rename":
		if m.GetSingleEntityRename().GetNewName() == "" {
			return apierror.InvalidArgument("mapping_rule.single_entity_rename.new_name is required")
		}
	case "entity_move":
		if m.GetEntityMove().GetNewSchema() == "" {
			return apierror.InvalidArgument("mapping_rule.entity_move.new_schema is required")
		}
	case "multi_column_data_type_change":
		c := m.GetMultiColumnDataTypeChange()
		if c.GetSourceDataTypeFilter() == "" || c.GetNewDataType() == "" {
			return apierror.InvalidArgument("mapping_rule.multi_column_data_type_change needs source_data_type_filter and new_data_type")
		}
	case "conditional_column_set_value":
		c := m.GetConditionalColumnSetValue()
		if c.GetValueTransformation() == nil || c.GetSourceFilter() == nil {
			return apierror.InvalidArgument("mapping_rule.conditional_column_set_value needs a source filter and value_transformation")
		}
	case "set_table_primary_key":
		if len(m.GetSetTablePrimaryKey().GetPrimaryKeyColumns()) == 0 {
			return apierror.InvalidArgument("mapping_rule.set_table_primary_key.primary_key_columns is required")
		}
	case "source_sql_change":
		if m.GetSourceSqlChange().GetSqlCode() == "" {
			return apierror.InvalidArgument("mapping_rule.source_sql_change.sql_code is required")
		}
	case "filter_table_columns":
		c := m.GetFilterTableColumns()
		if (len(c.GetIncludeColumns()) > 0) == (len(c.GetExcludeColumns()) > 0) {
			return apierror.InvalidArgument("mapping_rule.filter_table_columns must set exactly one of include_columns and exclude_columns")
		}
	}
	return nil
}

// addRule records a validated rule as revision of r; the caller holds mu.
func (s *Server) addRule(r *cwRecord, id string, m *dmspb.MappingRule) *dmspb.MappingRule {
	m = clone(m)
	m.Name = r.WS.GetName() + "/mappingRules/" + id
	m.RevisionId, m.RevisionCreateTime = randomHex(4), ts(s.now())
	if m.State == dmspb.MappingRule_STATE_UNSPECIFIED {
		m.State = dmspb.MappingRule_ENABLED
	}
	r.Rules[m.Name] = m
	s.touch(r)
	return clone(m)
}

func (s *Server) CreateMappingRule(_ context.Context, req *dmspb.CreateMappingRuleRequest) (*dmspb.MappingRule, error) {
	if req.GetMappingRuleId() == "" {
		return nil, apierror.InvalidArgument("mapping_rule_id is required")
	}
	if !ruleIDRE.MatchString(req.GetMappingRuleId()) {
		return nil, apierror.InvalidArgument("mapping_rule_id %q must be 1 to 63 letters, digits, underscores or hyphens, starting with a letter or digit", req.GetMappingRuleId())
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	m := req.GetMappingRule()
	if m == nil {
		return nil, apierror.InvalidArgument("mapping_rule is required")
	}
	if err := checkRule(m); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.workspaceLocked(req.GetParent())
	if err != nil {
		return nil, err
	}
	if prev, ok := s.requests[req.GetRequestId()]; ok && req.GetRequestId() != "" {
		if cur, ok := r.Rules[prev]; ok {
			return clone(cur), nil
		}
	}
	name := req.GetParent() + "/mappingRules/" + req.GetMappingRuleId()
	if _, ok := r.Rules[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	out := s.addRule(r, req.GetMappingRuleId(), m)
	if req.GetRequestId() != "" {
		s.requests[req.GetRequestId()] = name
	}
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return out, nil
}

// ruleLocked is the rule named name (with an optional @revision); the
// caller holds mu.
func (s *Server) ruleLocked(name string) (*cwRecord, *dmspb.MappingRule, error) {
	m := ruleRE.FindStringSubmatch(name)
	if m == nil {
		return nil, nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/conversionWorkspaces/{conversion_workspace}/mappingRules/{mapping_rule}", name)
	}
	r, err := s.workspaceLocked(m[1])
	if err != nil {
		return nil, nil, err
	}
	base := m[1] + "/mappingRules/" + m[2]
	rule, ok := r.Rules[base]
	if m[3] != "" {
		// "In order to retrieve a previous revision of the mapping rule,
		// also provide the revision ID": a committed one.
		ok = false
		if rule != nil && rule.GetRevisionId() == m[3] {
			ok = true
		}
		for i := len(r.Commits) - 1; i >= 0 && !ok; i-- {
			for _, c := range r.Commits[i].Rules {
				if c.GetName() == base && c.GetRevisionId() == m[3] {
					rule, ok = c, true
					break
				}
			}
		}
	}
	if !ok {
		return nil, nil, apierror.NotFound("Resource '%s' was not found", name)
	}
	return r, rule, nil
}

func (s *Server) GetMappingRule(_ context.Context, req *dmspb.GetMappingRuleRequest) (*dmspb.MappingRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, m, err := s.ruleLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	return clone(m), nil
}

// ListMappingRules answers the rules in the order they apply, by
// rule_order (UNVERIFIED: the list page gives no order).
// Docs re-read 2026-11-28, still unanswered: https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.conversionWorkspaces.mappingRules/list
func (s *Server) ListMappingRules(_ context.Context, req *dmspb.ListMappingRulesRequest) (*dmspb.ListMappingRulesResponse, error) {
	s.mu.Lock()
	r, err := s.workspaceLocked(req.GetParent())
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	all := cloneAll(r.rules())
	s.mu.Unlock()
	out, next, err := aipfilter.Page("dms-rules:"+req.GetParent(), all, req.GetPageToken(), int(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &dmspb.ListMappingRulesResponse{MappingRules: out, NextPageToken: next}, nil
}

func (s *Server) DeleteMappingRule(_ context.Context, req *dmspb.DeleteMappingRuleRequest) (*emptypb.Empty, error) {
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	if strings.Contains(req.GetName(), "@") {
		return nil, apierror.InvalidArgument("name %q: a mapping rule is deleted by its name, without a revision", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, m, err := s.ruleLocked(req.GetName())
	if err != nil {
		return nil, err
	}
	delete(r.Rules, m.GetName())
	s.touch(r)
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return &emptypb.Empty{}, nil
}

func (s *Server) ImportMappingRules(_ context.Context, req *dmspb.ImportMappingRulesRequest) (*longrunningpb.Operation, error) {
	switch req.GetRulesFormat() {
	case dmspb.ImportRulesFileFormat_IMPORT_RULES_FILE_FORMAT_ORATOPG_CONFIG_FILE:
	case dmspb.ImportRulesFileFormat_IMPORT_RULES_FILE_FORMAT_UNSPECIFIED:
		return nil, apierror.InvalidArgument("rules_format is required")
	default:
		// A HarbourBridge session file maps a source to Spanner, which a
		// conversion workspace's PostgreSQL destination is not.
		return nil, apierror.InvalidArgument("rules_format %s is not a format of a PostgreSQL conversion workspace's rules: use IMPORT_RULES_FILE_FORMAT_ORATOPG_CONFIG_FILE", req.GetRulesFormat())
	}
	if len(req.GetRulesFiles()) == 0 {
		return nil, apierror.InvalidArgument("rules_files is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.workspaceLocked(req.GetParent())
	if err != nil {
		return nil, err
	}
	job, err := s.startJob(r, dmspb.BackgroundJobType_BACKGROUND_JOB_TYPE_IMPORT_RULES_FILE, req.GetAutoCommit())
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range req.GetRulesFiles() {
		files = append(files, f.GetRulesSourceFilename())
	}
	job.JobDetails = &dmspb.BackgroundJobLogEntry_ImportRulesJobDetails_{ImportRulesJobDetails: &dmspb.BackgroundJobLogEntry_ImportRulesJobDetails{Files: files, FileFormat: req.GetRulesFormat()}}
	rules, err := parseMappingFiles(req.GetRulesFiles())
	op, oerr := s.startOp(parentOf(req.GetParent()), "importMappingRules", req.GetParent(), "")
	if oerr != nil {
		return nil, oerr
	}
	s.endJob(r, job, err)
	if err != nil {
		s.finishOp(op.Name, nil, err)
	} else {
		for i, m := range rules {
			s.addRule(r, fmt.Sprintf("import-%s-%d", job.GetId(), i+1), m)
		}
		if req.GetAutoCommit() {
			s.commitLocked(r, "")
		}
		s.finishOp(op.Name, clone(r.WS), nil)
	}
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return clone(s.ops[op.Name]), nil
}

// ---- operation contexts ----

// opContext is the context a background operation runs in, which
// CancelOperation cancels.
func (s *Server) opContext(op string, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	s.mu.Lock()
	s.opCancel[op] = cancel
	s.mu.Unlock()
	return ctx, func() {
		cancel()
		s.mu.Lock()
		delete(s.opCancel, op)
		s.mu.Unlock()
	}
}

// cancelled is err, or CANCELLED for an operation CancelOperation asked to
// stop; the caller holds mu.
func (s *Server) cancelled(op string, err error) error {
	if s.cancelRequested[op] {
		return &apierror.Error{Code: codes.Canceled, Message: "Operation was cancelled", Reason: "CANCELLED"}
	}
	return err
}

func (s *Server) FetchStaticIps(_ context.Context, req *dmspb.FetchStaticIpsRequest) (*dmspb.FetchStaticIpsResponse, error) {
	if _, _, err := checkParent("name", req.GetName()); err != nil {
		return nil, err
	}
	if s.opts.StaticIPs == nil {
		return nil, unimplemented("locations.fetchStaticIps", "this instance does not know the address its destinations connect from")
	}
	out, next, err := pageStrings("dms-ips:"+req.GetName(), s.opts.StaticIPs(), req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &dmspb.FetchStaticIpsResponse{StaticIps: out, NextPageToken: next}, nil
}

// DestinationProvider is a workspace's destinationProvider, for the
// console.
func DestinationProvider(ws *dmspb.ConversionWorkspace) dmspb.DatabaseProvider {
	return dmspb.DatabaseProvider(enumOfField(ws, "destination_provider"))
}

// SetDestinationProvider sets a workspace's destinationProvider, which
// clouddmspb v1.16.1 lacks.
func SetDestinationProvider(ws *dmspb.ConversionWorkspace, p dmspb.DatabaseProvider) {
	setEnum(ws, "destination_provider", protoreflect.EnumNumber(p))
}
