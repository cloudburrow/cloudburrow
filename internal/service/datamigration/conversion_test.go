package datamigration

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// catalogBackend answers the entity queries of a seed from a destination
// with a small catalog, and can hold a query until released.
type catalogBackend struct {
	*fakeBackend
	hold chan struct{}
	once sync.Once
}

func (c *catalogBackend) QueryTarget(ctx context.Context, t Target, db, q string) ([][]string, error) {
	if c.hold != nil {
		select {
		case <-c.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	switch {
	case q == entityQueries["schemas"]:
		return [][]string{{`["app", "public"]`}}, nil
	case q == entityQueries["tables"]:
		return [][]string{{`[{"schema": "app", "name": "orders", "comment": "", "columns": [` +
			`{"name": "id", "type": "integer", "udt": "int4", "precision": 32, "nullable": false, "pos": 1, "generated": true, "default": ""},` +
			`{"name": "note", "type": "character varying", "udt": "varchar", "length": 40, "nullable": true, "pos": 2}],` +
			`"constraints": [{"name": "orders_pkey", "type": "p", "cols": ["id"], "refcols": [], "reftable": ""}],` +
			`"indexes": [{"name": "orders_pkey", "unique": true, "method": "btree", "cols": ["id"]}],` +
			`"triggers": [{"name": "t1", "def": "CREATE TRIGGER t1 ...", "bits": 23}]}]`}}, nil
	case q == entityQueries["views"]:
		return [][]string{{`[{"schema": "app", "name": "v", "kind": "v", "def": " SELECT id`}, {`   FROM app.orders;"}]`}}, nil
	case q == entityQueries["sequences"]:
		return [][]string{{`[{"schema": "app", "name": "orders_id_seq", "start": "1", "min": "1", "max": "2147483647", "inc": 1, "cycle": false, "cache": 1}]`}}, nil
	case q == entityQueries["routines"]:
		return [][]string{{`[{"schema": "app", "name": "f", "kind": "f", "def": "CREATE FUNCTION app.f() ..."}]`}}, nil
	}
	return c.fakeBackend.QueryTarget(ctx, t, db, q)
}

func oracleWorkspace(id string) *dmspb.CreateConversionWorkspaceRequest {
	return &dmspb.CreateConversionWorkspaceRequest{Parent: parent, ConversionWorkspaceId: id, ConversionWorkspace: &dmspb.ConversionWorkspace{
		Source:      &dmspb.DatabaseEngineInfo{Engine: dmspb.DatabaseEngine_ORACLE, Version: "19"},
		Destination: &dmspb.DatabaseEngineInfo{Engine: dmspb.DatabaseEngine_POSTGRESQL, Version: "16"},
		DisplayName: "cw one", GlobalSettings: map[string]string{"skip_triggers": "false"}}}
}

func renameRule(entity, to string, order int64) *dmspb.MappingRule {
	return &dmspb.MappingRule{RuleScope: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE, RuleOrder: order,
		Filter:  &dmspb.MappingRuleFilter{Entities: []string{entity}},
		Details: &dmspb.MappingRule_SingleEntityRename{SingleEntityRename: &dmspb.SingleEntityRename{NewName: to}}}
}

func TestConversionWorkspaces(t *testing.T) {
	ctx := context.Background()
	f := &catalogBackend{fakeBackend: newFake()}
	f.existing["pg1"] = "POSTGRES_16"
	state := filepath.Join(t.TempDir(), "dms.json")
	s := testServer(t, state, f)
	name := parent + "/conversionWorkspaces/cw"

	// Validation.
	bad := oracleWorkspace("bad")
	bad.ConversionWorkspace.Source.Engine = dmspb.DatabaseEngine_MYSQL
	if _, err := s.CreateConversionWorkspace(ctx, bad); apierror.From(err).Code != codes.InvalidArgument {
		t.Fatalf("a MySQL source: %v", err)
	}
	bad = oracleWorkspace("bad")
	bad.ConversionWorkspace.Destination.Version = ""
	if _, err := s.CreateConversionWorkspace(ctx, bad); apierror.From(err).Code != codes.InvalidArgument {
		t.Fatalf("no destination version: %v", err)
	}
	op := wait(t, s)(s.CreateConversionWorkspace(ctx, oracleWorkspace("cw")))
	mustOK(t, op)
	ws, err := s.GetConversionWorkspace(ctx, &dmspb.GetConversionWorkspaceRequest{Name: name})
	if err != nil || ws.GetDisplayName() != "cw one" || ws.GetHasUncommittedChanges() || ws.GetLatestCommitId() != "" {
		t.Fatalf("get: %v %v", ws, err)
	}
	if _, err := s.CreateConversionWorkspace(ctx, oracleWorkspace("cw")); apierror.From(err).Code != codes.AlreadyExists {
		t.Fatalf("again: %v", err)
	}
	if l, err := s.ListConversionWorkspaces(ctx, &dmspb.ListConversionWorkspacesRequest{Parent: parent}); err != nil || len(l.GetConversionWorkspaces()) != 1 {
		t.Fatalf("list: %v %v", l, err)
	}
	mustOK(t, wait(t, s)(s.UpdateConversionWorkspace(ctx, &dmspb.UpdateConversionWorkspaceRequest{
		UpdateMask:          &fieldmaskpb.FieldMask{Paths: []string{"display_name"}},
		ConversionWorkspace: &dmspb.ConversionWorkspace{Name: name, DisplayName: "renamed"}})))

	// Mapping rules.
	bad2 := renameRule("app.orders", "o", 1)
	bad2.RuleScope = dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TRIGGER
	if _, err := s.CreateMappingRule(ctx, &dmspb.CreateMappingRuleRequest{Parent: name, MappingRuleId: "r0", MappingRule: bad2}); apierror.From(err).Code != codes.InvalidArgument {
		t.Fatalf("a rename of a trigger: %v", err)
	}
	two := renameRule("app.orders", "o", 1)
	two.Filter.Entities = append(two.Filter.Entities, "app.lines")
	if _, err := s.CreateMappingRule(ctx, &dmspb.CreateMappingRuleRequest{Parent: name, MappingRuleId: "r0", MappingRule: two}); apierror.From(err).Code != codes.InvalidArgument {
		t.Fatalf("a single rename of two entities: %v", err)
	}
	r1, err := s.CreateMappingRule(ctx, &dmspb.CreateMappingRuleRequest{Parent: name, MappingRuleId: "r1", MappingRule: renameRule("app.orders", "purchase_orders", 10)})
	if err != nil || r1.GetState() != dmspb.MappingRule_ENABLED || len(r1.GetRevisionId()) != 8 || r1.GetName() != name+"/mappingRules/r1" {
		t.Fatalf("create a rule: %v %v", r1, err)
	}
	if got, err := s.GetMappingRule(ctx, &dmspb.GetMappingRuleRequest{Name: r1.GetName() + "@" + r1.GetRevisionId()}); err != nil || got.GetRevisionId() != r1.GetRevisionId() {
		t.Fatalf("get a rule's revision: %v %v", got, err)
	}
	if _, err := s.GetMappingRule(ctx, &dmspb.GetMappingRuleRequest{Name: r1.GetName() + "@00000000"}); apierror.From(err).Code != codes.NotFound {
		t.Fatalf("an unknown revision: %v", err)
	}
	if ws, _ := s.GetConversionWorkspace(ctx, &dmspb.GetConversionWorkspaceRequest{Name: name}); !ws.GetHasUncommittedChanges() {
		t.Fatal("a rule leaves uncommitted changes")
	}

	// Commit, then a change rolled back.
	cop := wait(t, s)(s.CommitConversionWorkspace(ctx, &dmspb.CommitConversionWorkspaceRequest{Name: name, CommitName: "first"}))
	mustOK(t, cop)
	ws, _ = s.GetConversionWorkspace(ctx, &dmspb.GetConversionWorkspaceRequest{Name: name})
	first := ws.GetLatestCommitId()
	if first == "" || ws.GetHasUncommittedChanges() || ws.GetLatestCommitTime() == nil {
		t.Fatalf("committed: %v", ws)
	}
	if _, err := s.DeleteMappingRule(ctx, &dmspb.DeleteMappingRuleRequest{Name: r1.GetName()}); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.ListMappingRules(ctx, &dmspb.ListMappingRulesRequest{Parent: name}); len(l.GetMappingRules()) != 0 {
		t.Fatalf("deleted: %v", l)
	}
	mustOK(t, wait(t, s)(s.RollbackConversionWorkspace(ctx, &dmspb.RollbackConversionWorkspaceRequest{Name: name})))
	if l, _ := s.ListMappingRules(ctx, &dmspb.ListMappingRulesRequest{Parent: name}); len(l.GetMappingRules()) != 1 {
		t.Fatalf("rolled back: %v", l)
	}

	// Import a conversion mapping file.
	file := "EXPORT_SCHEMA 1\nSCHEMA APP\n# comment\nCASE_HANDLING LOWERCASE\nRENAME_TABLES events:LoginEvents users:PlatformUsers\n" +
		"RENAME_COLUMNS events.ts:created_at\nMOVE_TABLES audit_log:archive\nDATA_TYPE REAL:double precision,SMALLINT:int4\n" +
		"MODIFY_TYPE events:id:int8\nREPLACE_COLS events(dates_and_times:event_dates),users(pseudonym:nickname)\n"
	iop := wait(t, s)(s.ImportMappingRules(ctx, &dmspb.ImportMappingRulesRequest{Parent: name, AutoCommit: true,
		RulesFormat: dmspb.ImportRulesFileFormat_IMPORT_RULES_FILE_FORMAT_ORATOPG_CONFIG_FILE,
		RulesFiles:  []*dmspb.ImportMappingRulesRequest_RulesFile{{RulesSourceFilename: "map.cfg", RulesContent: file}}}))
	mustOK(t, iop)
	l, _ := s.ListMappingRules(ctx, &dmspb.ListMappingRulesRequest{Parent: name})
	// r1, 11 case rules, 2 renames, a column rename, a move, 2 types, a
	// modify and 2 replaced columns.
	if n := len(l.GetMappingRules()); n != 1+11+2+1+1+2+1+2 {
		t.Fatalf("imported %d rules: %v", n, l)
	}
	var sawMove, sawType bool
	for _, m := range l.GetMappingRules() {
		if m.GetEntityMove().GetNewSchema() == "archive" && m.GetFilter().GetEntities()[0] == "APP.audit_log" {
			sawMove = true
		}
		if m.GetMultiColumnDataTypeChange().GetSourceDataTypeFilter() == "SMALLINT" && m.GetMultiColumnDataTypeChange().GetNewDataType() == "INTEGER" {
			sawType = true
		}
	}
	if !sawMove || !sawType {
		t.Fatalf("imported rules: %v", l)
	}
	for _, bad := range []string{"SCHEMA APP\nRENAME_TABLES a:b\n", "EXPORT_SCHEMA 1\nRENAME_TABLES a:b\n", "EXPORT_SCHEMA 1\nPG_DSN dbi:Pg:x\n"} {
		op := wait(t, s)(s.ImportMappingRules(ctx, &dmspb.ImportMappingRulesRequest{Parent: name,
			RulesFormat: dmspb.ImportRulesFileFormat_IMPORT_RULES_FILE_FORMAT_ORATOPG_CONFIG_FILE,
			RulesFiles:  []*dmspb.ImportMappingRulesRequest_RulesFile{{RulesSourceFilename: "bad.cfg", RulesContent: bad}}}))
		if op.GetError().GetCode() != int32(codes.InvalidArgument) {
			t.Fatalf("import %q: %v", bad, op)
		}
	}

	// Seed from the destination.
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, &dmspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "pgdst",
		ConnectionProfile: &dmspb.ConnectionProfile{ConnectionProfile: &dmspb.ConnectionProfile_Alloydb{Alloydb: &dmspb.AlloyDbConnectionProfile{ClusterId: "pg1"}}}})))
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, pgSource("pgsrc", "pw"))))
	if _, err := s.SeedConversionWorkspace(ctx, &dmspb.SeedConversionWorkspaceRequest{Name: name,
		SeedFrom: &dmspb.SeedConversionWorkspaceRequest_SourceConnectionProfile{SourceConnectionProfile: parent + "/connectionProfiles/pgsrc"}}); apierror.From(err).Code != codes.InvalidArgument {
		t.Fatalf("seed from a PostgreSQL source: %v", err)
	}
	sop := wait(t, s)(s.SeedConversionWorkspace(ctx, &dmspb.SeedConversionWorkspaceRequest{Name: name,
		SeedFrom: &dmspb.SeedConversionWorkspaceRequest_DestinationConnectionProfile{DestinationConnectionProfile: parent + "/connectionProfiles/pgdst"}}))
	mustOK(t, sop)
	// Not committed: the latest commit's tree is still empty.
	d, err := s.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: name, Tree: dmspb.DescribeDatabaseEntitiesRequest_DESTINATION_TREE})
	if err != nil || len(d.GetDatabaseEntities()) != 0 {
		t.Fatalf("committed destination tree: %v %v", d, err)
	}
	d, err = s.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: name, Uncommitted: true,
		Tree: dmspb.DescribeDatabaseEntitiesRequest_DESTINATION_TREE, View: dmspb.DatabaseEntityView_DATABASE_ENTITY_VIEW_FULL})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*dmspb.DatabaseEntity{}
	for _, e := range d.GetDatabaseEntities() {
		byName[e.GetParentEntity()+"/"+e.GetShortName()] = e
	}
	tbl := byName["app/orders"].GetTable()
	if len(byName) != 6 || len(tbl.GetColumns()) != 2 || tbl.GetColumns()[1].GetLength() != 40 || !tbl.GetColumns()[0].GetAutoGenerated() ||
		tbl.GetConstraints()[0].GetType() != "PRIMARY_KEY" || tbl.GetIndices()[0].GetType() != "BTREE" ||
		tbl.GetTriggers()[0].GetTriggerType() != "BEFORE EACH ROW" || strings.Join(tbl.GetTriggers()[0].GetTriggeringEvents(), ",") != "INSERT,UPDATE" ||
		!strings.Contains(byName["app/v"].GetView().GetSqlCode(), "FROM app.orders") || string(byName["app/orders_id_seq"].GetSequence().GetMaxValue()) != "2147483647" ||
		byName["app/f"].GetDatabaseFunction() == nil || byName["/app"].GetSchema() == nil {
		t.Fatalf("destination tree: %v", d)
	}
	d, _ = s.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: name, Uncommitted: true,
		Tree: dmspb.DescribeDatabaseEntitiesRequest_DESTINATION_TREE, Filter: `entityType = "DATABASE_ENTITY_TYPE_TABLE"`})
	if len(d.GetDatabaseEntities()) != 1 {
		t.Fatalf("filtered: %v", d)
	}
	d, _ = s.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: name, Uncommitted: true,
		Tree: dmspb.DescribeDatabaseEntitiesRequest_DESTINATION_TREE, View: dmspb.DatabaseEntityView_DATABASE_ENTITY_VIEW_ROOT_SUMMARY})
	if len(d.GetDatabaseEntities()) != 2 || d.GetDatabaseEntities()[0].GetSchema().GetCustomFeatures().GetFields()["TABLE"].GetNumberValue() != 1 {
		t.Fatalf("root summary: %v", d)
	}
	mustOK(t, wait(t, s)(s.ConvertConversionWorkspace(ctx, &dmspb.ConvertConversionWorkspaceRequest{Name: name, AutoCommit: true})))
	mustOK(t, wait(t, s)(s.ApplyConversionWorkspace(ctx, &dmspb.ApplyConversionWorkspaceRequest{Name: name, DryRun: true,
		Destination: &dmspb.ApplyConversionWorkspaceRequest_ConnectionProfile{ConnectionProfile: parent + "/connectionProfiles/pgdst"}})))
	jobs, err := s.SearchBackgroundJobs(ctx, &dmspb.SearchBackgroundJobsRequest{ConversionWorkspace: name})
	if err != nil || len(jobs.GetJobs()) != 7 || jobs.GetJobs()[0].GetJobType() != dmspb.BackgroundJobType_BACKGROUND_JOB_TYPE_APPLY_DESTINATION ||
		jobs.GetJobs()[0].GetApplyJobDetails().GetConnectionProfile() != parent+"/connectionProfiles/pgdst" {
		t.Fatalf("jobs: %v %v", jobs, err)
	}
	if j, _ := s.SearchBackgroundJobs(ctx, &dmspb.SearchBackgroundJobsRequest{ConversionWorkspace: name, ReturnMostRecentPerJobType: true}); len(j.GetJobs()) != 4 {
		t.Fatalf("most recent per type: %v", j)
	}
	rev, err := s.DescribeConversionWorkspaceRevisions(ctx, &dmspb.DescribeConversionWorkspaceRevisionsRequest{ConversionWorkspace: name})
	if err != nil || len(rev.GetRevisions()) != 3 || rev.GetRevisions()[2].GetLatestCommitId() != first {
		t.Fatalf("revisions: %v %v", rev, err)
	}
	// The convert's commit holds the seeded tree.
	d, _ = s.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: name, Tree: dmspb.DescribeDatabaseEntitiesRequest_DESTINATION_TREE})
	if len(d.GetDatabaseEntities()) != 6 {
		t.Fatalf("committed tree: %v", d)
	}

	// Kept across a restart.
	s.Close()
	s2 := testServer(t, state, f)
	if l, _ := s2.ListMappingRules(ctx, &dmspb.ListMappingRulesRequest{Parent: name}); len(l.GetMappingRules()) != 21 {
		t.Fatalf("after a restart: %d rules", len(l.GetMappingRules()))
	}
	if rev, _ := s2.DescribeConversionWorkspaceRevisions(ctx, &dmspb.DescribeConversionWorkspaceRevisionsRequest{ConversionWorkspace: name}); len(rev.GetRevisions()) != 3 {
		t.Fatalf("revisions after a restart: %v", rev)
	}

	// A seed cancelled part-way.
	f.hold = make(chan struct{})
	op, err = s2.SeedConversionWorkspace(ctx, &dmspb.SeedConversionWorkspaceRequest{Name: name,
		SeedFrom: &dmspb.SeedConversionWorkspaceRequest_DestinationConnectionProfile{DestinationConnectionProfile: parent + "/connectionProfiles/pgdst"}})
	if err != nil {
		t.Fatal(err)
	}
	ops := &operations{s: s2}
	eventually(t, "the seed's context", func() bool { s2.mu.Lock(); defer s2.mu.Unlock(); return s2.opCancel[op.GetName()] != nil })
	if _, err := ops.CancelOperation(ctx, &longrunningpb.CancelOperationRequest{Name: op.GetName()}); err != nil {
		t.Fatal(err)
	}
	got := waitOp(t, s2, op, nil)
	var md dmspb.OperationMetadata
	_ = got.GetMetadata().UnmarshalTo(&md)
	if got.GetError().GetCode() != int32(codes.Canceled) || !md.GetRequestedCancellation() {
		t.Fatalf("cancelled seed: %v", got)
	}
	f.hold = nil
	if j, _ := s2.SearchBackgroundJobs(ctx, &dmspb.SearchBackgroundJobsRequest{ConversionWorkspace: name, MaxSize: 1}); j.GetJobs()[0].GetCompletionState() != dmspb.BackgroundJobLogEntry_FAILED {
		t.Fatalf("the cancelled seed's job: %v", j)
	}

	// REST: create, list and IAM.
	h := NewRESTHandler(s2)
	if c, m := restCall(t, h, http.MethodPost, "/v1/"+parent+"/conversionWorkspaces?conversionWorkspaceId=cw2",
		`{"source":{"engine":"SQLSERVER","version":"2019"},"destination":{"engine":"POSTGRESQL","version":"16"},"destinationProvider":"ALLOYDB"}`); c != 200 {
		t.Fatalf("REST create: %d %v", c, m)
	}
	if c, m := restCall(t, h, http.MethodGet, "/v1/"+parent+"/conversionWorkspaces/cw2", ""); c != 200 || m["destinationProvider"] != "ALLOYDB" ||
		m["source"].(map[string]any)["engine"] != "SQLSERVER" {
		t.Fatalf("REST get: %d %v", c, m)
	}
	if c, m := restCall(t, h, http.MethodGet, "/v1/"+parent+"/conversionWorkspaces/cw2:getIamPolicy", ""); c != 200 {
		t.Fatalf("REST getIamPolicy: %d %v", c, m)
	}
	if c, m := restCall(t, h, http.MethodGet, "/v1/"+name+"/mappingRules", ""); c != 200 || len(m["mappingRules"].([]any)) != 21 {
		t.Fatalf("REST list rules: %d", c)
	}
	// gcloud describe-entities' view, FULL_COMPACT, which only the REST
	// API's enum has: no DDLs.
	c, m := restCall(t, h, http.MethodGet, "/v1/"+name+":describeDatabaseEntities?tree=DESTINATION_TREE&uncommitted=true&view=DATABASE_ENTITY_VIEW_FULL_COMPACT", "")
	ents, _ := m["databaseEntities"].([]any)
	if c != 200 || len(ents) != 6 {
		t.Fatalf("REST describeDatabaseEntities FULL_COMPACT: %d %v", c, m)
	}
	for _, e := range ents {
		if _, ddl := e.(map[string]any)["entityDdl"]; ddl {
			t.Errorf("a FULL_COMPACT entity has DDLs: %v", e)
		}
	}
	if c, _ := restCall(t, h, http.MethodGet, "/v1/"+name+":describeDatabaseEntities?tree=DESTINATION_TREE&view=NO_SUCH_VIEW", ""); c != 400 {
		t.Errorf("an unknown view: %d", c)
	}
	mustOK(t, wait(t, s2)(s2.DeleteConversionWorkspace(ctx, &dmspb.DeleteConversionWorkspaceRequest{Name: name})))
	if _, err := s2.GetConversionWorkspace(ctx, &dmspb.GetConversionWorkspaceRequest{Name: name}); apierror.From(err).Code != codes.NotFound {
		t.Fatalf("deleted: %v", err)
	}
}
