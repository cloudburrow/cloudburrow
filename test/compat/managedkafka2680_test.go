//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// TestManagedKafkaConnectGoogleHosts: Managed Kafka Connect's
// connectors, configured to dial the Google hosts their configurations can
// name, reach the instance's services and nothing of Google's (#2680):
//
//   - the BigQuery sink's Storage Write API (useStorageWriteApi=true:
//     bigquerystorage.googleapis.com, gRPC);
//   - the Pub/Sub sink at a locational endpoint (cps.endpoint
//     us-central1-pubsub.googleapis.com:443) and the Pub/Sub source at a
//     regional one (pubsub.us-central1.rep.googleapis.com:443);
//   - the Cloud Storage sink at gcs.endpoint https://storage.googleapis.com;
//
// and a configuration naming any other Google host is refused
// (InvalidArgument) before a worker sees it. Behind the kind nodes' egress
// block (CLOUDBURROW_TEST_KIND_EGRESS), the block's check then finds no
// attempt to reach a Google host.
func TestManagedKafkaConnectGoogleHosts(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	bq, bqProject := bigqueryClient(t, h)
	ps := pubsubClient(t, h)
	st := storageClient(t, h)
	project := h.Project()
	g := mkClients(t, h)["grpc"]
	cc, cr := mkConnectClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := time.Now().UnixNano() % 1e6
	cl := mkCreate(t, h, g, project, fmt.Sprintf("gh-%d", suffix))
	for _, topic := range []string{"gh_bq", "gh-ps-out", "gh-ps-in", "gh-gcs"} {
		if _, err := g.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: topic,
			Topic: &mkpb.Topic{PartitionCount: 1, ReplicationFactor: 3}}); err != nil {
			t.Fatalf("CreateTopic %s: %v", topic, err)
		}
	}

	// The BigQuery table, writable by the service agent (as in
	// TestManagedKafkaBigQuerySink).
	dataset := fmt.Sprintf("kafka_write_api_%d", suffix)
	ds := bq.Dataset(dataset)
	if err := ds.Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create the dataset: %v", err)
	}
	t.Cleanup(func() { _ = ds.DeleteWithContents(context.Background()) })
	md, err := ds.Metadata(ctx)
	if err != nil {
		t.Fatalf("read the dataset: %v", err)
	}
	if _, err := ds.Update(ctx, bigquery.DatasetMetadataToUpdate{Access: append(md.Access,
		&bigquery.AccessEntry{Role: bigquery.WriterRole, EntityType: bigquery.UserEmailEntity, Entity: managedKafkaAgent(project)})}, md.ETag); err != nil {
		t.Fatalf("grant the service agent the dataset: %v", err)
	}
	if err := ds.Table("gh_bq").Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "id", Type: bigquery.IntegerFieldType}, {Name: "item", Type: bigquery.StringFieldType}}}); err != nil {
		t.Fatalf("create the table: %v", err)
	}
	// Pub/Sub and Cloud Storage.
	inTopic, outTopic := fmt.Sprintf("projects/%s/topics/gh-in-%d", project, suffix), fmt.Sprintf("projects/%s/topics/gh-out-%d", project, suffix)
	inSub, outSub := fmt.Sprintf("projects/%s/subscriptions/gh-in-sub-%d", project, suffix), fmt.Sprintf("projects/%s/subscriptions/gh-out-sub-%d", project, suffix)
	mkPubSub(t, h, ps, inTopic, inSub)
	mkPubSub(t, h, ps, outTopic, outSub)
	bucket := fmt.Sprintf("%s-gh-%d", project, suffix)
	if err := st.Bucket(bucket).Create(ctx, project, nil); err != nil {
		t.Fatalf("create the bucket: %v", err)
	}
	t.Cleanup(func() { emptyAndDelete(context.Background(), st.Bucket(bucket)) })

	parent := "projects/" + project + "/locations/us-central1"
	ccID := fmt.Sprintf("gh-connect-%d", suffix)
	ccName := parent + "/connectClusters/" + ccID
	spec := func(config map[string]string) *mkpb.ConnectCluster {
		return &mkpb.ConnectCluster{KafkaCluster: cl.GetName(), Config: config,
			CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
			PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: &mkpb.ConnectGcpConfig{AccessConfig: &mkpb.ConnectAccessConfig{
				NetworkConfigs: []*mkpb.ConnectNetworkConfig{{PrimarySubnet: "projects/" + project + "/regions/us-central1/subnetworks/default"}}}}}}
	}
	// A worker configuration naming a Google host nothing serves locally.
	_, err = cr.CreateConnectCluster(ctx, &mkpb.CreateConnectClusterRequest{Parent: parent, ConnectClusterId: ccID,
		ConnectCluster: spec(map[string]string{"producer.override.sasl.oauthbearer.token.endpoint.url": "https://securetoken.googleapis.com/v1/token"})})
	mkWant(t, "a worker configuration naming securetoken.googleapis.com", err, codes.InvalidArgument)
	op, err := cc.CreateConnectCluster(ctx, &mkpb.CreateConnectClusterRequest{Parent: parent, ConnectClusterId: ccID, ConnectCluster: spec(nil)})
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
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("CreateConnectCluster's operation: %v", err)
	}
	create := func(id string, configs map[string]string) error {
		_, err := cc.CreateConnector(ctx, &mkpb.CreateConnectorRequest{Parent: ccName, ConnectorId: id, Connector: &mkpb.Connector{Configs: configs}})
		return err
	}
	psSink := func(endpoint string) map[string]string {
		return map[string]string{"connector.class": "com.google.pubsub.kafka.sink.CloudPubSubSinkConnector",
			"tasks.max": "1", "topics": "gh-ps-out", "cps.project": project, "cps.topic": strings.TrimPrefix(outTopic, "projects/"+project+"/topics/"),
			"cps.endpoint": endpoint, "value.converter": "org.apache.kafka.connect.storage.StringConverter"}
	}
	// Refused: an endpoint of no Google service CloudBurrow serves.
	for _, ep := range []string{"aiplatform.googleapis.com:443", "pubsub.googleapis.com:443,storage.us-central1.rep.googleapis.com:443"} {
		mkWant(t, "cps.endpoint "+ep, create("gh-refused", psSink(ep)), codes.InvalidArgument)
	}
	if err := create("gh-bq", map[string]string{"connector.class": "com.wepay.kafka.connect.bigquery.BigQuerySinkConnector",
		"tasks.max": "1", "topics": "gh_bq", "project": bqProject, "defaultDataset": dataset, "useStorageWriteApi": "true",
		"bigQueryPartitionDecorator": "false", "key.converter": "org.apache.kafka.connect.storage.StringConverter",
		"value.converter": "org.apache.kafka.connect.json.JsonConverter", "value.converter.schemas.enable": "false"}); err != nil {
		t.Fatalf("CreateConnector gh-bq: %v", err)
	}
	if err := create("gh-ps-sink", psSink("us-central1-pubsub.googleapis.com:443")); err != nil {
		t.Fatalf("CreateConnector gh-ps-sink: %v", err)
	}
	if err := create("gh-ps-source", map[string]string{"connector.class": "com.google.pubsub.kafka.source.CloudPubSubSourceConnector",
		"tasks.max": "1", "cps.project": project, "cps.subscription": strings.TrimPrefix(inSub, "projects/"+project+"/subscriptions/"),
		"kafka.topic": "gh-ps-in", "cps.endpoint": "pubsub.us-central1.rep.googleapis.com:443",
		"key.converter": "org.apache.kafka.connect.storage.StringConverter", "value.converter": "org.apache.kafka.connect.converters.ByteArrayConverter"}); err != nil {
		t.Fatalf("CreateConnector gh-ps-source: %v", err)
	}
	if err := create("gh-gcs", map[string]string{"connector.class": "io.aiven.kafka.connect.gcs.GcsSinkConnector",
		"tasks.max": "1", "topics": "gh-gcs", "gcs.bucket.name": bucket, "gcs.credentials.default": "true",
		"gcs.endpoint": "https://storage.googleapis.com", "format.output.type": "jsonl", "file.flush.size": "1",
		"file.compression.type": "none", "value.converter": "org.apache.kafka.connect.storage.StringConverter"}); err != nil {
		t.Fatalf("CreateConnector gh-gcs: %v", err)
	}
	for _, id := range []string{"gh-bq", "gh-ps-sink", "gh-ps-source", "gh-gcs"} {
		deadline := time.Now().Add(4 * time.Minute)
		for {
			c, err := cc.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: ccName + "/connectors/" + id})
			if err == nil && c.GetState() == mkpb.Connector_RUNNING {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("connector %s: %v, %v", id, c.GetState(), err)
			}
			time.Sleep(2 * time.Second)
		}
	}

	mech, _, _ := mkOAuth(t)
	producer := mkKafka(t, h, cl, mech)
	// Kafka to Pub/Sub, through the locational endpoint.
	if err := mkProduce(ctx, producer, "gh-ps-out", "to us-central1-pubsub"); err != nil {
		t.Fatalf("produce gh-ps-out: %v", err)
	}
	if v := mkReceiveOne(t, ctx, ps, outSub); v != "to us-central1-pubsub" {
		t.Errorf("Pub/Sub Sink at the locational endpoint: Pub/Sub got %q", v)
	}
	// Pub/Sub to Kafka, through the regional endpoint.
	if _, err := ps.Publisher(inTopic).Publish(ctx, mkMessage("from the rep endpoint")).Get(ctx); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	consumer := mkKafka(t, h, cl, mech, kgo.ConsumeTopics("gh-ps-in"), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if v := mkConsumeOne(t, ctx, consumer); v != "from the rep endpoint" {
		t.Errorf("Pub/Sub Source at the regional endpoint: Kafka got %q", v)
	}
	// Kafka to Cloud Storage, at gcs.endpoint.
	if err := mkProduce(ctx, producer, "gh-gcs", "hello gcs.endpoint"); err != nil {
		t.Fatalf("produce gh-gcs: %v", err)
	}
	if obj := mkWaitObject(t, ctx, st, bucket, "hello gcs.endpoint"); obj == "" {
		t.Error("Cloud Storage Sink at gcs.endpoint: no object holds the record")
	}
	// Kafka to BigQuery, through the Storage Write API.
	for _, v := range []string{`{"id":1,"item":"write"}`, `{"id":2,"item":"api"}`} {
		if err := mkProduce(ctx, producer, "gh_bq", v); err != nil {
			t.Fatalf("produce gh_bq: %v", err)
		}
	}
	type row struct {
		ID   int64  `bigquery:"id"`
		Item string `bigquery:"item"`
	}
	deadline := time.Now().Add(4 * time.Minute)
	for {
		var got []row
		it, err := bq.Query(fmt.Sprintf("SELECT id, item FROM `%s.%s.gh_bq` ORDER BY id", bqProject, dataset)).Read(ctx)
		if err == nil {
			for {
				var r row
				if e := it.Next(&r); errors.Is(e, iterator.Done) {
					break
				} else if e != nil {
					err = e
					break
				}
				got = append(got, r)
			}
		}
		if err == nil && len(got) == 2 && got[0].Item == "write" && got[1].Item == "api" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("BigQuery Sink through the Storage Write API: the table = %v, %v", got, err)
		}
		time.Sleep(5 * time.Second)
	}

	// Behind the egress block: no attempt to reach a Google host.
	mkNoGoogleEgress(t, ctx)
}

// mkNoGoogleEgress runs the kind nodes' egress block's check, when the run
// is behind it (CLOUDBURROW_TEST_KIND_EGRESS), and fails on any GOOGLE line.
func mkNoGoogleEgress(t *testing.T, ctx context.Context) {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv(envKindEgress))
	cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if dir == "" || cluster == "" {
		t.Logf("%s or CLOUDBURROW_TEST_CLUSTER is not set: the egress block's check is the run's own", envKindEgress)
		return
	}
	out, err := exec.CommandContext(ctx, filepath.Join(dir, "kindblock"), "check", "-cluster", cluster, "-dir", dir).CombinedOutput()
	for _, l := range strings.Split(string(out), "\n") {
		if strings.Contains(l, "GOOGLE") {
			t.Errorf("the egress block saw an attempt to reach Google: %s", l)
		}
	}
	if err != nil {
		t.Errorf("the egress block's check: %v\n%s", err, out)
	}
}
