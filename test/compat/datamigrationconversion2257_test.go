//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestDataMigrationConversionWorkspaces (#2257), through the official Go
// client and gcloud database-migration conversion-workspaces: an Oracle
// to PostgreSQL conversion workspace is created, described and listed; a
// mapping rule is created and read back, one whose scope its rule does
// not take refused; an Ora2Pg-style conversion mapping file is imported
// (`import-rules --file-format ORA2PG`), one without EXPORT_SCHEMA fails;
// the workspace is seeded from an existing Cloud SQL for PostgreSQL
// destination whose catalog has a schema with a table (columns, primary
// key, index, trigger), a view, a sequence and a function, which
// describeDatabaseEntities answers from the DESTINATION tree (gcloud's
// describe-entities, which takes only SOURCE and DRAFT, answers the
// empty SOURCE tree); convert,
// apply --dry-run against the destination, commit with a name, rollback,
// list-background-jobs and the revisions are answered; an operation
// already done is cancelled as a no-op, and the workspace is deleted.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/GetConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/ListConversionWorkspaces, google.cloud.clouddms.v1.DataMigrationService/UpdateConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/DeleteConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/CreateMappingRule, google.cloud.clouddms.v1.DataMigrationService/GetMappingRule, google.cloud.clouddms.v1.DataMigrationService/ListMappingRules, google.cloud.clouddms.v1.DataMigrationService/DeleteMappingRule, google.cloud.clouddms.v1.DataMigrationService/ImportMappingRules, google.cloud.clouddms.v1.DataMigrationService/SeedConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/ConvertConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/ApplyConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/CommitConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/RollbackConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/DescribeDatabaseEntities, google.cloud.clouddms.v1.DataMigrationService/SearchBackgroundJobs, google.cloud.clouddms.v1.DataMigrationService/DescribeConversionWorkspaceRevisions
func TestDataMigrationConversionWorkspaces(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	c := dmsClient(t, h)
	ctx := dmsCtx(t)
	run, try, project := dmsGcloud(t, h)
	svc := sqlAdminService(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e6

	// The destination: an existing Cloud SQL for PostgreSQL instance
	// with a schema of its own.
	dest := fmt.Sprintf("dms-cw-%d", n)
	createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: dest, DatabaseVersion: "POSTGRES_16", Region: "us-central1",
		RootPassword: pgRootPassword, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	db := sqlEngine{}.open(t, h, project+":us-central1:"+dest, "postgres", pgRootPassword, "postgres")
	for _, stmt := range []string{
		"CREATE SCHEMA hr",
		"CREATE TABLE hr.employees (id serial PRIMARY KEY, name varchar(80) NOT NULL, hired timestamp(3), salary numeric(10,2))",
		"CREATE INDEX employees_name ON hr.employees (name)",
		"CREATE VIEW hr.names AS SELECT name FROM hr.employees",
		"CREATE SEQUENCE hr.badge START 100 INCREMENT 5",
		"CREATE FUNCTION hr.touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.hired := now(); RETURN NEW; END $$",
		"CREATE TRIGGER employees_touch BEFORE INSERT ON hr.employees FOR EACH ROW EXECUTE FUNCTION hr.touch()",
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	dstID, cwID := fmt.Sprintf("cw-dst-%d", n), fmt.Sprintf("cw-%d", n)
	dstName, cw := parent+"/connectionProfiles/"+dstID, parent+"/conversionWorkspaces/"+cwID
	t.Cleanup(func() {
		ctx := context.Background()
		if op, err := c.DeleteConversionWorkspace(ctx, &dmspb.DeleteConversionWorkspaceRequest{Name: cw}); err == nil {
			_ = op.Wait(ctx)
		}
		if op, err := c.DeleteConnectionProfile(ctx, &dmspb.DeleteConnectionProfileRequest{Name: dstName}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	pop, err := c.CreateConnectionProfile(ctx, &dmspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: dstID,
		ConnectionProfile: &dmspb.ConnectionProfile{ConnectionProfile: &dmspb.ConnectionProfile_Postgresql{Postgresql: &dmspb.PostgreSqlConnectionProfile{CloudSqlId: dest}}}})
	if err != nil {
		t.Fatal(err)
	}
	if p, err := pop.Wait(ctx); err != nil || p.GetState() != dmspb.ConnectionProfile_READY {
		t.Fatalf("the destination profile: %v %v", p, err)
	}

	// Create, describe and list through gcloud.
	run("conversion-workspaces", "create", cwID, "--display-name", "hr to pg", "--source-database-engine", "ORACLE",
		"--source-database-version", "19", "--destination-database-engine", "POSTGRESQL", "--destination-database-version", "16",
		"--global-settings", "skip_triggers=false", "--no-async")
	if out := run("conversion-workspaces", "describe", cwID, "--format", "value(displayName,source.engine,destination.engine,globalSettings)"); !strings.Contains(out, "hr to pg") ||
		!strings.Contains(out, "ORACLE") || !strings.Contains(out, "POSTGRESQL") || !strings.Contains(out, "skip_triggers") {
		t.Errorf("describe: %s", out)
	}
	if out := run("conversion-workspaces", "list", "--format", "value(name)"); !strings.Contains(out, cwID) {
		t.Errorf("list: %s", out)
	}
	if _, err := try("conversion-workspaces", "create", cwID+"-x", "--source-database-engine", "ORACLE", "--destination-database-engine", "POSTGRESQL",
		"--source-database-version", "19", "--destination-database-version", "16", "--display-name", "9 starts with a digit", "--no-async"); err == nil {
		t.Errorf("a display name starting with a digit was accepted")
	}
	ws, err := c.GetConversionWorkspace(ctx, &dmspb.GetConversionWorkspaceRequest{Name: cw})
	if err != nil || ws.GetSource().GetEngine() != dmspb.DatabaseEngine_ORACLE || ws.GetHasUncommittedChanges() {
		t.Fatalf("get: %v %v", ws, err)
	}
	uop, err := c.UpdateConversionWorkspace(ctx, &dmspb.UpdateConversionWorkspaceRequest{ConversionWorkspace: &dmspb.ConversionWorkspace{Name: cw, DisplayName: "hr workspace"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	if err != nil {
		t.Fatal(err)
	}
	if w, err := uop.Wait(ctx); err != nil || w.GetDisplayName() != "hr workspace" {
		t.Fatalf("update: %v %v", w, err)
	}

	// Mapping rules.
	rule := &dmspb.MappingRule{DisplayName: "rename emp", RuleScope: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE, RuleOrder: 10,
		Filter:  &dmspb.MappingRuleFilter{Entities: []string{"HR.EMP"}},
		Details: &dmspb.MappingRule_SingleEntityRename{SingleEntityRename: &dmspb.SingleEntityRename{NewName: "employees"}}}
	r1, err := c.CreateMappingRule(ctx, &dmspb.CreateMappingRuleRequest{Parent: cw, MappingRuleId: "rename-emp", MappingRule: rule})
	if err != nil || r1.GetState() != dmspb.MappingRule_ENABLED || len(r1.GetRevisionId()) != 8 {
		t.Fatalf("create a rule: %v %v", r1, err)
	}
	if got, err := c.GetMappingRule(ctx, &dmspb.GetMappingRuleRequest{Name: r1.GetName()}); err != nil || got.GetSingleEntityRename().GetNewName() != "employees" {
		t.Fatalf("get the rule: %v %v", got, err)
	}
	bad := &dmspb.MappingRule{RuleScope: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE, RuleOrder: 1, Filter: &dmspb.MappingRuleFilter{Entities: []string{"HR.EMP.ID"}},
		Details: &dmspb.MappingRule_SingleColumnChange{SingleColumnChange: &dmspb.SingleColumnChange{DataType: "bigint"}}}
	if _, err := c.CreateMappingRule(ctx, &dmspb.CreateMappingRuleRequest{Parent: cw, MappingRuleId: "bad", MappingRule: bad}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a column change scoped to a table: %v", err)
	}
	dir := t.TempDir()
	good, missing := filepath.Join(dir, "hr.conf"), filepath.Join(dir, "missing.conf")
	if err := os.WriteFile(good, []byte("EXPORT_SCHEMA 1\nSCHEMA HR\nCASE_HANDLING LOWERCASE\nMOVE_TABLES AUDIT_LOG:archive\nDATA_TYPE NUMBER(10):bigint\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(missing, []byte("SCHEMA HR\nRENAME_TABLES A:B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("conversion-workspaces", "import-rules", cwID, "--config-files", good, "--file-format", "ORA2PG", "--no-auto-commit")
	// gcloud waits for the import's operation; the file without
	// EXPORT_SCHEMA fails it, which gcloud prints ("Imported mapping
	// rules ... failed with error [...]"), and its background job says why.
	if out, err := try("conversion-workspaces", "import-rules", cwID, "--config-files", missing, "--file-format", "ORA2PG"); err == nil &&
		(!strings.Contains(out, "failed with error") || !strings.Contains(out, "EXPORT_SCHEMA")) {
		t.Errorf("a file without EXPORT_SCHEMA was imported: %s", out)
	}
	jobs, err := c.SearchBackgroundJobs(ctx, &dmspb.SearchBackgroundJobsRequest{ConversionWorkspace: cw, MaxSize: 1})
	if err != nil || len(jobs.GetJobs()) == 0 || jobs.GetJobs()[0].GetCompletionState() != dmspb.BackgroundJobLogEntry_FAILED ||
		!strings.Contains(jobs.GetJobs()[0].GetCompletionComment(), "EXPORT_SCHEMA") {
		t.Errorf("the failed import's job: %v %v", jobs, err)
	}
	var rules []*dmspb.MappingRule
	it := c.ListMappingRules(ctx, &dmspb.ListMappingRulesRequest{Parent: cw})
	for {
		m, err := it.Next()
		if err != nil {
			break
		}
		rules = append(rules, m)
	}
	// rename-emp, 11 CASE_HANDLING renames, a move and a type change.
	if len(rules) != 14 {
		t.Fatalf("rules after the import: %d %v", len(rules), rules)
	}
	if out := run("conversion-workspaces", "mapping-rules", "list", "--conversion-workspace", cwID, "--format", "value(name)"); !strings.Contains(out, "rename-emp") {
		t.Errorf("gcloud mapping-rules list: %s", out)
	}

	// Seed from the destination, and its entities.
	run("conversion-workspaces", "seed", cwID, "--destination-connection-profile", dstID, "--no-async")
	// gcloud describes the SOURCE and DRAFT trees (its --tree-type takes
	// only those); the source cannot be seeded here, so both are empty.
	if out := run("conversion-workspaces", "describe-entities", cwID, "--tree-type", "SOURCE", "--uncommitted", "--format", "value(shortName)"); strings.Contains(out, "employees") {
		t.Errorf("describe-entities SOURCE: %s", out)
	}
	ents := map[string]*dmspb.DatabaseEntity{}
	eit := c.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: cw, Tree: dmspb.DescribeDatabaseEntitiesRequest_DESTINATION_TREE,
		View: dmspb.DatabaseEntityView_DATABASE_ENTITY_VIEW_FULL, Filter: `parentEntity = "hr" OR shortName = "hr"`})
	for {
		e, err := eit.Next()
		if err != nil {
			break
		}
		ents[e.GetShortName()] = e
	}
	emp := ents["employees"].GetTable()
	cols := map[string]*dmspb.ColumnEntity{}
	for _, col := range emp.GetColumns() {
		cols[col.GetName()] = col
	}
	if len(ents) != 6 || ents["hr"].GetSchema() == nil || len(cols) != 4 || cols["name"].GetLength() != 80 || cols["name"].GetNullable() ||
		cols["salary"].GetPrecision() != 10 || cols["salary"].GetScale() != 2 || cols["hired"].GetFractionalSecondsPrecision() != 3 ||
		!strings.Contains(cols["id"].GetDefaultValue(), "nextval") {
		t.Fatalf("the destination's entities: %v", ents)
	}
	var pk, ix, trg bool
	for _, k := range emp.GetConstraints() {
		pk = pk || k.GetType() == "PRIMARY_KEY" && strings.Join(k.GetTableColumns(), ",") == "id"
	}
	for _, i := range emp.GetIndices() {
		ix = ix || i.GetName() == "employees_name" && !i.GetUnique() && i.GetType() == "BTREE"
	}
	for _, tg := range emp.GetTriggers() {
		trg = trg || tg.GetName() == "employees_touch" && tg.GetTriggerType() == "BEFORE EACH ROW" && strings.Join(tg.GetTriggeringEvents(), ",") == "INSERT"
	}
	if !pk || !ix || !trg || !strings.Contains(ents["names"].GetView().GetSqlCode(), "FROM hr.employees") ||
		ents["badge"].GetSequence().GetIncrement() != 5 || string(ents["badge"].GetSequence().GetStartValue()) != "100" ||
		!strings.Contains(ents["touch"].GetDatabaseFunction().GetSqlCode(), "NEW.hired") {
		t.Fatalf("the table's constraints, indexes and triggers, the view, sequence and function: %v", ents)
	}

	// Convert, apply as a dry run, commit with a name, roll back.
	run("conversion-workspaces", "convert", cwID, "--no-async")
	run("conversion-workspaces", "apply", cwID, "--destination-connection-profile", dstID, "--dry-run", "--no-async")
	if err := c.DeleteMappingRule(ctx, &dmspb.DeleteMappingRuleRequest{Name: r1.GetName()}); err != nil {
		t.Fatal(err)
	}
	commitOut := run("conversion-workspaces", "commit", cwID, "--commit-name", "before-review", "--format", "value(name)")
	dmsOpDone(t, ctx, c, "commit", commitOut)
	ws, _ = c.GetConversionWorkspace(ctx, &dmspb.GetConversionWorkspaceRequest{Name: cw})
	if ws.GetHasUncommittedChanges() || ws.GetLatestCommitId() == "" {
		t.Fatalf("after commit: %v", ws)
	}
	if _, err := c.CreateMappingRule(ctx, &dmspb.CreateMappingRuleRequest{Parent: cw, MappingRuleId: "later", MappingRule: rule}); err != nil {
		t.Fatal(err)
	}
	run("conversion-workspaces", "rollback", cwID, "--no-async")
	if _, err := c.GetMappingRule(ctx, &dmspb.GetMappingRuleRequest{Name: cw + "/mappingRules/later"}); status.Code(err) != codes.NotFound {
		t.Errorf("a rule made after the commit, rolled back: %v", err)
	}
	if out := run("conversion-workspaces", "list-background-jobs", cwID, "--most-recent-per-job-type", "--format", "value(jobType,completionState)"); !strings.Contains(out, "SOURCE_SEED") ||
		!strings.Contains(out, "CONVERT") || !strings.Contains(out, "APPLY_DESTINATION") || !strings.Contains(out, "IMPORT_RULES_FILE") {
		t.Errorf("list-background-jobs: %s", out)
	}
	jobs, err = c.SearchBackgroundJobs(ctx, &dmspb.SearchBackgroundJobsRequest{ConversionWorkspace: cw})
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs.GetJobs() {
		if j.GetJobType() == dmspb.BackgroundJobType_BACKGROUND_JOB_TYPE_SOURCE_SEED && (j.GetCompletionState() != dmspb.BackgroundJobLogEntry_SUCCEEDED ||
			j.GetSeedJobDetails().GetConnectionProfile() != dstName) {
			t.Errorf("the seed's job: %v", j)
		}
	}
	rev, err := c.DescribeConversionWorkspaceRevisions(ctx, &dmspb.DescribeConversionWorkspaceRevisionsRequest{ConversionWorkspace: cw})
	if err != nil || len(rev.GetRevisions()) < 2 || rev.GetRevisions()[0].GetLatestCommitId() != ws.GetLatestCommitId() {
		t.Fatalf("revisions: %v %v", rev, err)
	}
	// The latest commit's DESTINATION tree, without the FULL view's DDLs.
	committed := 0
	eit = c.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: cw, Tree: dmspb.DescribeDatabaseEntitiesRequest_DESTINATION_TREE,
		CommitId: ws.GetLatestCommitId()})
	for {
		if _, err := eit.Next(); err != nil {
			break
		}
		committed++
	}
	if committed < 6 {
		t.Errorf("the commit's destination tree: %d entities", committed)
	}

	// Cancelling an operation that is done leaves it as it is.
	if err := c.CancelOperation(ctx, &longrunningpb.CancelOperationRequest{Name: strings.TrimSpace(commitOut)}); err != nil {
		t.Errorf("cancel a done operation: %v", err)
	}

	run("conversion-workspaces", "delete", cwID, "--no-async")
	if _, err := c.GetConversionWorkspace(ctx, &dmspb.GetConversionWorkspaceRequest{Name: cw}); status.Code(err) != codes.NotFound {
		t.Errorf("after delete: %v", err)
	}
}
