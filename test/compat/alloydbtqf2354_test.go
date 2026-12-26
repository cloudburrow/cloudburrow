//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/oauth2"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// tqfLine is EXPLAIN's query forwarding status line
// (docs.cloud.google.com/alloydb/docs/transparent-query-forwarding).
var tqfLine = regexp.MustCompile(`^Query Forwarding: Eligible\. \(overhead=[0-9]+\.[0-9]{2}\)$`)

// tqfSimpleConn is a connection through the Go connector whose queries
// use the simple query protocol, the one transparent query forwarding
// forwards.
func tqfSimpleConn(ctx context.Context, t *testing.T, d *alloydbconn.Dialer, instance, user, password string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(fmt.Sprintf("user='%s' password='%s' dbname=postgres sslmode=disable", user, password))
	if err != nil {
		t.Fatal(err)
	}
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return d.Dial(ctx, instance) }
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connecting to %s through the connector: %v", instance, err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// tqfExplain is EXPLAIN's lines for q.
func tqfExplain(ctx context.Context, t *testing.T, c *pgx.Conn, q string) []string {
	t.Helper()
	rows, err := c.Query(ctx, "EXPLAIN "+q)
	if err != nil {
		t.Fatalf("EXPLAIN %s: %v", q, err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("EXPLAIN %s: %v", q, err)
	}
	return lines
}

// tqfEligible is whether EXPLAIN of q ends with the status line.
func tqfEligible(ctx context.Context, t *testing.T, c *pgx.Conn, q string) bool {
	t.Helper()
	lines := tqfExplain(ctx, t, c, q)
	return len(lines) > 0 && tqfLine.MatchString(lines[len(lines)-1])
}

// TestAlloyDBQueryForwarding2354 (#2354): transparent query forwarding on
// a PostgreSQL 17 cluster with a read pool, through the official AlloyDB
// and Cloud Monitoring clients and the Go connector:
//   - alloydb.enable_query_forwarding is a boolean, off by default, set for
//     a session (SET ... = TRUE) or for a database's new connections
//     (ALTER DATABASE ... SET ... = ON), no restart;
//   - EXPLAIN of an eligible query ends with "Query Forwarding: Eligible.
//     (overhead=N)"; of an index lookup (overhead not minimal), a SELECT
//     ... FOR SHARE, a temporary or unlogged table, a catalog, a volatile
//     function, a SQL value function or a user-defined function, none; nor
//     with the setting off;
//   - an eligible query runs on the read pool's node (its database's
//     rows returned grow by the table's) and sees the primary's write
//     just made (read-your-writes); its results are the primary's;
//   - the extended query protocol's queries, and a REPEATABLE READ
//     transaction's, are not forwarded;
//   - ExecuteSql (AlloyDB Studio's call) forwards in its session too;
//   - node/postgres/workload/distributed/tqf_query_count's descriptor as
//     Google publishes it, and its completed and disqualified points on
//     the primary's node;
//   - an IAM user's session is not forwarded ("IAM-based authentication
//     isn't supported"), through the connector and through the managed
//     connection pooler (where a built-in user's still is), and the
//     role cannot turn its marking off.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/ExecuteSql, google.monitoring.v3.MetricService/ListTimeSeries, google.monitoring.v3.MetricService/GetMetricDescriptor
func TestAlloyDBQueryForwarding2354(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	mc, err := monitoring.NewMetricClient(h.Context(), option.WithEndpoint(h.Endpoint(envSQLMonitoring)), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	project := h.Project()

	// The descriptor (docs.cloud.google.com/monitoring/api/metrics_gcp_a_b, read 2026-12-01).
	md, err := mc.GetMetricDescriptor(ctx, &monitoringpb.GetMetricDescriptorRequest{
		Name: "projects/" + project + "/metricDescriptors/alloydb.googleapis.com/node/postgres/workload/distributed/tqf_query_count"})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%s %s %s %s %v %s", md.GetMetricKind(), md.GetValueType(), md.GetUnit(), md.GetDisplayName(),
		md.GetMonitoredResourceTypes(), md.GetLabels()[0].GetKey()); got != "DELTA INT64 1 TQF query count [alloydb.googleapis.com/InstanceNode] status" ||
		!strings.HasPrefix(md.GetDescription(), "The cumulative count of queries handled by transparent query forwarding. Available on Postgres 16 and newer.") {
		t.Errorf("descriptor = %s, %q", got, md.GetDescription())
	}

	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("tqf-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	alloyDBPeered(t, h, project)
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		NetworkConfig:   &alloydbpb.Cluster_NetworkConfig{Network: "projects/" + project + "/global/networks/default"},
		DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_17, InitialUser: &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alloyDBDelete(t, c, name) })
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: alloyDBPublic(&alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}})})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	d := alloyDBDialer(t, h)
	pg := tqfSimpleConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	var setting string
	if err := pg.QueryRow(ctx, "SHOW alloydb.enable_query_forwarding").Scan(&setting); err != nil || setting != "off" {
		t.Errorf("the default: %q, %v; want off", setting, err)
	}
	var pe *pgconn.PgError
	if _, err := pg.Exec(ctx, "SET alloydb.enable_query_forwarding = 'sometimes'"); !errors.As(err, &pe) || pe.Code != "22023" ||
		pe.Message != `parameter "alloydb.enable_query_forwarding" requires a Boolean value` {
		t.Errorf("a value not boolean: %v", err)
	}
	alloyDBExec(ctx, t, pg,
		"CREATE TABLE tqf_items (id int PRIMARY KEY, v text)",
		"INSERT INTO tqf_items SELECT n, md5(n::text) FROM generate_series(1, 200000) AS n",
		"CREATE UNLOGGED TABLE tqf_scratch AS SELECT n FROM generate_series(1, 1000) AS n",
		"CREATE FUNCTION tqf_double(int) RETURNS int LANGUAGE plpgsql IMMUTABLE AS $$BEGIN RETURN $1 * 2; END$$",
		"ANALYZE tqf_items", "ANALYZE tqf_scratch")

	// No read pool: nothing to forward to.
	const eligible = "SELECT count(*), max(a.v) FROM tqf_items a, (SELECT 1 FROM tqf_items LIMIT 20) b"
	alloyDBExec(ctx, t, pg, "SET alloydb.enable_query_forwarding = TRUE")
	if tqfEligible(ctx, t, pg, eligible) {
		t.Error("EXPLAIN shows the query eligible on a cluster with no read pool")
	}
	rop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "pool", Instance: alloyDBPublic(&alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1},
		MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}})})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := waitLRO(ctx, rop)
	if err != nil {
		t.Fatal(err)
	}
	// The primary learns of its read pool within seconds.
	for deadline := time.Now().Add(2 * time.Minute); !tqfEligible(ctx, t, pg, eligible); {
		if time.Now().After(deadline) {
			t.Fatalf("EXPLAIN never shows the query eligible: %v", tqfExplain(ctx, t, pg, eligible))
		}
		time.Sleep(2 * time.Second)
	}
	if lines := tqfExplain(ctx, t, pg, eligible); len(lines) < 2 || !tqfLine.MatchString(lines[len(lines)-1]) {
		t.Errorf("EXPLAIN = %v", lines)
	}
	alloyDBExec(ctx, t, pg, "CREATE TEMP TABLE tqf_temp AS SELECT n FROM generate_series(1, 1000) AS n")
	for why, q := range map[string]string{
		"an index lookup":         "SELECT v FROM tqf_items WHERE id = 7",
		"a row-level lock":        "SELECT a.id FROM tqf_items a, (SELECT 1 FROM tqf_items LIMIT 20) b FOR SHARE OF a",
		"a temporary table":       "SELECT count(*) FROM tqf_items a, tqf_temp b",
		"an unlogged table":       "SELECT count(*) FROM tqf_items a, tqf_scratch b",
		"a catalog":               "SELECT count(*) FROM tqf_items a, pg_class b",
		"a volatile function":     "SELECT count(*), random() FROM tqf_items a, (SELECT 1 FROM tqf_items LIMIT 20) b",
		"a SQL value function":    "SELECT count(*), current_date FROM tqf_items a, (SELECT 1 FROM tqf_items LIMIT 20) b",
		"current_user":            "SELECT count(*), current_user FROM tqf_items a, (SELECT 1 FROM tqf_items LIMIT 20) b",
		"a user-defined function": "SELECT count(*), max(tqf_double(a.id)) FROM tqf_items a, (SELECT 1 FROM tqf_items LIMIT 20) b",
		"nextval":                 "SELECT count(*), nextval('tqf_seq') FROM tqf_items a, (SELECT 1 FROM tqf_items LIMIT 20) b",
	} {
		if why == "nextval" {
			alloyDBExec(ctx, t, pg, "CREATE SEQUENCE IF NOT EXISTS tqf_seq")
		}
		if tqfEligible(ctx, t, pg, q) {
			t.Errorf("%s: EXPLAIN shows it eligible", why)
		}
	}
	alloyDBExec(ctx, t, pg, "SET alloydb.enable_query_forwarding = off")
	if tqfEligible(ctx, t, pg, eligible) {
		t.Error("EXPLAIN shows the query eligible with the setting off")
	}
	alloyDBExec(ctx, t, pg, "SET alloydb.enable_query_forwarding = on")

	// Forwarded: the read pool's node runs it, after the primary's write.
	var want, got int64
	if err := pg.QueryRow(ctx, "SELECT count(*) FROM tqf_items").Scan(&want); err != nil {
		t.Fatal(err)
	}
	alloyDBExec(ctx, t, pg, "SET synchronous_commit = off", "INSERT INTO tqf_items SELECT n, 'ryw' FROM generate_series(200001, 200100) AS n")
	if err := pg.QueryRow(ctx, "SELECT count(*) FILTER (WHERE a.v = 'ryw') FROM tqf_items a, (SELECT 1 FROM tqf_items LIMIT 20) b").Scan(&got); err != nil || got != 2000 {
		t.Errorf("read-your-writes: %d rows of the write just made (%v), want 2000", got, err)
	}
	// The read pool's node scans the table: its rows returned grow by
	// the table's (its statistics, which any user reads).
	poolConn := alloyDBConn(ctx, t, d, pool.GetName(), "postgres", "burrow-pw")
	scanned := func() int64 {
		var n int64
		if err := poolConn.QueryRow(ctx, "SELECT pg_stat_get_db_tuples_returned(oid) FROM pg_database WHERE datname = 'postgres'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := scanned()
	var maxV string
	if err := pg.QueryRow(ctx, eligible).Scan(&got, &maxV); err != nil || got != (want+100)*20 || maxV != "ryw" {
		t.Errorf("forwarded: %d, %q, %v; want %d", got, maxV, err, (want+100)*20)
	}
	for deadline := time.Now().Add(30 * time.Second); scanned()-before < want; {
		if time.Now().After(deadline) {
			t.Errorf("the read pool's node returned %d rows since the query, want at least the table's %d (the query forwarded there)", scanned()-before, want)
			break
		}
		time.Sleep(time.Second)
	}
	// Not forwarded: the extended protocol's, a REPEATABLE READ
	// transaction's.
	if err := pg.QueryRow(ctx, eligible, pgx.QueryExecModeExec).Scan(&got, &maxV); err != nil || got != (want+100)*20 {
		t.Errorf("over the extended protocol: %d, %v", got, err)
	}
	tx, err := pg.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	if tqfEligible(ctx, t, pg, eligible) {
		t.Error("EXPLAIN shows the query eligible in a REPEATABLE READ transaction")
	}
	_ = tx.Rollback(ctx)

	// A database's setting, for its new connections.
	alloyDBExec(ctx, t, pg, "ALTER DATABASE postgres SET alloydb.enable_query_forwarding = ON")
	fresh := tqfSimpleConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	if err := fresh.QueryRow(ctx, "SHOW alloydb.enable_query_forwarding").Scan(&setting); err != nil || setting != "on" {
		t.Errorf("a new connection after ALTER DATABASE: %q, %v", setting, err)
	}
	if !tqfEligible(ctx, t, fresh, eligible) {
		t.Error("a new connection's EXPLAIN does not show the query eligible")
	}
	alloyDBExec(ctx, t, pg, "ALTER DATABASE postgres RESET alloydb.enable_query_forwarding")

	// ExecuteSql: one session, the simple protocol.
	res, err := c.ExecuteSql(ctx, &alloydbpb.ExecuteSqlRequest{Instance: primary.GetName(), Database: "postgres", User: "postgres",
		UserCredential: &alloydbpb.ExecuteSqlRequest_Password{Password: "burrow-pw"},
		SqlStatement:   "SET alloydb.enable_query_forwarding = on; EXPLAIN " + eligible + "; " + eligible})
	if err != nil || res.GetMetadata().GetStatus() != alloydbpb.ExecuteSqlMetadata_OK || len(res.GetSqlResults()) < 2 {
		t.Fatalf("ExecuteSql: %v, %v", res, err)
	}
	plan := res.GetSqlResults()[len(res.GetSqlResults())-2].GetRows()
	if len(plan) == 0 || !tqfLine.MatchString(plan[len(plan)-1].GetValues()[0].GetValue()) {
		t.Errorf("ExecuteSql's EXPLAIN = %v", plan)
	}

	// tqf_query_count on the primary's node: the forwarded queries
	// completed, the extended protocol's and others disqualified.
	read := func(status string) int64 {
		now := time.Now()
		it := mc.ListTimeSeries(ctx, &monitoringpb.ListTimeSeriesRequest{Name: "projects/" + project,
			Filter: fmt.Sprintf(`metric.type = "alloydb.googleapis.com/node/postgres/workload/distributed/tqf_query_count" AND metric.labels.status = %q AND resource.labels.cluster_id = %q AND resource.labels.instance_id = "primary"`,
				status, id),
			Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(now.Add(-time.Hour)), EndTime: timestamppb.New(now.Add(time.Minute))},
			View:     monitoringpb.ListTimeSeriesRequest_FULL})
		n := int64(0)
		for {
			ts, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatalf("ListTimeSeries: %v", err)
			}
			if ts.GetResource().GetType() != "alloydb.googleapis.com/InstanceNode" || ts.GetResource().GetLabels()["node_id"] == "" {
				t.Errorf("tqf_query_count on %v", ts.GetResource())
			}
			for _, p := range ts.GetPoints() {
				n += p.GetValue().GetInt64Value()
			}
		}
		return n
	}
	var completed, disqualified int64
	for deadline := time.Now().Add(4 * time.Minute); ; {
		completed, disqualified = read("completed"), read("disqualified")
		if completed >= 3 && disqualified >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tqf_query_count: completed %d, disqualified %d, fallback %d; want at least 3 and 1", completed, disqualified, read("fallback"))
		}
		time.Sleep(15 * time.Second)
	}
	t.Logf("tqf_query_count: completed %d, fallback %d, disqualified %d", completed, read("fallback"), disqualified)

	t.Run("iam", func(t *testing.T) {
		h := h.For(t)
		// Resource Manager under the shard's own name (the sql shards'
		// SQL_RESOURCEMANAGER), which iamProject's v1 client reads as
		// the shared one.
		shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
		iproject := iamProject(t, h, "tqfiam-")
		p := newIAMPrincipalIn(t, h, envSQLResourceManager, iproject, "tqfiam")
		role := strings.TrimSuffix(p.email, ".gserviceaccount.com")
		if _, err := c.CreateUser(ctx, &alloydbpb.CreateUserRequest{Parent: name, UserId: p.email,
			User: &alloydbpb.User{UserType: alloydbpb.User_ALLOYDB_IAM_USER}}); err != nil {
			t.Fatal(err)
		}
		alloyDBExec(ctx, t, pg, fmt.Sprintf(`GRANT SELECT ON tqf_items TO %q`, role))
		ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: p.token, Expiry: time.Now().Add(time.Hour)})
		dd, err := alloydbconn.NewDialer(ctx, append(alloyDBIAMDialerOptions(h), alloydbconn.WithIAMAuthN(),
			alloydbconn.WithTokenSource(ts), alloydbconn.WithIAMAuthNTokenSource(ts))...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = dd.Close() })
		iam := tqfSimpleConn(ctx, t, dd, primary.GetName(), role, "")
		alloyDBExec(ctx, t, iam, "SET alloydb.enable_query_forwarding = on")
		if tqfEligible(ctx, t, iam, eligible) {
			t.Error("an IAM user's EXPLAIN shows the query eligible")
		}
		if err := iam.QueryRow(ctx, eligible).Scan(&got, &maxV); err != nil || got != (want+100)*20 {
			t.Errorf("an IAM user's query: %d, %v", got, err)
		}
		// The role cannot turn its marking off.
		var pe *pgconn.PgError
		if _, err := iam.Exec(ctx, "SET cloudburrow.iam_authenticated = off"); !errors.As(err, &pe) || pe.Code != "42501" {
			t.Errorf("an IAM user's SET cloudburrow.iam_authenticated = off: %v, want 42501", err)
		}
		_ = iam.Close(ctx)

		// Through the managed connection pooler (session mode): a
		// built-in user's query is still forwarded, an IAM user's is not.
		pop, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: primary.GetName(),
			ConnectionPoolConfig: &alloydbpb.Instance_ConnectionPoolConfig{Enabled: true, Flags: map[string]string{"pool_mode": "session"}}},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"connection_pool_config"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := waitLRO(ctx, pop); err != nil {
			t.Fatalf("enable pooling: %v", err)
		}
		builtin := tqfSimpleConn(ctx, t, alloyDBDialer(t, h), primary.GetName(), "postgres", "burrow-pw")
		alloyDBExec(ctx, t, builtin, "SET alloydb.enable_query_forwarding = on")
		for deadline := time.Now().Add(2 * time.Minute); !tqfEligible(ctx, t, builtin, eligible); {
			if time.Now().After(deadline) {
				t.Fatalf("through the pooler a built-in user's query is never eligible: %v", tqfExplain(ctx, t, builtin, eligible))
			}
			time.Sleep(2 * time.Second)
		}
		pooledIAM := tqfSimpleConn(ctx, t, dd, primary.GetName(), role, "")
		var addr string
		if err := pooledIAM.QueryRow(ctx, "SELECT current_user").Scan(&addr); err != nil || addr != role {
			t.Fatalf("through the pooler the IAM user is %q (%v)", addr, err)
		}
		alloyDBExec(ctx, t, pooledIAM, "SET alloydb.enable_query_forwarding = on")
		if tqfEligible(ctx, t, pooledIAM, eligible) {
			t.Error("through the pooler an IAM user's EXPLAIN shows the query eligible")
		}
		if err := pooledIAM.QueryRow(ctx, eligible).Scan(&got, &maxV); err != nil || got != (want+100)*20 {
			t.Errorf("through the pooler an IAM user's query: %d, %v", got, err)
		}
	})
}
