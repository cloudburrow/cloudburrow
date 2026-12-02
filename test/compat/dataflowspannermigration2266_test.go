//go:build compat

package compat

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/spanner"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// Google's Spanner migration templates (#2266 round 4), against the
// instance's Cloud SQL and Spanner:
//   - Sourcedb_to_Spanner_Flex (module sourcedb-to-spanner,
//     templates/provided/sourcedb-to-spanner, read 2026-12-01) copies the
//     tables of a MySQL or PostgreSQL database, read through JDBC at the
//     private IP its shard configuration file names, into the Spanner
//     database's tables of the same names, and can also write the rows
//     it read as Avro files (gcsOutputDirectory);
//   - Avro_to_Spanner_Data_Validator (module gcs-spanner-dv) compares
//     those Avro files with the Spanner database and writes its report
//     to BigQuery;
//   - Spanner_to_SourceDb (module spanner-to-sourcedb) replicates a
//     Spanner database's change stream back into the MySQL source
//     (reverse replication), keeping its own shadow tables in a metadata
//     database.
// (Cdc_Data_Generator, of the same family: dataflowcdcgen2256_test.go.)
// Each wants workers of at least 4 vCPUs (machineType), as Google's
// guide says, which the launch environment gives.

// migrationMachineType is the launch's worker machine type: Sourcedb to
// Spanner and Spanner to SourceDb refuse fewer than 4 vCPUs.
const migrationMachineType = "n2-standard-4"

// launchFlexEnv launches the Google-provided Flex Template name from
// Google's path with the launch environment env (its temp location set
// to temp), and answers its job's ID.
func launchFlexEnv(t *testing.T, ctx context.Context, c dataflowClients, project, name, job, temp string, env *dataflowpb.FlexTemplateRuntimeEnvironment, p map[string]string) string {
	t.Helper()
	if env == nil {
		env = &dataflowpb.FlexTemplateRuntimeEnvironment{}
	}
	env.TempLocation = temp
	resp, err := c.flex.LaunchFlexTemplate(ctx, &dataflowpb.LaunchFlexTemplateRequest{ProjectId: project, Location: "us-central1",
		LaunchParameter: &dataflowpb.LaunchFlexTemplateParameter{JobName: job,
			Template:    &dataflowpb.LaunchFlexTemplateParameter_ContainerSpecGcsPath{ContainerSpecGcsPath: "gs://dataflow-templates-us-central1/latest/flex/" + name},
			Parameters:  p,
			Environment: env}})
	if err != nil {
		t.Fatalf("LaunchFlexTemplate(%s): %v", name, err)
	}
	return resp.GetJob().GetId()
}

// shardConfig is a JDBC shard configuration file of one shard (the
// sourcedb-to-spanner template's sourceConfigURL), as JSON.
func shardConfig(t *testing.T, host, port, user, password, db, namespace string) string {
	t.Helper()
	s := map[string]string{"logicalShardId": "shard1", "host": host, "port": port, "user": user, "password": password, "dbName": db}
	if namespace != "" {
		s["namespace"] = namespace
	}
	b, err := json.Marshal(map[string]any{"shardConfigs": []map[string]string{s}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// spannerSingers answers the Spanner table singers' rows, id=name, in
// id order, or the error.
func spannerSingers(ctx context.Context, sp *spanner.Client, table string) string {
	var got []string
	err := sp.Single().Query(ctx, spanner.Statement{SQL: "SELECT id, name FROM " + table + " ORDER BY id"}).Do(func(r *spanner.Row) error {
		var id int64
		var name spanner.NullString
		if err := r.Columns(&id, &name); err != nil {
			return err
		}
		got = append(got, fmt.Sprintf("%d=%s", id, name.StringVal))
		return nil
	})
	if err != nil {
		return "error: " + err.Error()
	}
	return strings.Join(got, ",")
}

// sqlSingers answers a source table's rows, id=name, in id order.
func sqlSingers(ctx context.Context, db *sql.DB, table string) string {
	rows, err := db.QueryContext(ctx, "SELECT id, name FROM "+table+" ORDER BY id")
	if err != nil {
		return "error: " + err.Error()
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id int64
		var name sql.NullString
		if err := rows.Scan(&id, &name); err != nil {
			return "error: " + err.Error()
		}
		got = append(got, fmt.Sprintf("%d=%s", id, name.String))
	}
	return strings.Join(got, ",")
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedSourceDbToSpannerMySQL (#2266): Google's
// Sourcedb_to_Spanner_Flex, launched at Google's path on workers of 4
// vCPUs, copies a Cloud SQL for MySQL database's table (read at its
// private IP, as the shard configuration file in Cloud Storage gives it)
// into the Spanner table of its name, and writes the rows it read as
// Avro files under gcsOutputDirectory. Then Google's
// Avro_to_Spanner_Data_Validator compares those files with the Spanner
// database and reports in BigQuery: every row matched, none mismatched.
// A launch on workers of 2 vCPUs fails, as Google's does.
func TestDataflowProvidedSourceDbToSpannerMySQL(t *testing.T) {
	e := newProvidedEnv(t, "s2sp", EnvBigQuery, EnvSpanner)
	bq, bqp := bigqueryClient(t, e.h)
	e.project = bqp
	addr := e.h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	t.Setenv("SPANNER_DISABLE_BUILTIN_METRICS", "true")
	src := newMySQLSource(t, e.h, e.ctx, e.project, e.suffix)
	for _, stmt := range []string{"CREATE TABLE IF NOT EXISTS orchard.singers (id INT NOT NULL PRIMARY KEY, name VARCHAR(64), born DATE)",
		"DELETE FROM orchard.singers", "INSERT INTO orchard.singers VALUES (1, 'Ada', '1815-12-10'), (2, 'Grace', '1906-12-09'), (3, NULL, NULL)"} {
		eventually(t, stmt, func() error { _, err := src.db.ExecContext(e.ctx, stmt); return err })
	}
	inst := "s2sp-" + e.suffix
	db := spannerDatabase(t, e.ctx, addr, e.project, inst, "orchard",
		"CREATE TABLE singers (id INT64 NOT NULL, name STRING(64), born DATE) PRIMARY KEY (id)")
	sp, err := localclient.Spanner(e.ctx, db, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	e.put(t, "source/shards.json", shardConfig(t, src.privateIP, "3306", "root", "Root-pass1", "orchard", ""))
	params := map[string]string{"sourceConfigURL": "gs://" + e.bucket + "/source/shards.json", "instanceId": inst, "databaseId": "orchard",
		"projectId": e.project, "outputDirectory": "gs://" + e.bucket + "/out", "gcsOutputDirectory": "gs://" + e.bucket + "/avro"}

	t.Run("refuses 2 vCPUs", func(t *testing.T) {
		id := launchFlexEnv(t, e.ctx, e.c, e.project, "Sourcedb_to_Spanner_Flex", "provided-s2sp-small-"+e.suffix, "gs://"+e.bucket+"/tmp",
			&dataflowpb.FlexTemplateRuntimeEnvironment{MachineType: "n2-standard-2"}, params)
		j := waitDataflowJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_DONE, dataflowpb.JobState_JOB_STATE_FAILED)
		if msgs := jobMessages(t, e.ctx, e.c, e.project, id); j.CurrentState != dataflowpb.JobState_JOB_STATE_FAILED || !strings.Contains(msgs, "has 2 vCPUs. Minimum allowed is 4") {
			t.Fatalf("a launch on n2-standard-2 is %s:\n%s", j.CurrentState, msgs)
		}
	})

	id := launchFlexEnv(t, e.ctx, e.c, e.project, "Sourcedb_to_Spanner_Flex", "provided-s2sp-"+e.suffix, "gs://"+e.bucket+"/tmp",
		&dataflowpb.FlexTemplateRuntimeEnvironment{MachineType: migrationMachineType}, params)
	e.done(t, "Sourcedb_to_Spanner_Flex", id)
	if got := spannerSingers(e.ctx, sp, "singers"); got != "1=Ada,2=Grace,3=" {
		t.Fatalf("the Spanner table singers holds %q; want 1=Ada,2=Grace,3=", got)
	}
	var born spanner.NullDate
	if err := sp.Single().Query(e.ctx, spanner.Statement{SQL: "SELECT born FROM singers WHERE id = 2"}).Do(func(r *spanner.Row) error { return r.Columns(&born) }); err != nil || born.String() != "1906-12-09" {
		t.Fatalf("Grace's born is %v (%v); want 1906-12-09", born, err)
	}
	if files := readPrefix(t, e.ctx, e.sc, e.bucket, "avro/"); len(files) == 0 {
		t.Fatalf("gcsOutputDirectory holds no Avro files")
	}

	t.Run("Avro_to_Spanner_Data_Validator", func(t *testing.T) {
		ds := "s2sp_dv_" + e.suffix
		if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
		id := launchFlexEnv(t, e.ctx, e.c, e.project, "Avro_to_Spanner_Data_Validator", "provided-dv-"+e.suffix, "gs://"+e.bucket+"/tmp", nil,
			map[string]string{"gcsInputDirectory": "gs://" + e.bucket + "/avro", "projectId": e.project, "instanceId": inst,
				"databaseId": "orchard", "bigQueryDataset": ds, "runId": "run1"})
		e.done(t, "Avro_to_Spanner_Data_Validator", id)
		got := dvRows(t, e.ctx, bq, "SELECT table_name, CONCAT(status, '/', CAST(source_row_count AS STRING), '/', CAST(destination_row_count AS STRING), '/', "+
			"CAST(matched_row_count AS STRING), '/', CAST(mismatch_row_count AS STRING)) FROM `"+bqp+"."+ds+".TableValidationStats` WHERE run_id = 'run1'")
		if !strings.Contains(got, "singers=") || !strings.Contains(got, "/3/3/3/0") {
			t.Fatalf("TableValidationStats holds %q; want singers with 3 source, 3 destination, 3 matched and 0 mismatched rows", got)
		}
	})
}

// dvRows is providedRows with each failure's error.
func dvRows(t *testing.T, ctx context.Context, bq *bigquery.Client, q string) string {
	t.Helper()
	got := providedRows(t, ctx, bq, q)
	if got == "" {
		if _, err := bq.Query(q).Read(ctx); err != nil {
			return "error: " + err.Error()
		}
	}
	return got
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedSourceDbToSpannerPostgres (#2266): `gcloud
// dataflow flex-template run` of Google's Sourcedb_to_Spanner_Flex with
// sourceDbDialect POSTGRESQL copies a Cloud SQL for PostgreSQL table
// (namespace public of the shard configuration) into Spanner.
func TestGcloudDataflowProvidedSourceDbToSpannerPostgres(t *testing.T) {
	e := newProvidedEnv(t, "pg2sp", EnvBigQuery, EnvSpanner, EnvCloudSQL)
	_, bqp := bigqueryClient(t, e.h)
	e.project = bqp
	addr := e.h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	t.Setenv("SPANNER_DISABLE_BUILTIN_METRICS", "true")
	src := newJDBCSource(t, e.h, e.ctx, e.project, e.suffix)
	eventually(t, "create singers", func() error {
		_, err := src.db.ExecContext(e.ctx, "CREATE TABLE IF NOT EXISTS singers (id BIGINT PRIMARY KEY, name TEXT); TRUNCATE singers; "+
			"INSERT INTO singers VALUES (1, 'Ada'), (2, 'Grace')")
		return err
	})
	inst := "pg2sp-" + e.suffix
	db := spannerDatabase(t, e.ctx, addr, e.project, inst, "orchard", "CREATE TABLE singers (id INT64 NOT NULL, name STRING(MAX)) PRIMARY KEY (id)")
	sp, err := localclient.Spanner(e.ctx, db, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	e.put(t, "source/shards.json", shardConfig(t, src.privateIP, "5432", "postgres", pgRootPassword, "postgres", "public"))
	gc := gcloudDataflow(t, e.h, e.project)
	out, err := gc("dataflow", "flex-template", "run", "provided-pg2sp-"+e.suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/Sourcedb_to_Spanner_Flex",
		"--temp-location=gs://"+e.bucket+"/tmp", "--worker-machine-type="+migrationMachineType,
		"--parameters=sourceDbDialect=POSTGRESQL,jdbcDriverClassName=org.postgresql.Driver,sourceConfigURL=gs://"+e.bucket+"/source/shards.json,instanceId="+inst+
			",databaseId=orchard,projectId="+e.project+",outputDirectory=gs://"+e.bucket+"/out",
		"--format=value(job.id)")
	if err != nil {
		t.Fatalf("gcloud dataflow flex-template run: %v\n%s", err, out)
	}
	e.done(t, "Sourcedb_to_Spanner_Flex", strings.TrimSpace(out))
	if got := spannerSingers(e.ctx, sp, "singers"); got != "1=Ada,2=Grace" {
		t.Fatalf("the Spanner table singers holds %q; want 1=Ada,2=Grace", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedSpannerToSourceDb (#2266): Google's
// Spanner_to_SourceDb reads a Spanner database's change stream (FOR ALL,
// NEW_ROW, allow_txn_exclusion, as its guide has it) and applies each
// change to the Cloud SQL for MySQL source at its private IP, as the
// shards file gives it: an insert, an update and a delete made in Spanner
// while the job runs reach the MySQL table.
func TestDataflowProvidedSpannerToSourceDb(t *testing.T) {
	e := newProvidedEnv(t, "sp2src", EnvBigQuery, EnvSpanner)
	_, bqp := bigqueryClient(t, e.h)
	e.project = bqp
	addr := e.h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	t.Setenv("SPANNER_DISABLE_BUILTIN_METRICS", "true")
	src := newMySQLSource(t, e.h, e.ctx, e.project, e.suffix)
	for _, stmt := range []string{"CREATE TABLE IF NOT EXISTS orchard.singers (id BIGINT NOT NULL PRIMARY KEY, name VARCHAR(64))",
		"DELETE FROM orchard.singers", "INSERT INTO orchard.singers VALUES (9, 'Nobody')"} {
		eventually(t, stmt, func() error { _, err := src.db.ExecContext(e.ctx, stmt); return err })
	}
	inst := "sp2src-" + e.suffix
	db := spannerDatabase(t, e.ctx, addr, e.project, inst, "orchard", "CREATE TABLE singers (id INT64 NOT NULL, name STRING(64)) PRIMARY KEY (id)")
	spannerDDL(t, e.ctx, addr, db, "CREATE CHANGE STREAM allstream FOR ALL OPTIONS (value_capture_type = 'NEW_ROW', retention_period = '7d', allow_txn_exclusion = true)")
	spannerEmptyDatabase(t, e.ctx, addr, e.project, inst, "orchardmeta")
	sp, err := localclient.Spanner(e.ctx, db, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	// The shards file is Sourcedb_to_Spanner's source configuration
	// ({"shardConfigs": [...]}, SourceConfigParser at the release built).
	e.put(t, "source/shards.json", shardConfig(t, src.privateIP, "3306", "root", "Root-pass1", "orchard", ""))
	id := launchFlexEnv(t, e.ctx, e.c, e.project, "Spanner_to_SourceDb", "provided-sp2src-"+e.suffix, "gs://"+e.bucket+"/tmp",
		&dataflowpb.FlexTemplateRuntimeEnvironment{MachineType: migrationMachineType},
		map[string]string{"changeStreamName": "allstream", "instanceId": inst, "databaseId": "orchard", "spannerProjectId": e.project,
			"metadataInstance": inst, "metadataDatabase": "orchardmeta", "sourceShardsFilePath": "gs://" + e.bucket + "/source/shards.json",
			"deadLetterQueueDirectory": "gs://" + e.bucket + "/dlq"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, e.ctx, e.c, e.project, "Spanner_to_SourceDb", id)
	for _, m := range [][]*spanner.Mutation{
		{spanner.Insert("singers", []string{"id", "name"}, []any{1, "Ada"}), spanner.Insert("singers", []string{"id", "name"}, []any{2, "Grace"})},
		{spanner.Update("singers", []string{"id", "name"}, []any{2, "Grace Hopper"})},
		{spanner.Insert("singers", []string{"id", "name"}, []any{9, "Nobody"})},
		{spanner.Delete("singers", spanner.Key{9})}} {
		if _, err := sp.Apply(e.ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	kafkaWait(t, e.ctx, e.c, e.project, id, "the MySQL table orchard.singers", "1=Ada,2=Grace Hopper", 8*time.Minute,
		func() string { return sqlSingers(e.ctx, src.db, "orchard.singers") })
	endJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}
