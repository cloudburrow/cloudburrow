//go:build compat

package compat

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/api/googleapi"
	mkrest "google.golang.org/api/managedkafka/v1"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/grpc/codes"
)

// mkDiscovery is the official discovery-based client of the v1 JSON API
// (google.golang.org/api/managedkafka/v1), whose messages carry the
// fields the v1 proto lacks: public clusters and the brokers' disk.
func mkDiscovery(t *testing.T, h *Harness) *mkrest.Service {
	t.Helper()
	svc, err := mkrest.NewService(h.Context(), option.WithEndpoint("http://"+h.Endpoint(EnvManagedKafka)+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// mkWaitOp waits for a JSON API operation.
func mkWaitOp(t *testing.T, ctx context.Context, svc *mkrest.Service, op *mkrest.Operation) *mkrest.Operation {
	t.Helper()
	for !op.Done {
		select {
		case <-ctx.Done():
			t.Fatalf("operation %s: %v", op.Name, ctx.Err())
		case <-time.After(2 * time.Second):
		}
		var err error
		if op, err = svc.Projects.Locations.Operations.Get(op.Name).Context(ctx).Do(); err != nil {
			t.Fatalf("operations.get: %v", err)
		}
	}
	if op.Error != nil {
		t.Fatalf("operation %s: %+v", op.Name, op.Error)
	}
	return op
}

func mkWantHTTP(t *testing.T, what string, err error, code int) {
	t.Helper()
	var ge *googleapi.Error
	if e, ok := err.(*googleapi.Error); ok {
		ge = e
	}
	if ge == nil || ge.Code != code {
		t.Errorf("%s: %v, want HTTP %d", what, err, code)
	}
}

// TestManagedKafkaPublicClusterAndDisk (#2358 round 4), through the
// official discovery-based client of the v1 JSON API, which carries what
// the v1 proto lacks: a public cluster's allowed source ranges (IPv4,
// /16 to /32, publicly routable, at least one) and the brokers' custom
// disk (100 GiB a broker's vCPU at least, never lowered), with
// effectiveCapacityConfig in the FULL view and publicClusterDetails; an
// update of the ranges and the disk as gcloud masks them, a smaller disk
// refused, and the public setting cleared. franz-go still reaches the
// cluster from this machine, the private path. The gRPC client reads the
// same cluster.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster, google.cloud.managedkafka.v1.ManagedKafka/GetCluster, google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster
// unverified: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster INVALID_ARGUMENT: the wording of the allowed source range and disk errors
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/brokers/configure-disk-size.
func TestManagedKafkaPublicClusterAndDisk(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	project := h.Project()
	svc := mkDiscovery(t, h)
	g := mkClients(t, h)["grpc"]
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	parent := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("pub-%d", time.Now().UnixNano()%1e6)
	name := parent + "/clusters/" + id
	cluster := func(ranges []string, disk int64) *mkrest.Cluster {
		c := &mkrest.Cluster{CapacityConfig: &mkrest.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
			GcpConfig: &mkrest.GcpConfig{AccessConfig: &mkrest.AccessConfig{NetworkConfigs: []*mkrest.NetworkConfig{
				{Subnet: "projects/" + project + "/regions/us-central1/subnetworks/default"}}}}}
		if ranges != nil {
			c.GcpConfig.AccessConfig.PublicClusterConfig = &mkrest.PublicClusterConfig{AllowedSourceIpRanges: ranges}
		}
		if disk > 0 {
			c.BrokerCapacityConfig = &mkrest.BrokerCapacityConfig{DiskSizeGib: disk}
		}
		return c
	}
	for what, c := range map[string]*mkrest.Cluster{
		"a /8 range":      cluster([]string{"8.0.0.0/8"}, 0),
		"an IPv6 range":   cluster([]string{"2001:db8::/48"}, 0),
		"a private range": cluster([]string{"10.1.0.0/16"}, 0),
		// Round 5: the other ranges the VPC documents as private, and the
		// reserved ones, are not publicly routable either.
		"an RFC 1918 172.16/12 range":    cluster([]string{"172.16.0.0/16"}, 0),
		"a shared 100.64/10 range":       cluster([]string{"100.64.0.0/16"}, 0),
		"a benchmarking 198.18/15 range": cluster([]string{"198.18.0.0/16"}, 0),
		"a link-local range":             cluster([]string{"169.254.0.0/16"}, 0),
		"a class E range":                cluster([]string{"240.0.0.0/16"}, 0),
		"no ranges":                      cluster([]string{}, 0),
		"overlapping ranges":             cluster([]string{"8.8.0.0/16", "8.8.8.0/24"}, 0),
		"a 99 GiB disk":                  cluster(nil, 99),
		"a 32769 GiB disk":               cluster(nil, 32769),
	} {
		if what == "no ranges" {
			c.GcpConfig.AccessConfig.PublicClusterConfig.ForceSendFields = []string{"AllowedSourceIpRanges"}
		}
		_, err := svc.Projects.Locations.Clusters.Create(parent, c).ClusterId(id + "-x").Context(ctx).Do()
		mkWantHTTP(t, what, err, http.StatusBadRequest)
	}
	op, err := svc.Projects.Locations.Clusters.Create(parent, cluster([]string{"203.0.113.0/24", "198.51.100.0/24"}, 200)).ClusterId(id).Context(ctx).Do()
	if err != nil {
		t.Fatalf("clusters.create: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		if op, err := g.DeleteCluster(ctx, &mkpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	mkWaitOp(t, ctx, svc, op)
	full, err := svc.Projects.Locations.Clusters.Get(name).View("CLUSTER_VIEW_FULL").Context(ctx).Do()
	if err != nil {
		t.Fatalf("clusters.get FULL: %v", err)
	}
	if pc := full.GcpConfig.AccessConfig.PublicClusterConfig; pc == nil || strings.Join(pc.AllowedSourceIpRanges, ",") != "203.0.113.0/24,198.51.100.0/24" {
		t.Errorf("publicClusterConfig = %+v", pc)
	}
	if full.BrokerCapacityConfig == nil || full.BrokerCapacityConfig.DiskSizeGib != 200 {
		t.Errorf("brokerCapacityConfig = %+v", full.BrokerCapacityConfig)
	}
	if e := full.EffectiveCapacityConfig; e == nil || e.BrokerCount != 3 || e.BrokerDiskSizeGib != 200 {
		t.Errorf("effectiveCapacityConfig = %+v", e)
	}
	// Round 5: one discovery DNS record (3 brokers and the bootstrap, at
	// most 30 a record), discovery-1.CLUSTER.LOCATION.managedkafka.PROJECT.cloud.goog.
	if d := full.PublicClusterDetails; d == nil || len(d.ExternalIpAddresses) == 0 ||
		strings.Join(d.DiscoveryDnsRecords, ",") != "discovery-1."+id+".us-central1.managedkafka."+project+".cloud.goog" {
		t.Errorf("publicClusterDetails = %+v", d)
	}
	if basic, err := svc.Projects.Locations.Clusters.Get(name).Context(ctx).Do(); err != nil || basic.EffectiveCapacityConfig != nil {
		t.Errorf("the basic view = %+v, %v", basic, err)
	}
	// The gRPC client reads the same cluster.
	gcl, err := g.GetCluster(ctx, &mkpb.GetClusterRequest{Name: name})
	if err != nil || gcl.GetState() != mkpb.Cluster_ACTIVE {
		t.Fatalf("GetCluster = %v, %v", gcl, err)
	}
	// This machine is the private path: a Kafka client connects.
	mech, _, _ := mkOAuth(t)
	kc := mkKafka(t, h, gcl, mech)
	if err := kc.Ping(ctx); err != nil {
		t.Errorf("a Kafka client of a public cluster, from this machine: %v", err)
	}
	// Round 5: each broker's log directory is a disk of 200 GiB (KIP-827's
	// total bytes, less the file system's own).
	mkWantLogDirs(t, ctx, kc, 3, 200)

	// gcloud's --allowed-source-ip-ranges and --broker-disk.
	upd := &mkrest.Cluster{GcpConfig: &mkrest.GcpConfig{AccessConfig: &mkrest.AccessConfig{
		PublicClusterConfig: &mkrest.PublicClusterConfig{AllowedSourceIpRanges: []string{"198.51.100.0/24"}}}},
		BrokerCapacityConfig: &mkrest.BrokerCapacityConfig{DiskSizeGib: 300}}
	op, err = svc.Projects.Locations.Clusters.Patch(name, upd).UpdateMask("gcpConfig.accessConfig.publicClusterConfig,brokerCapacityConfig.diskSizeGib").Context(ctx).Do()
	if err != nil {
		t.Fatalf("clusters.patch: %v", err)
	}
	mkWaitOp(t, ctx, svc, op)
	full, err = svc.Projects.Locations.Clusters.Get(name).View("CLUSTER_VIEW_FULL").Context(ctx).Do()
	if err != nil || full.GcpConfig.AccessConfig.PublicClusterConfig == nil || strings.Join(full.GcpConfig.AccessConfig.PublicClusterConfig.AllowedSourceIpRanges, ",") != "198.51.100.0/24" ||
		full.EffectiveCapacityConfig.BrokerDiskSizeGib != 300 || len(full.GcpConfig.AccessConfig.NetworkConfigs) != 1 {
		t.Fatalf("after the patch = %+v, %v", full, err)
	}
	// The larger disk is applied in place, the brokers still serving.
	mkWantLogDirs(t, ctx, kc, 3, 300)
	_, err = svc.Projects.Locations.Clusters.Patch(name, &mkrest.Cluster{BrokerCapacityConfig: &mkrest.BrokerCapacityConfig{DiskSizeGib: 250}}).
		UpdateMask("brokerCapacityConfig.diskSizeGib").Context(ctx).Do()
	mkWantHTTP(t, "a smaller disk", err, http.StatusBadRequest)
	// --no-public-cluster: the mask names the config, the body has none.
	op, err = svc.Projects.Locations.Clusters.Patch(name, &mkrest.Cluster{}).UpdateMask("gcpConfig.accessConfig.publicClusterConfig").Context(ctx).Do()
	if err != nil {
		t.Fatalf("clusters.patch, --no-public-cluster: %v", err)
	}
	mkWaitOp(t, ctx, svc, op)
	if c, err := svc.Projects.Locations.Clusters.Get(name).Context(ctx).Do(); err != nil || c.GcpConfig.AccessConfig.PublicClusterConfig != nil || c.PublicClusterDetails != nil {
		t.Errorf("after --no-public-cluster = %+v, %v", c, err)
	}
}

// TestManagedKafkaDebeziumCloudSQL (#2358 round 4): Google's Cloud SQL
// for PostgreSQL Source, as create-cloud-sql-postgres-source-connector
// sets it up, on the instance's Cloud SQL: an instance with
// cloudsql.logical_decoding and cloudsql.iam_authentication on; the
// Managed Kafka service agent an IAM database user
// (CLOUD_IAM_SERVICE_ACCOUNT) granted roles/cloudsql.client and
// roles/cloudsql.instanceUser, then REPLICATION and SELECT; a publication
// dbz_publication. The connector, with Google's example configuration (no
// host, user or password: driver.cloudSqlInstance, driver.enableIamAuth,
// driver.ipTypes, pgoutput), takes its snapshot into the topic
// PREFIX.public.orders, then streams a new row's change. franz-go reads
// both. A generic source's plaintext password and Debezium's MySQL
// connector, which Google does not offer, are INVALID_ARGUMENT.
//
// covers: google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/GetConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/DeleteConnector, sql.users.insert, sql.instances.insert
// unverified: google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnector INVALID_ARGUMENT: the wording of a plaintext password's refusal
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-generic-postgres-source-connector.
func TestManagedKafkaDebeziumCloudSQL(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	h.Endpoint(EnvSQLAdmin)
	project := h.Project()
	agent := managedKafkaAgent(project)
	g := mkClients(t, h)["grpc"]
	cc, cr := mkConnectClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	defer cancel()
	sfx := time.Now().UnixNano() % 1e6

	// The Cloud SQL instance and its IAM database user, as Google's guide
	// prepares them.
	// The instance is in a project of its own, made through Resource
	// Manager so its policy can be edited; the service agent is the Kafka
	// project's, granted there, as Google's guide grants it on the
	// instance's project.
	sqlProject := iamProject(t, h, "dbz-")
	sq := sqlAdminService(t, h)
	inst := createSQLInstance(t, sq, sqlProject, &sqladmin.DatabaseInstance{Name: fmt.Sprintf("dbz-%d", sfx), DatabaseVersion: "POSTGRES_17",
		RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", DatabaseFlags: []*sqladmin.DatabaseFlags{
			{Name: "cloudsql.logical_decoding", Value: "on"}, {Name: "cloudsql.iam_authentication", Value: "on"}}}})
	uop, err := sq.Users.Insert(sqlProject, inst.Name, &sqladmin.User{Name: agent, Type: "CLOUD_IAM_SERVICE_ACCOUNT"}).Do()
	if err != nil {
		t.Fatalf("users.insert of the service agent: %v", err)
	}
	waitSQLOp(t, sq, sqlProject, uop)
	pc, err := resourcemanager.NewProjectsClient(h.Context(), rmOptionsAt(h.Endpoint(EnvResourceManager))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	for _, role := range []string{"roles/cloudsql.client", sqlInstanceUserRole} {
		grantProject(t, h, pc, sqlProject, role, "serviceAccount:"+agent)
	}
	drv := fmt.Sprintf("dbz-pg-%d", sfx)
	cleanup, err := pgxv5.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cleanup() })
	db, err := sql.Open(drv, fmt.Sprintf("host=%s user=postgres password=Root-pass1 dbname=postgres sslmode=disable", inst.ConnectionName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	dbUser := strings.TrimSuffix(agent, ".gserviceaccount.com")
	slot := fmt.Sprintf("dbz_%d", sfx)
	for _, q := range []string{
		`CREATE TABLE public.orders (id int PRIMARY KEY, item text)`,
		`INSERT INTO public.orders VALUES (1, 'snapshot-row')`,
		`ALTER USER "` + dbUser + `" WITH REPLICATION`,
		`GRANT SELECT ON ALL TABLES IN SCHEMA public TO "` + dbUser + `"`,
		`CREATE PUBLICATION dbz_publication FOR TABLE public.orders`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = db.ExecContext(ctx, `SELECT pg_drop_replication_slot($1) FROM pg_replication_slots WHERE slot_name = $1 AND NOT active`, slot)
	})

	// The Kafka cluster and its Connect cluster.
	cl := mkCreate(t, h, g, project, fmt.Sprintf("dbz-%d", sfx))
	parent := "projects/" + project + "/locations/us-central1"
	ccName := parent + "/connectClusters/" + fmt.Sprintf("dbz-connect-%d", sfx)
	op, err := cc.CreateConnectCluster(ctx, &mkpb.CreateConnectClusterRequest{Parent: parent, ConnectClusterId: ccName[strings.LastIndex(ccName, "/")+1:],
		ConnectCluster: &mkpb.ConnectCluster{KafkaCluster: cl.GetName(), CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
			PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: &mkpb.ConnectGcpConfig{AccessConfig: &mkpb.ConnectAccessConfig{
				NetworkConfigs: []*mkpb.ConnectNetworkConfig{{PrimarySubnet: "projects/" + project + "/regions/us-central1/subnetworks/default"}}}}}}})
	if err != nil {
		t.Fatalf("CreateConnectCluster: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		if op, err := cc.DeleteConnectCluster(ctx, &mkpb.DeleteConnectClusterRequest{Name: ccName}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	if got, err := op.Wait(ctx); err != nil || got.GetState() != mkpb.ConnectCluster_ACTIVE {
		t.Fatalf("CreateConnectCluster's operation = %v, %v", got, err)
	}
	create := func(id string, configs map[string]string) (*mkpb.Connector, error) {
		return cr.CreateConnector(ctx, &mkpb.CreateConnectorRequest{Parent: ccName, ConnectorId: id, Connector: &mkpb.Connector{Configs: configs}})
	}
	_, err = create("generic", map[string]string{"connector.class": "io.debezium.connector.postgresql.PostgresConnector",
		"database.hostname": "10.0.0.3", "database.user": "u", "database.password": "plaintext", "database.dbname": "postgres", "topic.prefix": "g"})
	mkWant(t, "a generic source's plaintext password", err, codes.InvalidArgument)
	_, err = create("mysql", map[string]string{"connector.class": "io.debezium.connector.mysql.MySqlConnector",
		"database.hostname": "h", "database.user": "u", "topic.prefix": "m"})
	mkWant(t, "Debezium's MySQL connector", err, codes.InvalidArgument)

	prefix := fmt.Sprintf("pgcdc%d", sfx)
	configs := map[string]string{
		"connector.class":                "io.debezium.connector.postgresql.PostgresConnector",
		"database.dbname":                "postgres",
		"driver.cloudSqlInstance":        inst.ConnectionName,
		"driver.enableIamAuth":           "true",
		"driver.ipTypes":                 "PRIVATE,PUBLIC",
		"driver.sslmode":                 "disable",
		"key.converter":                  "org.apache.kafka.connect.json.JsonConverter",
		"key.converter.schemas.enable":   "false",
		"plugin.name":                    "pgoutput",
		"slot.name":                      slot,
		"table.include.list":             "public.orders",
		"topic.prefix":                   prefix,
		"value.converter":                "org.apache.kafka.connect.json.JsonConverter",
		"value.converter.schemas.enable": "true",
		"tasks.max":                      "1",
	}
	conn, err := create("cloudsql-pg", configs)
	if err != nil {
		t.Fatalf("CreateConnector, the Cloud SQL for PostgreSQL Source: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = cc.DeleteConnector(ctx, &mkpb.DeleteConnectorRequest{Name: conn.GetName()})
	})
	if got, err := cc.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: conn.GetName()}); err != nil || got.GetConfigs()["database.user"] != "" {
		t.Errorf("GetConnector = %v, %v: the configuration is the one written", got, err)
	}

	// The snapshot's row, then a new row's change, in PREFIX.public.orders.
	mech, _, _ := mkOAuth(t)
	topic := prefix + ".public.orders"
	kc := mkKafka(t, h, cl, mech, kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	type event struct {
		Payload struct {
			Op    string          `json:"op"`
			After json.RawMessage `json:"after"`
		} `json:"payload"`
	}
	read := func(want string) {
		t.Helper()
		deadline := time.Now().Add(6 * time.Minute)
		for time.Now().Before(deadline) {
			pctx, pcancel := context.WithTimeout(ctx, 20*time.Second)
			fs := kc.PollFetches(pctx)
			pcancel()
			for _, r := range fs.Records() {
				var e event
				if json.Unmarshal(r.Value, &e) == nil && strings.Contains(string(e.Payload.After), want) {
					return
				}
			}
			if ctx.Err() != nil {
				break
			}
		}
		st, _ := cc.GetConnector(context.Background(), &mkpb.GetConnectorRequest{Name: conn.GetName()})
		t.Fatalf("no change event with %q in %s; the connector is %v", want, topic, st.GetState())
	}
	read("snapshot-row")
	if _, err := db.ExecContext(ctx, `INSERT INTO public.orders VALUES (2, 'streamed-row')`); err != nil {
		t.Fatal(err)
	}
	read("streamed-row")
	if err := cc.DeleteConnector(ctx, &mkpb.DeleteConnectorRequest{Name: conn.GetName()}); err != nil {
		t.Errorf("DeleteConnector: %v", err)
	}
}

// mkWantLogDirs checks that each of the cluster's brokers has one log
// directory of about gib GiB (DescribeLogDirs' total bytes, KIP-827): at
// least 95% of it, the rest the file system's own, and no more.
func mkWantLogDirs(t *testing.T, ctx context.Context, kc *kgo.Client, brokers int, gib int64) {
	t.Helper()
	eventually(t, fmt.Sprintf("the brokers' %d GiB disks", gib), func() error {
		dirs, err := kadm.NewClient(kc).DescribeAllLogDirs(ctx, nil)
		if err != nil {
			return err
		}
		if len(dirs) != brokers {
			return fmt.Errorf("%d brokers' log directories, want %d", len(dirs), brokers)
		}
		for b, ds := range dirs {
			if len(ds) != 1 {
				return fmt.Errorf("broker %d has %d log directories", b, len(ds))
			}
			for dir, d := range ds {
				if d.Err != nil {
					return fmt.Errorf("broker %d's %s: %v", b, dir, d.Err)
				}
				if d.TotalBytes > gib<<30 || d.TotalBytes < gib<<30*95/100 {
					return fmt.Errorf("broker %d's %s is %d bytes, want about %d GiB", b, dir, d.TotalBytes, gib)
				}
			}
		}
		return nil
	})
}
