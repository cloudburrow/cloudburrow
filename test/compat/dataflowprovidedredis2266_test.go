//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	redispb "cloud.google.com/go/redis/apiv1/redispb"
	"github.com/redis/go-redis/v9"
)

// Google's Pub/Sub to Redis Flex Template (#2266), module
// v2/pubsub-to-redis (templates/provided/pubsub-to-redis, read
// 2026-11-29): "The Redis database endpoint must be accessible from the
// Dataflow workers' subnetwork". A Memorystore for Redis instance is
// reached by the clients on its authorized network, so a job's workers
// on that network reach it at the host and port it reports, and workers
// on another network do not.

// redisForDataflow makes a BASIC Memorystore for Redis instance with AUTH
// in project, authorized on network (a name of the project's), and
// answers it and its AUTH string.
func redisForDataflow(t *testing.T, h *Harness, project, id, network string) (*redispb.Instance, string) {
	t.Helper()
	c, _ := memorystoreAdminClient(t, h)
	ctx := memorystoreWait(t)
	parent := "projects/" + project + "/locations/us-central1"
	op, err := c.CreateInstance(ctx, &redispb.CreateInstanceRequest{Parent: parent, InstanceId: id,
		Instance: &redispb.Instance{Tier: redispb.Instance_BASIC, MemorySizeGb: 1, AuthEnabled: true,
			AuthorizedNetwork: "projects/" + project + "/global/networks/" + network}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(context.Background(), &redispb.DeleteInstanceRequest{Name: parent + "/instances/" + id}); err == nil {
			_ = waitLRODone(memorystoreWait(t), op)
		}
	})
	inst, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatalf("CreateInstance operation: %v", err)
	}
	auth, err := c.GetInstanceAuthString(authed(t, h, ctx), &redispb.GetInstanceAuthStringRequest{Name: inst.GetName()})
	if err != nil {
		t.Fatalf("GetInstanceAuthString: %v", err)
	}
	return inst, auth.GetAuthString()
}

// redisParams are the template's connection parameters for inst.
func redisParams(inst *redispb.Instance, auth, sub, sink string) map[string]string {
	return map[string]string{"inputSubscription": sub, "redisHost": inst.GetHost(), "redisPort": strconv.Itoa(int(inst.GetPort())),
		"redisPassword": auth, "redisSinkType": sink}
}

// redisTopic makes a topic and its subscription, and answers their names.
func redisTopic(t *testing.T, ctx context.Context, h *Harness, project, id string) (topic, sub string) {
	t.Helper()
	ps := pubsubClient(t, h)
	topic, sub = "projects/"+project+"/topics/"+id, "projects/"+project+"/subscriptions/"+id
	if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
		t.Fatal(err)
	}
	return topic, sub
}

// redisPublish publishes msgs (data: attributes) and answers their IDs, in
// order.
func redisPublish(t *testing.T, ctx context.Context, h *Harness, topic string, msgs ...*pubsubpb.PubsubMessage) []string {
	t.Helper()
	resp, err := pubsubClient(t, h).TopicAdminClient.Publish(ctx, &pubsubpb.PublishRequest{Topic: topic, Messages: msgs})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	return resp.GetMessageIds()
}

// redisKeys waits until rc holds the keys want (sorted, joined by ",")
// matching pattern, failing with the job's messages after within.
func redisKeys(t *testing.T, ctx context.Context, c dataflowClients, rc *redis.Client, project, id, pattern, want string, within time.Duration) {
	t.Helper()
	var got []string
	for deadline := time.Now().Add(within); ; time.Sleep(3 * time.Second) {
		got, _ = rc.Keys(ctx, pattern).Result()
		sort.Strings(got)
		if strings.Join(got, ",") == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Redis has the keys %v; want %s:\n%s", got, want, jobMessages(t, ctx, c, project, id))
		}
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToRedis (#2266): Google's Cloud_PubSub_to_Redis,
// launched through LaunchFlexTemplate at Google's path, with a Memorystore
// for Redis instance's host, port and AUTH string (GetInstanceAuthString)
// as redisHost, redisPort and redisPassword: with redisSinkType HASH_SINK,
// each message of the subscription is a hash hash:KEY:MESSAGE_ID (KEY its
// key attribute; hash:MESSAGE_ID without one) whose field data is its
// payload (and redisInsertTimeAsLong the time it was written), and with
// a ttl the hashes expire. A job on another network than
// the instance's authorized one does not reach it: nothing is written.
func TestDataflowProvidedPubSubToRedis(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvPubSub)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-redis-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	inst, auth := redisForDataflow(t, h, project, "dfredis-"+suffix, "default")
	rc := redis.NewClient(&redis.Options{Addr: net.JoinHostPort(inst.GetHost(), strconv.Itoa(int(inst.GetPort()))), Password: auth})
	t.Cleanup(func() { _ = rc.Close() })

	topic, sub := redisTopic(t, ctx, h, project, "provided-redis-"+suffix)
	ids := redisPublish(t, ctx, h, topic, &pubsubpb.PubsubMessage{Data: []byte("apple"), Attributes: map[string]string{"key": "fruit"}},
		&pubsubpb.PubsubMessage{Data: []byte("kiwi")})
	p := redisParams(inst, auth, sub, "HASH_SINK")
	p["ttl"] = "600"
	id := launchProvidedFlex(t, ctx, c, project, "Cloud_PubSub_to_Redis", "provided-redis-"+suffix, "gs://"+bucket+"/tmp", p)
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Cloud_PubSub_to_Redis", id)
	apple, kiwi := "hash:fruit:"+ids[0], "hash:"+ids[1]
	want := []string{apple, kiwi}
	sort.Strings(want)
	redisKeys(t, ctx, c, rc, project, id, "hash:*", strings.Join(want, ","), 6*time.Minute)
	for k, v := range map[string]string{apple: "apple", kiwi: "kiwi"} {
		// RedisHashIO sets the field redisInsertTimeAsLong beside data.
		if got, err := rc.HGetAll(ctx, k).Result(); err != nil || len(got) != 2 || got["data"] != v || got["redisInsertTimeAsLong"] == "" {
			t.Errorf("HGETALL %s = %v, %v; want data=%s and redisInsertTimeAsLong", k, got, err, v)
		}
		if ttl, err := rc.TTL(ctx, k).Result(); err != nil || ttl <= 0 || ttl > 600*time.Second {
			t.Errorf("TTL %s = %v, %v; want up to 600 s", k, ttl, err)
		}
	}
	// A message published while the job runs arrives too.
	late := redisPublish(t, ctx, h, topic, &pubsubpb.PubsubMessage{Data: []byte("plum"), Attributes: map[string]string{"key": "fruit"}})
	want = append(want, "hash:fruit:"+late[0])
	sort.Strings(want)
	redisKeys(t, ctx, c, rc, project, id, "hash:*", strings.Join(want, ","), 3*time.Minute)
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)

	// The same instance from a job on another network: its workers have
	// no route to it, so the message is never written.
	topic2, sub2 := redisTopic(t, ctx, h, project, "provided-redis-other-"+suffix)
	other := redisPublish(t, ctx, h, topic2, &pubsubpb.PubsubMessage{Data: []byte("fig")})
	resp, err := c.flex.LaunchFlexTemplate(ctx, &dataflowpb.LaunchFlexTemplateRequest{ProjectId: project, Location: "us-central1",
		LaunchParameter: &dataflowpb.LaunchFlexTemplateParameter{JobName: "provided-redis-other-" + suffix,
			Template:    &dataflowpb.LaunchFlexTemplateParameter_ContainerSpecGcsPath{ContainerSpecGcsPath: "gs://dataflow-templates-us-central1/latest/flex/Cloud_PubSub_to_Redis"},
			Parameters:  redisParams(inst, auth, sub2, "HASH_SINK"),
			Environment: &dataflowpb.FlexTemplateRuntimeEnvironment{TempLocation: "gs://" + bucket + "/tmp", Network: "other-" + suffix}}})
	if err != nil {
		t.Fatalf("LaunchFlexTemplate on another network: %v", err)
	}
	id2 := resp.GetJob().GetId()
	cancelOnFailure(t, c, project, id2)
	j := waitDataflowJob(t, ctx, c, project, id2, dataflowpb.JobState_JOB_STATE_RUNNING, dataflowpb.JobState_JOB_STATE_FAILED)
	if j.CurrentState == dataflowpb.JobState_JOB_STATE_RUNNING {
		time.Sleep(90 * time.Second)
	}
	if n, err := rc.Exists(ctx, "hash:"+other[0]).Result(); err != nil || n != 0 {
		t.Errorf("a job on another network wrote hash:%s (EXISTS = %d, %v)", other[0], n, err)
	}
	if j, err := c.jobs.GetJob(ctx, &dataflowpb.GetJobRequest{ProjectId: project, Location: "us-central1", JobId: id2}); err == nil &&
		j.GetCurrentState() == dataflowpb.JobState_JOB_STATE_RUNNING {
		endJob(t, ctx, c, project, id2, dataflowpb.JobState_JOB_STATE_CANCELLED)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedPubSubToRedis (#2266): `gcloud dataflow
// flex-template run` of Google's Cloud_PubSub_to_Redis, as its guide gives
// it (--template-file-gcs-location=gs://dataflow-templates-REGION/latest/
// flex/Cloud_PubSub_to_Redis, the instance's host, port and AUTH string),
// with the default STRING_SINK: the message is the string KEY:MESSAGE_ID,
// KEY its key attribute.
func TestGcloudDataflowProvidedPubSubToRedis(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvPubSub)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-gredis-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	inst, auth := redisForDataflow(t, h, project, "dfgredis-"+suffix, "default")
	rc := redis.NewClient(&redis.Options{Addr: net.JoinHostPort(inst.GetHost(), strconv.Itoa(int(inst.GetPort()))), Password: auth})
	t.Cleanup(func() { _ = rc.Close() })
	topic, sub := redisTopic(t, ctx, h, project, "provided-gredis-"+suffix)
	ids := redisPublish(t, ctx, h, topic, &pubsubpb.PubsubMessage{Data: []byte("mango"), Attributes: map[string]string{"key": "fruit"}})

	gc := gcloudDataflow(t, h, project)
	out, err := gc("dataflow", "flex-template", "run", "provided-gredis-"+suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/Cloud_PubSub_to_Redis",
		"--temp-location=gs://"+bucket+"/tmp",
		"--parameters=^;^inputSubscription="+sub+";redisHost="+inst.GetHost()+";redisPort="+strconv.Itoa(int(inst.GetPort()))+";redisPassword="+auth,
		"--format=value(job.id)")
	if err != nil {
		t.Fatalf("gcloud dataflow flex-template run: %v\n%s", err, out)
	}
	id := strings.TrimSpace(out)
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Cloud_PubSub_to_Redis", id)
	key := "fruit:" + ids[0]
	redisKeys(t, ctx, c, rc, project, id, "fruit:*", key, 6*time.Minute)
	if got, err := rc.Get(ctx, key).Result(); err != nil || got != "mango" {
		t.Errorf("GET %s = %q, %v; want mango", key, got, err)
	}
	if out, err := gc("dataflow", "jobs", "cancel", id, "--region=us-central1"); err != nil {
		t.Fatalf("gcloud dataflow jobs cancel: %v\n%s", err, out)
	}
	if j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_CANCELLED {
		t.Fatalf("the cancelled job is %s", j.CurrentState)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToRedisStreams (#2266): Google's
// Cloud_PubSub_to_Redis with redisSinkType STREAMS_SINK writes each
// message as an entry of the stream KEY:MESSAGE_ID (KEY its key
// attribute; MESSAGE_ID alone without one), its one field that name and
// its value the payload (MessageToRedisStreams, RedisIO.writeStreams).
func TestDataflowProvidedPubSubToRedisStreams(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvPubSub)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-sredis-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	inst, auth := redisForDataflow(t, h, project, "dfsredis-"+suffix, "default")
	rc := redis.NewClient(&redis.Options{Addr: net.JoinHostPort(inst.GetHost(), strconv.Itoa(int(inst.GetPort()))), Password: auth})
	t.Cleanup(func() { _ = rc.Close() })
	topic, sub := redisTopic(t, ctx, h, project, "provided-sredis-"+suffix)
	ids := redisPublish(t, ctx, h, topic, &pubsubpb.PubsubMessage{Data: []byte("apple"), Attributes: map[string]string{"key": "fruit"}},
		&pubsubpb.PubsubMessage{Data: []byte("kiwi")})
	id := launchProvidedFlex(t, ctx, c, project, "Cloud_PubSub_to_Redis", "provided-sredis-"+suffix, "gs://"+bucket+"/tmp",
		redisParams(inst, auth, sub, "STREAMS_SINK"))
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Cloud_PubSub_to_Redis", id)
	apple, kiwi := "fruit:"+ids[0], ids[1]
	want := []string{apple, kiwi}
	sort.Strings(want)
	redisKeys(t, ctx, c, rc, project, id, "*", strings.Join(want, ","), 6*time.Minute)
	for k, v := range map[string]string{apple: "apple", kiwi: "kiwi"} {
		if typ, err := rc.Type(ctx, k).Result(); err != nil || typ != "stream" {
			t.Errorf("TYPE %s = %q, %v; want stream", k, typ, err)
			continue
		}
		msgs, err := rc.XRange(ctx, k, "-", "+").Result()
		if err != nil || len(msgs) != 1 || len(msgs[0].Values) != 1 || msgs[0].Values[k] != v {
			t.Errorf("XRANGE %s = %v, %v; want one entry %s=%s", k, msgs, err, k, v)
		}
	}
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedPubSubToRedisLogs (#2266): `gcloud dataflow
// flex-template run` of Google's Cloud_PubSub_to_Redis with redisSinkType
// LOGGING_SINK writes each JSON message as the hash log:MESSAGE_ID, each
// of its fields a field (MessageToRedisLogs), with the hash writer's
// redisInsertTimeAsLong; with a timestamp the hash
// is log:EPOCH_MILLIS:MESSAGE_ID and has timestampAsLong too, a ttl
// expires it, and a message that is not JSON is dropped.
func TestGcloudDataflowProvidedPubSubToRedisLogs(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvPubSub)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-lredis-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	inst, auth := redisForDataflow(t, h, project, "dflredis-"+suffix, "default")
	rc := redis.NewClient(&redis.Options{Addr: net.JoinHostPort(inst.GetHost(), strconv.Itoa(int(inst.GetPort()))), Password: auth})
	t.Cleanup(func() { _ = rc.Close() })
	topic, sub := redisTopic(t, ctx, h, project, "provided-lredis-"+suffix)
	ids := redisPublish(t, ctx, h, topic, &pubsubpb.PubsubMessage{Data: []byte(`{"level": "INFO", "msg": "started"}`)},
		&pubsubpb.PubsubMessage{Data: []byte(`{"level": "WARN", "timestamp": "2026-12-01T10:00:00"}`)},
		&pubsubpb.PubsubMessage{Data: []byte("not json")})

	gc := gcloudDataflow(t, h, project)
	out, err := gc("dataflow", "flex-template", "run", "provided-lredis-"+suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/Cloud_PubSub_to_Redis",
		"--temp-location=gs://"+bucket+"/tmp",
		"--parameters=^;^inputSubscription="+sub+";redisHost="+inst.GetHost()+";redisPort="+strconv.Itoa(int(inst.GetPort()))+
			";redisPassword="+auth+";redisSinkType=LOGGING_SINK;ttl=600",
		"--format=value(job.id)")
	if err != nil {
		t.Fatalf("gcloud dataflow flex-template run: %v\n%s", err, out)
	}
	id := strings.TrimSpace(out)
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Cloud_PubSub_to_Redis", id)
	plain := "log:" + ids[0]
	var stamped string
	for deadline := time.Now().Add(6 * time.Minute); ; time.Sleep(3 * time.Second) {
		keys, _ := rc.Keys(ctx, "log:*").Result()
		sort.Strings(keys)
		if len(keys) == 2 {
			for _, k := range keys {
				if k != plain {
					stamped = k
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Redis has the keys %v; want %s and a stamped one:\n%s", keys, plain, jobMessages(t, ctx, c, project, id))
		}
	}
	if !strings.HasPrefix(stamped, "log:") || !strings.HasSuffix(stamped, ":"+ids[1]) {
		t.Errorf("the timestamped message's hash is %q; want log:EPOCH_MILLIS:%s", stamped, ids[1])
	}
	// The hash writer (RedisHashIO) adds redisInsertTimeAsLong to each
	// hash it writes, as with HASH_SINK.
	if got, err := rc.HGetAll(ctx, plain).Result(); err != nil || len(got) != 3 || got["level"] != "INFO" || got["msg"] != "started" ||
		got["redisInsertTimeAsLong"] == "" {
		t.Errorf("HGETALL %s = %v, %v; want level=INFO msg=started and redisInsertTimeAsLong", plain, got, err)
	}
	if got, err := rc.HGetAll(ctx, stamped).Result(); err != nil || got["level"] != "WARN" || got["timestampAsLong"] == "" ||
		!strings.Contains(stamped, ":"+got["timestampAsLong"]+":") {
		t.Errorf("HGETALL %s = %v, %v; want level=WARN and its timestampAsLong in the key", stamped, got, err)
	}
	if ttl, err := rc.TTL(ctx, plain).Result(); err != nil || ttl <= 0 || ttl > 600*time.Second {
		t.Errorf("TTL %s = %v, %v; want up to 600 s", plain, ttl, err)
	}
	if n, _ := rc.Exists(ctx, "log:"+ids[2]).Result(); n != 0 {
		t.Errorf("the message that is not JSON was written as log:%s", ids[2])
	}
	if out, err := gc("dataflow", "jobs", "cancel", id, "--region=us-central1"); err != nil {
		t.Fatalf("gcloud dataflow jobs cancel: %v\n%s", err, out)
	}
	if j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_CANCELLED {
		t.Fatalf("the cancelled job is %s", j.CurrentState)
	}
}
