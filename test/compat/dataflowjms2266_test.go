//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
)

// An Apache ActiveMQ Classic broker on a Compute Engine VM for Google's
// JMS and MQTT templates (#2266): Pubsub_to_Jms writes its queues over
// OpenWire (ActiveMQConnectionFactory, tcp://IP:61616),
// Mqtt_to_PubSub subscribes to its topics over MQTT (tcp://IP:1883), the
// "JMS server" and "MQTT broker" their guides want reachable from the
// workers (templates/provided/pubsub-to-jms, mqtt-to-pubsub, read
// 2026-11-29). The broker and its Java runtime are the official image's
// (apache/activemq-classic, Apache-2.0, on Eclipse Temurin), run on a
// debian-12 VM (vmServer); the test sends and reads messages through the
// broker's REST API (/api/message, on its web console's 127.0.0.1:8161)
// over an SSH tunnel.

// activeMQImage is the broker's image, pinned by its index digest
// (dependencies.json realTools.activeMQClassic).
const activeMQImage = "docker.io/apache/activemq-classic:6.1.8@sha256:015faf259d726f296be16ab9d6e0a97bc195dc321f1d68c931dfdff03e600d72"

// activeMQ is a running broker on a VM.
type activeMQ struct {
	// IP is the VM's internal IP, which the job's workers dial.
	IP   string
	rest *http.Client
	base string
}

// newActiveMQ starts a broker with its default transports (OpenWire 61616,
// MQTT 1883, STOMP, AMQP, WebSocket) on a new debian-12 VM named vm.
func newActiveMQ(t *testing.T, ctx context.Context, h *Harness, project, vm string) *activeMQ {
	t.Helper()
	v := newVMServer(t, ctx, h, project, vm)
	java := imageArchive(t, activeMQImage, "/opt/java/openjdk")
	amq := imageArchive(t, activeMQImage, "/opt/apache-activemq")
	v.script(t, "set -e; "+untarTo(java, "/opt/java")+"; "+untarTo(amq, "/opt")+
		"; sudo systemd-run --unit activemq --setenv=JAVA_HOME=/opt/java/openjdk --property=Restart=on-failure"+
		" /opt/apache-activemq/bin/activemq console"+
		"; for i in $(seq 1 90); do (echo > /dev/tcp/127.0.0.1/61616) 2>/dev/null && (echo > /dev/tcp/127.0.0.1/8161) 2>/dev/null && echo AMQ-UP && exit 0; sleep 1; done"+
		"; sudo journalctl -u activemq --no-pager | tail -30; exit 1", "AMQ-UP", java, amq)
	local := freePort(t)
	v.tunnel(t, local, 8161)
	// A new connection for each request: one kept alive through the SSH
	// tunnel was found stalled when used again tens of seconds later
	// (#2294).
	return &activeMQ{IP: v.IP, rest: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: vmDial, DisableKeepAlives: true}},
		base: fmt.Sprintf("http://127.0.0.1:%d/api/message/", local)}
}

// send sends body to the destination name of kind (queue or topic) with
// the REST API's POST.
func (m *activeMQ) send(t *testing.T, ctx context.Context, kind, name, body string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, m.base+name+"?type="+kind, strings.NewReader(url.Values{"body": {body}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("admin", "admin")
	resp, err := m.rest.Do(req)
	if err != nil {
		t.Fatalf("send to %s %s: %v", kind, name, err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("send to %s %s: %s %s", kind, name, resp.Status, b)
	}
}

// receive consumes one message of queue name, "" when none arrives
// within two seconds.
func (m *activeMQ) receive(t *testing.T, ctx context.Context, name string) string {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, m.base+name+"?type=queue&oneShot=true&readTimeout=2000", nil)
	req.SetBasicAuth("admin", "admin")
	resp, err := m.rest.Do(req)
	if err != nil {
		t.Fatalf("receive from queue %s: %v", name, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNoContent {
		return ""
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("receive from queue %s: %s %s", name, resp.Status, b)
	}
	return string(b)
}

// queueSize answers the number of messages of queue name the broker has
// not had acknowledged (its QueueSize attribute, read through the web
// console's Jolokia API).
func (m *activeMQ) queueSize(t *testing.T, ctx context.Context, name string) int {
	t.Helper()
	u := strings.TrimSuffix(m.base, "message/") + "jolokia/read/org.apache.activemq:type=Broker,brokerName=localhost,destinationType=Queue,destinationName=" + name + "/QueueSize"
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.SetBasicAuth("admin", "admin")
	// The broker's Jolokia answers only a localhost origin
	// (conf/jolokia-access.xml's strict checking).
	req.Header.Set("Origin", "http://localhost:8161")
	resp, err := m.rest.Do(req)
	if err != nil {
		t.Fatalf("read the queue %s's size: %v", name, err)
	}
	defer resp.Body.Close()
	var v struct {
		Value  int    `json:"value"`
		Status int    `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || v.Status != http.StatusOK {
		t.Fatalf("read the queue %s's size: %s %v %s", name, resp.Status, err, v.Error)
	}
	return v.Value
}

// pubsubBodies pulls and acknowledges sub's messages until n have arrived
// or within passes, and answers their data, sorted.
func pubsubBodies(t *testing.T, ctx context.Context, h *Harness, sub string, n int, within time.Duration) []string {
	t.Helper()
	ps := pubsubClient(t, h)
	var got []string
	for deadline := time.Now().Add(within); len(got) < n && time.Now().Before(deadline); {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		resp, err := ps.SubscriptionAdminClient.Pull(pctx, &pubsubpb.PullRequest{Subscription: sub, MaxMessages: 10})
		cancel()
		if err != nil || len(resp.GetReceivedMessages()) == 0 {
			time.Sleep(time.Second)
			continue
		}
		var ack []string
		for _, m := range resp.GetReceivedMessages() {
			got = append(got, string(m.GetMessage().GetData()))
			ack = append(ack, m.GetAckId())
		}
		_ = ps.SubscriptionAdminClient.Acknowledge(ctx, &pubsubpb.AcknowledgeRequest{Subscription: sub, AckIds: ack})
	}
	sort.Strings(got)
	return got
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedPubSubToJmsAndMqtt (#2266): on one ActiveMQ
// broker on a Compute Engine VM of the jobs' network, `gcloud dataflow
// flex-template run` of Google's Pubsub_to_Jms (templates/provided/
// pubsub-to-jms) writes each message of a subscription to a queue
// (outputType queue), and of Google's Mqtt_to_PubSub (templates/provided/
// mqtt-to-pubsub) publishes to a Pub/Sub topic each message the broker
// delivers on an MQTT topic it subscribes to (brokerServer tcp://IP:1883);
// both as their guides give them
// (--template-file-gcs-location=gs://dataflow-templates-REGION/latest/
// flex/NAME).
func TestGcloudDataflowProvidedPubSubToJmsAndMqtt(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvPubSub)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-gjms-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	m := newActiveMQ(t, ctx, h, project, "amq-gjms-"+suffix)
	inTopic, inSub := redisTopic(t, ctx, h, project, "provided-gjms-in-"+suffix)
	outTopic, outSub := redisTopic(t, ctx, h, project, "provided-gmqtt-out-"+suffix)
	redisPublish(t, ctx, h, inTopic, &pubsubpb.PubsubMessage{Data: []byte("mango")}, &pubsubpb.PubsubMessage{Data: []byte("lime")})

	gc := gcloudDataflow(t, h, project)
	run := func(name, job, params string) string {
		t.Helper()
		out, err := gc("dataflow", "flex-template", "run", job, "--region=us-central1",
			"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/"+name,
			"--temp-location=gs://"+bucket+"/tmp", "--parameters=^~^"+params, "--format=value(job.id)")
		if err != nil {
			t.Fatalf("gcloud dataflow flex-template run %s: %v\n%s", name, err, out)
		}
		id := strings.TrimSpace(out)
		cancelOnFailure(t, c, project, id)
		return id
	}
	jms := run("Pubsub_to_Jms", "provided-gjms-"+suffix, "inputSubscription="+inSub+"~jmsServer=tcp://"+m.IP+":61616"+
		"~outputName=fruit~outputType=queue~username=admin~password=admin")
	mqtt := run("Mqtt_to_PubSub", "provided-gmqtt-"+suffix, "brokerServer=tcp://"+m.IP+":1883~inputTopic=sensors"+
		"~outputTopic="+outTopic+"~username=admin~password=admin")
	streamingRunning(t, ctx, c, project, "Pubsub_to_Jms", jms)
	streamingRunning(t, ctx, c, project, "Mqtt_to_PubSub", mqtt)

	var got []string
	for deadline := time.Now().Add(4 * time.Minute); len(got) < 2 && time.Now().Before(deadline); {
		if b := m.receive(t, ctx, "fruit"); b != "" {
			got = append(got, b)
		}
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "lime,mango" {
		t.Fatalf("the queue fruit had %v; want [lime mango]:\n%s", got, jobMessages(t, ctx, c, project, jms))
	}
	// An MQTT topic's message reaches only the subscribers it has when it
	// is sent: it is sent again until the job's subscription delivers it.
	var out []string
	for deadline := time.Now().Add(4 * time.Minute); len(out) == 0 && time.Now().Before(deadline); {
		m.send(t, ctx, "topic", "sensors", "temp=21")
		out = pubsubBodies(t, ctx, h, outSub, 1, 10*time.Second)
	}
	if len(out) == 0 || out[0] != "temp=21" {
		t.Fatalf("the Pub/Sub topic has %v; want temp=21:\n%s", out, jobMessages(t, ctx, c, project, mqtt))
	}
	for _, id := range []string{jms, mqtt} {
		if out, err := gc("dataflow", "jobs", "cancel", id, "--region=us-central1"); err != nil {
			t.Fatalf("gcloud dataflow jobs cancel: %v\n%s", err, out)
		}
	}
	for _, id := range []string{jms, mqtt} {
		if j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_CANCELLED {
			t.Fatalf("the cancelled job is %s", j.CurrentState)
		}
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedJmsToPubSub (#2294): Google's Jms_to_PubSub
// (templates/provided/jms-to-pubsub), launched through LaunchFlexTemplate
// at Google's path, reads the messages of a queue of an ActiveMQ broker on
// a Compute Engine VM of the job's network (jmsServer tcp://IP:61616,
// inputType queue, with a username and password) and publishes each to
// the Pub/Sub topic outputTopic; a message sent while the job runs
// arrives too. JmsIO acknowledges what it read as its checkpoints are
// finalized (CLIENT_ACKNOWLEDGE, the template's): the broker then has none
// of them left, and once the job is cancelled delivers none again.
func TestDataflowProvidedJmsToPubSub(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvPubSub)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-jps-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	m := newActiveMQ(t, ctx, h, project, "amq-jps-"+suffix)
	outTopic, outSub := redisTopic(t, ctx, h, project, "provided-jps-out-"+suffix)
	m.send(t, ctx, "queue", "orders", "apple")
	m.send(t, ctx, "queue", "orders", "kiwi")

	id := launchProvidedFlex(t, ctx, c, project, "Jms_to_PubSub", "provided-jps-"+suffix, "gs://"+bucket+"/tmp", map[string]string{
		"jmsServer": "tcp://" + m.IP + ":61616", "inputName": "orders", "inputType": "queue", "outputTopic": outTopic,
		"username": "admin", "password": "admin"})
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Jms_to_PubSub", id)

	var got []string
	kafkaWait(t, ctx, c, project, id, "the Pub/Sub topic's messages", "apple,kiwi", 4*time.Minute, func() string {
		got = append(got, pubsubBodies(t, ctx, h, outSub, 2-len(got), 5*time.Second)...)
		sort.Strings(got)
		return strings.Join(got, ",")
	})
	m.send(t, ctx, "queue", "orders", "plum")
	kafkaWait(t, ctx, c, project, id, "the Pub/Sub topic's messages", "apple,kiwi,plum", 2*time.Minute, func() string {
		got = append(got, pubsubBodies(t, ctx, h, outSub, 3-len(got), 5*time.Second)...)
		sort.Strings(got)
		return strings.Join(got, ",")
	})
	// What the job read is acknowledged once a checkpoint holding it is
	// finalized: the broker has none of the three left.
	kafkaWait(t, ctx, c, project, id, "the queue orders' unacknowledged messages", "0", 2*time.Minute, func() string {
		return fmt.Sprint(m.queueSize(t, ctx, "orders"))
	})
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
	if b := m.receive(t, ctx, "orders"); b != "" {
		t.Fatalf("the queue orders redelivered %q after the job read and acknowledged it", b)
	}
}
