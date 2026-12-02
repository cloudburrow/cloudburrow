//go:build compat

package compat

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
)

// Google's Managed I/O to Managed I/O template (#2266 round 4):
// Managed_IO_to_Managed_IO, of module managed-io-to-managed-io
// (its README and sources at the release built, read 2026-12-01), reads
// with one of Beam's Managed I/O connectors (ICEBERG, ICEBERG_CDC, KAFKA,
// BIGQUERY) and writes with another (ICEBERG, KAFKA, BIGQUERY), each
// configured by a JSON object of the connector's own configuration
// (beam.apache.org/documentation/io/managed-io). A KAFKA or ICEBERG_CDC
// source makes the job streaming; the others are batch.

// managedConfig is cfg as the template's JSON configuration parameter.
func managedConfig(t *testing.T, cfg map[string]any) string {
	t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedManagedIOBigQueryToBigQuery (#2266): Google's
// Managed_IO_to_Managed_IO, launched at Google's path, reads a BigQuery
// table with the BIGQUERY Managed I/O source (the Storage Read API) and
// writes its rows into a new BigQuery table with the BIGQUERY sink, in a
// batch job that ends DONE.
func TestDataflowProvidedManagedIOBigQueryToBigQuery(t *testing.T) {
	e := newProvidedEnv(t, "mio", EnvBigQuery)
	bq, bqp := bigqueryClient(t, e.h)
	e.project = bqp
	ds := "managed_io_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(t.Context()) })
	if _, err := bq.Query(fmt.Sprintf("CREATE TABLE `%s.%s.people` AS SELECT 'Ada' AS name, 36 AS age UNION ALL SELECT 'Grace', 45", bqp, ds)).Read(e.ctx); err != nil {
		t.Fatal(err)
	}
	waitTableRows(t, e, bq, ds, "people", 2)
	id := launchProvidedFlex(t, e.ctx, e.c, e.project, "Managed_IO_to_Managed_IO", "provided-mio-bq-"+e.suffix, "gs://"+e.bucket+"/tmp",
		map[string]string{
			"sourceConnectorType": "BIGQUERY", "sourceConfig": managedConfig(t, map[string]any{"table": bqp + "." + ds + ".people"}),
			"sinkConnectorType": "BIGQUERY", "sinkConfig": managedConfig(t, map[string]any{"table": bqp + ":" + ds + ".copy"})})
	e.done(t, "Managed_IO_to_Managed_IO", id)
	if got := providedRows(t, e.ctx, bq, "SELECT name, age FROM `"+bqp+"."+ds+".copy` ORDER BY name"); got != "Ada=36,Grace=45" {
		t.Fatalf("the table copy holds %q; want Ada=36,Grace=45", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedManagedIOBigQueryQuery (#2266): the BIGQUERY
// source reads a query's rows (Beam's BigQueryIO learns their schema from
// the query's dry run, statistics.query.schema) and the BIGQUERY sink
// writes them to a new table.
func TestDataflowProvidedManagedIOBigQueryQuery(t *testing.T) {
	e := newProvidedEnv(t, "mioq", EnvBigQuery)
	bq, bqp := bigqueryClient(t, e.h)
	e.project = bqp
	ds := "managed_io_q_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(t.Context()) })
	if _, err := bq.Query(fmt.Sprintf("CREATE TABLE `%s.%s.people` AS SELECT 'Ada' AS name, 36 AS age UNION ALL SELECT 'Grace', 45 UNION ALL SELECT 'Alan', 41", bqp, ds)).Read(e.ctx); err != nil {
		t.Fatal(err)
	}
	waitTableRows(t, e, bq, ds, "people", 3)
	id := launchProvidedFlex(t, e.ctx, e.c, e.project, "Managed_IO_to_Managed_IO", "provided-mio-q-"+e.suffix, "gs://"+e.bucket+"/tmp",
		map[string]string{
			"sourceConnectorType": "BIGQUERY", "sourceConfig": managedConfig(t, map[string]any{"query": "SELECT name, age + 1 AS age FROM `" + bqp + "." + ds + ".people` WHERE age > 40"}),
			"sinkConnectorType": "BIGQUERY", "sinkConfig": managedConfig(t, map[string]any{"table": bqp + ":" + ds + ".older"})})
	e.done(t, "Managed_IO_to_Managed_IO", id)
	if got := providedRows(t, e.ctx, bq, "SELECT name, age FROM `"+bqp+"."+ds+".older` ORDER BY name"); got != "Alan=42,Grace=46" {
		t.Fatalf("the table older holds %q; want Alan=42,Grace=46", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedManagedIOConnectorsNotBuilt (#2266): the template's
// module, at the release built (2026-11-18-00_RC00), brings Beam's
// Managed I/O and, through its common module, BigQuery's I/O, but neither
// Beam's Kafka I/O nor its Iceberg I/O (managed-io-to-managed-io/pom.xml);
// so a KAFKA or ICEBERG source or sink fails the launch, before any job
// runs, with Beam's error that no transform of the connector's identifier
// is on the classpath, as the image built from the same module does
// (gaps.md, UNVERIFIED against Google's image: re-read 2026-12-01,
// https://github.com/GoogleCloudPlatform/DataflowTemplates/blob/2026-11-18-00_RC00/v2/managed-io-to-managed-io/README_Managed_IO_to_Managed_IO.md).
func TestDataflowProvidedManagedIOConnectorsNotBuilt(t *testing.T) {
	e := newProvidedEnv(t, "mion", EnvBigQuery)
	bq, bqp := bigqueryClient(t, e.h)
	e.project = bqp
	ds := "managed_io_n_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(t.Context()) })
	if _, err := bq.Query(fmt.Sprintf("CREATE TABLE `%s.%s.people` AS SELECT 'Ada' AS name", bqp, ds)).Read(e.ctx); err != nil {
		t.Fatal(err)
	}
	waitTableRows(t, e, bq, ds, "people", 1)
	for _, c := range []struct{ name, src, srcConf, sink, sinkConf, urn string }{
		{"kafka-source", "KAFKA", `{"bootstrap_servers":"10.0.0.9:9092","topic":"t","format":"JSON","schema":"{\"type\":\"object\"}"}`,
			"BIGQUERY", `{"table":"` + bqp + `:none.none"}`, "beam:schematransform:org.apache.beam:kafka_read:v1"},
		{"kafka-sink", "BIGQUERY", `{"table":"` + bqp + `.` + ds + `.people"}`, "KAFKA", `{"bootstrap_servers":"10.0.0.9:9092","topic":"t","format":"JSON"}`,
			"beam:schematransform:org.apache.beam:kafka_write:v1"},
		{"iceberg-source", "ICEBERG", `{"table":"db.t","catalog_name":"c","catalog_properties":{"warehouse":"gs://` + e.bucket + `/wh","type":"hadoop"}}`,
			"BIGQUERY", `{"table":"` + bqp + `:none.none"}`, "beam:schematransform:org.apache.beam:iceberg_read:v1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := launchProvidedFlex(t, e.ctx, e.c, e.project, "Managed_IO_to_Managed_IO", "provided-mion-"+c.name+"-"+e.suffix, "gs://"+e.bucket+"/tmp",
				map[string]string{"sourceConnectorType": c.src, "sourceConfig": c.srcConf, "sinkConnectorType": c.sink, "sinkConfig": c.sinkConf})
			j := waitDataflowJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_DONE, dataflowpb.JobState_JOB_STATE_FAILED)
			msgs := jobMessages(t, e.ctx, e.c, e.project, id)
			if j.CurrentState != dataflowpb.JobState_JOB_STATE_FAILED || !strings.Contains(msgs, "Could not find a transform with the identifier "+c.urn) {
				t.Fatalf("the job is %s; want FAILED naming %s:\n%s", j.CurrentState, c.urn, msgs)
			}
		})
	}
}

// waitTableRows waits until BigQuery's table ds.name has n rows.
func waitTableRows(t *testing.T, e *providedEnv, bq *bigquery.Client, ds, name string, n uint64) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		md, err := bq.Dataset(ds).Table(name).Metadata(e.ctx)
		if err == nil && md.NumRows == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the table %s: %v", name, err)
		}
	}
}
