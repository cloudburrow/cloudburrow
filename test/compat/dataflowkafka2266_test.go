//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

// A Kafka broker on a Compute Engine VM for Google's Kafka templates
// (#2266). Their guides read from "a Kafka cluster ... reachable from the
// Dataflow workers' subnetwork" (templates/provided/kafka-to-bigquery,
// read 2026-11-29): here, as on Google, a VM on the job's network,
// reached at its internal IP. The broker is Apache Kafka's own image
// (apache/kafka, Apache-2.0, #2256): its file system, an Alpine Java
// runtime, is copied into the debian-12 VM with `gcloud compute scp` and
// its own entrypoint run there in it with chroot and systemd-run, in
// KRaft mode with two listeners: PLAINTEXT on 9092, advertised at the
// VM's internal IP, for the job's workers, and EXTERNAL on 9094,
// advertised at the local end of a `gcloud compute ssh -L` tunnel, for
// the test's own client.

// kafkaImage is the broker's image, pinned by its index digest
// (dependencies.json realTools.kafka).
const kafkaImage = "docker.io/apache/kafka:4.1.1@sha256:0bc1bb2478f45b6cea78864df86acdc11e8df2c5172477819a4d12942cbe5d40"

// kafkaBroker is a running broker on a VM.
type kafkaBroker struct {
	// IP is the VM's internal IP; Bootstrap the broker's address there
	// (IP:9092), which the job's workers dial.
	IP, Bootstrap string
	// Client reaches the broker from the test (its EXTERNAL listener).
	Client *kgo.Client
	Admin  *kadm.Client
	// external is the test's end of the tunnel to the EXTERNAL listener,
	// local its port.
	external string
	local    int
	vm       *vmServer
}

// newKafkaBroker starts a single-node broker on a new debian-12 VM named
// vm on the project's default network.
func newKafkaBroker(t *testing.T, ctx context.Context, h *Harness, project, vm string) *kafkaBroker {
	t.Helper()
	b := newKafkaBrokerWith(t, ctx, h, project, vm, kafkaOpts{})
	b.Start(t, ctx)
	return b
}

// kafkaOpts place a broker: on a subnetwork, its PLAINTEXT listener on
// the VM's internal IP only, advertised by a name.
type kafkaOpts struct {
	// Subnet is the VM's subnetwork in vmServerZone's region ("" the
	// default network).
	Subnet string
	// BindInternal binds the PLAINTEXT listener to the VM's internal IP
	// only, and the EXTERNAL one to its loopback, rather than every
	// address.
	BindInternal bool
	// Host is the name PLAINTEXT is advertised at, which the job's
	// clients reconnect to ("" the internal IP); Bootstrap uses it too.
	Host func(v *vmServer) string
	// Secure adds an SSL listener (9095) that requires a client
	// certificate and a SASL_SSL one (9096) of SCRAM-SHA-512, their
	// certificates from a CA of the broker's own (kafkaSecure), as the
	// Kafka templates' TLS and SASL_SCRAM_512 modes want them (#2266).
	Secure bool
}

// newKafkaBrokerWith makes the VM and installs the broker on it; Start
// starts it.
func newKafkaBrokerWith(t *testing.T, ctx context.Context, h *Harness, project, vm string, o kafkaOpts) *kafkaBroker {
	t.Helper()
	v := newVMServerOn(t, ctx, h, project, vm, o.Subnet)
	root := imageRootfs(t, kafkaImage)
	local := freePort(t)
	host := v.IP
	if o.Host != nil {
		host = o.Host(v)
	}
	listeners := "listeners=PLAINTEXT://:9092,CONTROLLER://localhost:9093,EXTERNAL://:9094"
	if o.BindInternal {
		listeners = "listeners=PLAINTEXT://" + v.IP + ":9092,CONTROLLER://localhost:9093,EXTERNAL://127.0.0.1:9094"
	}
	props := strings.Join([]string{
		"process.roles=broker,controller", "node.id=1", "controller.quorum.voters=1@localhost:9093",
		listeners,
		fmt.Sprintf("advertised.listeners=PLAINTEXT://%s:9092,EXTERNAL://127.0.0.1:%d", host, local),
		"listener.security.protocol.map=PLAINTEXT:PLAINTEXT,CONTROLLER:PLAINTEXT,EXTERNAL:PLAINTEXT",
		"controller.listener.names=CONTROLLER", "inter.broker.listener.name=PLAINTEXT", "log.dirs=/var/lib/kafka/data",
		"offsets.topic.replication.factor=1", "transaction.state.log.replication.factor=1", "transaction.state.log.min.isr=1",
		"group.initial.rebalance.delay.ms=0", "num.partitions=1"}, "\n")
	keys := ""
	if o.Secure {
		listeners += ",SSL://:9095,SASL_SSL://:9096"
		props = strings.Replace(props, "listener.security.protocol.map=PLAINTEXT:PLAINTEXT,CONTROLLER:PLAINTEXT,EXTERNAL:PLAINTEXT",
			"listener.security.protocol.map=PLAINTEXT:PLAINTEXT,CONTROLLER:PLAINTEXT,EXTERNAL:PLAINTEXT,SSL:SSL,SASL_SSL:SASL_SSL", 1)
		props = strings.Replace(props, fmt.Sprintf("EXTERNAL://127.0.0.1:%d", local),
			fmt.Sprintf("EXTERNAL://127.0.0.1:%d,SSL://%s:9095,SASL_SSL://%s:9096", local, host, host), 1)
		props += "\n" + strings.Join([]string{
			"ssl.keystore.location=/etc/kafka/secrets/broker.jks", "ssl.keystore.password=" + kafkaStorePassword,
			"ssl.key.password=" + kafkaStorePassword, "ssl.truststore.location=/etc/kafka/secrets/truststore.jks",
			"ssl.truststore.password=" + kafkaStorePassword, "listener.name.ssl.ssl.client.auth=required",
			"sasl.enabled.mechanisms=SCRAM-SHA-512",
			"listener.name.sasl_ssl.scram-sha-512.sasl.jaas.config=org.apache.kafka.common.security.scram.ScramLoginModule required;"}, "\n")
		keys = "; " + kafkaKeystores(v.IP)
	}
	props = strings.Replace(props, "listeners=PLAINTEXT://:9092,CONTROLLER://localhost:9093,EXTERNAL://:9094", listeners, 1)
	props = strings.Replace(props, "listeners=PLAINTEXT://"+v.IP+":9092,CONTROLLER://localhost:9093,EXTERNAL://127.0.0.1:9094", listeners, 1)
	// The image's entrypoint and command, as its user (appuser, 1000)
	// with its environment: its launcher (/etc/kafka/docker/run) formats
	// the log directory (CLUSTER_ID) and writes the final configuration
	// from the one mounted at /mnt/shared/config, as for `docker run -v`.
	v.script(t, "set -e; "+rootfsAt(root, "/opt/kafka-root")+
		"; printf '%s\\n' '"+strings.ReplaceAll(props, "\n", "' '")+"' | sudo tee /opt/kafka-root/mnt/shared/config/server.properties >/dev/null"+
		"; sudo chown 1000:1000 /opt/kafka-root/mnt/shared/config/server.properties"+keys+" && echo KAFKA-INSTALLED",
		"KAFKA-INSTALLED", root)
	return &kafkaBroker{IP: v.IP, Bootstrap: host + ":9092", external: fmt.Sprintf("127.0.0.1:%d", local), vm: v, local: local}
}

// Start starts the broker installed on its VM and connects the test's
// client to it.
func (b *kafkaBroker) Start(t *testing.T, ctx context.Context) {
	t.Helper()
	v := b.vm
	v.script(t, "sudo systemd-run --unit kafka --property=Restart=on-failure chroot --userspec=1000:1000 /opt/kafka-root"+
		" /usr/bin/env -i HOME=/home/appuser PATH=/opt/java/openjdk/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"+
		" JAVA_HOME=/opt/java/openjdk LANG=en_US.UTF-8 CLUSTER_ID=5L6g3nShT-eMCtK--X86sw /__cacert_entrypoint.sh /etc/kafka/docker/run"+
		"; for i in $(seq 1 90); do (echo > /dev/tcp/127.0.0.1/9094) 2>/dev/null && echo KAFKA-UP && exit 0; sleep 1; done; sudo journalctl -u kafka --no-pager | tail -30; exit 1",
		"KAFKA-UP")
	v.tunnel(t, b.local, 9094)
	kc, err := kgo.NewClient(kgo.SeedBrokers(b.external), kgo.Dialer(vmDial), kgo.AllowAutoTopicCreation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(kc.Close)
	b.Client, b.Admin = kc, kadm.NewClient(kc)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := b.Admin.BrokerMetadata(pctx)
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the broker through the SSH tunnel: %v", err)
		}
	}
}

// topic makes a topic of one partition.
func (b *kafkaBroker) topic(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	resp, err := b.Admin.CreateTopic(ctx, 1, 1, nil, name)
	if err != nil || resp.Err != nil {
		t.Fatalf("CreateTopic(%s): %v %v", name, err, resp.Err)
	}
}

// ensureTopic makes a topic of one partition unless it is there: a job
// writing to a broker that auto-creates topics may have made it first.
func (b *kafkaBroker) ensureTopic(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	// kadm's CreateTopic answers the topic's own error as its error too.
	resp, err := b.Admin.CreateTopic(ctx, 1, 1, nil, name)
	if errors.Is(err, kerr.TopicAlreadyExists) && errors.Is(resp.Err, kerr.TopicAlreadyExists) {
		return
	}
	if err != nil || resp.Err != nil {
		t.Fatalf("CreateTopic(%s): %v %v", name, err, resp.Err)
	}
}

// produce writes records (key: value) to topic, waiting for each.
func (b *kafkaBroker) produce(t *testing.T, ctx context.Context, topic string, kv ...[2]string) {
	t.Helper()
	var rs []*kgo.Record
	for _, p := range kv {
		r := &kgo.Record{Topic: topic, Value: []byte(p[1])}
		if p[0] != "" {
			r.Key = []byte(p[0])
		}
		rs = append(rs, r)
	}
	if err := b.Client.ProduceSync(ctx, rs...).FirstErr(); err != nil {
		t.Fatalf("produce to %s: %v", topic, err)
	}
}

// consume reads topic from its start until it holds n records or within
// passes, and answers them as "key=value", sorted.
func (b *kafkaBroker) consume(t *testing.T, ctx context.Context, topic string, n int, within time.Duration) []string {
	t.Helper()
	c, err := kgo.NewClient(kgo.SeedBrokers(b.external), kgo.Dialer(vmDial),
		kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var got []string
	deadline := time.Now().Add(within)
	for len(got) < n && time.Now().Before(deadline) {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		fs := c.PollFetches(pctx)
		cancel()
		fs.EachRecord(func(r *kgo.Record) { got = append(got, string(r.Key)+"="+string(r.Value)) })
	}
	sort.Strings(got)
	return got
}

// kafkaWait waits until got answers want, failing with the job's
// messages after within.
func kafkaWait(t *testing.T, ctx context.Context, c dataflowClients, project, id, what, want string, within time.Duration, got func() string) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(within); ; time.Sleep(3 * time.Second) {
		if last = got(); last == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is %q; want %q:\n%s", what, last, want, jobMessages(t, ctx, c, project, id))
		}
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedKafkaToBigQuery (#2266): Google's
// Kafka_to_BigQuery_Flex (templates/provided/kafka-to-bigquery), launched
// through LaunchFlexTemplate at Google's path, reads JSON messages from a
// topic of a broker on a Compute Engine VM of the job's network (its
// internal IP:9092 as readBootstrapServerAndTopic, NONE authentication,
// from the earliest offset) and writes each as a row of the BigQuery
// table outputTableSpec, with the Storage Write API the template always
// uses; a message produced while the job runs arrives too.
func TestDataflowProvidedKafkaToBigQuery(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	bq, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-kbq-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	ds := "kafka_bq_" + suffix
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if err := bq.Dataset(ds).Table("orders").Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "fruit", Type: bigquery.StringFieldType}, {Name: "qty", Type: bigquery.IntegerFieldType}}}); err != nil {
		t.Fatal(err)
	}
	k := newKafkaBroker(t, ctx, h, project, "kafka-bq-"+suffix)
	k.topic(t, ctx, "orders")
	k.produce(t, ctx, "orders", [2]string{"", `{"fruit":"apple","qty":3}`}, [2]string{"", `{"fruit":"kiwi","qty":5}`})

	id := launchProvidedFlex(t, ctx, c, project, "Kafka_to_BigQuery_Flex", "provided-kafka-bq-"+suffix, "gs://"+bucket+"/tmp", map[string]string{
		"readBootstrapServerAndTopic": k.Bootstrap + ";orders", "kafkaReadAuthenticationMode": "NONE", "kafkaReadOffset": "earliest",
		"messageFormat": "JSON", "writeMode": "SINGLE_TABLE_NAME", "outputTableSpec": project + ":" + ds + ".orders",
		"useBigQueryDLQ": "false"})
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Kafka_to_BigQuery_Flex", id)
	q := fmt.Sprintf("SELECT fruit, qty FROM `%s.%s.orders` ORDER BY fruit", project, ds)
	kafkaWait(t, ctx, c, project, id, "the table", "apple=3,kiwi=5", 4*time.Minute, func() string { return providedRows(t, ctx, bq, q) })
	k.produce(t, ctx, "orders", [2]string{"", `{"fruit":"plum","qty":7}`})
	kafkaWait(t, ctx, c, project, id, "the table", "apple=3,kiwi=5,plum=7", 2*time.Minute, func() string { return providedRows(t, ctx, bq, q) })
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedKafkaToKafka (#2266): Google's Kafka_to_Kafka
// (templates/provided/kafka-to-kafka), launched through
// LaunchFlexTemplate at Google's path, copies each record of a topic, key
// and value, to another topic of the broker (on a Compute Engine VM of the
// job's network), with NONE authentication on both sides. A job on
// another network than the VM's has no route to it: its launcher cannot
// read the topic's partitions, and the job fails with nothing copied.
func TestDataflowProvidedKafkaToKafka(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-kk-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	k := newKafkaBroker(t, ctx, h, project, "kafka-kk-"+suffix)
	k.topic(t, ctx, "src")
	k.topic(t, ctx, "dst")
	k.topic(t, ctx, "dst-other")
	k.produce(t, ctx, "src", [2]string{"fruit", "apple"}, [2]string{"veg", "leek"})
	params := func(dst string) map[string]string {
		return map[string]string{"readBootstrapServerAndTopic": k.Bootstrap + ";src", "kafkaReadAuthenticationMode": "NONE",
			"kafkaReadOffset": "earliest", "writeBootstrapServerAndTopic": k.Bootstrap + ";" + dst, "kafkaWriteAuthenticationMethod": "NONE"}
	}

	// The same broker from a job on another network: its workers have no
	// route to the VM, so nothing is copied.
	resp, err := c.flex.LaunchFlexTemplate(ctx, &dataflowpb.LaunchFlexTemplateRequest{ProjectId: project, Location: "us-central1",
		LaunchParameter: &dataflowpb.LaunchFlexTemplateParameter{JobName: "provided-kafka-other-" + suffix,
			Template:    &dataflowpb.LaunchFlexTemplateParameter_ContainerSpecGcsPath{ContainerSpecGcsPath: "gs://dataflow-templates-us-central1/latest/flex/Kafka_to_Kafka"},
			Parameters:  params("dst-other"),
			Environment: &dataflowpb.FlexTemplateRuntimeEnvironment{TempLocation: "gs://" + bucket + "/tmp", Network: "other-" + suffix}}})
	if err != nil {
		t.Fatalf("LaunchFlexTemplate on another network: %v", err)
	}
	other := resp.GetJob().GetId()
	cancelOnFailure(t, c, project, other)

	id := launchProvidedFlex(t, ctx, c, project, "Kafka_to_Kafka", "provided-kafka-kk-"+suffix, "gs://"+bucket+"/tmp", params("dst"))
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Kafka_to_Kafka", id)
	kafkaWait(t, ctx, c, project, id, "the topic dst", "fruit=apple,veg=leek", 4*time.Minute, func() string {
		return strings.Join(k.consume(t, ctx, "dst", 2, 10*time.Second), ",")
	})
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)

	// Its launcher, on that network too, cannot read the topic's
	// partitions from the broker, so the job fails before it runs.
	j := waitDataflowJob(t, ctx, c, project, other, dataflowpb.JobState_JOB_STATE_FAILED, dataflowpb.JobState_JOB_STATE_RUNNING)
	if msgs := jobMessages(t, ctx, c, project, other); j.CurrentState != dataflowpb.JobState_JOB_STATE_FAILED ||
		!strings.Contains(msgs, "Timeout expired while fetching topic metadata") {
		t.Errorf("the job on another network is %s; want FAILED, its launcher unable to reach the broker:\n%s", j.CurrentState, msgs)
	}
	if got := k.consume(t, ctx, "dst-other", 1, 5*time.Second); len(got) != 0 {
		t.Errorf("a job on another network copied %v", got)
	}
	if j.CurrentState == dataflowpb.JobState_JOB_STATE_RUNNING {
		endJob(t, ctx, c, project, other, dataflowpb.JobState_JOB_STATE_CANCELLED)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedKafkaToGCS (#2266): `gcloud dataflow
// flex-template run` of Google's Kafka_to_Gcs_Flex, as its guide gives it
// (--template-file-gcs-location=gs://dataflow-templates-REGION/latest/
// flex/Kafka_to_Gcs_Flex), reads JSON messages from a broker on a Compute
// Engine VM of the job's network and writes each window's messages to
// files under outputDirectory named by outputFilenamePrefix.
func TestGcloudDataflowProvidedKafkaToGCS(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-kgcs-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	k := newKafkaBroker(t, ctx, h, project, "kafka-gcs-"+suffix)
	k.topic(t, ctx, "events")
	k.produce(t, ctx, "events", [2]string{"", `{"fruit":"mango"}`}, [2]string{"", `{"fruit":"lime"}`})

	gc := gcloudDataflow(t, h, project)
	out, err := gc("dataflow", "flex-template", "run", "provided-kafka-gcs-"+suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/Kafka_to_Gcs_Flex",
		"--temp-location=gs://"+bucket+"/tmp",
		"--parameters=^~^readBootstrapServerAndTopic="+k.Bootstrap+";events~kafkaReadAuthenticationMode=NONE~kafkaReadOffset=earliest"+
			"~messageFormat=JSON~useBigQueryDLQ=false~windowDuration=10s~outputDirectory=gs://"+bucket+"/out/~outputFilenamePrefix=fruit-",
		"--format=value(job.id)")
	if err != nil {
		t.Fatalf("gcloud dataflow flex-template run: %v\n%s", err, out)
	}
	id := strings.TrimSpace(out)
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Kafka_to_Gcs_Flex", id)
	kafkaWait(t, ctx, c, project, id, "the output", `{"fruit":"lime"},{"fruit":"mango"}`, 4*time.Minute, func() string {
		return strings.Join(readPrefix(t, ctx, sc, bucket, "out/fruit-"), ",")
	})
	if out, err := gc("dataflow", "jobs", "cancel", id, "--region=us-central1"); err != nil {
		t.Fatalf("gcloud dataflow jobs cancel: %v\n%s", err, out)
	}
	if j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_CANCELLED {
		t.Fatalf("the cancelled job is %s", j.CurrentState)
	}
}

// kafkaStorePassword is the password of the secure broker's key and
// trust stores (and their keys).
const kafkaStorePassword = "cb-kafka-2266"

// kafkaKeystores is the VM's shell command that makes, with the image's
// keytool, a CA of the broker's own and, signed by it, the broker's and a
// client's keys (broker.jks, client.jks), and a trust store of the CA
// (truststore.jks), in the image's /etc/kafka/secrets; the client's
// files are also copied to the home directory for the test to fetch.
func kafkaKeystores(ip string) string {
	kt := "sudo chroot /opt/kafka-root /opt/java/openjdk/bin/keytool"
	d := "/etc/kafka/secrets"
	pw := " -storepass " + kafkaStorePassword + " -keypass " + kafkaStorePassword
	cmds := []string{"sudo mkdir -p /opt/kafka-root" + d,
		kt + " -genkeypair -alias ca -keyalg RSA -keysize 2048 -dname CN=cb-kafka-ca -ext bc:c -validity 30 -storetype PKCS12 -keystore " + d + "/ca.p12" + pw,
		kt + " -exportcert -rfc -alias ca -keystore " + d + "/ca.p12 -storepass " + kafkaStorePassword + " -file " + d + "/ca.pem",
		kt + " -importcert -noprompt -alias ca -file " + d + "/ca.pem -storetype JKS -keystore " + d + "/truststore.jks -storepass " + kafkaStorePassword}
	for _, n := range []string{"broker", "client"} {
		ext := ""
		if n == "broker" {
			ext = " -ext SAN=ip:" + ip
		}
		cmds = append(cmds,
			kt+" -genkeypair -alias "+n+" -keyalg RSA -keysize 2048 -dname CN="+n+" -validity 30 -storetype JKS -keystore "+d+"/"+n+".jks"+pw,
			kt+" -certreq -alias "+n+" -keystore "+d+"/"+n+".jks -storepass "+kafkaStorePassword+" -file "+d+"/"+n+".csr",
			kt+" -gencert -rfc -alias ca -keystore "+d+"/ca.p12 -storepass "+kafkaStorePassword+" -validity 30"+ext+" -infile "+d+"/"+n+".csr -outfile "+d+"/"+n+".crt",
			kt+" -importcert -noprompt -alias ca -file "+d+"/ca.pem -keystore "+d+"/"+n+".jks -storepass "+kafkaStorePassword,
			kt+" -importcert -noprompt -alias "+n+" -file "+d+"/"+n+".crt -keystore "+d+"/"+n+".jks -storepass "+kafkaStorePassword)
	}
	cmds = append(cmds, "sudo chown -R 1000:1000 /opt/kafka-root"+d,
		"sudo cp /opt/kafka-root"+d+"/client.jks /opt/kafka-root"+d+"/truststore.jks .", "sudo chmod 644 client.jks truststore.jks",
		"sudo chown $(id -u) client.jks truststore.jks")
	return strings.Join(cmds, " && ")
}
