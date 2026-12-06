//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
)

// The yaml module's Iceberg templates whose other end is a third party's
// server or a database (#2408): Google's Beam YAML templates
// (templates/provided-yaml, DataflowTemplates' yaml/ module at
// 2026-11-18-00_RC00, read 2026-12-03) Kafka_To_Iceberg_Yaml,
// MySQL_To_Iceberg_Yaml, PostgreSQL_To_Iceberg_Yaml, Iceberg_To_MySql_Yaml
// and Iceberg_To_PostgreSQL_Yaml, launched through LaunchFlexTemplate at
// gs://dataflow-templates-REGION/latest/flex/NAME and run by the
// pipeline-yaml launcher. Their Iceberg table is in a Hadoop catalog whose
// warehouse is in the instance's Cloud Storage (catalogProperties
// {"type": "hadoop", "warehouse": "gs://..."}, the templates' own
// example). Each test writes a table with one template and reads its rows
// back with another, through Beam's Iceberg read.

// icebergCatalog is a Hadoop catalog whose warehouse is in bucket.
func icebergCatalog(bucket string) string {
	return fmt.Sprintf(`{"type": "hadoop", "warehouse": "gs://%s/warehouse"}`, bucket)
}

// sqlRows answers query's (name, age) rows as name=age, comma-joined, or
// the error.
func sqlRows(ctx context.Context, db *sql.DB, query string) string {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return "error: " + err.Error()
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var name string
		var age int64
		if err := rows.Scan(&name, &age); err != nil {
			return "error: " + err.Error()
		}
		got = append(got, fmt.Sprintf("%s=%d", name, age))
	}
	if err := rows.Err(); err != nil {
		return "error: " + err.Error()
	}
	return strings.Join(got, ",")
}

// icebergSnapshot fails the test unless the Iceberg table ns/name of the
// bucket's warehouse has data files and a snapshot.
func icebergSnapshot(t *testing.T, e *providedEnv, table string) {
	t.Helper()
	dir := "warehouse/" + strings.ReplaceAll(table, ".", "/")
	if len(providedObjects(t, e, dir+"/data/")) == 0 || len(providedObjects(t, e, dir+"/metadata/snap-")) == 0 {
		t.Fatalf("the Iceberg table %s has no data files or snapshot: %v", table, providedObjects(t, e, dir+"/"))
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedMySQLIcebergYaml (#2408): Google's
// MySQL_To_Iceberg_Yaml (templates/provided-yaml/mysql-to-iceberg), a
// batch job, reads a Cloud SQL for MySQL table at the instance's private
// IP on the job's network (jdbcUrl, username, password, location) and
// writes its rows to an Iceberg table the job makes; then Google's
// Iceberg_To_MySql_Yaml (iceberg-to-mysql) reads the table back and
// writes its rows to another MySQL table (location), read with the
// official Go connector.
func TestDataflowProvidedMySQLIcebergYaml(t *testing.T) {
	e, _ := yamlEnv(t, "myicey")
	src := newMySQLSource(t, e.h, e.ctx, e.project, e.suffix)
	eventually(t, "create orchard.arrivals", func() error {
		_, err := src.db.ExecContext(e.ctx, "CREATE TABLE IF NOT EXISTS orchard.arrivals (name VARCHAR(64), age INT)")
		return err
	})
	catalog := icebergCatalog(e.bucket)
	jdbc := "jdbc:mysql://" + src.privateIP + ":3306/orchard"
	id := launchProvidedFlex(t, e.ctx, e.c, e.project, "MySQL_To_Iceberg_Yaml", "provided-my-icey-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"jdbcUrl": jdbc, "username": "root", "password": "Root-pass1", "location": "people",
		"table": "orchard.people", "catalogName": "lake", "catalogProperties": catalog})
	e.done(t, "MySQL_To_Iceberg_Yaml", id)
	icebergSnapshot(t, e, "orchard.people")

	id = launchProvidedFlex(t, e.ctx, e.c, e.project, "Iceberg_To_MySql_Yaml", "provided-ice-myy-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"table": "orchard.people", "catalogName": "lake", "catalogProperties": catalog,
		"jdbcUrl": jdbc, "username": "root", "password": "Root-pass1", "location": "arrivals"})
	e.done(t, "Iceberg_To_MySql_Yaml", id)
	if got := sqlRows(e.ctx, src.db, "SELECT name, age FROM orchard.arrivals ORDER BY name"); got != "Ada=36,Grace=45" {
		t.Errorf("after Iceberg_To_MySql_Yaml orchard.arrivals holds %q; want Ada=36,Grace=45", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPostgreSQLIcebergYaml (#2408): Google's
// PostgreSQL_To_Iceberg_Yaml (templates/provided-yaml/
// postgresql-to-iceberg), a batch job, reads a Cloud SQL for PostgreSQL
// table at the instance's private IP (postgresTable) and writes it to an
// Iceberg table; Google's Iceberg_To_PostgreSQL_Yaml
// (iceberg-to-postgresql) reads the rows the filter keeps back into
// another PostgreSQL table (postgresTable), read with the official Go
// connector.
func TestDataflowProvidedPostgreSQLIcebergYaml(t *testing.T) {
	e, _ := yamlEnv(t, "pgicey")
	src := newJDBCSource(t, e.h, e.ctx, e.project, e.suffix)
	catalog := icebergCatalog(e.bucket)
	id := launchProvidedFlex(t, e.ctx, e.c, e.project, "PostgreSQL_To_Iceberg_Yaml", "provided-pg-icey-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"jdbcUrl": src.url(), "username": "postgres", "password": pgRootPassword, "postgresTable": "people",
		"table": "census.people", "catalogName": "lake", "catalogProperties": catalog})
	e.done(t, "PostgreSQL_To_Iceberg_Yaml", id)
	icebergSnapshot(t, e, "census.people")

	id = launchProvidedFlex(t, e.ctx, e.c, e.project, "Iceberg_To_PostgreSQL_Yaml", "provided-ice-pgy-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"table": "census.people", "catalogName": "lake", "catalogProperties": catalog, "filter": "age > 40",
		"jdbcUrl": src.url(), "username": "postgres", "password": pgRootPassword, "postgresTable": "arrivals"})
	e.done(t, "Iceberg_To_PostgreSQL_Yaml", id)
	if got := sqlRows(e.ctx, src.db, "SELECT name, age FROM arrivals ORDER BY name"); got != "Grace=45" {
		t.Errorf("after Iceberg_To_PostgreSQL_Yaml arrivals holds %q; want Grace=45 (the filter age > 40)", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedKafkaToIcebergYaml (#2408): Google's
// Kafka_To_Iceberg_Yaml (templates/provided-yaml/kafka-to-iceberg), a
// streaming job, reads a topic's JSON messages from a broker on a Compute
// Engine VM of the job's network (bootstrapServers its internal IP) and
// writes them to an Iceberg table, committing a snapshot every
// triggeringFrequencySeconds; a message produced while the job runs is
// written too. Google's Iceberg_To_Bigtable_Yaml then reads the table
// back into Bigtable, read with the official Go client.
func TestDataflowProvidedKafkaToIcebergYaml(t *testing.T) {
	e, _ := yamlEnv(t, "kicey", EnvBigtable, EnvCompute)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	k := newKafkaBroker(t, ctx, e.h, e.project, "kafka-icey-"+e.suffix)
	k.topic(t, ctx, "orders")
	k.produce(t, ctx, "orders", [2]string{"", `{"fruit":"apple","qty":3}`}, [2]string{"", `{"fruit":"kiwi","qty":5}`})
	catalog := icebergCatalog(e.bucket)
	id := launchProvidedFlex(t, ctx, e.c, e.project, "Kafka_To_Iceberg_Yaml", "provided-kafka-icey-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"bootstrapServers": k.Bootstrap, "topic": "orders", "format": "JSON", "schema": fruitJSONSchema,
		"table": "shop.orders", "catalogName": "lake", "catalogProperties": catalog, "triggeringFrequencySeconds": "5"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "Kafka_To_Iceberg_Yaml", id)
	snaps := func() int { return len(providedObjects(t, e, "warehouse/shop/orders/metadata/snap-")) }
	kafkaWait(t, ctx, e.c, e.project, id, "the Iceberg table's first snapshot", "found", 6*time.Minute, func() string {
		if snaps() > 0 {
			return "found"
		}
		time.Sleep(5 * time.Second)
		return "none"
	})
	first := snaps()
	k.produce(t, ctx, "orders", [2]string{"", `{"fruit":"plum","qty":7}`})
	kafkaWait(t, ctx, e.c, e.project, id, "the Iceberg table's next snapshot", "found", 3*time.Minute, func() string {
		if snaps() > first {
			return "found"
		}
		time.Sleep(5 * time.Second)
		return "none"
	})
	endJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)

	table := "dfkice" + e.suffix
	_, bt := bigtableTable(t, e.h, table)
	fields := `{"key": {"expression": "fruit.encode('utf-8')", "output_type": "bytes"}, "type": {"expression": "'SetCell'", "output_type": "string"}, ` +
		`"family_name": {"expression": "'info'", "output_type": "string"}, "column_qualifier": {"expression": "b'qty'", "output_type": "bytes"}, ` +
		`"value": {"expression": "str(qty).encode('utf-8')", "output_type": "bytes"}, "timestamp_micros": {"expression": "1000", "output_type": "integer"}}`
	id = launchProvidedFlex(t, ctx, e.c, e.project, "Iceberg_To_Bigtable_Yaml", "provided-kice-bty-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"table": "shop.orders", "catalogName": "lake", "catalogProperties": catalog, "language": "python", "fields": fields,
		"projectId": e.h.Project(), "instanceId": bigtableInstance, "tableId": table, "errorPath": "gs://" + e.bucket + "/errors/kice"})
	e.done(t, "Iceberg_To_Bigtable_Yaml", id)
	if got := bigtableRows(ctx, bt, table); got != "apple=3,kiwi=5,plum=7" {
		t.Errorf("the Iceberg table, read into Bigtable, holds %q; want apple=3,kiwi=5,plum=7", got)
	}
}
