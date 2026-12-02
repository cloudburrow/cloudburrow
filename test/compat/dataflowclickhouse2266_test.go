//go:build compat

package compat

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// ClickHouse for Google's ClickHouse templates (#2266): BigQuery_to_ClickHouse
// and PubSub_to_ClickHouse, of module googlecloud-to-clickhouse, write to
// a ClickHouse server their workers reach (templates/provided/
// bigquery-to-clickhouse, read 2026-12-01): here a VM on the job's
// network, at its internal IP. The server is ClickHouse's own image
// (clickhouse/clickhouse-server, Apache-2.0): its statically linked
// binary and configuration (which listens on every address) are copied
// into the debian-12 VM and run there, with a user dataflow of its own.
// The test queries it through its HTTP interface over an SSH tunnel.

// clickhouseImage is the server's image, pinned by its index digest
// (dependencies.json realTools.clickhouseServer).
const clickhouseImage = "docker.io/clickhouse/clickhouse-server:25.8.33.6@sha256:0152dd511befe6a2c2ef53e930726179669b08116da78500b37c51c96ff5ee77"

// clickhouseUser is the server's user for the jobs and the test, and
// clickhousePassword its password.
const (
	clickhouseUser     = "dataflow"
	clickhousePassword = "cb-dataflow-2266"
)

// clickhouse is a running server on a VM.
type clickhouse struct {
	// IP is the VM's internal IP; the jobs reach the server's HTTP
	// interface at IP:8123.
	IP   string
	rest *http.Client
	base string
}

// newClickHouse starts a server on a new debian-12 VM named vm.
func newClickHouse(t *testing.T, ctx context.Context, h *Harness, project, vm string) *clickhouse {
	t.Helper()
	v := newVMServer(t, ctx, h, project, vm)
	bin := imageArchive(t, clickhouseImage, "/usr/bin/clickhouse")
	conf := imageArchive(t, clickhouseImage, "/etc/clickhouse-server")
	users := "<clickhouse><users><" + clickhouseUser + "><password>" + clickhousePassword + "</password><networks><ip>::/0</ip></networks>" +
		"<profile>default</profile><quota>default</quota><access_management>1</access_management></" + clickhouseUser + "></users></clickhouse>"
	v.script(t, "set -e; "+untarTo(bin, "/opt/clickhouse")+"; "+untarTo(conf, "/etc")+
		"; printf '%s' '"+users+"' | sudo tee /etc/clickhouse-server/users.d/dataflow.xml >/dev/null"+
		"; sudo mkdir -p /var/lib/clickhouse /var/log/clickhouse-server"+
		"; sudo systemd-run --unit clickhouse --property=Restart=on-failure --property=LimitNOFILE=262144"+
		" /opt/clickhouse/clickhouse server --config-file=/etc/clickhouse-server/config.xml"+
		"; for i in $(seq 1 120); do curl -sf http://127.0.0.1:8123/ping >/dev/null 2>&1 && echo CH-UP && exit 0; sleep 1; done"+
		"; sudo journalctl -u clickhouse --no-pager | tail -40; sudo tail -40 /var/log/clickhouse-server/clickhouse-server.err.log; exit 1",
		"CH-UP", bin, conf)
	local := freePort(t)
	v.tunnel(t, local, 8123)
	return &clickhouse{IP: v.IP, base: fmt.Sprintf("http://127.0.0.1:%d/", local),
		rest: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: vmDial, DisableKeepAlives: true}}}
}

// query runs sql as the user and answers its result's text (TSV), or the
// error.
func (c *clickhouse) query(ctx context.Context, sql string) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.base, strings.NewReader(sql))
	req.Header.Set("X-ClickHouse-User", clickhouseUser)
	req.Header.Set("X-ClickHouse-Key", clickhousePassword)
	resp, err := c.rest.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", resp.Status, b)
	}
	return strings.TrimSpace(string(b)), nil
}

func (c *clickhouse) exec(t *testing.T, ctx context.Context, sql string) {
	t.Helper()
	if _, err := c.query(ctx, sql); err != nil {
		t.Fatalf("ClickHouse %q: %v", sql, err)
	}
}

// rows answers sql's rows, their columns joined with "=" and the rows
// with ",".
func (c *clickhouse) rows(ctx context.Context, sql string) string {
	out, err := c.query(ctx, sql)
	if err != nil {
		return "error: " + err.Error()
	}
	return strings.ReplaceAll(strings.ReplaceAll(out, "\t", "="), "\n", ",")
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedBigQueryToClickHouse (#2266): `gcloud dataflow
// flex-template run` of Google's BigQuery_to_ClickHouse, as its guide
// gives it, reads the ClickHouse table's schema through JDBC on its
// launcher (jdbcUrl at the VM's internal IP) and writes each row of a
// BigQuery table into it.
func TestGcloudDataflowProvidedBigQueryToClickHouse(t *testing.T) {
	e := newProvidedEnv(t, "bqch", EnvBigQuery, EnvCompute)
	bq, bqp := bigqueryClient(t, e.h)
	e.project = bqp
	ds := "bq_ch_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if _, err := bq.Query(fmt.Sprintf("CREATE TABLE `%s.%s.people` AS SELECT 'Ada' AS name, 36 AS age UNION ALL SELECT 'Grace', 45", bqp, ds)).Read(e.ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if md, err := bq.Dataset(ds).Table("people").Metadata(e.ctx); err == nil && md.NumRows == 2 {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the table people: %v", err)
		}
	}
	ch := newClickHouse(t, e.ctx, e.h, e.project, "ch-bq-"+e.suffix)
	ch.exec(t, e.ctx, "CREATE TABLE people (name String, age Int64) ENGINE = MergeTree ORDER BY name")
	gc := gcloudDataflow(t, e.h, e.project)
	out, err := gc("dataflow", "flex-template", "run", "provided-bq-ch-"+e.suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/BigQuery_to_ClickHouse",
		"--temp-location=gs://"+e.bucket+"/tmp",
		"--parameters=^~^jdbcUrl=jdbc:clickhouse://"+ch.IP+":8123/default~clickHouseUsername="+clickhouseUser+
			"~clickHousePassword="+clickhousePassword+"~clickHouseTable=people~inputTableSpec="+bqp+":"+ds+".people",
		"--format=value(job.id)")
	if err != nil {
		t.Fatalf("gcloud dataflow flex-template run: %v\n%s", err, out)
	}
	id := strings.TrimSpace(out)
	e.done(t, "BigQuery_to_ClickHouse", id)
	if got := ch.rows(e.ctx, "SELECT name, age FROM people ORDER BY name"); got != "Ada=36,Grace=45" {
		t.Fatalf("the ClickHouse table people holds %q", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToClickHouse (#2266): Google's
// PubSub_to_ClickHouse, launched at Google's path, writes each JSON
// message of its subscription as a row of a ClickHouse table (its
// clickHouseUrl the VM's internal IP), in windows, and a message that does
// not fit the table's schema goes to the ClickHouse dead-letter table.
func TestDataflowProvidedPubSubToClickHouse(t *testing.T) {
	h, x, cancel := newXlangStream(t, "psch")
	defer cancel()
	h.Endpoint(EnvCompute)
	ch := newClickHouse(t, x.ctx, h, x.project, "ch-ps-"+x.suffix)
	ch.exec(t, x.ctx, "CREATE TABLE fruit (name String, qty Int32) ENGINE = MergeTree ORDER BY name")
	// The dead-letter table, with the schema the template's guide gives.
	ch.exec(t, x.ctx, "CREATE TABLE fruit_dlq (raw_message String, error_message String, stack_trace String, failed_at DateTime) ENGINE = MergeTree ORDER BY failed_at")
	topic, sub := x.topicSub("psch")
	id := x.launch("PubSub_to_ClickHouse", "provided-ps-ch", map[string]string{"inputSubscription": sub,
		"clickHouseUrl": "http://" + ch.IP + ":8123", "clickHouseDatabase": "default", "clickHouseTable": "fruit",
		"clickHouseUsername": clickhouseUser, "clickHousePassword": clickhousePassword,
		"clickHouseDeadLetterTable": "fruit_dlq", "windowSeconds": "10"})
	x.running("PubSub_to_ClickHouse", id)
	x.publish(topic, []byte(`{"name": "apple", "qty": 3}`), []byte(`{"name": "kiwi", "qty": 5}`), []byte(`not json`))
	kafkaWait(t, x.ctx, x.c, x.project, id, "the ClickHouse table fruit", "apple=3,kiwi=5", 6*time.Minute,
		func() string { return ch.rows(x.ctx, "SELECT name, qty FROM fruit ORDER BY name") })
	kafkaWait(t, x.ctx, x.c, x.project, id, "the dead-letter table's rows", "1", 3*time.Minute,
		func() string { return ch.rows(x.ctx, "SELECT count() FROM fruit_dlq") })
	x.cancelJob(id)
}
