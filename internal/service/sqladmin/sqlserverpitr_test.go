package sqladmin

import (
	"bytes"
	"compress/gzip"
	"context"
	"strings"
	"testing"
	"time"

	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// msPITRInstance is a SQL Server instance with automated backups and
// point-in-time recovery on.
func msPITRInstance(name, version string) *sqladminapi.DatabaseInstance {
	in := msInstance(name, version)
	in.Settings.BackupConfiguration = &sqladminapi.BackupConfiguration{Enabled: true, PointInTimeRecoveryEnabled: true}
	return in
}

func msCycle(t *testing.T, srv *Server, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.msLogCycle(ctx, name, false); err != nil {
		t.Fatalf("the log cycle of %s: %v", name, err)
	}
}

func msClone(t *testing.T, svc *sqladminapi.Service, src string, cc *sqladminapi.CloneContext) string {
	t.Helper()
	call := svc.Instances.Clone("proj", src, &sqladminapi.InstancesCloneRequest{CloneContext: cc})
	call.Header().Set(EULAHeader, "Y")
	op, err := call.Do()
	return opErr(t, svc, op, err)
}

// tick waits a little, so the writes either side of a point in time are
// apart on the millisecond clock STOPAT reads.
func tick() { time.Sleep(15 * time.Millisecond) }

// Point-in-time recovery of a SQL Server instance (#1916): each database
// is put in the full recovery model and given a base, then log backups;
// getLatestRecoveryTime answers the window; a clone to a pointInTime
// restores the base and the log backups WITH STOPAT and recovers each
// database, as it was then; a point outside the window is 400; a chain
// broken by someone else's BACKUP LOG goes on from a new base.
func TestSQLServerPITR(t *testing.T) {
	srv, svc, prov, _ := msBackupServer(t)
	msCreate(t, svc, msPITRInstance("ms", "SQLSERVER_2022_ENTERPRISE"), true)
	ms := prov.engine("ms")
	ms.set("app", "v1")
	ms.set("sales", "s1")
	msCycle(t, srv, "ms") // the new databases' bases
	if ms.model["app"] != "FULL" || !ms.chained["app"] {
		t.Fatalf("app's recovery model %q, chain started %v", ms.model["app"], ms.chained["app"])
	}
	tick()
	ms.set("app", "v2")
	tick()
	atV2 := time.Now().UTC()
	tick()
	ms.set("app", "v3")
	ms.set("sales", "s2")
	msCycle(t, srv, "ms")
	if ms.logBackups == 0 {
		t.Fatal("no BACKUP LOG was taken")
	}

	lr, err := svc.Projects.Instances.GetLatestRecoveryTime("proj", "ms").Do()
	if err != nil {
		t.Fatal(err)
	}
	earliest, _ := time.Parse(time.RFC3339Nano, lr.EarliestRecoveryTime)
	latest, _ := time.Parse(time.RFC3339Nano, lr.LatestRecoveryTime)
	if lr.Kind != "sql#getLatestRecoveryTime" || !earliest.Before(atV2) || latest.Before(atV2) {
		t.Fatalf("the window %s to %s does not hold %s", lr.EarliestRecoveryTime, lr.LatestRecoveryTime, atV2.Format(time.RFC3339Nano))
	}

	if msg := msClone(t, svc, "ms", &sqladminapi.CloneContext{DestinationInstanceName: "then",
		PointInTime: atV2.Format(time.RFC3339Nano)}); msg != "" {
		t.Fatalf("a point-in-time clone: %s", msg)
	}
	then := prov.engine("then")
	if v, _ := then.db("app"); v != "v2" {
		t.Errorf("app at %s: %q, want v2", atV2.Format(time.RFC3339Nano), v)
	}
	if v, _ := then.db("sales"); v != "s1" {
		t.Errorf("sales at %s: %q, want s1", atV2.Format(time.RFC3339Nano), v)
	}
	if then.dbState("app") != "ONLINE" {
		t.Errorf("the clone's app is %s, not recovered", then.dbState("app"))
	}
	var full, logs, recovered int
	for _, r := range then.restores {
		switch {
		case r.RecoveryOnly:
			recovered++
		case r.Kind == "FULL" && r.NoRecovery:
			full++
		case r.Kind == "TLOG" && r.NoRecovery && r.StopAt != "":
			logs++
		default:
			t.Errorf("a point-in-time restore ran %+v", r)
		}
	}
	if full != 2 || logs < 2 || recovered != 2 {
		t.Errorf("restores: %d full, %d log WITH STOPAT, %d recoveries", full, logs, recovered)
	}
	if left := prov.leftFiles("then"); len(left) != 0 {
		t.Errorf("files left in the clone's server: %v", left)
	}

	// cloneContext.databaseNames with a point in time.
	if msg := msClone(t, svc, "ms", &sqladminapi.CloneContext{DestinationInstanceName: "onlyapp",
		PointInTime: time.Now().UTC().Format(time.RFC3339Nano), DatabaseNames: []string{"app"}}); msg != "" {
		t.Fatalf("a point-in-time clone of app: %s", msg)
	}
	only := prov.engine("onlyapp")
	if v, _ := only.db("app"); v != "v3" {
		t.Errorf("app now: %q, want v3", v)
	}
	if _, ok := only.db("sales"); ok {
		t.Error("databaseNames [app] cloned sales too")
	}

	call := svc.Instances.Clone("proj", "ms", &sqladminapi.InstancesCloneRequest{CloneContext: &sqladminapi.CloneContext{
		DestinationInstanceName: "early", PointInTime: earliest.Add(-time.Hour).Format(time.RFC3339Nano)}})
	call.Header().Set(EULAHeader, "Y")
	if _, err := call.Do(); code(err) != 400 {
		t.Errorf("a point before the window: %v, want 400", err)
	}

	// Someone else's BACKUP LOG breaks the chain: a new base follows.
	ms.breakChain("app")
	msCycle(t, srv, "ms")
	c, err := srv.loadMSChain("ms")
	if err != nil || c == nil {
		t.Fatal(err)
	}
	last := c.DBs["app"].lastFile()
	if last.Kind != "FULL" || !last.Rebase {
		t.Errorf("after a broken chain the last file is %+v, want a new base", last)
	}

	// Retention: eight days on, the window starts at the newest base taken
	// by its start, and the older files are gone.
	before := len(c.DBs["app"].Files)
	tick()
	ms.set("app", "v4")
	if err := srv.takePITRBase("ms"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Advance(8 * 24 * time.Hour); err != nil {
		t.Fatal(err)
	}
	c, _ = srv.loadMSChain("ms")
	if n := len(c.DBs["app"].Files); n >= before || c.DBs["app"].Files[0].Kind != "FULL" {
		t.Errorf("after the retention window %d files are kept, from %+v", n, c.DBs["app"].Files[0])
	}
}

// Point-in-time recovery needs automated backups, and is turned on with a
// patch, which restarts the instance and takes the first bases;
// differential and transaction log BAK imports are refused on an instance
// that has it.
func TestSQLServerPITRPatchAndImports(t *testing.T) {
	srv, svc, prov, objs := msBackupServer(t)
	msCreate(t, svc, msInstance("ms", "SQLSERVER_2019_STANDARD"), true)
	prov.engine("ms").set("app", "a")
	op, err := svc.Instances.Patch("proj", "ms", &sqladminapi.DatabaseInstance{Settings: &sqladminapi.Settings{
		BackupConfiguration: &sqladminapi.BackupConfiguration{PointInTimeRecoveryEnabled: true}}}).Do()
	if code(err) != 400 {
		t.Fatalf("point-in-time recovery without backups: %v, want 400", err)
	}
	op, err = svc.Instances.Patch("proj", "ms", &sqladminapi.DatabaseInstance{Settings: &sqladminapi.Settings{
		BackupConfiguration: &sqladminapi.BackupConfiguration{Enabled: true, PointInTimeRecoveryEnabled: true}}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("turn point-in-time recovery on: %s", msg)
	}
	if op.OperationType != "UPDATE" {
		t.Errorf("operation %s", op.OperationType)
	}
	c, err := srv.loadMSChain("ms")
	if err != nil || c == nil || c.DBs["app"] == nil || c.DBs["app"].Files[0].Kind != "FULL" {
		t.Fatalf("no base after point-in-time recovery was turned on: %+v %v", c, err)
	}
	objs.objs["b/d.bak"] = []byte("BAK|5|app|d")
	for name, o := range map[string]*sqladminapi.ImportContextBakImportOptions{
		"DIFF":       {BakType: "DIFF"},
		"TLOG":       {BakType: "TLOG"},
		"noRecovery": {NoRecovery: true},
	} {
		_, err := svc.Instances.Import("proj", "ms", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
			Uri: "gs://b/d.bak", FileType: "BAK", Database: "z", BakImportOptions: o}}).Do()
		if code(err) != 400 {
			t.Errorf("a %s import with point-in-time recovery: %v, want 400", name, err)
		}
	}
	// Off again: the chain's files go.
	op, err = svc.Instances.Patch("proj", "ms", &sqladminapi.DatabaseInstance{Settings: &sqladminapi.Settings{
		BackupConfiguration: &sqladminapi.BackupConfiguration{Enabled: true, PointInTimeRecoveryEnabled: false,
			ForceSendFields: []string{"PointInTimeRecoveryEnabled"}}}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("turn point-in-time recovery off: %s", msg)
	}
	if c, _ := srv.loadMSChain("ms"); c != nil {
		t.Error("the log chain stayed after point-in-time recovery was turned off")
	}
}

// A transaction log export (bakType TLOG) writes the instance's log
// backups of the database in the window to the folder, each once.
func TestSQLServerTLOGExport(t *testing.T) {
	srv, svc, prov, objs := msBackupServer(t)
	msCreate(t, svc, msPITRInstance("ms", "SQLSERVER_2022_ENTERPRISE"), true)
	ms := prov.engine("ms")
	ms.set("app", "v1")
	msCycle(t, srv, "ms")
	ms.set("app", "v2")
	msCycle(t, srv, "ms")
	export := func(o *sqladminapi.ExportContextBakExportOptions) string {
		op, err := svc.Instances.Export("proj", "ms", &sqladminapi.InstancesExportRequest{ExportContext: &sqladminapi.ExportContext{
			Uri: "gs://b/logs", FileType: "BAK", Databases: []string{"app"}, BakExportOptions: o}}).Do()
		return opErr(t, svc, op, err)
	}
	if msg := export(&sqladminapi.ExportContextBakExportOptions{BakType: "TLOG"}); msg != "" {
		t.Fatalf("a TLOG export: %s", msg)
	}
	var names []string
	for k := range objs.objs {
		if strings.HasPrefix(k, "b/logs/") {
			names = append(names, k)
		}
	}
	if len(names) < 2 {
		t.Fatalf("exported %v, want each log backup", names)
	}
	for _, n := range names {
		if !strings.HasPrefix(string(objs.objs[n]), "BAK|2|app|") || !strings.HasSuffix(n, ".trn") {
			t.Errorf("%s holds %q", n, objs.objs[n])
		}
	}
	// Again: what is there already is not written again (Create fails on
	// an existing object).
	if msg := export(&sqladminapi.ExportContextBakExportOptions{BakType: "TLOG"}); msg != "" {
		t.Fatalf("a second TLOG export: %s", msg)
	}
	// A window that ends before every log backup exports nothing new.
	if msg := export(&sqladminapi.ExportContextBakExportOptions{BakType: "TLOG", ExportLogStartTime: "2020-01-01T00:00:00Z",
		ExportLogEndTime: "2020-01-02T00:00:00Z"}); msg != "" {
		t.Fatalf("a TLOG export of 2020: %s", msg)
	}
	for _, bad := range []*sqladminapi.ExportContextBakExportOptions{
		{BakType: "TLOG", ExportLogStartTime: "yesterday"},
		{BakType: "TLOG", ExportLogStartTime: "2026-11-28T10:00:00Z", ExportLogEndTime: "2026-11-28T09:00:00Z"},
		{BakType: "TLOG", Striped: true},
	} {
		if _, err := svc.Instances.Export("proj", "ms", &sqladminapi.InstancesExportRequest{ExportContext: &sqladminapi.ExportContext{
			Uri: "gs://b/x", FileType: "BAK", Databases: []string{"app"}, BakExportOptions: bad}}).Do(); code(err) != 400 {
			t.Errorf("TLOG export %+v: %v, want 400", bad, err)
		}
	}
}

func msReplicaInsert(t *testing.T, svc *sqladminapi.Service, name, master string, accept bool, rc *sqladminapi.ReplicaConfiguration, region string) (string, error) {
	t.Helper()
	call := svc.Instances.Insert("proj", &sqladminapi.DatabaseInstance{Name: name, MasterInstanceName: master,
		ReplicaConfiguration: rc, Region: region, Settings: &sqladminapi.Settings{Tier: "db-custom-2-7680"}})
	if accept {
		call.Header().Set(EULAHeader, "Y")
	}
	op, err := call.Do()
	if err != nil {
		return "", err
	}
	return opErr(t, svc, op, nil), nil
}

// A SQL Server read replica (#1916) is SQL Server 2017, 2019 or 2022
// Enterprise's; its user accepts Microsoft's licence for it; it is seeded
// from a copy-only base of each of its primary's databases and its
// primary's logins, restored WITH STANDBY, and then restores each of the
// primary's log backups: new databases and dropped ones follow, logins
// made after it do not ("Logins aren't replicated"). stopReplica and
// settings.databaseReplicationEnabled pause it; promotion recovers its
// databases; an import into it is refused.
func TestSQLServerReadReplica(t *testing.T) {
	srv, svc, prov, _ := msBackupServer(t)
	msCreate(t, svc, msInstance("std", "SQLSERVER_2022_STANDARD"), true)
	if _, err := msReplicaInsert(t, svc, "stdr", "std", true, nil, ""); code(err) != 400 || !strings.Contains(err.Error(), "Enterprise") {
		t.Errorf("a replica of a Standard instance: %v, want 400", err)
	}
	msCreate(t, svc, msInstance("pri", "SQLSERVER_2022_ENTERPRISE"), true)
	pri := prov.engine("pri")
	pri.set("app", "v1")
	pri.logins = append(pri.logins, MSLogin{Name: "app", PasswordHash: "0x0200BB", SID: "0xAB"})

	pri.ineligible = []string{"old: read-only"}
	if _, err := msReplicaInsert(t, svc, "r1", "pri", true, nil, ""); code(err) != 400 || !strings.Contains(err.Error(), "not eligible") {
		t.Errorf("a replica of an instance with a read-only database: %v, want 400", err)
	}
	pri.ineligible = nil
	if _, err := msReplicaInsert(t, svc, "r1", "pri", false, nil, ""); code(err) != 412 {
		t.Errorf("a replica with no acceptance of Microsoft's licence: %v, want 412", err)
	}
	if msg, err := msReplicaInsert(t, svc, "r1", "pri", true, nil, ""); err != nil || msg != "" {
		t.Fatalf("create the replica: %v %s", err, msg)
	}
	in, err := svc.Instances.Get("proj", "r1").Do()
	if err != nil || in.State != "RUNNABLE" || in.InstanceType != "READ_REPLICA_INSTANCE" || in.DatabaseVersion != "SQLSERVER_2022_ENTERPRISE" ||
		in.MasterInstanceName != "proj:pri" {
		t.Fatalf("the replica: %+v %v", in, err)
	}
	spec := prov.started["r1"]
	if spec.MSSQLEULA == nil || spec.SAPassword == "" || spec.SAPassword == prov.started["pri"].SAPassword || spec.RootPassword != "" {
		t.Errorf("the replica's acceptance and passwords: %+v %q", spec.MSSQLEULA, spec.RootPassword)
	}
	r1 := prov.engine("r1")
	if v, _ := r1.db("app"); v != "v1" || r1.dbState("app") != "STANDBY" {
		t.Fatalf("the replica's app: %q, %s", v, r1.dbState("app"))
	}
	if len(r1.logins) != 2 || r1.logins[1].SID != "0xAB" {
		t.Errorf("the replica's logins: %+v", r1.logins)
	}
	// The first base of a database starts its log chain, so it is not
	// copy-only; any later one is.
	if first := pri.backups[0]; first.CopyOnly || first.Differential {
		t.Errorf("the log chain's first base ran %+v", first)
	}

	pri.set("app", "v2")
	pri.set("new", "n1")
	pri.logins = append(pri.logins, MSLogin{Name: "later", PasswordHash: "0x0200CC", SID: "0xCD"})
	srv.msLogTick(1, 6)
	if v, _ := r1.db("app"); v != "v2" {
		t.Errorf("the replica's app after a cycle: %q, want v2", v)
	}
	if v, _ := r1.db("new"); v != "n1" || r1.dbState("new") != "STANDBY" {
		t.Errorf("the primary's new database on the replica: %q %s", v, r1.dbState("new"))
	}
	if len(r1.logins) != 2 {
		t.Errorf("a login made after the replica was copied to it: %+v", r1.logins)
	}
	for _, r := range r1.restores {
		if !r.RecoveryOnly && (r.Standby == "" || !r.KillSessions) {
			t.Errorf("a replica restore ran %+v, want WITH STANDBY after ending its sessions", r)
		}
	}
	_ = pri.DeleteDatabase(context.Background(), "new")
	srv.msLogTick(1, 6)
	if _, ok := r1.db("new"); ok {
		t.Error("a database dropped on the primary stayed on the replica")
	}
	if left := prov.leftFiles("r1"); len(left) != 0 {
		t.Errorf("files left in the replica's server: %v", left)
	}

	// Stopped, it restores nothing; started, it catches up.
	op, err := svc.Instances.StopReplica("proj", "r1").Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatal(msg)
	}
	pri.set("app", "v3")
	srv.msLogTick(1, 6)
	if v, _ := r1.db("app"); v != "v2" {
		t.Errorf("a stopped replica's app: %q, want v2", v)
	}
	op, err = svc.Instances.StartReplica("proj", "r1").Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatal(msg)
	}
	srv.msLogTick(1, 6)
	if v, _ := r1.db("app"); v != "v3" {
		t.Errorf("a started replica's app: %q, want v3", v)
	}
	// "To disable replication, set settings.databaseReplicationEnabled".
	op, err = svc.Instances.Patch("proj", "r1", &sqladminapi.DatabaseInstance{Settings: &sqladminapi.Settings{
		DatabaseReplicationEnabled: false, ForceSendFields: []string{"DatabaseReplicationEnabled"}}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("databaseReplicationEnabled false: %s", msg)
	}
	if in, _ := svc.Instances.Get("proj", "r1").Do(); in.Settings.DatabaseReplicationEnabled {
		t.Error("databaseReplicationEnabled is still true")
	}
	pri.set("app", "v4")
	srv.msLogTick(1, 6)
	if v, _ := r1.db("app"); v != "v3" {
		t.Errorf("a disabled replica's app: %q, want v3", v)
	}
	op, err = svc.Instances.Patch("proj", "r1", &sqladminapi.DatabaseInstance{Settings: &sqladminapi.Settings{
		DatabaseReplicationEnabled: true}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("databaseReplicationEnabled true: %s", msg)
	}
	srv.msLogTick(1, 6)
	if v, _ := r1.db("app"); v != "v4" {
		t.Errorf("an enabled replica's app: %q, want v4", v)
	}

	// Read-only: nothing is imported into it.
	if _, err := svc.Instances.Import("proj", "r1", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
		Uri: "gs://b/x.sql", FileType: "SQL", Database: "app"}}).Do(); code(err) != 400 {
		t.Errorf("an import into a replica: %v, want 400", err)
	}
	// A cascading replica needs a cascadable one.
	if _, err := msReplicaInsert(t, svc, "r1r", "r1", true, nil, ""); code(err) != 400 || !strings.Contains(err.Error(), "cascadable") {
		t.Errorf("a replica of a replica that is not cascadable: %v, want 400", err)
	}
	// The primary keeps its replicas: no restore into it.
	op, err = svc.BackupRuns.Insert("proj", "pri", &sqladminapi.BackupRun{}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("backup: %s", msg)
	}
	runs, _ := svc.BackupRuns.List("proj", "pri").Do()
	if _, err := svc.Instances.RestoreBackup("proj", "pri", &sqladminapi.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladminapi.RestoreBackupContext{BackupRunId: runs.Items[0].Id}}).Do(); code(err) != 400 {
		t.Errorf("a restore into a primary with replicas: %v, want 400", err)
	}

	// Promotion recovers each database, and the replica is on its own.
	op, err = svc.Instances.PromoteReplica("proj", "r1").Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("promote: %s", msg)
	}
	if r1.dbState("app") != "ONLINE" {
		t.Errorf("the promoted replica's app is %s", r1.dbState("app"))
	}
	in, _ = svc.Instances.Get("proj", "r1").Do()
	if in.MasterInstanceName != "" || in.InstanceType == "READ_REPLICA_INSTANCE" || !in.Settings.BackupConfiguration.Enabled {
		t.Errorf("the promoted replica: %s %s backups %v", in.MasterInstanceName, in.InstanceType, in.Settings.BackupConfiguration.Enabled)
	}
	pri.set("app", "v5")
	srv.msLogTick(1, 6)
	if v, _ := r1.db("app"); v != "v4" {
		t.Errorf("the promoted replica still restores its old primary's log: %q", v)
	}
}

// A cascadable replica (replicaConfiguration.cascadableReplica, a
// cross-region replica of an Enterprise Plus primary) can have replicas of
// its own, which restore the same log backups after it.
func TestSQLServerCascadingReplica(t *testing.T) {
	srv, svc, prov, _ := msBackupServer(t)
	ent := msInstance("ent", "SQLSERVER_2019_ENTERPRISE")
	msCreate(t, svc, ent, true)
	if _, err := msReplicaInsert(t, svc, "casc", "ent", true, &sqladminapi.ReplicaConfiguration{CascadableReplica: true}, "europe-west1"); code(err) != 400 ||
		!strings.Contains(err.Error(), "Enterprise Plus") {
		t.Errorf("a cascadable replica of an Enterprise instance: %v, want 400", err)
	}
	plus := msInstance("plus", "SQLSERVER_2019_ENTERPRISE")
	plus.Settings.Edition = "ENTERPRISE_PLUS"
	msCreate(t, svc, plus, true)
	if _, err := msReplicaInsert(t, svc, "casc", "plus", true, &sqladminapi.ReplicaConfiguration{CascadableReplica: true}, ""); code(err) != 400 ||
		!strings.Contains(err.Error(), "region") {
		t.Errorf("a cascadable replica in its primary's region: %v, want 400", err)
	}
	prov.engine("plus").set("app", "p1")
	if msg, err := msReplicaInsert(t, svc, "casc", "plus", true, &sqladminapi.ReplicaConfiguration{CascadableReplica: true}, "europe-west1"); err != nil || msg != "" {
		t.Fatalf("a cascadable replica: %v %s", err, msg)
	}
	if in, _ := svc.Instances.Get("proj", "casc").Do(); in.ReplicaConfiguration == nil || !in.ReplicaConfiguration.CascadableReplica {
		t.Errorf("the replica's replicaConfiguration: %+v", in.ReplicaConfiguration)
	}
	if msg, err := msReplicaInsert(t, svc, "cascr", "casc", true, nil, "europe-west1"); err != nil || msg != "" {
		t.Fatalf("a replica of the cascadable replica: %v %s", err, msg)
	}
	cascr := prov.engine("cascr")
	if v, _ := cascr.db("app"); v != "p1" {
		t.Errorf("the cascaded replica's app: %q", v)
	}
	prov.engine("plus").set("app", "p2")
	srv.msLogTick(1, 6)
	if v, _ := cascr.db("app"); v != "p2" {
		t.Errorf("the cascaded replica's app after a cycle: %q, want p2", v)
	}
	if _, err := svc.Instances.Delete("proj", "casc").Do(); code(err) != 400 {
		t.Errorf("deleting a replica that has a replica: %v, want 400", err)
	}
}

// High availability of a SQL Server instance (#1916): availabilityType
// REGIONAL, served on every edition, and instances.failover.
func TestSQLServerHighAvailability(t *testing.T) {
	_, svc, prov, _ := msBackupServer(t)
	in := msInstance("ha", "SQLSERVER_2022_EXPRESS")
	in.Settings.AvailabilityType = "REGIONAL"
	msCreate(t, svc, in, true)
	got, err := svc.Instances.Get("proj", "ha").Do()
	if err != nil || got.Settings.AvailabilityType != "REGIONAL" {
		t.Fatalf("the instance: %+v %v", got, err)
	}
	if spec := prov.started["ha"]; spec.HAEpochs[1] != 1 {
		t.Errorf("the standby's epoch: %v", spec.HAEpochs)
	}
	op, err := svc.Instances.Failover("proj", "ha", &sqladminapi.InstancesFailoverRequest{FailoverContext: &sqladminapi.FailoverContext{
		SettingsVersion: got.Settings.SettingsVersion}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("failover: %s", msg)
	}
	if spec := prov.started["ha"]; spec.PrimaryNode() != 1 {
		t.Errorf("after the failover the primary is node %d", spec.PrimaryNode())
	}
	msCreate(t, svc, msInstance("zonal", "SQLSERVER_2019_STANDARD"), true)
	op, err = svc.Instances.Patch("proj", "zonal", &sqladminapi.DatabaseInstance{Settings: &sqladminapi.Settings{AvailabilityType: "REGIONAL"}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("patch to REGIONAL: %s", msg)
	}
	if got, _ := svc.Instances.Get("proj", "zonal").Do(); got.Settings.AvailabilityType != "REGIONAL" {
		t.Errorf("zonal's availabilityType: %s", got.Settings.AvailabilityType)
	}
}

// A SQL Server major version upgrade (#1916): upgradableDatabaseVersions
// lists later releases and higher editions; the upgrade backs up each
// database and the logins, replaces the server with the new version's and
// restores them; a downgrade, a replica on its own, or a primary with
// replicas without includeReplicasForMajorVersionUpgrade is 400; with it,
// the replicas are rebuilt on the new version and seeded again.
func TestSQLServerMajorVersionUpgrade(t *testing.T) {
	_, svc, prov, _ := msBackupServer(t)
	msCreate(t, svc, msInstance("ms", "SQLSERVER_2019_STANDARD"), true)
	in, err := svc.Instances.Get("proj", "ms").Do()
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, v := range in.UpgradableDatabaseVersions {
		have[v.MajorVersion] = true
	}
	for _, v := range []string{"SQLSERVER_2019_ENTERPRISE", "SQLSERVER_2022_STANDARD", "SQLSERVER_2025_ENTERPRISE"} {
		if !have[v] {
			t.Errorf("upgradableDatabaseVersions lack %s: %v", v, have)
		}
	}
	for _, v := range []string{"SQLSERVER_2017_STANDARD", "SQLSERVER_2019_EXPRESS", "SQLSERVER_2022_WEB", "SQLSERVER_2019_STANDARD"} {
		if have[v] {
			t.Errorf("upgradableDatabaseVersions hold %s", v)
		}
	}
	ms := prov.engine("ms")
	ms.set("app", "kept")
	ms.logins = append(ms.logins, MSLogin{Name: "app", PasswordHash: "0x0200BB", SID: "0xAB"})
	for _, v := range []string{"SQLSERVER_2017_ENTERPRISE", "SQLSERVER_2019_EXPRESS", "MYSQL_8_0"} {
		if _, err := svc.Instances.Patch("proj", "ms", &sqladminapi.DatabaseInstance{DatabaseVersion: v}).Do(); code(err) != 400 {
			t.Errorf("an upgrade to %s: %v, want 400", v, err)
		}
	}
	op, err := svc.Instances.Patch("proj", "ms", &sqladminapi.DatabaseInstance{DatabaseVersion: "SQLSERVER_2022_ENTERPRISE"}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("upgrade: %s", msg)
	}
	if op.OperationType != "MAJOR_VERSION_UPGRADE" {
		t.Errorf("operation %s", op.OperationType)
	}
	in, _ = svc.Instances.Get("proj", "ms").Do()
	if in.DatabaseVersion != "SQLSERVER_2022_ENTERPRISE" || prov.started["ms"].DatabaseVersion != "SQLSERVER_2022_ENTERPRISE" {
		t.Errorf("after the upgrade: %s, the server runs %s", in.DatabaseVersion, prov.started["ms"].DatabaseVersion)
	}
	if v, _ := ms.db("app"); v != "kept" || len(ms.logins) != 2 {
		t.Errorf("after the upgrade app is %q, logins %+v", v, ms.logins)
	}

	// A failed upgrade starts the old version again with the data.
	prov.mu.Lock()
	prov.failVersion = "SQLSERVER_2025_ENTERPRISE"
	prov.mu.Unlock()
	op, err = svc.Instances.Patch("proj", "ms", &sqladminapi.DatabaseInstance{DatabaseVersion: "SQLSERVER_2025_ENTERPRISE"}).Do()
	msg := opErr(t, svc, op, err)
	prov.mu.Lock()
	prov.failVersion = ""
	prov.mu.Unlock()
	if msg == "" {
		t.Error("an upgrade whose server does not start succeeded")
	}
	in, _ = svc.Instances.Get("proj", "ms").Do()
	if in.DatabaseVersion != "SQLSERVER_2022_ENTERPRISE" || in.State != "RUNNABLE" {
		t.Errorf("after a failed upgrade: %s %s", in.DatabaseVersion, in.State)
	}
	if v, _ := ms.db("app"); v != "kept" {
		t.Errorf("after a failed upgrade app is %q", v)
	}

	// With replicas: a 2019 Enterprise primary and its replica, to 2022.
	msCreate(t, svc, msInstance("ent", "SQLSERVER_2019_ENTERPRISE"), true)
	prov.engine("ent").set("app", "e1")
	if msg, err := msReplicaInsert(t, svc, "rep", "ent", true, nil, ""); err != nil || msg != "" {
		t.Fatalf("replica: %v %s", err, msg)
	}
	if _, err := svc.Instances.Patch("proj", "rep", &sqladminapi.DatabaseInstance{DatabaseVersion: "SQLSERVER_2022_ENTERPRISE"}).Do(); code(err) != 400 {
		t.Errorf("upgrading the replica on its own: %v, want 400", err)
	}
	if _, err := svc.Instances.Patch("proj", "ent", &sqladminapi.DatabaseInstance{DatabaseVersion: "SQLSERVER_2022_ENTERPRISE"}).Do(); code(err) != 400 {
		t.Errorf("upgrading a primary with replicas without including them: %v, want 400", err)
	}
	op, err = svc.Instances.Patch("proj", "ent", &sqladminapi.DatabaseInstance{DatabaseVersion: "SQLSERVER_2022_ENTERPRISE",
		IncludeReplicasForMajorVersionUpgrade: true}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("upgrade with replicas: %s", msg)
	}
	rep, _ := svc.Instances.Get("proj", "rep").Do()
	if rep.DatabaseVersion != "SQLSERVER_2022_ENTERPRISE" || rep.State != "RUNNABLE" {
		t.Errorf("the replica after its primary's upgrade: %s %s", rep.DatabaseVersion, rep.State)
	}
	if v, _ := prov.engine("rep").db("app"); v != "e1" || prov.engine("rep").dbState("app") != "STANDBY" {
		t.Errorf("the rebuilt replica's app: %q %s", v, prov.engine("rep").dbState("app"))
	}
}

// A SQL file is imported into an existing database as sqlcmd runs it, in
// batches split on GO; a .gz file is gunzipped; a missing database fails
// the import.
func TestSQLServerSQLImport(t *testing.T) {
	_, svc, prov, objs := msBackupServer(t)
	msCreate(t, svc, msInstance("ms", "SQLSERVER_2022_STANDARD"), true)
	ms := prov.engine("ms")
	ms.set("app", "")
	objs.objs["b/f.sql"] = []byte("CREATE TABLE t (a int)\nGO\nINSERT t VALUES (1)\ngo 2\n")
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("SELECT 1\n"))
	_ = zw.Close()
	objs.objs["b/f.sql.gz"] = gz.Bytes()
	imp := func(uri, db string) string {
		op, err := svc.Instances.Import("proj", "ms", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
			Uri: uri, FileType: "SQL", Database: db}}).Do()
		return opErr(t, svc, op, err)
	}
	if msg := imp("gs://b/f.sql", "app"); msg != "" {
		t.Fatalf("import: %s", msg)
	}
	want := []string{"CREATE TABLE t (a int)\n", "INSERT t VALUES (1)\n", "INSERT t VALUES (1)\n"}
	if got := ms.batches["app"]; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("batches %q, want %q", got, want)
	}
	if msg := imp("gs://b/f.sql.gz", "app"); msg != "" {
		t.Fatalf("import of .gz: %s", msg)
	}
	if got := ms.batches["app"]; got[len(got)-1] != "SELECT 1\n" {
		t.Errorf("the .gz file's batch: %q", got[len(got)-1])
	}
	if msg := imp("gs://b/f.sql", "nope"); !strings.Contains(msg, "nope") {
		t.Errorf("an import into a missing database: %q", msg)
	}
	if _, err := svc.Instances.Import("proj", "ms", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
		Uri: "gs://b/f.sql", FileType: "SQL"}}).Do(); code(err) != 400 {
		t.Errorf("an import with no database: %v, want 400", err)
	}
	if _, err := svc.Instances.Import("proj", "ms", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
		Uri: "gs://b/f.sql", FileType: "SQL", Database: "app", SqlImportOptions: &sqladminapi.ImportContextSqlImportOptions{Parallel: true}}}).Do(); code(err) != 400 {
		t.Errorf("a parallel import into SQL Server: %v, want 400", err)
	}
}

func TestSplitBatches(t *testing.T) {
	got, err := SplitBatches(strings.NewReader("a\r\nGO\r\n\r\nGO\nb\n  go 3 -- thrice\nc\nGOTO x\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a\n", "b\n", "b\n", "b\n", "c\nGOTO x\n"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("%q, want %q", got, want)
	}
}

// The statements of the log chain.
func TestSQLServerLogStatements(t *testing.T) {
	if got := BackupLogStatement("my]db", "/var/opt/mssql/cloudburrow/x.bak", BAKLog{}); got !=
		"BACKUP LOG [my]]db] TO DISK = N'/var/opt/mssql/cloudburrow/x.bak' WITH FORMAT, INIT, CHECKSUM" {
		t.Errorf("BACKUP LOG: %s", got)
	}
	if got := RestoreStatement("app", "/p.bak", BAKRestore{Kind: "TLOG", Standby: msUndoFile("app")}, nil); got !=
		"RESTORE LOG [app] FROM DISK = N'/p.bak' WITH STANDBY = N'/var/opt/mssql/data/app_617070.tuf'" {
		t.Errorf("RESTORE LOG WITH STANDBY: %s", got)
	}
	if got := RestoreStatement("app", "/p.bak", BAKRestore{Kind: "TLOG", NoRecovery: true, StopAt: "2026-11-28T10:00:00.250"}, nil); got !=
		"RESTORE LOG [app] FROM DISK = N'/p.bak' WITH NORECOVERY, STOPAT = N'2026-11-28T10:00:00.250'" {
		t.Errorf("RESTORE LOG WITH STOPAT: %s", got)
	}
	if !strings.Contains(killSessionsStatement("a'b"), "DB_ID(N'a''b')") {
		t.Errorf("kill sessions: %s", killSessionsStatement("a'b"))
	}
}

var errFakeStart = Errorf(503, "the server did not start")
