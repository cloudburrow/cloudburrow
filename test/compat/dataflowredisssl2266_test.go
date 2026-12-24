//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	redispb "cloud.google.com/go/redis/apiv1/redispb"
	"github.com/redis/go-redis/v9"
)

// Pub/Sub to Redis's sslEnabled against Memorystore's in-transit
// encryption (#2266 round 4). The template's RedisIO connects with
// Jedis's default SSL socket factory, which trusts the JVM's default CAs
// only, and takes no CA parameter (PubSubToRedis.java at the release
// built). A Memorystore for Redis instance with SERVER_AUTHENTICATION
// serves a certificate of its own CA, which "you must download and
// install on the client accessing your Redis instance"
// (memorystore/docs/redis/about-in-transit-encryption, read 2026-12-01),
// and which no JVM trusts by default; so on Google the template's
// sslEnabled cannot connect to such an instance, and its guide offers
// it for Redis Enterprise's publicly trusted endpoints. CloudBurrow's
// instance's certificate is its own CA's too, so the job fails the TLS
// handshake as Google's does, and writes nothing.

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToRedisSSLUntrustedCA (#2266): with
// sslEnabled true, Cloud_PubSub_to_Redis's job reaches the instance's
// TLS port but refuses its certificate (the instance's own CA, not one of
// the JVM's): the message is never written, while a client that installs
// the instance's CA (server_ca_certs) connects.
func TestDataflowProvidedPubSubToRedisSSLUntrustedCA(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvPubSub)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-redisssl-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)

	mc, _ := memorystoreAdminClient(t, h)
	mctx := memorystoreWait(t)
	parent := "projects/" + project + "/locations/us-central1"
	id := "dfredisssl-" + suffix
	op, err := mc.CreateInstance(mctx, &redispb.CreateInstanceRequest{Parent: parent, InstanceId: id,
		Instance: &redispb.Instance{Tier: redispb.Instance_BASIC, MemorySizeGb: 1, AuthEnabled: true,
			TransitEncryptionMode: redispb.Instance_SERVER_AUTHENTICATION,
			AuthorizedNetwork:     "projects/" + project + "/global/networks/default"}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() {
		if op, err := mc.DeleteInstance(context.Background(), &redispb.DeleteInstanceRequest{Name: parent + "/instances/" + id}); err == nil {
			_ = waitLRODone(memorystoreWait(t), op)
		}
	})
	inst, err := waitLRO(mctx, op)
	if err != nil {
		t.Fatalf("CreateInstance operation: %v", err)
	}
	auth, err := mc.GetInstanceAuthString(authed(t, h, mctx), &redispb.GetInstanceAuthStringRequest{Name: inst.GetName()})
	if err != nil {
		t.Fatalf("GetInstanceAuthString: %v", err)
	}
	var cas []string
	for _, ca := range inst.GetServerCaCerts() {
		cas = append(cas, ca.GetCert())
	}
	if len(cas) == 0 {
		t.Fatal("the instance has no server_ca_certs")
	}
	rc := redis.NewClient(&redis.Options{Addr: net.JoinHostPort(inst.GetHost(), strconv.Itoa(int(inst.GetPort()))), Password: auth.GetAuthString(),
		TLSConfig: trustCA(t, cas)})
	t.Cleanup(func() { _ = rc.Close() })
	// A client with the instance's CA connects.
	if err := rc.Ping(ctx).Err(); err != nil {
		t.Fatalf("PING with the instance's CA: %v", err)
	}

	topic, sub := redisTopic(t, ctx, h, project, "provided-redisssl-"+suffix)
	ids := redisPublish(t, ctx, h, topic, &pubsubpb.PubsubMessage{Data: []byte("apple")})
	p := redisParams(inst, auth.GetAuthString(), sub, "STRING_SINK")
	p["sslEnabled"] = "true"
	jid := launchProvidedFlex(t, ctx, c, project, "Cloud_PubSub_to_Redis", "provided-redisssl-"+suffix, "gs://"+bucket+"/tmp", p)
	cancelOnFailure(t, c, project, jid)
	j := waitDataflowJob(t, ctx, c, project, jid, dataflowpb.JobState_JOB_STATE_RUNNING, dataflowpb.JobState_JOB_STATE_FAILED)
	// The job runs (its launch does not fail) and writes nothing: its
	// workers' TLS handshake with the instance fails (Jedis's
	// SSLHandshakeException, certificate_unknown, in the runner's log,
	// which the job's messages do not carry).
	if j.CurrentState != dataflowpb.JobState_JOB_STATE_RUNNING {
		t.Fatalf("the job is %s; want RUNNING:\n%s", j.CurrentState, jobMessages(t, ctx, c, project, jid))
	}
	time.Sleep(2 * time.Minute)
	if keys, err := rc.Keys(ctx, "*").Result(); err != nil || len(keys) != 0 {
		t.Fatalf("the job wrote %v (%v) through a certificate the JVM does not trust; message %s", keys, err, ids[0])
	}
	msgs := jobMessages(t, ctx, c, project, jid)
	if !strings.Contains(msgs, "PKIX path building failed") && !strings.Contains(msgs, "SSLHandshakeException") {
		t.Logf("the job's messages name no TLS handshake failure:\n%s", msgs)
	}
	if j, err := c.jobs.GetJob(ctx, &dataflowpb.GetJobRequest{ProjectId: project, Location: "us-central1", JobId: jid}); err == nil &&
		j.GetCurrentState() == dataflowpb.JobState_JOB_STATE_RUNNING {
		endJob(t, ctx, c, project, jid, dataflowpb.JobState_JOB_STATE_CANCELLED)
	}
}
