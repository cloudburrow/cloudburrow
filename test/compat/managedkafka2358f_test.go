//go:build compat

package compat

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	mkrest "google.golang.org/api/managedkafka/v1"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// mkBrokerDeployment is the Kubernetes deployment of a cluster's broker n
// (managedkafka.ServerName): kafka-ID-HASH-N, in the instance's namespace.
func mkBrokerDeployment(cluster string, n int) string {
	sum := sha256.Sum256([]byte(cluster))
	id := cluster[strings.LastIndex(cluster, "/")+1:]
	if len(id) > 40 {
		id = strings.TrimRight(id[:40], "-")
	}
	return fmt.Sprintf("kafka-%s-%s-%d", id, hex.EncodeToString(sum[:4]), n)
}

// TestManagedKafkaFullDisk (#2358 round 6): a broker's disk filling up, end
// to end, as troubleshoot-clusters describes it (read 2026-12-02): "If
// your cluster runs out of disk space on a broker", the broker stops
// taking writes, and producers see NOT_ENOUGH_REPLICAS once fewer than
// min.insync.replicas brokers keep the partition; "you can increase the
// disk capacity to make the cluster operational". The cluster's brokers
// have Google's default disk, 100 GiB a broker (one vCPU each). Two of the
// three brokers' disks are filled at once with fallocate (the space a
// producer's traffic would take, without writing 200 GiB); a producer
// with acks=all is then refused NOT_ENOUGH_REPLICAS. The disk grown to
// 200 GiB through the JSON API (gcloud's --broker-disk), the brokers serve
// again and the producer's record is taken.
//
// The test keeps to a budget (#2497): every wait is bounded by one
// deadline, a produce that does not return is given up at its own, and a
// failure names the brokers' pods (a broker whose disk stays full
// restarts again and again, CrashLoopBackOff), never hanging.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster
func TestManagedKafkaFullDisk(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	kc := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kc == "" {
		t.Skipf("%s is not set: the brokers' disks are filled in their pods", envKubeconfig)
	}
	project := h.Project()
	svc := mkDiscovery(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	id := fmt.Sprintf("full-%d", time.Now().UnixNano()%1e6)
	cl := mkCreateWith(t, h, project, id, func(*mkpb.Cluster) {})
	// The brokers' pods, named when the test fails (before the cluster's
	// deletion, which t.Cleanup runs after this).
	pods := func() string {
		out, _ := kubectlRun(kc, "", 30*time.Second, "-n", "cloudburrow", "get", "pods", "-o", "wide", "--no-headers")
		var lines []string
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, strings.TrimSuffix(mkBrokerDeployment(cl.GetName(), 0), "-0")) {
				lines = append(lines, l)
			}
		}
		return strings.Join(lines, "\n")
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the brokers' pods:\n%s", pods())
		}
	})
	full, err := svc.Projects.Locations.Clusters.Get(cl.GetName()).View("CLUSTER_VIEW_FULL").Context(ctx).Do()
	if err != nil || full.EffectiveCapacityConfig == nil || full.EffectiveCapacityConfig.BrokerDiskSizeGib != 100 {
		t.Fatalf("the cluster's effective disk = %+v, %v; want Google's default of 100 GiB", full, err)
	}
	mech, _, _ := mkOAuth(t)
	// A record's delivery is bounded, as the Java producer's
	// delivery.timeout.ms bounds it. franz-go's idempotent producer
	// otherwise never fails a batch the leader answered REQUEST_TIMED_OUT
	// (acks=all, the followers just stopped and still in the ISR): it
	// retries it for ever, past its context, and every later record of
	// the partition waits behind it, so NOT_ENOUGH_REPLICAS never reaches
	// the producer. That was #2497's CI failure: each produce while the
	// disks were full ran out its 75 s.
	client := mkKafka(t, h, cl, mech, kgo.RecordRetries(4), kgo.RecordDeliveryTimeout(45*time.Second),
		kgo.ProducerBatchMaxBytes(1<<16), kgo.RequiredAcks(kgo.AllISRAcks()), kgo.AllowIdempotentProduceCancellation())
	adm := kadm.NewClient(client)
	const topic = "orders"
	// The partition's replicas in the order 0, 1, 2: broker 0, whose disk
	// stays free, is its preferred leader, so the leader takes the
	// producer's records and refuses them NOT_ENOUGH_REPLICAS once its
	// followers stop. Left to chance, the leader was a full broker in
	// some runs and the free one in others (#2497's CI failure).
	create := kmsg.NewPtrCreateTopicsRequest()
	ct := kmsg.NewCreateTopicsRequestTopic()
	ct.Topic, ct.NumPartitions, ct.ReplicationFactor = topic, -1, -1
	ra := kmsg.NewCreateTopicsRequestTopicReplicaAssignment()
	ra.Partition, ra.Replicas = 0, []int32{0, 1, 2}
	ct.ReplicaAssignment = append(ct.ReplicaAssignment, ra)
	create.Topics = append(create.Topics, ct)
	cresp, err := create.RequestWith(ctx, client)
	if err == nil && len(cresp.Topics) != 1 {
		err = fmt.Errorf("%d topics in the response", len(cresp.Topics))
	}
	if err == nil {
		err = kerr.ErrorForCode(cresp.Topics[0].ErrorCode)
	}
	if err != nil {
		t.Fatalf("CreateTopics %s, replicas 0, 1, 2: %v", topic, err)
	}
	// A produce is given up a little after its minute: a request in
	// flight to a broker that stopped is not bounded by its context.
	produce := func(v string) error {
		pctx, pcancel := context.WithTimeout(ctx, time.Minute)
		defer pcancel()
		done := make(chan error, 1)
		go func() { done <- client.ProduceSync(pctx, &kgo.Record{Topic: topic, Value: []byte(v)}).FirstErr() }()
		select {
		case err := <-done:
			return err
		case <-time.After(time.Minute + 15*time.Second):
			return fmt.Errorf("the produce did not return in %v", time.Minute+15*time.Second)
		}
	}
	eventually(t, "the first record", func() error { return produce("before") })
	eventually(t, "broker 0 leads the partition", func() error {
		td, err := adm.ListTopics(ctx, topic)
		if err != nil {
			return err
		}
		p, ok := td[topic].Partitions[0]
		if !ok || p.Leader != 0 {
			return fmt.Errorf("partition 0: %+v", p)
		}
		return nil
	})

	// Brokers 1 and 2's disks filled, leaving 64 KiB.
	fill := `set -e
d=/var/lib/kafka/data
free=$(df -k "$d" | awk 'NR==2 {print $4}')
fallocate -l $(( (free - 64) * 1024 )) "$d/cloudburrow-fill"
df -k "$d" | awk 'NR==2 {print "free KiB:", $4}'`
	for _, n := range []int{1, 2} {
		out, err := kubectlRun(kc, "", 2*time.Minute, "-n", "cloudburrow", "exec", "deployment/"+mkBrokerDeployment(cl.GetName(), n), "--", "sh", "-c", fill)
		if err != nil {
			t.Fatalf("fill broker %d's disk: %v: %s", n, err, out)
		}
		t.Logf("broker %d: %s", n, out)
	}
	refused := func(err error) bool {
		return errors.Is(err, kerr.NotEnoughReplicas) || errors.Is(err, kerr.NotEnoughReplicasAfterAppend)
	}
	var last error
	for deadline := time.Now().Add(5 * time.Minute); time.Now().Before(deadline) && ctx.Err() == nil; {
		last = produce("while-full")
		if refused(last) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if !refused(last) {
		t.Fatalf("a producer with two brokers' disks full: %v; want NOT_ENOUGH_REPLICAS", last)
	}

	// The disk grown, the brokers serve again.
	op, err := svc.Projects.Locations.Clusters.Patch(cl.GetName(), &mkrest.Cluster{BrokerCapacityConfig: &mkrest.BrokerCapacityConfig{DiskSizeGib: 200}}).
		UpdateMask("brokerCapacityConfig.diskSizeGib").Context(ctx).Do()
	if err != nil {
		t.Fatalf("clusters.patch, a larger disk: %v", err)
	}
	mkWaitOp(t, ctx, svc, op)
	var ok error
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline) && ctx.Err() == nil; {
		if ok = produce("after-grow"); ok == nil {
			break
		}
		time.Sleep(3 * time.Second)
	}
	if ok != nil {
		t.Fatalf("a producer once the disks are grown: %v", ok)
	}
	mkWantLogDirs(t, ctx, client, 3, 200)
}

// TestManagedKafkaDebeziumPrivateIP (#2358 round 6): a Debezium
// PostgreSQL source of Managed Kafka Connect against a Cloud SQL
// instance's private IP, the Generic PostgreSQL Source as
// create-generic-postgres-source-connector sets it up (read 2026-12-02):
// database.hostname the instance's private address, its password a
// secret path, ${directory:/var/secrets:PROJECT-SECRET-VERSION}, of a
// version the Connect cluster mounts (gcp_config.secret_paths). The
// instance is on the network default's private services access range. A
// Connect cluster whose worker subnet is in another VPC network (of the
// same Kafka cluster) does not reach that address, as Google's workers
// reach only their own VPC network: the connector fails and nothing
// arrives. Moved to a subnet of default, the connector's snapshot row
// lands in PREFIX.public.orders.
//
// covers: google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/UpdateConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/GetConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/DeleteConnector, sql.instances.insert
func TestManagedKafkaDebeziumPrivateIP(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	h.Endpoint(EnvSQLAdmin)
	computeAddr := sqlComputeEndpoint(h)
	if computeAddr == "" {
		t.Skip("needs --services compute")
	}
	project := h.Project()
	cc, cr := mkConnectClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	defer cancel()
	sfx := time.Now().UnixNano() % 1e6

	// The instance's private services access range on default, and another
	// network with a /22 subnet for the first Connect cluster.
	copts := []option.ClientOption{option.WithEndpoint("http://" + computeAddr), option.WithoutAuthentication()}
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	rng := fmt.Sprintf("dbzp-psa-%d", sfx)
	aop, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: project, AddressResource: &computepb.Address{
		Name: proto.String(rng), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
		PrefixLength: proto.Int32(24), Network: proto.String("global/networks/default")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := aop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: project, Address: rng})
	})
	psaConnect(t, computeAddr, project, "default", rng)
	other := fmt.Sprintf("dbzp-net-%d", sfx)
	computeNetwork(t, computeAddr, project, other, "10.152.0.0/22", "")
	otherSubnet := "projects/" + project + "/regions/us-central1/subnetworks/" + other + "-s"
	defaultSubnet := "projects/" + project + "/regions/us-central1/subnetworks/default"

	// The instance: a public address for this test's own session, and a
	// private one on default, which the connector names.
	sq := sqlAdminService(t, h)
	inst := createSQLInstance(t, sq, project, &sqladmin.DatabaseInstance{Name: fmt.Sprintf("dbzp-%d", sfx), DatabaseVersion: "POSTGRES_17",
		RootPassword: "Root-pass1", Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840",
			IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: true, PrivateNetwork: "projects/" + project + "/global/networks/default", AllocatedIpRange: rng},
			DatabaseFlags:   []*sqladmin.DatabaseFlags{{Name: "cloudsql.logical_decoding", Value: "on"}}}})
	private := ""
	for _, a := range inst.IpAddresses {
		if a.Type == "PRIVATE" {
			private = a.IpAddress
		}
	}
	if private == "" {
		t.Fatalf("the instance has no PRIVATE address: %+v", inst.IpAddresses)
	}
	drv := fmt.Sprintf("dbzp-pg-%d", sfx)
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
	for _, q := range []string{
		`CREATE TABLE public.orders (id int PRIMARY KEY, item text)`,
		`INSERT INTO public.orders VALUES (1, 'private-row')`,
		`CREATE PUBLICATION dbz_publication FOR TABLE public.orders`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	// The password, a Secret Manager version the Connect cluster mounts.
	sm := secretsClientWith(t, h)
	secretID := fmt.Sprintf("dbzp-pass-%d", sfx)
	sec, err := sm.CreateSecret(ctx, &smpb.CreateSecretRequest{Parent: "projects/" + project, SecretId: secretID,
		Secret: &smpb.Secret{Replication: &smpb.Replication{Replication: &smpb.Replication_Automatic_{Automatic: &smpb.Replication_Automatic{}}}}})
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	t.Cleanup(func() { _ = sm.DeleteSecret(context.Background(), &smpb.DeleteSecretRequest{Name: sec.GetName()}) })
	ver, err := sm.AddSecretVersion(ctx, &smpb.AddSecretVersionRequest{Parent: sec.GetName(), Payload: &smpb.SecretPayload{Data: []byte("Root-pass1")}})
	if err != nil {
		t.Fatalf("AddSecretVersion: %v", err)
	}
	versionPath := "projects/" + project + "/secrets/" + secretID + "/versions/" + ver.GetName()[strings.LastIndex(ver.GetName(), "/")+1:]

	// The Kafka cluster on both networks' subnets; the Connect cluster
	// first on the other network's.
	cl := mkCreateWith(t, h, project, fmt.Sprintf("dbzp-%d", sfx), func(c *mkpb.Cluster) {
		c.GetGcpConfig().GetAccessConfig().NetworkConfigs = []*mkpb.NetworkConfig{{Subnet: defaultSubnet}, {Subnet: otherSubnet}}
	})
	parent := "projects/" + project + "/locations/us-central1"
	ccID := fmt.Sprintf("dbzp-connect-%d", sfx)
	ccName := parent + "/connectClusters/" + ccID
	access := func(subnet string) *mkpb.ConnectGcpConfig {
		return &mkpb.ConnectGcpConfig{SecretPaths: []string{versionPath}, AccessConfig: &mkpb.ConnectAccessConfig{
			NetworkConfigs: []*mkpb.ConnectNetworkConfig{{PrimarySubnet: subnet}}}}
	}
	op, err := cc.CreateConnectCluster(ctx, &mkpb.CreateConnectClusterRequest{Parent: parent, ConnectClusterId: ccID,
		ConnectCluster: &mkpb.ConnectCluster{KafkaCluster: cl.GetName(), CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
			PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: access(otherSubnet)}}})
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
	prefix := fmt.Sprintf("pgpriv%d", sfx)
	configs := func(slot string) map[string]string {
		return map[string]string{
			"connector.class":                "io.debezium.connector.postgresql.PostgresConnector",
			"database.hostname":              private,
			"database.port":                  "5432",
			"database.user":                  "postgres",
			"database.password":              "${directory:/var/secrets:" + project + "-" + secretID + "-1}",
			"database.dbname":                "postgres",
			"database.connectionTimeZone":    "UTC",
			"key.converter":                  "org.apache.kafka.connect.json.JsonConverter",
			"key.converter.schemas.enable":   "false",
			"plugin.name":                    "pgoutput",
			"slot.name":                      slot,
			"table.include.list":             "public.orders",
			"topic.prefix":                   prefix,
			"value.converter":                "org.apache.kafka.connect.json.JsonConverter",
			"value.converter.schemas.enable": "false",
			"tasks.max":                      "1",
		}
	}
	create := func(id, slot string) (*mkpb.Connector, error) {
		return cr.CreateConnector(ctx, &mkpb.CreateConnectorRequest{Parent: ccName, ConnectorId: id, Connector: &mkpb.Connector{Configs: configs(slot)}})
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = db.ExecContext(ctx, `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name LIKE 'dbzp%' AND NOT active`)
	})

	// From the other network: the private address is not reached. The
	// connector is refused when its configuration is validated (Debezium
	// connects then), or fails once it starts; nothing arrives.
	far, err := create("far", fmt.Sprintf("dbzp_far_%d", sfx))
	if err == nil {
		deadline := time.Now().Add(3 * time.Minute)
		for {
			got, gerr := cc.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: far.GetName()})
			if gerr == nil && got.GetState() == mkpb.Connector_FAILED {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the connector on another network than the instance's private address: %v, %v; want FAILED", got.GetState(), gerr)
			}
			time.Sleep(5 * time.Second)
		}
		if err := cc.DeleteConnector(ctx, &mkpb.DeleteConnectorRequest{Name: far.GetName()}); err != nil {
			t.Fatalf("DeleteConnector: %v", err)
		}
	} else {
		t.Logf("the connector on another network is refused: %v", err)
	}
	mech, _, _ := mkOAuth(t)
	topic := prefix + ".public.orders"
	kc := mkKafka(t, h, cl, mech, kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	pctx, pcancel := context.WithTimeout(ctx, 15*time.Second)
	if recs := kc.PollFetches(pctx).Records(); len(recs) > 0 {
		t.Fatalf("records arrived from another network: %d", len(recs))
	}
	pcancel()

	// The Connect cluster moved to default's subnet: the snapshot arrives.
	uop, err := cc.UpdateConnectCluster(ctx, &mkpb.UpdateConnectClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"gcp_config.access_config"}},
		ConnectCluster: &mkpb.ConnectCluster{Name: ccName, PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: access(defaultSubnet)}}})
	if err != nil {
		t.Fatalf("UpdateConnectCluster to default's subnet: %v", err)
	}
	if _, err := uop.Wait(ctx); err != nil {
		t.Fatalf("UpdateConnectCluster's operation: %v", err)
	}
	near, err := create("near", fmt.Sprintf("dbzp_near_%d", sfx))
	if err != nil {
		t.Fatalf("CreateConnector on the instance's network: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = cc.DeleteConnector(ctx, &mkpb.DeleteConnectorRequest{Name: near.GetName()})
	})
	deadline := time.Now().Add(5 * time.Minute)
	for {
		rctx, rcancel := context.WithTimeout(ctx, 20*time.Second)
		fs := kc.PollFetches(rctx)
		rcancel()
		for _, r := range fs.Records() {
			if strings.Contains(string(r.Value), "private-row") {
				return
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			st, _ := cc.GetConnector(context.Background(), &mkpb.GetConnectorRequest{Name: near.GetName()})
			t.Fatalf("no snapshot row in %s from the instance's private address; the connector is %v", topic, st.GetState())
		}
	}
}
