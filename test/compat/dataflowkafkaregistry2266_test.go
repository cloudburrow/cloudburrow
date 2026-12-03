//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
)

// A schema registry beside the Kafka broker for Google's Kafka templates'
// AVRO_CONFLUENT_WIRE_FORMAT messages with schemaFormat SCHEMA_REGISTRY
// (#2266 round 5): the templates read each message's schema by the ID
// its Confluent wire format carries (a zero byte, the ID's four bytes,
// the Avro binary record) from "the Confluent Schema Registry instance"
// at schemaRegistryConnectionUrl (templates/provided/kafka-to-bigquery,
// read 2026-12-02), with Confluent's client, which speaks the registry's
// REST API. Confluent's own Schema Registry is under the Confluent
// Community License, so the registry here is Apicurio Registry
// (Apache-2.0), whose ccompat API is that REST API, run from its own
// image's file system on the broker's VM, in memory.

// apicurioImage is the registry's image, pinned by its index digest
// (dependencies.json realTools.apicurioRegistry).
const apicurioImage = "docker.io/apicurio/apicurio-registry:3.1.2@sha256:b9cee57da3c87321a5e960b61a1a7d7bbb19a2faab3cc584feb87236a9b32bc1"

// schemaRegistry is a registry running on a broker's VM.
type schemaRegistry struct {
	// URL is the Confluent-compatible API at the VM's internal IP, which
	// the job's workers dial; base the same through the test's tunnel.
	URL, base string
	http      *http.Client
}

// newSchemaRegistry starts a registry on the broker's VM.
func newSchemaRegistry(t *testing.T, b *kafkaBroker) *schemaRegistry {
	t.Helper()
	v := b.vm
	root := imageRootfs(t, apicurioImage)
	env := "/usr/bin/env -i HOME=/home/default PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" +
		" JAVA_HOME=/usr/lib/jvm/jre JAVA_VERSION=17 JAVA_APP_DIR=/deployments JAVA_DATA_DIR=/deployments/data LANG=C.utf8" +
		" JBOSS_CONTAINER_OPENJDK_JRE_MODULE=/opt/jboss/container/openjdk/jre JBOSS_CONTAINER_JAVA_PROXY_MODULE=/opt/jboss/container/java/proxy" +
		" JBOSS_CONTAINER_JAVA_JVM_MODULE=/opt/jboss/container/java/jvm JBOSS_CONTAINER_UTIL_LOGGING_MODULE=/opt/jboss/container/util/logging/" +
		" JBOSS_CONTAINER_JAVA_RUN_MODULE=/opt/jboss/container/java/run JAVA_MAX_MEM_RATIO=20" +
		" 'JAVA_OPTIONS=-Dquarkus.http.host=0.0.0.0 -Djava.util.logging.manager=org.jboss.logmanager.LogManager'"
	v.script(t, "set -e; "+rootfsAt(root, "/opt/registry-root")+
		"; sudo systemd-run --unit registry --property=Restart=on-failure chroot --userspec=185:0 /opt/registry-root "+env+
		" /opt/jboss/container/java/run/run-java.sh"+
		"; for i in $(seq 1 180); do curl -sf http://127.0.0.1:8080/apis/ccompat/v7/subjects >/dev/null 2>&1 && echo REGISTRY-UP && exit 0; sleep 1; done"+
		"; sudo journalctl -u registry --no-pager | tail -40; exit 1",
		"REGISTRY-UP", root)
	local := freePort(t)
	v.tunnel(t, local, 8080)
	return &schemaRegistry{URL: "http://" + v.IP + ":8080/apis/ccompat/v7", base: fmt.Sprintf("http://127.0.0.1:%d/apis/ccompat/v7", local),
		http: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: vmDial, DisableKeepAlives: true}}}
}

// register registers an Avro schema under subject and answers its ID.
func (r *schemaRegistry) register(t *testing.T, ctx context.Context, subject, schema string) uint32 {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"schema": schema})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, r.base+"/subjects/"+subject+"/versions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/vnd.schemaregistry.v1+json")
	resp, err := r.http.Do(req)
	if err != nil {
		t.Fatalf("register %s: %v", subject, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out struct {
		ID uint32 `json:"id"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &out) != nil {
		t.Fatalf("register %s: %s: %s", subject, resp.Status, b)
	}
	return out.ID
}

// confluentAvro is a record in the Confluent wire format: the magic byte
// 0, the schema ID big-endian, and the record's Avro binary encoding,
// whose fields are given in order as strings and int64s.
func confluentAvro(id uint32, fields ...any) []byte {
	var b bytes.Buffer
	b.WriteByte(0)
	_ = binary.Write(&b, binary.BigEndian, id)
	long := func(n int64) {
		var buf [binary.MaxVarintLen64]byte
		b.Write(buf[:binary.PutVarint(buf[:], n)])
	}
	for _, f := range fields {
		switch v := f.(type) {
		case string:
			long(int64(len(v)))
			b.WriteString(v)
		case int64:
			long(v)
		}
	}
	return b.Bytes()
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedKafkaToBigQuerySchemaRegistry (#2266): Google's
// Kafka_to_BigQuery_Flex with messageFormat AVRO_CONFLUENT_WIRE_FORMAT and
// schemaFormat SCHEMA_REGISTRY reads Avro records of two schemas from one
// topic of a broker on a VM of the job's network, each schema fetched by
// its ID from a schema registry on that VM, and writes each schema's
// records to a table of outputDataset that it makes and names after the
// schema (its namespace and name, after bqTableNamePrefix).
func TestDataflowProvidedKafkaToBigQuerySchemaRegistry(t *testing.T) {
	e, bq := yamlEnv(t, "kreg", EnvCompute)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	ds := "kafka_reg_" + e.suffix
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	k := newKafkaBroker(t, ctx, e.h, e.project, "kafka-reg-"+e.suffix)
	reg := newSchemaRegistry(t, k)
	fruitID := reg.register(t, ctx, "orders-value",
		`{"type":"record","name":"Fruit","namespace":"shop","fields":[{"name":"fruit","type":"string"},{"name":"qty","type":"long"}]}`)
	vegID := reg.register(t, ctx, "orders-veg-value",
		`{"type":"record","name":"Veg","namespace":"shop","fields":[{"name":"veg","type":"string"}]}`)
	k.topic(t, ctx, "orders")
	produce := func(vals ...[]byte) {
		kv := make([][2]string, len(vals))
		for i, v := range vals {
			kv[i] = [2]string{"", string(v)}
		}
		k.produce(t, ctx, "orders", kv...)
	}
	produce(confluentAvro(fruitID, "apple", int64(3)), confluentAvro(fruitID, "kiwi", int64(5)), confluentAvro(vegID, "leek"))

	id := launchProvidedFlex(t, ctx, e.c, e.project, "Kafka_to_BigQuery_Flex", "provided-kafka-reg-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"readBootstrapServerAndTopic": k.Bootstrap + ";orders", "kafkaReadAuthenticationMode": "NONE", "kafkaReadOffset": "earliest",
		"messageFormat": "AVRO_CONFLUENT_WIRE_FORMAT", "schemaFormat": "SCHEMA_REGISTRY", "schemaRegistryConnectionUrl": reg.URL,
		"schemaRegistryAuthenticationMode": "NONE", "writeMode": "DYNAMIC_TABLE_NAMES", "outputProject": e.project, "outputDataset": ds,
		"bqTableNamePrefix": "kafka", "useBigQueryDLQ": "false"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "Kafka_to_BigQuery_Flex", id)
	fruitQ := fmt.Sprintf("SELECT fruit, qty FROM `%s.%s.kafka-shop-Fruit` ORDER BY fruit", e.project, ds)
	kafkaWait(t, ctx, e.c, e.project, id, "the table kafka-shop-Fruit", "apple=3,kiwi=5", 5*time.Minute, func() string { return providedRows(t, ctx, bq, fruitQ) })
	vegQ := fmt.Sprintf("SELECT veg, 'veg' FROM `%s.%s.kafka-shop-Veg`", e.project, ds)
	kafkaWait(t, ctx, e.c, e.project, id, "the table kafka-shop-Veg", "leek=veg", 2*time.Minute, func() string { return providedRows(t, ctx, bq, vegQ) })
	produce(confluentAvro(fruitID, "plum", int64(7)))
	kafkaWait(t, ctx, e.c, e.project, id, "the table kafka-shop-Fruit", "apple=3,kiwi=5,plum=7", 3*time.Minute, func() string { return providedRows(t, ctx, bq, fruitQ) })
	if s := strings.TrimSpace(jobMessages(t, ctx, e.c, e.project, id)); strings.Contains(s, "Unknown magic byte") {
		t.Errorf("the job's messages report bad records:\n%s", s)
	}
	endJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}
