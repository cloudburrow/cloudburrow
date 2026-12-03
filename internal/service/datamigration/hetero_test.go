package datamigration

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// fakeMS is a SQL Server source: a catalog, its rows and its changes.
type fakeMS struct {
	mu      sync.Mutex
	cat     *MSCatalog
	pre     MSPrerequisites
	lsn     string
	rows    map[string][][]*string
	changes []fakeChange
	opened  []Source
}

type fakeChange struct {
	lsn, capture string
	MSChange
}

func sp(s string) *string { return &s }

func newFakeMS() *fakeMS {
	return &fakeMS{
		cat: &MSCatalog{Schemas: []string{"dbo"},
			Tables: []MSTable{
				{Schema: "dbo", Name: "Orders", CaptureInstance: "dbo_Orders", Columns: []MSColumn{
					{Name: "Id", Type: "int", Identity: true, IdentitySeed: 1, IdentityIncrement: 1, Position: 1},
					{Name: "Name", Type: "nvarchar", MaxLength: 50, Nullable: true, Position: 2},
					{Name: "Price", Type: "money", Nullable: true, Position: 3},
				}, PrimaryKey: &MSKey{Name: "PK_Orders", Columns: []string{"Id"}}},
				{Schema: "dbo", Name: "Log", Columns: []MSColumn{{Name: "Line", Type: "nvarchar", MaxLength: -1, Nullable: true, Position: 1}}},
			},
			Views:      []MSModule{{Schema: "dbo", Name: "Cheap", Definition: "CREATE VIEW dbo.Cheap AS SELECT TOP 10 [Id] FROM dbo.Orders"}},
			Procedures: []MSModule{{Schema: "dbo", Name: "Touch", Definition: "CREATE PROCEDURE dbo.Touch AS SELECT 1"}},
		},
		pre: MSPrerequisites{Version: "16.0.4135.4", CDCEnabled: true, SnapshotIsolation: true, AgentKnown: true, AgentRunning: true},
		lsn: "0000002A000001F00003",
		rows: map[string][][]*string{"dbo.Orders": {
			{sp("1"), sp("tea"), sp("2.5000")},
			{sp("2"), sp("it's"), nil},
		}},
	}
}

func (f *fakeMS) Catalog(context.Context) (*MSCatalog, error) { return f.cat, nil }
func (f *fakeMS) Prerequisites(context.Context) (MSPrerequisites, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pre, nil
}
func (f *fakeMS) MaxLSN(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lsn, nil
}
func (f *fakeMS) ReadTable(_ context.Context, schema, table string, cols []MSRead, row func([]*string) error) error {
	for _, r := range f.rows[schema+"."+table] {
		if err := row(r[:len(cols)]); err != nil {
			return err
		}
	}
	return nil
}
func (f *fakeMS) Changes(_ context.Context, ci string, _ []MSRead, after, upTo string) ([]MSChange, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []MSChange
	for _, c := range f.changes {
		if c.capture == ci && c.lsn > normalLSN(after) && c.lsn <= normalLSN(upTo) {
			out = append(out, c.MSChange)
		}
	}
	return out, nil
}
func (f *fakeMS) Close() error { return nil }

// heteroBackend is fakeBackend with a SQL Server source, recording what
// it runs on the destination.
type heteroBackend struct {
	*fakeBackend
	ms      *fakeMS
	smu     sync.Mutex
	scripts []string
	tables  map[string]bool
}

func (h *heteroBackend) OpenSQLServer(_ context.Context, src Source) (MSSource, error) {
	if src.Password != "pw" {
		return nil, &ConnError{Auth: true, Msg: "Login failed for user '" + src.User + "'."}
	}
	h.ms.mu.Lock()
	h.ms.opened = append(h.ms.opened, src)
	h.ms.mu.Unlock()
	return h.ms, nil
}

func (h *heteroBackend) ExecTarget(_ context.Context, _ Target, db, script string) error {
	h.smu.Lock()
	defer h.smu.Unlock()
	h.scripts = append(h.scripts, db+": "+script)
	return nil
}

func (h *heteroBackend) QueryTarget(ctx context.Context, t Target, db, q string) ([][]string, error) {
	h.smu.Lock()
	defer h.smu.Unlock()
	switch {
	case q == "SELECT 1":
		return [][]string{{"1"}}, nil
	case strings.HasPrefix(q, "CREATE TABLE"):
		h.tables[strings.Fields(q)[2]] = true
		h.scripts = append(h.scripts, db+": "+q)
		return nil, nil
	case strings.HasPrefix(q, "CREATE") || strings.HasPrefix(q, "ALTER"):
		h.scripts = append(h.scripts, db+": "+q)
		return nil, nil
	case strings.Contains(q, "to_regclass"):
		for n := range h.tables {
			if strings.Contains(q, strings.ReplaceAll(n, `'`, `''`)) {
				return [][]string{{"t"}}, nil
			}
		}
		return [][]string{{"f"}}, nil
	}
	return nil, nil
}

func (h *heteroBackend) all() string {
	h.smu.Lock()
	defer h.smu.Unlock()
	return strings.Join(h.scripts, "\n")
}

func TestHeterogeneousSQLServerToPostgres(t *testing.T) {
	ctx := context.Background()
	b := &heteroBackend{fakeBackend: newFake(), ms: newFakeMS(), tables: map[string]bool{}}
	b.existing["pg1"] = "POSTGRES_16"
	s := testServer(t, "", b)
	h := NewRESTHandler(s)
	create := func(id, body string) (int, map[string]any) {
		return restCall(t, h, http.MethodPost, "/v1/"+parent+"/connectionProfiles?connectionProfileId="+id, body)
	}
	// Source profiles: validation, then gcloud's `connection-profiles
	// create sqlserver --host --port --username --password --database`.
	for _, tc := range []struct{ why, body string }{
		{"no port", `{"role":"SOURCE","sqlserver":{"host":"10.0.0.9","username":"sa","password":"pw","database":"shop"}}`},
		{"no username", `{"role":"SOURCE","sqlserver":{"host":"10.0.0.9","port":1433,"password":"pw","database":"shop"}}`},
		{"two connectivities", `{"role":"SOURCE","sqlserver":{"host":"10.0.0.9","port":1433,"username":"sa","password":"pw","database":"shop","staticIpConnectivity":{},"forwardSshConnectivity":{"hostname":"b","username":"u","password":"p"}}}`},
		{"SERVER_CLIENT", `{"role":"SOURCE","sqlserver":{"host":"10.0.0.9","port":1433,"username":"sa","password":"pw","database":"shop","ssl":{"type":"SERVER_CLIENT"}}}`},
		{"a destination at a host", `{"role":"DESTINATION","sqlserver":{"host":"10.0.0.9","port":1433,"username":"sa","password":"pw","database":"shop"}}`},
	} {
		if c, m := create("bad", tc.body); c != 400 {
			t.Errorf("%s: %d %v", tc.why, c, m)
		}
	}
	c, m := create("mssrc", `{"role":"SOURCE","sqlserver":{"host":"10.0.0.9","port":1433,"username":"sa","password":"pw","database":"shop","staticIpConnectivity":{}}}`)
	if c != 200 {
		t.Fatalf("source: %d %v", c, m)
	}
	if op := waitJSONOp(t, s, m); op["error"] != nil {
		t.Fatalf("source: %v", op)
	}
	_, got := restCall(t, h, http.MethodGet, "/v1/"+parent+"/connectionProfiles/mssrc", "")
	if ss, _ := got["sqlserver"].(map[string]any); got["state"] != "READY" || ss["password"] != nil || ss["database"] != "shop" {
		t.Fatalf("the source: %v", got)
	}
	c, m = create("pgdst", `{"role":"DESTINATION","postgresql":{"cloudSqlId":"pg1","database":"shop"}}`)
	if c != 200 {
		t.Fatalf("destination: %d %v", c, m)
	}
	waitJSONOp(t, s, m)

	// The conversion workspace: seeded from the source, converted, applied.
	ws := parent + "/conversionWorkspaces/cw"
	mustOK(t, wait(t, s)(s.CreateConversionWorkspace(ctx, &dmspb.CreateConversionWorkspaceRequest{Parent: parent, ConversionWorkspaceId: "cw",
		ConversionWorkspace: &dmspb.ConversionWorkspace{Source: &dmspb.DatabaseEngineInfo{Engine: sqlServerEngine, Version: "2022"},
			Destination: &dmspb.DatabaseEngineInfo{Engine: dmspb.DatabaseEngine_POSTGRESQL, Version: "16"}}})))
	mustOK(t, wait(t, s)(s.SeedConversionWorkspace(ctx, &dmspb.SeedConversionWorkspaceRequest{Name: ws,
		SeedFrom: &dmspb.SeedConversionWorkspaceRequest_SourceConnectionProfile{SourceConnectionProfile: parent + "/connectionProfiles/mssrc"}})))
	src, err := s.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: ws, Uncommitted: true, Tree: dmspb.DescribeDatabaseEntitiesRequest_SOURCE_TREE})
	if err != nil || len(src.GetDatabaseEntities()) < 5 {
		t.Fatalf("the SOURCE tree: %v %v", src, err)
	}
	// A job before a commit is refused.
	jobBody := `{"type":"CONTINUOUS","source":"` + parent + `/connectionProfiles/mssrc","destination":"` + parent + `/connectionProfiles/pgdst",` +
		`"conversionWorkspace":{"name":"` + ws + `"}`
	newJob := func(id, extra string) (int, map[string]any) {
		return restCall(t, h, http.MethodPost, "/v1/"+parent+"/migrationJobs?migrationJobId="+id, jobBody+extra+"}")
	}
	if c, m := newJob("early", ""); c != 400 {
		t.Fatalf("a job of an uncommitted workspace: %d %v", c, m)
	}
	mustOK(t, wait(t, s)(s.ConvertConversionWorkspace(ctx, &dmspb.ConvertConversionWorkspaceRequest{Name: ws})))
	draft, _ := s.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: ws, Uncommitted: true, Tree: dmspb.DescribeDatabaseEntitiesRequest_DRAFT_TREE,
		View: dmspb.DatabaseEntityView_DATABASE_ENTITY_VIEW_FULL})
	var codesSeen []string
	for _, e := range draft.GetDatabaseEntities() {
		for _, i := range e.GetIssues() {
			codesSeen = append(codesSeen, i.GetCode())
		}
	}
	if all := strings.Join(codesSeen, ","); !strings.Contains(all, "CB-PK-1") || !strings.Contains(all, "CB-CODE-1") {
		t.Fatalf("the draft's issues: %v", all)
	}
	mustOK(t, wait(t, s)(s.ApplyConversionWorkspace(ctx, &dmspb.ApplyConversionWorkspaceRequest{Name: ws,
		Destination: &dmspb.ApplyConversionWorkspaceRequest_ConnectionProfile{ConnectionProfile: parent + "/connectionProfiles/pgdst"}})))
	applied := b.all()
	if !strings.Contains(applied, `CREATE TABLE "dbo"."orders"`) || !strings.Contains(applied, "GENERATED BY DEFAULT AS IDENTITY") ||
		!strings.Contains(applied, "numeric(19,4)") || strings.Contains(applied, "touch") {
		t.Fatalf("the apply ran: %s", applied)
	}
	mustOK(t, wait(t, s)(s.CommitConversionWorkspace(ctx, &dmspb.CommitConversionWorkspaceRequest{Name: ws})))

	// The job's checks.
	for _, tc := range []struct{ why, extra string }{
		{"too many connections", `,"sqlserverToPostgresConfig":{"postgresDestinationConfig":{"maxConcurrentConnections":300}}`},
		{"a short transaction timeout", `,"sqlserverToPostgresConfig":{"postgresDestinationConfig":{"transactionTimeout":"10s"}}`},
		{"a skipped dump without its LSN", `,"sqlserverToPostgresConfig":{"sqlserverSourceConfig":{"skipFullDump":true}}`},
		{"a bad LSN", `,"sqlserverToPostgresConfig":{"sqlserverSourceConfig":{"skipFullDump":true,"cdcStartPosition":"nope"}}`},
		{"an unknown commit", `,"conversionWorkspace":{"name":"` + ws + `","commitId":"nope"}`},
		{"dump flags", `,"dumpPath":"gs://b/d.sql"`},
	} {
		if c, m := newJob("bad", tc.extra); c != 400 {
			t.Errorf("%s: %d %v", tc.why, c, m)
		}
	}
	c, m = newJob("j", `,"filter":"shortName:orders","sqlserverToPostgresConfig":{"sqlserverSourceConfig":{"maxConcurrentCdcConnections":5},"postgresDestinationConfig":{"transactionTimeout":"60s"}}`)
	if c != 200 {
		t.Fatalf("the job: %d %v", c, m)
	}
	waitJSONOp(t, s, m)
	job := parent + "/migrationJobs/j"
	j, _ := s.GetMigrationJob(ctx, &dmspb.GetMigrationJobRequest{Name: job})
	if j.GetConversionWorkspace().GetCommitId() == "" || j.GetDestinationDatabase().GetEngine() != dmspb.DatabaseEngine_POSTGRESQL {
		t.Fatalf("the job: %v", j)
	}
	if _, err := s.demoteDestination(job); apierror.From(err).Code != codes.FailedPrecondition {
		t.Fatalf("a heterogeneous job's demotion: %v", err)
	}

	// Verification: snapshot isolation off fails it.
	b.ms.mu.Lock()
	b.ms.pre.SnapshotIsolation = false
	b.ms.mu.Unlock()
	op := wait(t, s)(s.VerifyMigrationJob(ctx, &dmspb.VerifyMigrationJobRequest{Name: job}))
	if op.GetError() == nil || !strings.Contains(op.GetError().String(), "Snapshot isolation") {
		t.Fatalf("verification without snapshot isolation: %v", op.GetError())
	}
	b.ms.mu.Lock()
	b.ms.pre.SnapshotIsolation = true
	b.ms.mu.Unlock()

	// The run: the full dump, then CDC.
	mustOK(t, wait(t, s)(s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: job})))
	eventually(t, "CDC", func() bool { _, ph := jobState(t, s, job); return ph == dmspb.MigrationJob_CDC })
	dump := b.all()
	if !strings.Contains(dump, `INSERT INTO "dbo"."orders" ("id", "name", "price") VALUES ('1', 'tea', '2.5000'),`) ||
		!strings.Contains(dump, `('2', 'it''s', NULL)`) || !strings.Contains(dump, "setval(pg_get_serial_sequence") ||
		strings.Contains(dump, `INTO "dbo"."log"`) {
		t.Fatalf("the full dump: %s", dump)
	}
	if hj, ok := s.HeteroJobOf(job); !ok || hj.Rows != 2 || hj.LSN != b.ms.lsn || len(hj.Tables) != 1 {
		t.Fatalf("the job's progress: %+v", hj)
	}
	b.ms.mu.Lock()
	b.ms.changes = append(b.ms.changes,
		fakeChange{"0000002A000001F00009", "dbo_Orders", MSChange{Op: 2, Values: []*string{sp("3"), sp("cake"), sp("4.0000")}}},
		fakeChange{"0000002A000001F0000A", "dbo_Orders", MSChange{Op: 3, Values: []*string{sp("1"), sp("tea"), sp("2.5000")}}},
		fakeChange{"0000002A000001F0000A", "dbo_Orders", MSChange{Op: 4, Values: []*string{sp("1"), sp("green tea"), sp("2.5000")}}},
		fakeChange{"0000002A000001F0000B", "dbo_Orders", MSChange{Op: 1, Values: []*string{sp("2"), nil, nil}}})
	b.ms.lsn = "0000002A000001F0000B"
	b.ms.mu.Unlock()
	eventually(t, "the changes", func() bool { return strings.Contains(b.all(), `DELETE FROM "dbo"."orders" WHERE "id" = '2'`) })
	cdc := b.all()
	if !strings.Contains(cdc, `ON CONFLICT ("id") DO UPDATE`) || !strings.Contains(cdc, `SET "id" = '1', "name" = 'green tea'`) {
		t.Fatalf("CDC: %s", cdc)
	}
	// Stopped and resumed, it replicates from its LSN.
	mustOK(t, wait(t, s)(s.StopMigrationJob(ctx, &dmspb.StopMigrationJobRequest{Name: job})))
	if st, _ := jobState(t, s, job); st != dmspb.MigrationJob_STOPPED {
		t.Fatalf("stopped: %v", st)
	}
	mustOK(t, wait(t, s)(s.ResumeMigrationJob(ctx, &dmspb.ResumeMigrationJobRequest{Name: job})))
	if st, ph := jobState(t, s, job); st != dmspb.MigrationJob_RUNNING || ph != dmspb.MigrationJob_CDC {
		t.Fatalf("resumed: %v %v", st, ph)
	}
	mustOK(t, wait(t, s)(s.PromoteMigrationJob(ctx, &dmspb.PromoteMigrationJobRequest{Name: job})))
	if st, _ := jobState(t, s, job); st != dmspb.MigrationJob_COMPLETED {
		t.Fatalf("promoted: %v", st)
	}
	mustOK(t, wait(t, s)(s.DeleteMigrationJob(ctx, &dmspb.DeleteMigrationJobRequest{Name: job})))
}

func TestHeterogeneousSkipFullDumpAndOneTime(t *testing.T) {
	ctx := context.Background()
	b := &heteroBackend{fakeBackend: newFake(), ms: newFakeMS(), tables: map[string]bool{`"dbo"."orders"`: true}}
	b.existing["pg1"] = "POSTGRES_16"
	b.existing["pg2"] = "POSTGRES_16"
	s := testServer(t, "", b)
	h := NewRESTHandler(s)
	for id, body := range map[string]string{
		"mssrc": `{"role":"SOURCE","sqlserver":{"host":"10.0.0.9","port":1433,"username":"sa","password":"pw","database":"shop"}}`,
		"pgdst": `{"role":"DESTINATION","postgresql":{"cloudSqlId":"pg1"}}`,
		"pgtwo": `{"role":"DESTINATION","postgresql":{"cloudSqlId":"pg2"}}`,
	} {
		_, m := restCall(t, h, http.MethodPost, "/v1/"+parent+"/connectionProfiles?connectionProfileId="+id, body)
		waitJSONOp(t, s, m)
	}
	ws := parent + "/conversionWorkspaces/cw"
	mustOK(t, wait(t, s)(s.CreateConversionWorkspace(ctx, &dmspb.CreateConversionWorkspaceRequest{Parent: parent, ConversionWorkspaceId: "cw",
		ConversionWorkspace: &dmspb.ConversionWorkspace{Source: &dmspb.DatabaseEngineInfo{Engine: sqlServerEngine, Version: "2019"},
			Destination: &dmspb.DatabaseEngineInfo{Engine: dmspb.DatabaseEngine_POSTGRESQL, Version: "16"}}})))
	mustOK(t, wait(t, s)(s.SeedConversionWorkspace(ctx, &dmspb.SeedConversionWorkspaceRequest{Name: ws, AutoCommit: true,
		SeedFrom: &dmspb.SeedConversionWorkspaceRequest_SourceConnectionProfile{SourceConnectionProfile: parent + "/connectionProfiles/mssrc"}})))
	mustOK(t, wait(t, s)(s.ConvertConversionWorkspace(ctx, &dmspb.ConvertConversionWorkspaceRequest{Name: ws, AutoCommit: true})))

	// Customer-managed full dump: CDC from the given LSN.
	c, m := restCall(t, h, http.MethodPost, "/v1/"+parent+"/migrationJobs?migrationJobId=cm", `{"type":"CONTINUOUS","source":"`+parent+
		`/connectionProfiles/mssrc","destination":"`+parent+`/connectionProfiles/pgdst","conversionWorkspace":{"name":"`+ws+`"},`+
		`"sqlserverToPostgresConfig":{"sqlserverSourceConfig":{"skipFullDump":true,"cdcStartPosition":"0x0000002A000001F00003"}}}`)
	if c != 200 {
		t.Fatalf("the job: %d %v", c, m)
	}
	waitJSONOp(t, s, m)
	b.ms.mu.Lock()
	b.ms.changes = append(b.ms.changes, fakeChange{"0000002A000001F00009", "dbo_Orders", MSChange{Op: 2, Values: []*string{sp("9"), sp("x"), nil}}})
	b.ms.lsn = "0000002A000001F00009"
	b.ms.mu.Unlock()
	job := parent + "/migrationJobs/cm"
	mustOK(t, wait(t, s)(s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: job})))
	eventually(t, "the change", func() bool { return strings.Contains(b.all(), `VALUES ('9', 'x', NULL) ON CONFLICT`) })
	if strings.Contains(b.all(), "TRUNCATE") {
		t.Fatalf("a customer-managed dump copied: %s", b.all())
	}
	mustOK(t, wait(t, s)(s.StopMigrationJob(ctx, &dmspb.StopMigrationJobRequest{Name: job})))

	// One-time: the dump, then COMPLETED.
	c, m = restCall(t, h, http.MethodPost, "/v1/"+parent+"/migrationJobs?migrationJobId=once", `{"type":"ONE_TIME","source":"`+parent+
		`/connectionProfiles/mssrc","destination":"`+parent+`/connectionProfiles/pgtwo","conversionWorkspace":{"name":"`+ws+`"}}`)
	if c != 200 {
		t.Fatalf("the one-time job: %d %v", c, m)
	}
	waitJSONOp(t, s, m)
	once := parent + "/migrationJobs/once"
	mustOK(t, wait(t, s)(s.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: once})))
	eventually(t, "COMPLETED", func() bool { st, _ := jobState(t, s, once); return st == dmspb.MigrationJob_COMPLETED })
}
