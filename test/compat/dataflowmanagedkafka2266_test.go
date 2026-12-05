//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
)

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedManagedKafkaToBigQuery (#2266 round 6): Google's
// Kafka_to_BigQuery_Flex (templates/provided/kafka-to-bigquery, read
// 2026-12-03), launched through LaunchFlexTemplate at Google's path,
// reads a topic of a Managed Service for Apache Kafka cluster connected
// to the job's network's subnet (the default network's us-central1
// subnet), at the cluster's bootstrap address
// (bootstrap.CLUSTER.REGION.managedkafka.PROJECT.cloud.goog:9092), with
// kafkaReadAuthenticationMode APPLICATION_DEFAULT_CREDENTIALS: the
// template's GcpLoginCallbackHandler signs in over SASL_SSL with
// OAUTHBEARER as the workers' service account, from the metadata server's
// token, as Google documents for a managed cluster. The workers resolve the
// cluster's and its brokers' names to their addresses in the subnet, and
// trust the brokers' certificate (publicly trusted on Google, the
// instance's CA here). The records, produced with franz-go, arrive as
// rows of the BigQuery table, and one produced while the job runs too.
func TestDataflowProvidedManagedKafkaToBigQuery(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvManagedKafka)
	h.Endpoint(EnvManagedKafkaBrokers)
	if os.Getenv(EnvCompute) == "" {
		t.Skip("needs --services compute")
	}
	h.Endpoint(EnvCompute)
	bq, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-mkbq-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	ds := "mkafka_bq_" + suffix
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if err := bq.Dataset(ds).Table("orders").Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "fruit", Type: bigquery.StringFieldType}, {Name: "qty", Type: bigquery.IntegerFieldType}}}); err != nil {
		t.Fatal(err)
	}

	g := mkClients(t, h)["grpc"]
	id := "df-" + suffix
	cl := mkCreate(t, h, g, project, id)
	if _, err := g.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: "orders",
		Topic: &mkpb.Topic{PartitionCount: 2, ReplicationFactor: 3}}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	mech, _, _ := mkOAuth(t)
	kc := mkKafka(t, h, cl, mech)
	for _, v := range []string{`{"fruit":"apple","qty":3}`, `{"fruit":"kiwi","qty":5}`} {
		if err := mkProduce(ctx, kc, "orders", v); err != nil {
			t.Fatalf("produce %s: %v", v, err)
		}
	}
	// The bootstrap address Google's console and gcloud give for the
	// template's readBootstrapServerAndTopic.
	bootstrap := mkBootstrap(t, h, cl)
	if want := "bootstrap." + id + ".us-central1.managedkafka." + project + ".cloud.goog:9092"; bootstrap != want {
		t.Fatalf("bootstrapAddress is %s; want %s", bootstrap, want)
	}

	jid := launchProvidedFlex(t, ctx, c, project, "Kafka_to_BigQuery_Flex", "provided-mkafka-bq-"+suffix, "gs://"+bucket+"/tmp", map[string]string{
		"readBootstrapServerAndTopic": bootstrap + ";orders", "kafkaReadAuthenticationMode": "APPLICATION_DEFAULT_CREDENTIALS",
		"kafkaReadOffset": "earliest", "messageFormat": "JSON", "writeMode": "SINGLE_TABLE_NAME",
		"outputTableSpec": project + ":" + ds + ".orders", "useBigQueryDLQ": "false"})
	cancelOnFailure(t, c, project, jid)
	streamingRunning(t, ctx, c, project, "Kafka_to_BigQuery_Flex", jid)
	q := fmt.Sprintf("SELECT fruit, qty FROM `%s.%s.orders` ORDER BY fruit", project, ds)
	kafkaWait(t, ctx, c, project, jid, "the table", "apple=3,kiwi=5", 5*time.Minute, func() string { return providedRows(t, ctx, bq, q) })
	if err := mkProduce(ctx, kc, "orders", `{"fruit":"plum","qty":7}`); err != nil {
		t.Fatalf("produce: %v", err)
	}
	kafkaWait(t, ctx, c, project, jid, "the table", "apple=3,kiwi=5,plum=7", 2*time.Minute, func() string { return providedRows(t, ctx, bq, q) })
	endJob(t, ctx, c, project, jid, dataflowpb.JobState_JOB_STATE_CANCELLED)
}
