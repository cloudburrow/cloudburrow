package datamigration

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
)

// msBackup is a fake backup file: its kind and log sequence numbers.
type msBackup struct {
	kind        string
	first, last int
}

// fakeSQLServer is a Backend that also serves SQL Server migrations: a
// bucket of fake backups and destinations whose databases follow SQL
// Server's log chain (a log backup restores only from where the database
// is, "too recent" past it and "too early" before it).
type fakeSQLServer struct {
	*fakeBackend
	ss       sync.Mutex
	objects  map[string]msBackup
	dbs      map[string]map[string]string
	lsn      map[string]int
	restores []string
}

func newFakeSQLServer() *fakeSQLServer {
	f := &fakeSQLServer{fakeBackend: newFake(), objects: map[string]msBackup{}, dbs: map[string]map[string]string{}, lsn: map[string]int{}}
	f.existing["mssql"] = "SQLSERVER_2022_STANDARD"
	f.existing["mssql2"] = "SQLSERVER_2022_STANDARD"
	f.existing["pg"] = "POSTGRES_16"
	return f
}

func (f *fakeSQLServer) put(name string, b msBackup) {
	f.ss.Lock()
	defer f.ss.Unlock()
	f.objects[name] = b
}

func (f *fakeSQLServer) ListBackupObjects(_ context.Context, bucket, prefix string) ([]string, error) {
	f.ss.Lock()
	defer f.ss.Unlock()
	if bucket != "dms-backups" {
		return nil, fmt.Errorf("the bucket %s does not exist", bucket)
	}
	var out []string
	for n := range f.objects {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (f *fakeSQLServer) TargetDatabases(_ context.Context, t Target) ([]string, error) {
	f.ss.Lock()
	defer f.ss.Unlock()
	var out []string
	for d := range f.dbs[t.ID] {
		out = append(out, d)
	}
	sort.Strings(out)
	return out, nil
}

func (f *fakeSQLServer) DropDatabase(_ context.Context, t Target, db string) error {
	f.ss.Lock()
	defer f.ss.Unlock()
	delete(f.dbs[t.ID], db)
	delete(f.lsn, t.ID+"/"+db)
	return nil
}

func (f *fakeSQLServer) state(id, db string) string {
	f.ss.Lock()
	defer f.ss.Unlock()
	return f.dbs[id][db]
}

func (f *fakeSQLServer) RestoreBackup(_ context.Context, t Target, r BackupRestore) (BackupSet, error) {
	f.ss.Lock()
	defer f.ss.Unlock()
	if f.dbs[t.ID] == nil {
		f.dbs[t.ID] = map[string]string{}
	}
	key := t.ID + "/" + r.Database
	if r.RecoveryOnly {
		if _, ok := f.dbs[t.ID][r.Database]; !ok {
			return BackupSet{}, fmt.Errorf("Database '%s' does not exist", r.Database)
		}
		f.dbs[t.ID][r.Database] = "ONLINE"
		f.restores = append(f.restores, "RECOVERY "+r.Database)
		return BackupSet{}, nil
	}
	b, ok := f.objects[r.Objects[0]]
	if !ok {
		return BackupSet{}, fmt.Errorf("no object %s", r.Objects[0])
	}
	if b.kind != r.Kind {
		return BackupSet{}, fmt.Errorf("%s is not a %s backup", r.Objects[0], r.Kind)
	}
	set := BackupSet{Kind: b.kind, FirstLSN: strconv.Itoa(b.first), LastLSN: strconv.Itoa(b.last)}
	switch b.kind {
	case "FULL":
		if _, ok := f.dbs[t.ID][r.Database]; ok {
			return set, fmt.Errorf("The following database already exists in destination: %s", r.Database)
		}
		f.lsn[key] = b.last
	default:
		cur := f.lsn[key]
		if b.kind == "TLOG" && b.first > cur {
			return set, fmt.Errorf("The log in this backup set begins at LSN %d, which is too recent to apply to the database", b.first)
		}
		if b.kind == "TLOG" && b.last < cur {
			return set, fmt.Errorf("The log in this backup set terminates at LSN %d, which is too early to apply to the database", b.last)
		}
		f.lsn[key] = b.last
	}
	f.dbs[t.ID][r.Database] = "RESTORING"
	f.restores = append(f.restores, fmt.Sprintf("%s %s %s %v", r.Kind, r.Database, strings.Join(r.Objects, ","), r.CertPath != ""))
	return set, nil
}

var _ SQLServerBackend = (*fakeSQLServer)(nil)

// gcloudPattern is gcloud 594's default --sqlserver-backup-file-pattern.
const gcloudPattern = `.*(\.|_)(<epoch>\d*)\.(trn|bak|trn\.final)`

func ssJobBody(dst, pattern string, dbs ...string) string {
	var backups []string
	for _, d := range dbs {
		backups = append(backups, fmt.Sprintf(`{"database":%q}`, d))
	}
	return fmt.Sprintf(`{"type":"CONTINUOUS","source":%q,"destination":%q,"sqlserverHomogeneousMigrationJobConfig":{"backupFilePattern":%s,"databaseBackups":[%s],"useDiffBackup":true}}`,
		parent+"/connectionProfiles/mssrc", parent+"/connectionProfiles/"+dst, strconv.Quote(pattern), strings.Join(backups, ","))
}

func TestSQLServerProfilesAndJobChecks(t *testing.T) {
	f := newFakeSQLServer()
	s := testServer(t, "", f)
	h := NewRESTHandler(s)
	create := func(id, body string) (int, map[string]any) {
		return restCall(t, h, http.MethodPost, "/v1/"+parent+"/connectionProfiles?connectionProfileId="+id, body)
	}
	c, m := create("mssrc", `{"role":"SOURCE","sqlserver":{"backups":{"gcsBucket":"dms-backups","gcsPrefix":"prod"}}}`)
	if c != 200 {
		t.Fatalf("source: %d %v", c, m)
	}
	op := waitJSONOp(t, s, m)
	resp, _ := op["response"].(map[string]any)
	ss, _ := resp["sqlserver"].(map[string]any)
	if b, _ := ss["backups"].(map[string]any); b["gcsPrefix"] != "prod/" || b["gcsBucket"] != "dms-backups" {
		t.Fatalf("the source's backups: %v", resp)
	}
	_, got := restCall(t, h, http.MethodGet, "/v1/"+parent+"/connectionProfiles/mssrc", "")
	if got["state"] != "READY" {
		t.Fatalf("source: %v", got)
	}
	for _, tc := range []struct {
		why, body string
		code      int
	}{
		{"no bucket", `{"role":"SOURCE","sqlserver":{"backups":{}}}`, 400},
		{"backups and host", `{"sqlserver":{"host":"10.0.0.1","port":1433,"backups":{"gcsBucket":"b"}}}`, 400},
		// A heterogeneous source at a host names its database (round 7).
		{"a source at a host without its database", `{"role":"SOURCE","sqlserver":{"host":"10.0.0.1","port":1433,"username":"sa","password":"x"}}`, 400},
		{"a Cloud SQL source", `{"role":"SOURCE","sqlserver":{"cloudSqlId":"mssql","backups":{"gcsBucket":"b"}}}`, 501},
		{"backups of a destination", `{"role":"DESTINATION","sqlserver":{"backups":{"gcsBucket":"b"}}}`, 400},
		{"a PostgreSQL instance", `{"role":"DESTINATION","sqlserver":{"cloudSqlId":"pg","username":"sqlserver","password":"pw"}}`, 400},
		{"a missing instance", `{"role":"DESTINATION","sqlserver":{"cloudSqlId":"nope"}}`, 0},
		{"a destination through PSC", `{"role":"DESTINATION","sqlserver":{"cloudSqlId":"mssql","privateServiceConnectConnectivity":{"serviceAttachment":"projects/p1/regions/us-central1/serviceAttachments/a"}}}`, 501},
	} {
		c, m := create("bad", tc.body)
		if (tc.code != 0 && c != tc.code) || (tc.code == 0 && c == 200) {
			t.Errorf("%s: %d %v", tc.why, c, m)
		}
	}
	c, m = create("msdst", `{"role":"DESTINATION","sqlserver":{"cloudSqlId":"mssql","username":"sqlserver","password":"pw"}}`)
	if c != 200 {
		t.Fatalf("destination: %d %v", c, m)
	}
	op = waitJSONOp(t, s, m)
	resp, _ = op["response"].(map[string]any)
	ss, _ = resp["sqlserver"].(map[string]any)
	if resp["provider"] != "CLOUDSQL" || ss["password"] != nil || ss["passwordSet"] != true {
		t.Fatalf("the destination: %v", resp)
	}
	// The job's checks.
	job := func(id, body string) (int, map[string]any) {
		return restCall(t, h, http.MethodPost, "/v1/"+parent+"/migrationJobs?migrationJobId="+id, body)
	}
	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("db%d", i)
	}
	for _, tc := range []struct {
		why, body string
		code      int
	}{
		{"no config", fmt.Sprintf(`{"type":"CONTINUOUS","source":%q,"destination":%q}`, parent+"/connectionProfiles/mssrc", parent+"/connectionProfiles/msdst"), 400},
		{"one-time", strings.Replace(ssJobBody("msdst", gcloudPattern, "crm"), "CONTINUOUS", "ONE_TIME", 1), 400},
		{"no pattern", ssJobBody("msdst", "", "crm"), 400},
		{"a pattern without its groups", ssJobBody("msdst", `.*\.bak`, "crm"), 400},
		{"an invalid pattern", ssJobBody("msdst", `(<epoch>\d*`, "crm"), 400},
		{"no databases", ssJobBody("msdst", gcloudPattern), 400},
		{"21 databases", ssJobBody("msdst", gcloudPattern, many...), 400},
		{"a database twice", ssJobBody("msdst", gcloudPattern, "crm", "CRM"), 400},
		{"master", ssJobBody("msdst", gcloudPattern, "master"), 400},
		{"a DAG", strings.Replace(ssJobBody("msdst", gcloudPattern, "crm"), `"useDiffBackup":true`, `"dagConfig":{"sourceAg":"ag1","linkedServer":"ls"}`, 1), 501},
		{"an encrypted database without its password", strings.Replace(ssJobBody("msdst", gcloudPattern, "crm"), `{"database":"crm"}`,
			`{"database":"crm","encryptionOptions":{"certPath":"gs://dms-backups/k.cer","pvkPath":"gs://dms-backups/k.pvk"}}`, 1), 400},
		{"a dump path", strings.Replace(ssJobBody("msdst", gcloudPattern, "crm"), `"type"`, `"dumpPath":"gs://b/x","type"`, 1), 400},
	} {
		c, m := job("bad", tc.body)
		if c != tc.code {
			t.Errorf("%s: %d %v", tc.why, c, m)
		}
	}
	// The yyyy/mm/dd/hh/mi/ss capture group set is a pattern too.
	if _, err := compilePattern(`(?<db>.*)_backup_(?<yyyy>\d{4})(?<mm>\d{2})(?<dd>\d{2})_(?<hh>\d{2})(?<mi>\d{2})(?<ss>\d{2})\.trn`); err != nil {
		t.Fatal(err)
	}
	c, m = job("j1", ssJobBody("msdst", gcloudPattern, "crm"))
	if c != 200 {
		t.Fatalf("job: %d %v", c, m)
	}
	op = waitJSONOp(t, s, m)
	resp, _ = op["response"].(map[string]any)
	if src, _ := resp["sourceDatabase"].(map[string]any); src["engine"] != "SQLSERVER" {
		t.Fatalf("the job's source database: %v", resp)
	}
	// "You can run only one migration job for a single destination Cloud
	// SQL for SQL Server instance."
	if c, m := create("msdst-b", `{"role":"DESTINATION","sqlserver":{"cloudSqlId":"mssql"}}`); c != 200 {
		t.Fatalf("a second profile of the instance: %d %v", c, m)
	}
	if c, m := job("j2", ssJobBody("msdst-b", gcloudPattern, "shop")); c != 400 || !strings.Contains(fmt.Sprint(m), "only one migration job") {
		t.Fatalf("a second job into the instance: %d %v", c, m)
	}
	// The job's objects are its databases.
	_, objs := restCall(t, h, http.MethodGet, "/v1/"+parent+"/migrationJobs/j1/objects", "")
	list, _ := objs["migrationJobObjects"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["state"] != "NOT_STARTED" {
		t.Fatalf("objects: %v", objs)
	}
	// The source profile's prefix is updated.
	c, m = restCall(t, h, http.MethodPatch, "/v1/"+parent+"/connectionProfiles/mssrc?updateMask=sqlserver.backups.gcsPrefix",
		`{"sqlserver":{"backups":{"gcsPrefix":"other/"}}}`)
	if c != 200 {
		t.Fatalf("update: %d %v", c, m)
	}
	waitJSONOp(t, s, m)
	_, got = restCall(t, h, http.MethodGet, "/v1/"+parent+"/connectionProfiles/mssrc", "")
	if b := got["sqlserver"].(map[string]any)["backups"].(map[string]any); b["gcsPrefix"] != "other/" {
		t.Fatalf("updated: %v", got)
	}
}

func TestSQLServerMigrationRun(t *testing.T) {
	f := newFakeSQLServer()
	state := filepath.Join(t.TempDir(), "dms.json")
	s := testServer(t, state, f)
	h := NewRESTHandler(s)
	post := func(path, body string) map[string]any {
		t.Helper()
		c, m := restCall(t, h, http.MethodPost, "/v1/"+path, body)
		if c != 200 {
			t.Fatalf("POST %s: %d %v", path, c, m)
		}
		return waitJSONOp(t, s, m)
	}
	post(parent+"/connectionProfiles?connectionProfileId=mssrc", `{"role":"SOURCE","sqlserver":{"backups":{"gcsBucket":"dms-backups","gcsPrefix":"prod/"}}}`)
	post(parent+"/connectionProfiles?connectionProfileId=msdst", `{"role":"DESTINATION","sqlserver":{"cloudSqlId":"mssql"}}`)
	body := strings.Replace(ssJobBody("msdst", gcloudPattern, "crm", "shop"), `{"database":"crm"}`,
		`{"database":"crm","encryptionOptions":{"certPath":"gs://dms-backups/keys/crm.cer","pvkPath":"gs://dms-backups/keys/crm.pvk","pvkPassword":"secret"}}`, 1)
	post(parent+"/migrationJobs?migrationJobId=j", body)
	job := parent + "/migrationJobs/j"

	// crm: a full backup, a differential one (.dif, which gcloud's pattern
	// does not name but Google's naming does), and logs; shop: a striped
	// full backup.
	f.put("prod/crm/full/crm.1700000000.bak", msBackup{"FULL", 100, 100})
	f.put("prod/crm/diff/crm.1700000500.dif", msBackup{"DIFF", 100, 150})
	f.put("prod/crm/log/crm.1700000400.trn", msBackup{"TLOG", 90, 140}) // before the differential one
	f.put("prod/crm/log/crm.1700000600.trn", msBackup{"TLOG", 140, 170})
	f.put("prod/crm/log/crm.1700000700.trn", msBackup{"TLOG", 170, 190})
	f.put("prod/crm/log/notes.txt", msBackup{"TLOG", 0, 0}) // not a backup by the pattern
	f.put("keys/crm.cer", msBackup{})
	f.put("keys/crm.pvk", msBackup{})

	// Verification: shop has no full backup, and the destination already
	// holds crm.
	f.ss.Lock()
	f.dbs["mssql"] = map[string]string{"crm": "ONLINE"}
	f.ss.Unlock()
	c, m := restCall(t, h, http.MethodPost, "/v1/"+job+":verify", `{}`)
	if c != 200 {
		t.Fatalf("verify: %d %v", c, m)
	}
	done := waitJSONOp(t, s, m)
	msg := fmt.Sprint(done["error"])
	if !strings.Contains(msg, "The following database already exists in destination: crm") || !strings.Contains(msg, "No full backup of shop") {
		t.Fatalf("verification: %v", done)
	}
	f.ss.Lock()
	f.dbs["mssql"] = map[string]string{}
	f.ss.Unlock()
	f.put("prod/shop/full/1700000100/shop-1.bak", msBackup{"FULL", 300, 300})
	f.put("prod/shop/full/1700000100/shop-2.bak", msBackup{"FULL", 300, 300})
	f.put("prod/shop/log/shop.1700000200.trn", msBackup{"TLOG", 300, 320})

	if op := post(job+":start", `{}`); op["error"] != nil {
		t.Fatalf("start: %v", op)
	}
	objects := func() map[string]map[string]any {
		_, o := restCall(t, h, http.MethodGet, "/v1/"+job+"/objects", "")
		out := map[string]map[string]any{}
		list, _ := o["migrationJobObjects"].([]any)
		for _, x := range list {
			m := x.(map[string]any)
			out[m["sourceObject"].(map[string]any)["database"].(string)] = m
		}
		return out
	}
	eventually(t, "CDC", func() bool { _, ph := jobState(t, s, job); return ph == dmspb.MigrationJob_CDC })
	eventually(t, "crm's logs", func() bool {
		o := objects()["crm"]
		return o["phase"] == "CDC" && f.state("mssql", "crm") == "RESTORING"
	})
	f.ss.Lock()
	restores := append([]string(nil), f.restores...)
	f.ss.Unlock()
	want := []string{
		"FULL crm prod/crm/full/crm.1700000000.bak true", "DIFF crm prod/crm/diff/crm.1700000500.dif false",
		"TLOG crm prod/crm/log/crm.1700000600.trn false", "TLOG crm prod/crm/log/crm.1700000700.trn false",
		"FULL shop prod/shop/full/1700000100/shop-1.bak,prod/shop/full/1700000100/shop-2.bak false", "TLOG shop prod/shop/log/shop.1700000200.trn false",
	}
	if strings.Join(restores, "\n") != strings.Join(want, "\n") {
		t.Fatalf("restores:\n%s\nwant:\n%s", strings.Join(restores, "\n"), strings.Join(want, "\n"))
	}

	// A log backup out of the chain: shop fails with Google's error, the
	// job runs on with it.
	f.put("prod/shop/log/shop.1700000300.trn", msBackup{"TLOG", 330, 340})
	eventually(t, "shop failed", func() bool { return objects()["shop"]["state"] == "FAILED" })
	if e := fmt.Sprint(objects()["shop"]["error"]); !strings.Contains(e, "Missing WAL file at Log Sequence Number (LSN) 320") {
		t.Fatalf("shop's error: %s", e)
	}
	if st, _ := jobState(t, s, job); st != dmspb.MigrationJob_RUNNING {
		t.Fatalf("job: %v", st)
	}
	// Not ready, the job is not promoted.
	if c, m := restCall(t, h, http.MethodPost, "/v1/"+job+":promote", `{}`); c != 400 {
		t.Fatalf("promote before ready: %d %v", c, m)
	}
	// The missing log uploaded, shop is restarted alone.
	f.put("prod/shop/log/shop.1700000250.trn", msBackup{"TLOG", 320, 330})
	if op := post(job+":restart", `{"restartFailedObjects":true}`); op["error"] != nil {
		t.Fatalf("restart: %v", op)
	}
	eventually(t, "shop again", func() bool {
		o := objects()["shop"]
		return o["state"] == "RUNNING" && o["phase"] == "CDC" && f.lsnOf("mssql", "shop") == 340
	})
	if f.lsnOf("mssql", "crm") != 190 {
		t.Fatalf("crm was restored again: %d", f.lsnOf("mssql", "crm"))
	}

	// The final log backups: the job is ready to promote.
	f.put("prod/crm/log/crm.1700000800.trn.final", msBackup{"TLOG", 190, 200})
	f.put("prod/shop/log/shop.1700000400.trn.final", msBackup{"TLOG", 340, 350})
	eventually(t, "READY_FOR_PROMOTE", func() bool { _, ph := jobState(t, s, job); return ph == phaseReadyForPromote })
	_, raw := restCall(t, h, http.MethodGet, "/v1/"+job, "")
	if raw["phase"] != "READY_FOR_PROMOTE" {
		t.Fatalf("the job's phase in JSON: %v", raw["phase"])
	}
	// A restart after the state is reloaded keeps the progress.
	s2 := testServer(t, state, f)
	if got := s2.SQLServerDatabases(job); len(got) != 2 || got[0].Phase != "READY_FOR_PROMOTE" {
		t.Fatalf("reloaded: %+v", got)
	}
	s2.Close()

	// Promote crm alone, then the job.
	if op := post(job+":promote", `{"objectsFilter":{"sourceObjectsConfig":{"objectsSelectionType":"SPECIFIED_OBJECTS","objectConfigs":[{"objectIdentifier":{"database":"crm","type":"DATABASE"}}]}}}`); op["error"] != nil {
		t.Fatalf("promote crm: %v", op)
	}
	if f.state("mssql", "crm") != "ONLINE" || f.state("mssql", "shop") != "RESTORING" {
		t.Fatalf("after promoting crm: %s %s", f.state("mssql", "crm"), f.state("mssql", "shop"))
	}
	if o := objects()["crm"]; o["state"] != "COMPLETED" || o["phase"] != "PROMOTED" {
		t.Fatalf("crm: %v", o)
	}
	if st, ph := jobState(t, s, job); st != dmspb.MigrationJob_RUNNING || ph != phaseReadyForPromote {
		t.Fatalf("job after promoting crm: %v %v", st, ph)
	}
	if op := post(job+":promote", `{}`); op["error"] != nil {
		t.Fatalf("promote: %v", op)
	}
	if st, _ := jobState(t, s, job); st != dmspb.MigrationJob_COMPLETED {
		t.Fatalf("job: %v", st)
	}
	if f.state("mssql", "shop") != "ONLINE" {
		t.Fatalf("shop: %s", f.state("mssql", "shop"))
	}
	// Deleted, the job leaves its destination profile and databases.
	c, m = restCall(t, h, http.MethodDelete, "/v1/"+job, "")
	if c != 200 {
		t.Fatalf("delete: %d %v", c, m)
	}
	waitJSONOp(t, s, m)
	if c, _ := restCall(t, h, http.MethodGet, "/v1/"+parent+"/connectionProfiles/msdst", ""); c != 200 {
		t.Fatalf("the destination profile went with the job: %d", c)
	}
	if f.state("mssql", "crm") != "ONLINE" {
		t.Fatal("the destination's databases went with the job")
	}
}

func TestSQLServerPromoteWhenReady(t *testing.T) {
	f := newFakeSQLServer()
	s := testServer(t, "", f)
	h := NewRESTHandler(s)
	for _, c := range []struct{ path, body string }{
		{parent + "/connectionProfiles?connectionProfileId=mssrc", `{"role":"SOURCE","sqlserver":{"backups":{"gcsBucket":"dms-backups"}}}`},
		{parent + "/connectionProfiles?connectionProfileId=msdst", `{"role":"DESTINATION","sqlserver":{"cloudSqlId":"mssql2"}}`},
		{parent + "/migrationJobs?migrationJobId=w", strings.Replace(ssJobBody("msdst", gcloudPattern, "hr"), `"useDiffBackup":true`, `"promoteWhenReady":true`, 1)},
	} {
		code, m := restCall(t, h, http.MethodPost, "/v1/"+c.path, c.body)
		if code != 200 {
			t.Fatalf("%s: %d %v", c.path, code, m)
		}
		waitJSONOp(t, s, m)
	}
	f.put("hr/full/hr.1700000000.bak", msBackup{"FULL", 10, 10})
	f.put("hr/diff/hr.1700000050.bak", msBackup{"DIFF", 10, 15}) // ignored: no useDiffBackup
	f.put("hr/log/hr.1700000100.trn.final", msBackup{"TLOG", 10, 20})
	_, m := restCall(t, h, http.MethodPost, "/v1/"+parent+"/migrationJobs/w:start", `{}`)
	waitJSONOp(t, s, m)
	eventually(t, "COMPLETED", func() bool {
		st, _ := jobState(t, s, parent+"/migrationJobs/w")
		return st == dmspb.MigrationJob_COMPLETED
	})
	if f.state("mssql2", "hr") != "ONLINE" {
		t.Fatalf("hr: %s", f.state("mssql2", "hr"))
	}
	for _, r := range f.restores {
		if strings.HasPrefix(r, "DIFF") {
			t.Fatalf("a differential backup was restored without useDiffBackup: %v", f.restores)
		}
	}
}

func (f *fakeSQLServer) lsnOf(id, db string) int {
	f.ss.Lock()
	defer f.ss.Unlock()
	return f.lsn[id+"/"+db]
}
