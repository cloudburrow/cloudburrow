//go:build compat

package compat

// AlloyDB's default database version, PostgreSQL 18 (#2291), as Google's
// version policy names it ("PostgreSQL 18 (default)",
// docs.cloud.google.com/alloydb/docs/db-version-policies, re-read
// 2026-11-29); the flags its flags page notes as PostgreSQL 16, 17 or 18
// or later (reference/database-flags); the extensions of PostgreSQL 18
// (reference/extensions); and the in-place major version upgrades of
// upgrade-db-inplace-major-version: from each version to any later one,
// refused for a cluster with large objects.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	alloydb "cloud.google.com/go/alloydb/apiv1"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	"cloud.google.com/go/iam/apiv1/iampb"
	vlogging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/jackc/pgx/v5"
	"google.golang.org/api/iterator"
	auditpb "google.golang.org/genproto/googleapis/cloud/audit"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// alloyDBNewCluster creates cluster id of version (unspecified: the
// default) with no instance, deleted at the end of the test.
func alloyDBNewCluster(ctx context.Context, t *testing.T, h *Harness, c *alloydb.AlloyDBAdminClient, id string, version alloydbpb.DatabaseVersion) *alloydbpb.Cluster {
	t.Helper()
	loc := "projects/" + h.Project() + "/locations/us-central1"
	alloyDBPeered(t, h, h.Project())
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		DatabaseVersion: version,
		NetworkConfig:   &alloydbpb.Cluster_NetworkConfig{Network: "projects/" + h.Project() + "/global/networks/default"},
		InitialUser:     &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alloyDBDelete(t, c, loc+"/clusters/"+id) })
	cl, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

// alloyDBNewPrimary creates cluster's primary with flags.
func alloyDBNewPrimary(ctx context.Context, t *testing.T, c *alloydb.AlloyDBAdminClient, cluster string, flags map[string]string) *alloydbpb.Instance {
	t.Helper()
	op, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary", Instance: alloyDBPublic(&alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}, DatabaseFlags: flags})})
	if err != nil {
		t.Fatal(err)
	}
	in, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func alloyDBScalar(ctx context.Context, t *testing.T, pg *pgx.Conn, q string) string {
	t.Helper()
	var v string
	if err := pg.QueryRow(ctx, q).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return v
}

// TestAlloyDBDefaultVersion2291 (#2291): through the official AlloyDB
// client, over gRPC and REST, a cluster that names no version is
// POSTGRES_18. Its primary, with a flag of each version note set
// (scram_iterations, 16 or later; transaction_timeout, 17 or later;
// io_method, 18 or later), runs PostgreSQL 18 with them, as the official
// Go connector reads; hstore, pg_trgm, uuid-ossp and pgcrypto are the
// versions Google lists (pgcrypto 1.3, #2302). ListSupportedDatabaseFlags lists each flag with
// the versions from its note; a POSTGRES_16 cluster refuses the 17 and 18
// ones and takes the 16 one.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/GetCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/ListSupportedDatabaseFlags
func TestAlloyDBDefaultVersion2291(t *testing.T) {
	h := New(t)
	clients := alloyDBClients(t, h)
	ctx := alloyDBWait(t)
	suffix := time.Now().UnixNano() % 1e6
	for transport, c := range clients {
		id := fmt.Sprintf("v18-%s-%d", transport, suffix)
		cl := alloyDBNewCluster(ctx, t, h, c, id, alloydbpb.DatabaseVersion_DATABASE_VERSION_UNSPECIFIED)
		if cl.GetDatabaseVersion() != alloydbpb.DatabaseVersion_POSTGRES_18 {
			t.Errorf("%s: the created cluster's version %s, want POSTGRES_18", transport, cl.GetDatabaseVersion())
		}
		if got, err := c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: cl.GetName()}); err != nil || got.GetDatabaseVersion() != alloydbpb.DatabaseVersion_POSTGRES_18 {
			t.Errorf("%s: GetCluster: %v, %v", transport, got, err)
		}
	}
	c := clients["grpc"]
	name := "projects/" + h.Project() + "/locations/us-central1/clusters/" + fmt.Sprintf("v18-grpc-%d", suffix)

	// The flags by version.
	resp := c.ListSupportedDatabaseFlags(ctx, &alloydbpb.ListSupportedDatabaseFlagsRequest{Parent: "projects/" + h.Project() + "/locations/us-central1"})
	listed := map[string][]alloydbpb.DatabaseVersion{}
	for {
		f, err := resp.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListSupportedDatabaseFlags: %v", err)
		}
		listed[f.GetFlagName()] = f.GetSupportedDbVersions()
	}
	for flag, want := range map[string]string{
		"scram_iterations":    "POSTGRES_16,POSTGRES_17,POSTGRES_18",
		"transaction_timeout": "POSTGRES_17,POSTGRES_18",
		"io_method":           "POSTGRES_18",
		"work_mem":            "POSTGRES_14,POSTGRES_15,POSTGRES_16,POSTGRES_17,POSTGRES_18",
	} {
		var got []string
		for _, v := range listed[flag] {
			got = append(got, v.String())
		}
		if strings.Join(got, ",") != want {
			t.Errorf("%s's supported versions %v, want %s", flag, got, want)
		}
	}

	primary := alloyDBNewPrimary(ctx, t, c, name, map[string]string{"scram_iterations": "8192", "transaction_timeout": "600000", "io_method": "sync"})
	pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary.GetName(), "postgres", "burrow-pw")
	if v := alloyDBScalar(ctx, t, pg, "SHOW server_version_num"); !strings.HasPrefix(v, "18") {
		t.Errorf("server_version_num %s, want 18", v)
	}
	for q, want := range map[string]string{"SHOW scram_iterations": "8192", "SHOW transaction_timeout": "10min", "SHOW io_method": "sync"} {
		if v := alloyDBScalar(ctx, t, pg, q); v != want {
			t.Errorf("%s = %q, want %q", q, v, want)
		}
	}
	// PostgreSQL 18's extensions, at the versions Google lists for every
	// version (reference/extensions); pgcrypto too, which PostgreSQL 18
	// ships as 1.4, at Google's 1.3 (#2302).
	for ext, want := range map[string]string{"hstore": "1.8", "pg_trgm": "1.6", "pgcrypto": "1.3", "uuid-ossp": "1.1"} {
		alloyDBExec(ctx, t, pg, `CREATE EXTENSION "`+ext+`"`)
		if v := alloyDBScalar(ctx, t, pg, "SELECT extversion FROM pg_extension WHERE extname = '"+ext+"'"); v != want {
			t.Errorf("%s's version %s, want Google's %s", ext, v, want)
		}
	}
	// pg_cron and pglogical "you must first set the database flag
	// alloydb.enable_pg_cron [alloydb.enable_pglogical] to the value on"
	// before CREATE EXTENSION (#2302): this primary has neither.
	// UNVERIFIED (re-read 2026-11-30: reference/extensions): the message,
	// which Google does not show; this is each extension's own.
	for _, ext := range []string{"pg_cron", "pglogical"} {
		if _, err := pg.Exec(ctx, "CREATE EXTENSION "+ext); err == nil {
			t.Errorf("CREATE EXTENSION %s with its flag off succeeded, want it refused", ext)
		}
	}
	_ = pg.Close(ctx)

	// A POSTGRES_16 cluster: the 17 and 18 flags are refused, the 16 one
	// taken (validated only: no server starts).
	c16 := alloyDBNewCluster(ctx, t, h, c, fmt.Sprintf("v16-%d", suffix), alloydbpb.DatabaseVersion_POSTGRES_16)
	for flag, v := range map[string]string{"transaction_timeout": "600000", "io_method": "sync", "scram_iterations": "8192"} {
		_, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: c16.GetName(), InstanceId: "primary", ValidateOnly: true,
			Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
				DatabaseFlags: map[string]string{flag: v}}})
		if flag == "scram_iterations" {
			if err != nil {
				t.Errorf("%s on POSTGRES_16: %v", flag, err)
			}
		} else if alloyDBCode(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "or later") {
			t.Errorf("%s on POSTGRES_16: %v, want INVALID_ARGUMENT", flag, err)
		}
	}
}

// TestAlloyDBUpgradePaths2291 (#2291): in-place major version upgrades
// through the official client, as Google documents them. A POSTGRES_16
// cluster with a table is upgraded to 17, then 18, its rows kept and its
// server's version each time, as the Go connector reads; validate_only
// takes each later version and refuses the same or an earlier one; on 17
// the 18-only io_method is refused and transaction_timeout taken; a large
// object fails the upgrade to 18, the cluster left on 17 and its primary
// READY, and once it is removed the upgrade succeeds; on 18 the 18-only
// flag is taken. A POSTGRES_14 cluster goes straight to 18.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/UpgradeCluster, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance
func TestAlloyDBUpgradePaths2291(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := time.Now().UnixNano() % 1e6
	cl := alloyDBNewCluster(ctx, t, h, c, fmt.Sprintf("up16-%d", suffix), alloydbpb.DatabaseVersion_POSTGRES_16)
	name := cl.GetName()
	primary := alloyDBNewPrimary(ctx, t, c, name, nil)
	d := alloyDBDialer(t, h)
	conn := func() *pgx.Conn { return alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw") }
	pg := conn()
	alloyDBExec(ctx, t, pg, "CREATE TABLE orders (id int)", "INSERT INTO orders VALUES (1), (2)")
	_ = pg.Close(ctx)

	validate := func(want map[alloydbpb.DatabaseVersion]bool) {
		t.Helper()
		for v, ok := range want {
			_, err := c.UpgradeCluster(ctx, &alloydbpb.UpgradeClusterRequest{Name: name, Version: v, ValidateOnly: true})
			if ok && err != nil {
				t.Errorf("validate_only to %s: %v", v, err)
			}
			if !ok && alloyDBCode(err) != codes.InvalidArgument {
				t.Errorf("validate_only to %s: %v, want INVALID_ARGUMENT", v, err)
			}
		}
	}
	upgrade := func(to alloydbpb.DatabaseVersion) error {
		t.Helper()
		op, err := c.UpgradeCluster(ctx, &alloydbpb.UpgradeClusterRequest{Name: name, Version: to})
		if err != nil {
			t.Fatal(err)
		}
		_, err = waitLRO(ctx, op)
		return err
	}
	check := func(version alloydbpb.DatabaseVersion) {
		t.Helper()
		if got, err := c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name}); err != nil || got.GetDatabaseVersion() != version {
			t.Errorf("the cluster: %v, %v, want %s", got, err, version)
		}
		if in, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primary.GetName()}); err != nil || in.GetState() != alloydbpb.Instance_READY {
			t.Errorf("the primary: %v, %v, want READY", in, err)
		}
		pg := conn()
		defer pg.Close(ctx)
		major := strings.TrimPrefix(version.String(), "POSTGRES_")
		if v := alloyDBScalar(ctx, t, pg, "SHOW server_version_num"); !strings.HasPrefix(v, major) {
			t.Errorf("server_version_num %s, want %s", v, major)
		}
		if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM orders"); n != "2" {
			t.Errorf("%s rows after the upgrade, want 2", n)
		}
	}
	flags := func(f map[string]string) error {
		_, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: primary.GetName(), DatabaseFlags: f},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"database_flags"}}, ValidateOnly: true})
		return err
	}

	v14, v15, v16, v17, v18 := alloydbpb.DatabaseVersion_POSTGRES_14, alloydbpb.DatabaseVersion_POSTGRES_15, alloydbpb.DatabaseVersion_POSTGRES_16,
		alloydbpb.DatabaseVersion_POSTGRES_17, alloydbpb.DatabaseVersion_POSTGRES_18
	validate(map[alloydbpb.DatabaseVersion]bool{v14: false, v15: false, v16: false, v17: true, v18: true})
	if err := upgrade(v17); err != nil {
		t.Fatalf("16 to 17: %v", err)
	}
	check(v17)
	validate(map[alloydbpb.DatabaseVersion]bool{v16: false, v17: false, v18: true})
	if err := flags(map[string]string{"io_method": "sync"}); alloyDBCode(err) != codes.InvalidArgument {
		t.Errorf("io_method on POSTGRES_17: %v, want INVALID_ARGUMENT", err)
	}
	if err := flags(map[string]string{"transaction_timeout": "600000"}); err != nil {
		t.Errorf("transaction_timeout on POSTGRES_17: %v", err)
	}

	// A large object fails the upgrade's pre-upgrade check.
	pg = conn()
	oid := alloyDBScalar(ctx, t, pg, "SELECT lo_create(0)::text")
	_ = pg.Close(ctx)
	if err := upgrade(v18); alloyDBCode(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "pg_largeobject_metadata") {
		t.Fatalf("17 to 18 with a large object: %v, want FAILED_PRECONDITION", err)
	}
	check(v17)
	pg = conn()
	alloyDBExec(ctx, t, pg, "SELECT lo_unlink("+oid+")")
	_ = pg.Close(ctx)
	if err := upgrade(v18); err != nil {
		t.Fatalf("17 to 18: %v", err)
	}
	check(v18)
	validate(map[alloydbpb.DatabaseVersion]bool{v17: false, v18: false})
	if err := flags(map[string]string{"io_method": "sync"}); err != nil {
		t.Errorf("io_method on POSTGRES_18: %v", err)
	}

	// 14 straight to 18: every later version is allowed.
	c14 := alloyDBNewCluster(ctx, t, h, c, fmt.Sprintf("up14-%d", suffix), v14)
	for _, v := range []alloydbpb.DatabaseVersion{v15, v16, v17, v18} {
		if _, err := c.UpgradeCluster(ctx, &alloydbpb.UpgradeClusterRequest{Name: c14.GetName(), Version: v, ValidateOnly: true}); err != nil {
			t.Errorf("validate_only 14 to %s: %v", v, err)
		}
	}
	op, err := c.UpgradeCluster(ctx, &alloydbpb.UpgradeClusterRequest{Name: c14.GetName(), Version: v18})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := waitLRO(ctx, op); err != nil || res.GetStatus() != alloydbpb.UpgradeClusterResponse_SUCCESS {
		t.Fatalf("14 to 18: %v, %v", res, err)
	}
	if got, err := c.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: c14.GetName()}); err != nil || got.GetDatabaseVersion() != v18 {
		t.Errorf("after 14 to 18: %v, %v", got, err)
	}
}

// TestAlloyDBPgAudit18Default2291 (#2291), in the alloydbmetrics shard
// with TestAlloyDBPgAudit2278: pgAudit on the default version. In a
// project whose IAM policy enables Data Access audit logs for
// alloydb.googleapis.com, a cluster that names no version (POSTGRES_18)
// gets a primary with alloydb.enable_pgaudit on and pgaudit.log ddl;
// CREATE EXTENSION pgaudit makes Google's pgaudit 18.0 for PostgreSQL 18
// (reference/extensions), and a table's creation is read back by the
// official Logging client as a PgAuditEntry Data Access entry.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestAlloyDBPgAudit18Default2291(t *testing.T) {
	h := New(t)
	shardEndpoint(h, envSQLLogging, EnvLogging)
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	c := alloyDBClients(t, h)["grpc"]
	lc, err := vlogging.NewClient(h.Context(), loggingClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lc.Close() })
	project := iamProject(t, h, "pg18")
	if _, err := rmProjects(t, h).SetIamPolicy(h.Context(), &iampb.SetIamPolicyRequest{Resource: "projects/" + project, Policy: &iampb.Policy{
		AuditConfigs: []*iampb.AuditConfig{{Service: "alloydb.googleapis.com", AuditLogConfigs: []*iampb.AuditLogConfig{
			{LogType: iampb.AuditLogConfig_DATA_READ}, {LogType: iampb.AuditLogConfig_DATA_WRITE}}}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"bindings", "etag", "audit_configs"}}}); err != nil {
		t.Fatalf("SetIamPolicy with audit configs: %v", err)
	}
	ctx := alloyDBWait(t)
	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("pga18-%d", time.Now().UnixNano()%1e6)
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		PscConfig:   &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser: &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alloyDBDelete(t, c, loc+"/clusters/"+id) })
	cl, err := waitLRO(ctx, op)
	if err != nil || cl.GetDatabaseVersion() != alloydbpb.DatabaseVersion_POSTGRES_18 {
		t.Fatalf("the default cluster: %v, %v", cl, err)
	}
	primary := alloyDBNewPrimary(ctx, t, c, cl.GetName(), map[string]string{"alloydb.enable_pgaudit": "on", "pgaudit.log": "ddl"})
	pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
	defer pg.Close(ctx)
	alloyDBExec(ctx, t, pg, "CREATE EXTENSION pgaudit")
	if v := alloyDBScalar(ctx, t, pg, "SELECT extversion FROM pg_extension WHERE extname = 'pgaudit'"); v != "18.0" {
		t.Fatalf("pgaudit's version %q; Google's for PostgreSQL 18 is 18.0", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SHOW server_version_num"); !strings.HasPrefix(v, "18") {
		t.Errorf("server_version_num %s, want 18", v)
	}
	alloyDBExec(ctx, t, pg, "CREATE TABLE audited18 (id int)")
	filter := `resource.type="alloydb.googleapis.com/Instance" AND logName="projects/` + project +
		`/logs/cloudaudit.googleapis.com%2Fdata_access" AND protoPayload.request.@type="type.googleapis.com/google.cloud.alloydb.audit.v1.PgAuditEntry"`
	for deadline := time.Now().Add(2 * time.Minute); ; {
		found := false
		it := lc.ListLogEntries(h.Context(), &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project}, Filter: filter})
		for {
			e, err := it.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				t.Fatalf("ListLogEntries: %v", err)
			}
			var al auditpb.AuditLog
			if err := e.GetProtoPayload().UnmarshalTo(&al); err != nil {
				t.Fatalf("protoPayload: %v", err)
			}
			f := al.GetRequest().GetFields()
			found = found || (f["auditClass"].GetStringValue() == "DDL" && f["command"].GetStringValue() == "CREATE TABLE" &&
				f["statement"].GetStringValue() == "CREATE TABLE audited18 (id int)")
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no pgAudit entry for CREATE TABLE audited18")
		}
		time.Sleep(5 * time.Second)
	}
}
