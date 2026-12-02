//go:build compat

package compat

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
)

// The yaml module's templates (#2266 round 5): Google's Beam YAML
// templates (templates/provided-yaml, DataflowTemplates' yaml/ module,
// read 2026-12-02), each a pipeline file run by one Python launcher
// (Google's gcr.io/dataflow-templates/pipeline-yaml), launched at
// gs://dataflow-templates-REGION/latest/flex/NAME. Their sources here are
// third parties' servers on the job's network: a Kafka broker (Apache
// Kafka's own image, Apache-2.0) on a Compute Engine VM, reached at its
// internal IP, and Cloud SQL for MySQL and PostgreSQL instances' private
// IPs. Their Java transforms (ReadFromKafka, ReadFromMySql,
// ReadFromPostgres, WriteToBigQuery, WriteToBigTable)
// are expanded on the launcher by Beam's Java expansion services and run
// in the job's Java SDK harness beside its Python one.

// fruitJSONSchema is the JSON Schema of the topics' JSON messages, as
// ReadFromKafka's format JSON takes its schema.
const fruitJSONSchema = `{"type": "object", "properties": {"fruit": {"type": "string"}, "qty": {"type": "integer"}}}`

// yamlEnv is a provided-template environment with Artifact Registry
// (the YAML launcher's Python index, which the instance seeds) and the
// others given.
func yamlEnv(t *testing.T, prefix string, endpoints ...string) (*providedEnv, *bigquery.Client) {
	t.Helper()
	e := newProvidedEnv(t, prefix, append([]string{EnvRun, EnvBigQuery}, endpoints...)...)
	bq, p := bigqueryClient(t, e.h)
	e.project = p
	return e, bq
}

// fruitTable makes the dataset ds with a table name of (fruit, qty).
func fruitTable(t *testing.T, ctx context.Context, bq *bigquery.Client, ds, name string) {
	t.Helper()
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if err := bq.Dataset(ds).Table(name).Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "fruit", Type: bigquery.StringFieldType}, {Name: "qty", Type: bigquery.IntegerFieldType}}}); err != nil {
		t.Fatal(err)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedKafkaToBigQueryYaml (#2266): Google's
// Kafka_to_BigQuery_Yaml (templates/provided-yaml/kafka-to-bigquery),
// launched through LaunchFlexTemplate at Google's path, reads JSON
// messages of a topic on a broker on a Compute Engine VM of the job's
// network (bootstrapServers its internal IP) and writes each as a row of
// the BigQuery table; a message that is not JSON of the schema goes to
// outputDeadletterTable, which the job makes; a message produced while
// the job runs arrives too.
func TestDataflowProvidedKafkaToBigQueryYaml(t *testing.T) {
	e, bq := yamlEnv(t, "kbqy", EnvCompute)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	ds := "kafka_bqy_" + e.suffix
	fruitTable(t, ctx, bq, ds, "orders")
	k := newKafkaBroker(t, ctx, e.h, e.project, "kafka-bqy-"+e.suffix)
	k.topic(t, ctx, "orders")
	k.produce(t, ctx, "orders", [2]string{"", `{"fruit":"apple","qty":3}`}, [2]string{"", `{"fruit":"kiwi","qty":5}`},
		[2]string{"", `not json`})

	id := launchProvidedFlex(t, ctx, e.c, e.project, "Kafka_to_BigQuery_Yaml", "provided-kafka-bqy-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"bootstrapServers": k.Bootstrap, "topic": "orders", "format": "JSON", "schema": fruitJSONSchema,
		"table": e.project + ":" + ds + ".orders", "outputDeadletterTable": e.project + ":" + ds + ".orders_dlq"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "Kafka_to_BigQuery_Yaml", id)
	q := fmt.Sprintf("SELECT fruit, qty FROM `%s.%s.orders` ORDER BY fruit", e.project, ds)
	kafkaWait(t, ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5", 5*time.Minute, func() string { return providedRows(t, ctx, bq, q) })
	k.produce(t, ctx, "orders", [2]string{"", `{"fruit":"plum","qty":7}`})
	kafkaWait(t, ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5,plum=7", 3*time.Minute, func() string { return providedRows(t, ctx, bq, q) })
	dlq := fmt.Sprintf("SELECT COUNT(*) AS n, 'rows' AS k FROM `%s.%s.orders_dlq`", e.project, ds)
	kafkaWait(t, ctx, e.c, e.project, id, "the dead-letter table", "1=rows", 2*time.Minute, func() string {
		return yamlCount(ctx, bq, dlq)
	})
	endJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// yamlCount answers a COUNT query's n=k row, or the error.
func yamlCount(ctx context.Context, bq *bigquery.Client, q string) string {
	it, err := bq.Query(q).Read(ctx)
	if err != nil {
		return "error: " + err.Error()
	}
	var r struct {
		N int64  `bigquery:"n"`
		K string `bigquery:"k"`
	}
	if err := it.Next(&r); err != nil {
		return "error: " + err.Error()
	}
	return fmt.Sprintf("%d=%s", r.N, r.K)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedKafkaToBigtableYaml (#2266): Google's
// Kafka_To_Bigtable_Yaml (templates/provided-yaml/kafka-to-bigtable)
// reads a topic's JSON messages from a broker on a VM of the job's
// network, maps each to a Bigtable mutation with Python expressions
// (fields, Google's example's shape) and, windowed, writes them to the
// table. The fields include timestamp_micros: the parameter's help calls
// it optional, but Beam 2.78's Bigtable write (BigtableWriteSchemaTransform
// Provider's changeMutationInput, Row.getInt64) fails a SetCell without
// it, "Cannot find field timestamp_micros in schema", as it does on
// Google, whose workers run the same Beam code (2026-12-02).
func TestDataflowProvidedKafkaToBigtableYaml(t *testing.T) {
	e, _ := yamlEnv(t, "kbty", EnvBigtable, EnvCompute)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	table := "dfkafkabt" + e.suffix
	_, bt := bigtableTable(t, e.h, table)
	k := newKafkaBroker(t, ctx, e.h, e.project, "kafka-bty-"+e.suffix)
	k.topic(t, ctx, "orders")
	k.produce(t, ctx, "orders", [2]string{"", `{"fruit":"apple","qty":3}`}, [2]string{"", `{"fruit":"kiwi","qty":5}`})
	fields := `{"key": {"expression": "fruit.encode('utf-8')", "output_type": "bytes"}, "type": {"expression": "'SetCell'", "output_type": "string"}, ` +
		`"family_name": {"expression": "'info'", "output_type": "string"}, "column_qualifier": {"expression": "b'qty'", "output_type": "bytes"}, ` +
		`"value": {"expression": "str(qty).encode('utf-8')", "output_type": "bytes"}, "timestamp_micros": {"expression": "1000", "output_type": "integer"}}`
	id := launchProvidedFlex(t, ctx, e.c, e.project, "Kafka_To_Bigtable_Yaml", "provided-kafka-bty-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"bootstrapServers": k.Bootstrap, "topic": "orders", "format": "JSON", "schema": fruitJSONSchema, "language": "python", "fields": fields,
		"projectId": e.h.Project(), "instanceId": bigtableInstance, "tableId": table, "windowing": `{"type": "fixed", "size": "5s"}`})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "Kafka_To_Bigtable_Yaml", id)
	tbl := bt.Open(table)
	rows := func() string {
		var got []string
		err := tbl.ReadRows(ctx, bigtable.InfiniteRange(""), func(r bigtable.Row) bool {
			for _, c := range r["info"] {
				got = append(got, r.Key()+"="+string(c.Value))
			}
			return true
		})
		if err != nil {
			return "error: " + err.Error()
		}
		sort.Strings(got)
		return strings.Join(got, ",")
	}
	kafkaWait(t, ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5", 5*time.Minute, rows)
	k.produce(t, ctx, "orders", [2]string{"", `{"fruit":"plum","qty":7}`})
	kafkaWait(t, ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5,plum=7", 3*time.Minute, rows)
	endJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedMySQLToBigQueryYaml (#2266): Google's
// MySQL_To_BigQuery_Yaml (templates/provided-yaml/mysql-to-bigquery), a
// batch job launched through LaunchFlexTemplate, reads a Cloud SQL for
// MySQL table at the instance's private IP on the job's network (jdbcUrl,
// username, password, location the table) and appends its rows to the
// existing BigQuery table; readQuery's rows instead, in a second job.
func TestDataflowProvidedMySQLToBigQueryYaml(t *testing.T) {
	e, bq := yamlEnv(t, "mysqly")
	src := newMySQLSource(t, e.h, e.ctx, e.project, e.suffix)
	ds := "mysql_bqy_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if err := bq.Dataset(ds).Table("people").Create(e.ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "name", Type: bigquery.StringFieldType}, {Name: "age", Type: bigquery.IntegerFieldType}}}); err != nil {
		t.Fatal(err)
	}
	base := map[string]string{"jdbcUrl": "jdbc:mysql://" + src.privateIP + ":3306/orchard", "username": "root", "password": "Root-pass1",
		"table": e.project + ":" + ds + ".people"}
	params := func(kv ...string) map[string]string {
		p := map[string]string{}
		for k, v := range base {
			p[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			p[kv[i]] = kv[i+1]
		}
		return p
	}
	id := launchProvidedFlex(t, e.ctx, e.c, e.project, "MySQL_To_BigQuery_Yaml", "provided-mysqly-"+e.suffix, "gs://"+e.bucket+"/tmp", params("location", "people"))
	e.done(t, "MySQL_To_BigQuery_Yaml", id)
	q := fmt.Sprintf("SELECT name, age FROM `%s.%s.people` ORDER BY name, age", e.project, ds)
	if got := providedRows(t, e.ctx, bq, q); got != "Ada=36,Grace=45" {
		t.Fatalf("the table holds %q; want Ada=36,Grace=45", got)
	}
	id = launchProvidedFlex(t, e.ctx, e.c, e.project, "MySQL_To_BigQuery_Yaml", "provided-mysqly-q-"+e.suffix, "gs://"+e.bucket+"/tmp",
		params("readQuery", "SELECT name, age + 1 AS age FROM people WHERE age > 40"))
	e.done(t, "MySQL_To_BigQuery_Yaml", id)
	if got := providedRows(t, e.ctx, bq, q); got != "Ada=36,Grace=45,Grace=46" {
		t.Fatalf("after the query's job the table holds %q; want Ada=36,Grace=45,Grace=46", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestTerraformDataflowProvidedPostgreSQLToBigQueryYaml (#2266): a
// Terraform google_dataflow_flex_template_job of Google's
// PostgreSQL_to_BigQuery_Yaml (templates/provided-yaml/
// postgresql-to-bigquery) at Google's path copies a Cloud SQL for
// PostgreSQL table, read at the instance's private IP on the job's
// network (postgresTable), into the existing BigQuery table; the batch
// job ends DONE.
func TestTerraformDataflowProvidedPostgreSQLToBigQueryYaml(t *testing.T) {
	e, bq := yamlEnv(t, "pgy")
	src := newJDBCSource(t, e.h, e.ctx, e.project, e.suffix)
	ds := "pg_bqy_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if err := bq.Dataset(ds).Table("people").Create(e.ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "name", Type: bigquery.StringFieldType}, {Name: "age", Type: bigquery.IntegerFieldType}}}); err != nil {
		t.Fatal(err)
	}
	m := newTFModule(t)
	m.write(fmt.Sprintf(`
resource "google_dataflow_flex_template_job" "j" {
  project                 = %q
  region                  = "us-central1"
  name                    = %q
  container_spec_gcs_path = "gs://dataflow-templates-us-central1/latest/flex/PostgreSQL_to_BigQuery_Yaml"
  temp_location           = "gs://%s/tmp"
  on_delete               = "cancel"
  parameters = {
    jdbcUrl       = %q
    username      = "postgres"
    password      = %q
    postgresTable = "people"
    table         = %q
  }
}
output "id" {
  value = google_dataflow_flex_template_job.j.job_id
}
`, e.project, "tf-pgy-"+e.suffix, e.bucket, src.url(), pgRootPassword, e.project+":"+ds+".people"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	id := strings.TrimSpace(m.stdout("output", "-raw", "id"))
	e.done(t, "PostgreSQL_to_BigQuery_Yaml", id)
	q := fmt.Sprintf("SELECT name, age FROM `%s.%s.people` ORDER BY name", e.project, ds)
	if got := providedRows(t, e.ctx, bq, q); got != "Ada=36,Grace=45" {
		t.Fatalf("the table holds %q; want Ada=36,Grace=45", got)
	}
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
}
