//go:build compat

package compat

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/spanner"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// Google's Cdc_Data_Generator (#2256; module cdc-data-generator,
// v2/cdc-data-generator/README_Cdc_Data_Generator.md at the release built,
// read 2026-12-02) reads a sink database's schema and, every second,
// generates rows for each of its tables at insertQps, writing them through
// a keyed stateful DoFn that reads the schema as a side input
// (BatchAndWriteFn): the shape the local Flink runner left out of the job
// until FlinkStreamingPortablePipelineTranslator added such a stage's
// transformation to it (third_party/apache-beam/PROVENANCE.md).

// cdcGenWait is how long a test waits for the generated rows: the
// template's first ticks come once its schema side input is read and its
// job's stages run (about a minute on a laptop).
const cdcGenWait = 8 * time.Minute

// cdcGenLaunch launches Cdc_Data_Generator for sinkType with the sink
// options file object, at 2 inserts a second per table, and answers its
// job's ID.
func cdcGenLaunch(t *testing.T, e *providedEnv, sinkType, object string) string {
	t.Helper()
	id := launchFlexEnv(t, e.ctx, e.c, e.project, "Cdc_Data_Generator", "provided-cdcgen-"+e.suffix, "gs://"+e.bucket+"/tmp", nil,
		map[string]string{"sinkType": sinkType, "sinkOptions": "gs://" + e.bucket + "/" + object, "insertQps": "2", "maxParallelism": "4"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, e.ctx, e.c, e.project, "Cdc_Data_Generator", id)
	return id
}

// cdcGenRows waits until count answers at least want rows, failing with
// the job's messages after cdcGenWait.
func cdcGenRows(t *testing.T, e *providedEnv, id, what string, want int64, count func() (int64, error)) int64 {
	t.Helper()
	var n int64
	var err error
	for deadline := time.Now().Add(cdcGenWait); ; time.Sleep(5 * time.Second) {
		if n, err = count(); err == nil && n >= want {
			return n
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s holds %d rows (%v); want at least %d:\n%s", what, n, err, want, jobMessages(t, e.ctx, e.c, e.project, id))
		}
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedCdcDataGeneratorSpanner (#2256): Google's
// Cdc_Data_Generator with sinkType SPANNER and the sink options file
// {"projectId", "instanceId", "databaseId"} (its help text's) reads the
// Spanner database's table and keeps inserting generated rows into it
// while the streaming job runs; the job then cancels.
func TestDataflowProvidedCdcDataGeneratorSpanner(t *testing.T) {
	e := newProvidedEnv(t, "cdcsp", EnvSpanner)
	addr := e.h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	t.Setenv("SPANNER_DISABLE_BUILTIN_METRICS", "true")
	inst := "cdcsp-" + e.suffix
	db := spannerDatabase(t, e.ctx, addr, e.project, inst, "shop",
		"CREATE TABLE orders (id INT64 NOT NULL, note STRING(64), qty INT64) PRIMARY KEY (id)")
	sp, err := localclient.Spanner(e.ctx, db, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	b, err := json.Marshal(map[string]string{"projectId": e.project, "instanceId": inst, "databaseId": "shop"})
	if err != nil {
		t.Fatal(err)
	}
	e.put(t, "sink/spanner.json", string(b))
	id := cdcGenLaunch(t, e, "SPANNER", "sink/spanner.json")
	count := func() (int64, error) {
		var n int64
		err := sp.Single().Query(e.ctx, spanner.Statement{SQL: "SELECT COUNT(*) FROM orders"}).Do(func(r *spanner.Row) error { return r.Columns(&n) })
		return n, err
	}
	first := cdcGenRows(t, e, id, "the Spanner table orders", 4, count)
	// It keeps generating: more rows a few ticks later.
	cdcGenRows(t, e, id, "the Spanner table orders", first+4, count)
	endJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedCdcDataGeneratorMySQL (#2256): Google's
// Cdc_Data_Generator with sinkType MYSQL writes generated rows into a
// Cloud SQL for MySQL database at its private IP. Its sink options file is
// a JSON array of shards (logicalShardId, host, port, user, password,
// dbName), which the template reads with ShardFileReader at the release
// built, not the {"connectionUrl", ...} object its help text describes:
// Google's job reads the same file the same way.
func TestDataflowProvidedCdcDataGeneratorMySQL(t *testing.T) {
	e := newProvidedEnv(t, "cdcmy", EnvCloudSQL)
	src := newMySQLSource(t, e.h, e.ctx, e.project, e.suffix)
	for _, stmt := range []string{"CREATE DATABASE IF NOT EXISTS cdcgen",
		"CREATE TABLE IF NOT EXISTS cdcgen.orders (id BIGINT NOT NULL PRIMARY KEY, note VARCHAR(64), qty INT)", "DELETE FROM cdcgen.orders"} {
		eventually(t, stmt, func() error { _, err := src.db.ExecContext(e.ctx, stmt); return err })
	}
	b, err := json.Marshal([]map[string]string{{"logicalShardId": "shard1", "host": src.privateIP, "port": "3306", "user": "root",
		"password": "Root-pass1", "dbName": "cdcgen"}})
	if err != nil {
		t.Fatal(err)
	}
	e.put(t, "sink/shards.json", string(b))
	id := cdcGenLaunch(t, e, "MYSQL", "sink/shards.json")
	count := func() (int64, error) { return sqlCount(e.ctx, src.db, "cdcgen.orders") }
	first := cdcGenRows(t, e, id, "the MySQL table cdcgen.orders", 4, count)
	cdcGenRows(t, e, id, "the MySQL table cdcgen.orders", first+4, count)
	endJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// sqlCount answers table's row count.
func sqlCount(ctx context.Context, db *sql.DB, table string) (int64, error) {
	var s string
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&s); err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("count %q: %w", s, err)
	}
	return n, nil
}
