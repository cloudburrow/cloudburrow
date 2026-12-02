//go:build compat

package compat

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/spanner"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedKafkaToSpannerYaml (#2396): Google's
// Kafka_To_Spanner_Yaml (templates/provided-yaml/kafka-to-spanner, the
// release's KafkaToSpanner.yaml and KafkaToSpannerYamlIT, read
// 2026-12-02), launched through LaunchFlexTemplate at Google's path, reads
// a topic's JSON messages from a broker on a Compute Engine VM of the job's
// network and, in fixed windows, writes each as a row of the Spanner table
// with Beam's streaming SpannerIO write; a message produced while the job
// runs arrives too. The rows are read back with the official Spanner
// client. The write reads the database's schema once, in a stage fed by an
// Impulse that reads the dialect as a side input: until #2396 the local
// Flink runner never passed that stage's watermark on, so the schema's
// view never fired and the job wrote nothing.
func TestDataflowProvidedKafkaToSpannerYaml(t *testing.T) {
	e := newProvidedEnv(t, "ksy", EnvRun, EnvSpanner, EnvCompute)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	addr := e.h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	t.Setenv("SPANNER_DISABLE_BUILTIN_METRICS", "true")
	inst := "ksy-" + e.suffix
	// KafkaToSpannerYamlIT's table.
	db := spannerDatabase(t, ctx, addr, e.project, inst, "shop",
		"CREATE TABLE orders (id INT64 NOT NULL, name STRING(1024)) PRIMARY KEY (id)")
	sp, err := localclient.Spanner(ctx, db, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	k := newKafkaBroker(t, ctx, e.h, e.project, "kafka-ksy-"+e.suffix)
	k.topic(t, ctx, "orders")
	k.produce(t, ctx, "orders", [2]string{"11", `{"id": 11, "name": "Dataflow"}`}, [2]string{"12", `{"id": 12, "name": "Spanner"}`})

	id := launchProvidedFlex(t, ctx, e.c, e.project, "Kafka_To_Spanner_Yaml", "provided-kafka-spy-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"bootstrapServers": k.Bootstrap, "topic": "orders", "format": "JSON",
		"schema":    `{"type":"object","properties":{"id":{"type":"integer"},"name":{"type":"string"}}}`,
		"projectId": e.project, "instanceId": inst, "databaseId": "shop", "tableId": "orders",
		// windowing_options: fixed windows of size seconds (default 60).
		"size": "5"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "Kafka_To_Spanner_Yaml", id)
	rows := func() string {
		var got []string
		err := sp.Single().Query(ctx, spanner.Statement{SQL: "SELECT id, name FROM orders"}).Do(func(r *spanner.Row) error {
			var n int64
			var s spanner.NullString
			if err := r.Columns(&n, &s); err != nil {
				return err
			}
			got = append(got, fmt.Sprintf("%d=%s", n, s.StringVal))
			return nil
		})
		if err != nil {
			return "error: " + err.Error()
		}
		sort.Strings(got)
		return strings.Join(got, ",")
	}
	kafkaWait(t, ctx, e.c, e.project, id, "the Spanner table", "11=Dataflow,12=Spanner", 5*time.Minute, rows)
	k.produce(t, ctx, "orders", [2]string{"21", `{"id": 21, "name": "Kafka"}`})
	kafkaWait(t, ctx, e.c, e.project, id, "the Spanner table", "11=Dataflow,12=Spanner,21=Kafka", 3*time.Minute, rows)
	endJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}
