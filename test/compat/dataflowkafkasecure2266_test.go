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
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/twmb/franz-go/pkg/kadm"
)

// The Kafka templates' TLS and SASL_SCRAM_512 authentication (#2266
// round 4; templates/provided/kafka-to-bigquery, read 2026-12-01). TLS
// is mutual TLS (security.protocol SSL) with a Java key store and trust
// store the template copies from Cloud Storage, their passwords read
// from Secret Manager; SASL_SCRAM_512 is SCRAM-SHA-512 over SASL_SSL, its
// username, password and trust store password from Secret Manager and
// its trust store from Cloud Storage. Both turn off the broker's host
// name check (ssl.endpoint.identification.algorithm ""). The job's
// launcher and workers reach Secret Manager at its Google host,
// secretmanager.googleapis.com, through the job's relay. SASL_PLAIN is
// SASL_SSL too but takes no trust store, so it trusts only the JVM's
// default CAs, as on Google: a broker whose certificate is its own CA's
// is not reached (gaps.md).

// secretVersion makes the secret id in project with one version of
// value, and answers the version's name.
func secretVersion(t *testing.T, ctx context.Context, h *Harness, project, id, value string) string {
	t.Helper()
	sm := secretsClient(t, h)
	s, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/" + project, SecretId: id,
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{
			Automatic: &secretmanagerpb.Replication_Automatic{}}}}})
	if err != nil {
		t.Fatalf("CreateSecret %s: %v", id, err)
	}
	t.Cleanup(func() {
		_ = sm.DeleteSecret(context.Background(), &secretmanagerpb.DeleteSecretRequest{Name: s.GetName()})
	})
	v, err := sm.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: s.GetName(),
		Payload: &secretmanagerpb.SecretPayload{Data: []byte(value)}})
	if err != nil {
		t.Fatalf("AddSecretVersion %s: %v", id, err)
	}
	return v.GetName()
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedKafkaToBigQuerySecure (#2266): Google's
// Kafka_to_BigQuery_Flex reads a topic of a broker on a VM of the job's
// network through its mutual-TLS listener (kafkaReadAuthenticationMode
// TLS: the client key store and trust store from Cloud Storage, their
// passwords from Secret Manager) and through its SCRAM-SHA-512 one
// (SASL_SCRAM_512: username and password from Secret Manager), and
// writes the messages to BigQuery tables.
func TestDataflowProvidedKafkaToBigQuerySecure(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvSecrets)
	bq, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-ksec-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	ds := "kafka_sec_" + suffix
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	k := newKafkaBrokerWith(t, ctx, h, project, "kafka-sec-"+suffix, kafkaOpts{Secure: true})
	k.Start(t, ctx)
	if _, err := k.Admin.AlterUserSCRAMs(ctx, nil, []kadm.UpsertSCRAM{{User: "alice", Mechanism: kadm.ScramSha512,
		Iterations: 4096, Password: "alice-2266"}}); err != nil {
		t.Fatalf("AlterUserSCRAMs: %v", err)
	}
	k.topic(t, ctx, "orders")
	k.produce(t, ctx, "orders", [2]string{"", `{"fruit":"apple","qty":3}`}, [2]string{"", `{"fruit":"kiwi","qty":5}`})
	put := bucketWriter(t, ctx, sc, bucket)
	for _, f := range []string{"client.jks", "truststore.jks"} {
		b, err := os.ReadFile(k.vm.fetch(t, f))
		if err != nil {
			t.Fatal(err)
		}
		put("kafka/"+f, string(b))
	}
	storePass := secretVersion(t, ctx, h, project, "kafka-store-"+suffix, kafkaStorePassword)
	user := secretVersion(t, ctx, h, project, "kafka-user-"+suffix, "alice")
	pass := secretVersion(t, ctx, h, project, "kafka-pass-"+suffix, "alice-2266")

	for _, mode := range []struct{ name, port string }{{"TLS", "9095"}, {"SASL_SCRAM_512", "9096"}} {
		t.Run(mode.name, func(t *testing.T) {
			table := "orders_" + mode.name
			if err := bq.Dataset(ds).Table(table).Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
				{Name: "fruit", Type: bigquery.StringFieldType}, {Name: "qty", Type: bigquery.IntegerFieldType}}}); err != nil {
				t.Fatal(err)
			}
			p := map[string]string{"readBootstrapServerAndTopic": k.IP + ":" + mode.port + ";orders", "kafkaReadAuthenticationMode": mode.name,
				"kafkaReadOffset": "earliest", "messageFormat": "JSON", "writeMode": "SINGLE_TABLE_NAME",
				"outputTableSpec": project + ":" + ds + "." + table, "useBigQueryDLQ": "false"}
			if mode.name == "TLS" {
				p["kafkaReadKeystoreLocation"] = "gs://" + bucket + "/kafka/client.jks"
				p["kafkaReadTruststoreLocation"] = "gs://" + bucket + "/kafka/truststore.jks"
				p["kafkaReadTruststorePasswordSecretId"] = storePass
				p["kafkaReadKeystorePasswordSecretId"] = storePass
				p["kafkaReadKeyPasswordSecretId"] = storePass
			} else {
				p["kafkaReadSaslScramUsernameSecretId"] = user
				p["kafkaReadSaslScramPasswordSecretId"] = pass
				p["kafkaReadSaslScramTruststoreLocation"] = "gs://" + bucket + "/kafka/truststore.jks"
				p["kafkaReadSaslScramTruststorePasswordSecretId"] = storePass
			}
			id := launchProvidedFlex(t, ctx, c, project, "Kafka_to_BigQuery_Flex", "provided-kafka-"+map[string]string{"TLS": "tls", "SASL_SCRAM_512": "scram"}[mode.name]+"-"+suffix,
				"gs://"+bucket+"/tmp", p)
			cancelOnFailure(t, c, project, id)
			streamingRunning(t, ctx, c, project, "Kafka_to_BigQuery_Flex", id)
			q := fmt.Sprintf("SELECT fruit, qty FROM `%s.%s.%s` ORDER BY fruit", project, ds, table)
			kafkaWait(t, ctx, c, project, id, "the table", "apple=3,kiwi=5", 5*time.Minute, func() string { return providedRows(t, ctx, bq, q) })
			endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
		})
	}
}
