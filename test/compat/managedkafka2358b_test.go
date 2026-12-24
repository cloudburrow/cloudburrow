//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	adminpb "cloud.google.com/go/iam/admin/apiv1/adminpb"
	credentialspb "cloud.google.com/go/iam/credentials/apiv1/credentialspb"
	managedkafka "cloud.google.com/go/managedkafka/apiv1"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/storage"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// mkAccount is a new service account of project and a minter of its
// access tokens (IAM Credentials' generateAccessToken, with lifetime), as
// the ADC fixture's account, granted Service Account Token Creator on it.
func mkAccount(t *testing.T, h *Harness, project, prefix string) (string, func(lifetime time.Duration) string) {
	t.Helper()
	sa := newServiceAccount(t, h, project, prefix)
	me, ts := instanceAccount(t)
	grantOn(t, h, sa.GetName(), "roles/iam.serviceAccountTokenCreator", "serviceAccount:"+me)
	ic := iamCredentialsAs(t, h, ts)
	return sa.GetEmail(), func(lifetime time.Duration) string {
		t.Helper()
		resp, err := ic.GenerateAccessToken(context.Background(), &credentialspb.GenerateAccessTokenRequest{
			Name: "projects/-/serviceAccounts/" + sa.GetEmail(), Scope: []string{"https://www.googleapis.com/auth/cloud-platform"},
			Lifetime: durationpb.New(lifetime)})
		if err != nil {
			t.Fatalf("GenerateAccessToken for %s: %v", sa.GetEmail(), err)
		}
		return resp.GetAccessToken()
	}
}

// mkPlain is SASL/PLAIN with the principal's email and an access token,
// as Google documents it.
func mkPlain(email, token string) sasl.Mechanism {
	return plain.Auth{User: email, Pass: token}.AsMechanism()
}

// mkProduce produces one record to topic, answering the first error.
func mkProduce(ctx context.Context, cl *kgo.Client, topic, value string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return cl.ProduceSync(ctx, &kgo.Record{Topic: topic, Value: []byte(value)}).FirstErr()
}

// TestManagedKafkaAclsAndAuth (#2358 round 2): Kafka ACLs through both
// transports of the official client, enforced by the brokers on every
// principal as Google's are, and the ways a client authenticates:
//
//   - with no ACL on a topic, every authenticated principal may use it
//     (allow.everyone.if.no.acl.found); CreateAcl topic/orders for alice
//     alone refuses bob, TOPIC_AUTHORIZATION_FAILED, to franz-go;
//     AddAclEntry lets him in, UpdateAcl (with the etag; a stale one
//     ABORTED) replaces the entries, RemoveAclEntry of the last entry
//     deletes the ACL; AddAclEntry of a missing ACL creates it; kadm sees
//     the API's bindings and the API Kafka's;
//   - PLAIN with a service account key the instance issued, base64 of its
//     JSON, as the password; a deleted key or another's name is refused;
//   - a session ends with its access token: a client whose token expires
//     is cut off at its re-authentication, one with a token callback
//     carries on;
//   - a pod in the instance's cluster resolves the bootstrap address and
//     lists the topics with Apache Kafka's own CLI.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateAcl, google.cloud.managedkafka.v1.ManagedKafka/GetAcl, google.cloud.managedkafka.v1.ManagedKafka/ListAcls, google.cloud.managedkafka.v1.ManagedKafka/UpdateAcl, google.cloud.managedkafka.v1.ManagedKafka/DeleteAcl, google.cloud.managedkafka.v1.ManagedKafka/AddAclEntry, google.cloud.managedkafka.v1.ManagedKafka/RemoveAclEntry
// unverified: google.cloud.managedkafka.v1.ManagedKafka/CreateAcl ALREADY_EXISTS: an ACL whose pattern has entries (docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/kafka-acls/update-kafka-acls)
// unverified: google.cloud.managedkafka.v1.ManagedKafka/UpdateAcl ABORTED: a stale etag (docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/kafka-acls/update-kafka-acls)
// unverified: google.cloud.managedkafka.v1.ManagedKafka/AddAclEntry ALREADY_EXISTS: an entry the ACL has
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/kafka-acls/update-kafka-acls.
func TestManagedKafkaAclsAndAuth(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	// The accounts the ACLs name need a project Resource Manager knows.
	project := iamProject(t, h, "mk-")
	clients := mkClients(t, h)
	g, r := clients["grpc"], clients["rest"]
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	cl := mkCreate(t, h, g, project, fmt.Sprintf("acl-%d", time.Now().UnixNano()%1e6))
	if _, err := g.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: "orders",
		Topic: &mkpb.Topic{PartitionCount: 1, ReplicationFactor: 3}}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	alice, aliceTok := mkAccount(t, h, project, "alice")
	bob, bobTok := mkAccount(t, h, project, "bob")
	// A fresh client each time: ACLs apply to every request.
	produceAs := func(t *testing.T, h *Harness, email, token, topic string) error {
		t.Helper()
		c := mkKafka(t, h, cl, mkPlain(email, token), kgo.RecordRetries(1))
		defer c.Close()
		return mkProduce(ctx, c, topic, "from "+email)
	}
	at, bt := aliceTok(time.Hour), bobTok(time.Hour)
	if err := produceAs(t, h, bob, bt, "orders"); err != nil {
		t.Fatalf("bob, no ACL on the topic: %v", err)
	}

	acl := cl.GetName() + "/acls/topic/orders"
	entry := func(email, perm, op string) *mkpb.AclEntry {
		return &mkpb.AclEntry{Principal: "User:" + email, PermissionType: perm, Operation: op, Host: "*"}
	}
	a, err := g.CreateAcl(ctx, &mkpb.CreateAclRequest{Parent: cl.GetName(), AclId: "topic/orders",
		Acl: &mkpb.Acl{AclEntries: []*mkpb.AclEntry{entry(alice, "ALLOW", "ALL")}}})
	if err != nil || a.GetName() != acl || a.GetResourceType() != "TOPIC" || a.GetResourceName() != "orders" ||
		a.GetPatternType() != "LITERAL" || a.GetEtag() == "" || len(a.GetAclEntries()) != 1 {
		t.Fatalf("CreateAcl = %v, %v", a, err)
	}
	_, err = g.CreateAcl(ctx, &mkpb.CreateAclRequest{Parent: cl.GetName(), AclId: "topic/orders",
		Acl: &mkpb.Acl{AclEntries: []*mkpb.AclEntry{entry(bob, "ALLOW", "ALL")}}})
	mkWant(t, "CreateAcl again", err, codes.AlreadyExists)
	if err := produceAs(t, h, bob, bt, "orders"); !errors.Is(err, kerr.TopicAuthorizationFailed) {
		t.Errorf("bob, with an ACL for alice alone: %v, want TOPIC_AUTHORIZATION_FAILED", err)
	}
	if err := produceAs(t, h, alice, at, "orders"); err != nil {
		t.Errorf("alice, allowed: %v", err)
	}

	add, err := r.AddAclEntry(ctx, &mkpb.AddAclEntryRequest{Acl: acl, AclEntry: entry(bob, "ALLOW", "WRITE")})
	if err != nil || add.GetAclCreated() || len(add.GetAcl().GetAclEntries()) != 2 {
		t.Fatalf("AddAclEntry bob WRITE = %v, %v", add, err)
	}
	_, err = r.AddAclEntry(ctx, &mkpb.AddAclEntryRequest{Acl: acl, AclEntry: entry(bob, "ALLOW", "WRITE")})
	mkWant(t, "AddAclEntry of an entry it has", err, codes.AlreadyExists)
	if err := produceAs(t, h, bob, bt, "orders"); err != nil {
		t.Errorf("bob, after AddAclEntry: %v", err)
	}
	// kadm reads the same bindings.
	adm := kadm.NewClient(mkKafka(t, h, cl, mkPlain(alice, at)))
	described, err := adm.DescribeACLs(ctx, kadm.NewACLs().Topics("orders").ResourcePatternType(kadm.ACLPatternLiteral).
		Allow("User:"+bob).AllowHosts("*").Operations(kadm.OpWrite))
	if err != nil || len(described) != 1 || len(described[0].Described) != 1 {
		t.Errorf("kadm DescribeACLs of bob's entry = %v, %v", described, err)
	}

	cur, err := r.GetAcl(ctx, &mkpb.GetAclRequest{Name: acl})
	if err != nil || len(cur.GetAclEntries()) != 2 {
		t.Fatalf("GetAcl = %v, %v", cur, err)
	}
	_, err = g.UpdateAcl(ctx, &mkpb.UpdateAclRequest{Acl: &mkpb.Acl{Name: acl, Etag: a.GetEtag(), AclEntries: []*mkpb.AclEntry{entry(alice, "ALLOW", "ALL")}}})
	mkWant(t, "UpdateAcl with a stale etag", err, codes.Aborted)
	_, err = g.UpdateAcl(ctx, &mkpb.UpdateAclRequest{Acl: &mkpb.Acl{Name: acl, Etag: cur.GetEtag()}})
	mkWant(t, "UpdateAcl with no entries", err, codes.InvalidArgument)
	up, err := g.UpdateAcl(ctx, &mkpb.UpdateAclRequest{Acl: &mkpb.Acl{Name: acl, Etag: cur.GetEtag(),
		AclEntries: []*mkpb.AclEntry{entry(alice, "ALLOW", "ALL"), entry(bob, "DENY", "WRITE")}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"acl_entries"}}})
	if err != nil || len(up.GetAclEntries()) != 2 || up.GetEtag() == cur.GetEtag() {
		t.Fatalf("UpdateAcl = %v, %v", up, err)
	}
	if err := produceAs(t, h, bob, bt, "orders"); !errors.Is(err, kerr.TopicAuthorizationFailed) {
		t.Errorf("bob, denied: %v, want TOPIC_AUTHORIZATION_FAILED", err)
	}

	rm, err := g.RemoveAclEntry(ctx, &mkpb.RemoveAclEntryRequest{Acl: acl, AclEntry: entry(bob, "DENY", "WRITE")})
	if err != nil || rm.GetAcl() == nil || rm.GetAclDeleted() {
		t.Fatalf("RemoveAclEntry of one of two = %v, %v", rm, err)
	}
	_, err = g.RemoveAclEntry(ctx, &mkpb.RemoveAclEntryRequest{Acl: acl, AclEntry: entry(bob, "DENY", "WRITE")})
	mkWant(t, "RemoveAclEntry of an entry it lacks", err, codes.NotFound)
	rm, err = r.RemoveAclEntry(ctx, &mkpb.RemoveAclEntryRequest{Acl: acl, AclEntry: entry(alice, "allow", "all")})
	if err != nil || !rm.GetAclDeleted() {
		t.Fatalf("RemoveAclEntry of the last = %v, %v", rm, err)
	}
	_, err = g.GetAcl(ctx, &mkpb.GetAclRequest{Name: acl})
	mkWant(t, "GetAcl after the last entry went", err, codes.NotFound)
	if err := produceAs(t, h, bob, bt, "orders"); err != nil {
		t.Errorf("bob, the ACL gone: %v", err)
	}

	// AddAclEntry creates a missing ACL; a prefixed pattern and the
	// cluster's.
	add, err = g.AddAclEntry(ctx, &mkpb.AddAclEntryRequest{Acl: cl.GetName() + "/acls/consumerGroupPrefixed/app-", AclEntry: entry("*", "ALLOW", "READ")})
	if err != nil || !add.GetAclCreated() || add.GetAcl().GetResourceType() != "GROUP" || add.GetAcl().GetPatternType() != "PREFIXED" {
		t.Fatalf("AddAclEntry of a new ACL = %v, %v", add, err)
	}
	if _, err := r.CreateAcl(ctx, &mkpb.CreateAclRequest{Parent: cl.GetName(), AclId: "cluster",
		Acl: &mkpb.Acl{AclEntries: []*mkpb.AclEntry{entry(alice, "ALLOW", "DESCRIBE_CONFIGS"), entry(alice, "ALLOW", "ALTER"), entry(alice, "ALLOW", "DESCRIBE")}}}); err != nil {
		t.Fatalf("CreateAcl cluster: %v", err)
	}
	// An ACL Kafka's own tools made is listed: alice may, with ALTER on
	// the cluster, as Kafka requires of CreateAcls.
	if res, err := adm.CreateACLs(ctx, kadm.NewACLs().Topics("audit").ResourcePatternType(kadm.ACLPatternLiteral).
		Allow("User:"+bob).AllowHosts("*").Operations(kadm.OpRead)); err != nil || res[0].Err != nil {
		t.Fatalf("kadm CreateACLs: %v, %v", err, res)
	}
	for transport, c := range clients {
		names := map[string]bool{}
		it := c.ListAcls(ctx, &mkpb.ListAclsRequest{Parent: cl.GetName()})
		for {
			a, err := it.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				t.Fatalf("%s ListAcls: %v", transport, err)
			}
			names[strings.TrimPrefix(a.GetName(), cl.GetName()+"/acls/")] = true
		}
		for _, want := range []string{"cluster", "consumerGroupPrefixed/app-", "topic/audit"} {
			if !names[want] {
				t.Errorf("%s ListAcls lacks %s: %v", transport, want, names)
			}
		}
	}
	if err := r.DeleteAcl(ctx, &mkpb.DeleteAclRequest{Name: cl.GetName() + "/acls/cluster"}); err != nil {
		t.Errorf("DeleteAcl: %v", err)
	}
	err = g.DeleteAcl(ctx, &mkpb.DeleteAclRequest{Name: cl.GetName() + "/acls/cluster"})
	mkWant(t, "DeleteAcl again", err, codes.NotFound)
	_, err = g.CreateAcl(ctx, &mkpb.CreateAclRequest{Parent: cl.GetName(), AclId: "topic/x",
		Acl: &mkpb.Acl{AclEntries: []*mkpb.AclEntry{{Principal: "User:" + bob, PermissionType: "ALLOW", Operation: "READ", Host: "10.0.0.1"}}}})
	mkWant(t, "an entry whose host is not *", err, codes.InvalidArgument)
	_, err = r.CreateAcl(ctx, &mkpb.CreateAclRequest{Parent: cl.GetName(), AclId: "topics/x",
		Acl: &mkpb.Acl{AclEntries: []*mkpb.AclEntry{entry(bob, "ALLOW", "READ")}}})
	mkWant(t, "an acl_id of no form", err, codes.InvalidArgument)

	t.Run("service account key", func(t *testing.T) {
		h := h.For(t)
		ia := iamAdmin(t, h)
		key, err := ia.CreateServiceAccountKey(authed(t, h, ctx), &adminpb.CreateServiceAccountKeyRequest{Name: "projects/" + project + "/serviceAccounts/" + alice})
		if err != nil {
			t.Fatalf("CreateServiceAccountKey: %v", err)
		}
		// Google: "base64 -w 0 < my_service_account_key.json" is the password.
		pass := base64.StdEncoding.EncodeToString(key.GetPrivateKeyData())
		if err := produceAs(t, h, alice, pass, "orders"); err != nil {
			t.Errorf("PLAIN with alice's key: %v", err)
		}
		if err := produceAs(t, h, bob, pass, "orders"); err == nil {
			t.Error("PLAIN with alice's key as bob succeeded")
		}
		if err := ia.DeleteServiceAccountKey(ctx, &adminpb.DeleteServiceAccountKeyRequest{Name: key.GetName()}); err != nil {
			t.Fatalf("DeleteServiceAccountKey: %v", err)
		}
		if err := produceAs(t, h, alice, pass, "orders"); err == nil {
			t.Error("PLAIN with a deleted key succeeded")
		}
	})

	t.Run("an expired token ends the session", func(t *testing.T) {
		h := h.For(t)
		// A static token of 20 seconds: the front gives the session that
		// lifetime; franz-go re-authenticates before it ends, with the
		// same token, which has expired by then, and the session ends.
		static := mkKafka(t, h, cl, mkPlain(alice, aliceTok(20*time.Second)), kgo.RecordRetries(2))
		// A token callback, as GcpLoginCallbackHandler refreshes.
		refreshing := mkKafka(t, h, cl, plain.Plain(func(context.Context) (plain.Auth, error) {
			return plain.Auth{User: alice, Pass: aliceTok(20 * time.Second)}, nil
		}), kgo.RecordRetries(2))
		for name, c := range map[string]*kgo.Client{"static": static, "refreshing": refreshing} {
			if err := mkProduce(ctx, c, "orders", "before"); err != nil {
				t.Fatalf("%s, before the token expires: %v", name, err)
			}
		}
		time.Sleep(30 * time.Second)
		if err := mkProduce(ctx, static, "orders", "after"); err == nil {
			t.Error("a client whose token expired 10 seconds ago still produced")
		}
		if err := mkProduce(ctx, refreshing, "orders", "after"); err != nil {
			t.Errorf("a client that refreshes its token: %v", err)
		}
	})

	t.Run("a pod resolves the bootstrap address", func(t *testing.T) {
		h := h.For(t)
		mkPodClient(t, h, cl, alice, aliceTok(time.Hour))
	})
}

// mkPodClient runs Apache Kafka's own CLI in a pod of the instance's
// cluster against the cluster's bootstrap address, as Google documents a
// client in the cluster's network: SASL_SSL, PLAIN with an access token,
// the instance's CA as the trust store. Its output must list orders.
func mkPodClient(t *testing.T, h *Harness, cl *mkpb.Cluster, email, token string) {
	t.Helper()
	kc := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kc == "" {
		t.Skipf("%s is not set", envKubeconfig)
	}
	caFile := os.Getenv(EnvManagedKafkaCA) // a file, not an endpoint
	if caFile == "" {
		t.Skipf("%s is not set", EnvManagedKafkaCA)
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatalf("the CA: %v", err)
	}
	bootstrap := mkBootstrap(t, h, cl)
	name := fmt.Sprintf("mk-client-%d", time.Now().UnixNano()%1e6)
	script := `set -e
printf '%s' "$CA" > /tmp/ca.pem
keytool -importcert -noprompt -alias cb -file /tmp/ca.pem -keystore /tmp/ts.jks -storepass changeit >/dev/null
cat > /tmp/c.properties <<EOF
security.protocol=SASL_SSL
sasl.mechanism=PLAIN
sasl.jaas.config=org.apache.kafka.common.security.plain.PlainLoginModule required username="$KAFKA_USER" password="$KAFKA_PASS";
ssl.truststore.location=/tmp/ts.jks
ssl.truststore.password=changeit
EOF
# CoreDNS reloads its rules within 30 seconds of a cluster's creation.
for i in $(seq 1 12); do
  if /opt/kafka/bin/kafka-topics.sh --bootstrap-server "$BOOTSTRAP" --command-config /tmp/c.properties --list; then exit 0; fi
  sleep 5
done
exit 1
`
	q := func(s string) string { b, _ := jsonMarshalString(s); return b }
	manifest := `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"` + name + `","namespace":"default"},"spec":{"restartPolicy":"Never",
"containers":[{"name":"c","image":"` + components.ManagedKafkaImage + `",
"imagePullPolicy":"IfNotPresent","command":["sh","-c",` + q(script) + `],
"env":[{"name":"CA","value":` + q(string(ca)) + `},{"name":"KAFKA_USER","value":` + q(email) + `},{"name":"KAFKA_PASS","value":` + q(token) + `},
{"name":"BOOTSTRAP","value":` + q(bootstrap) + `}]}]}}`
	if out, err := kubectlRun(kc, manifest, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("apply the client pod: %v: %s", err, out)
	}
	t.Cleanup(func() { _, _ = kubectlRun(kc, "", time.Minute, "-n", "default", "delete", "pod", name, "--wait=false") })
	deadline := time.Now().Add(4 * time.Minute)
	for {
		phase, _ := kubectlRun(kc, "", time.Minute, "-n", "default", "get", "pod", name, "-o", "jsonpath={.status.phase}")
		if phase == "Succeeded" || phase == "Failed" || time.Now().After(deadline) {
			logs, _ := kubectlRun(kc, "", time.Minute, "-n", "default", "logs", name)
			if phase != "Succeeded" || !strings.Contains(logs, "orders") {
				t.Fatalf("the pod's client is %q:\n%s", phase, logs)
			}
			return
		}
		time.Sleep(3 * time.Second)
	}
}

// TestManagedKafkaConnect (#2358 round 2): Managed Kafka Connect through
// both transports of the official client: a Connect cluster on a cluster,
// its workers Apache Kafka's Connect runtime with Google's connector
// plugins; connectors moving records Pub/Sub to Kafka (Pub/Sub Source),
// Kafka to Pub/Sub (Pub/Sub Sink) and Kafka to Cloud Storage (Cloud
// Storage Sink), the instance's Pub/Sub and Cloud Storage reached at
// Google's names; pause, resume, stop and restart; Google's required
// configurations checked; the PostgreSQL source UNIMPLEMENTED.
//
// covers: google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/GetConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/ListConnectClusters, google.cloud.managedkafka.v1.ManagedKafkaConnect/UpdateConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/DeleteConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/GetConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/ListConnectors, google.cloud.managedkafka.v1.ManagedKafkaConnect/UpdateConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/DeleteConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/PauseConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/ResumeConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/StopConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/RestartConnector
func TestManagedKafkaConnect(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	project := h.Project()
	clients := mkClients(t, h)
	g := clients["grpc"]
	cc, cr := mkConnectClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	defer cancel()
	cl := mkCreate(t, h, g, project, fmt.Sprintf("kc-%d", time.Now().UnixNano()%1e6))
	for _, topic := range []string{"from-pubsub", "to-pubsub", "to-gcs"} {
		if _, err := g.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: topic,
			Topic: &mkpb.Topic{PartitionCount: 1, ReplicationFactor: 3}}); err != nil {
			t.Fatalf("CreateTopic %s: %v", topic, err)
		}
	}
	parent := "projects/" + project + "/locations/us-central1"
	ccID := fmt.Sprintf("connect-%d", time.Now().UnixNano()%1e6)
	ccName := parent + "/connectClusters/" + ccID
	subnet := "projects/" + project + "/regions/us-central1/subnetworks/default"
	spec := func() *mkpb.ConnectCluster {
		return &mkpb.ConnectCluster{KafkaCluster: cl.GetName(), Labels: map[string]string{"env": "a"},
			CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
			PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: &mkpb.ConnectGcpConfig{
				AccessConfig: &mkpb.ConnectAccessConfig{NetworkConfigs: []*mkpb.ConnectNetworkConfig{{PrimarySubnet: subnet}}}}}}
	}
	bad := spec()
	bad.CapacityConfig.VcpuCount = 2
	_, err := cr.CreateConnectCluster(ctx, &mkpb.CreateConnectClusterRequest{Parent: parent, ConnectClusterId: ccID, ConnectCluster: bad})
	mkWant(t, "a Connect cluster of 2 vCPUs", err, codes.InvalidArgument)
	op, err := cc.CreateConnectCluster(ctx, &mkpb.CreateConnectClusterRequest{Parent: parent, ConnectClusterId: ccID, ConnectCluster: spec()})
	if err != nil {
		t.Fatalf("CreateConnectCluster: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		if op, err := cc.DeleteConnectCluster(ctx, &mkpb.DeleteConnectClusterRequest{Name: ccName}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	got, err := op.Wait(ctx)
	if err != nil || got.GetState() != mkpb.ConnectCluster_ACTIVE || got.GetKafkaCluster() != cl.GetName() {
		t.Fatalf("CreateConnectCluster's operation = %v, %v", got, err)
	}
	it := cr.ListConnectClusters(ctx, &mkpb.ListConnectClustersRequest{Parent: parent})
	found := false
	for {
		c, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatalf("ListConnectClusters: %v", err)
		}
		found = found || c.GetName() == ccName
	}
	if !found {
		t.Errorf("ListConnectClusters lacks %s", ccName)
	}
	uop, err := cr.UpdateConnectCluster(ctx, &mkpb.UpdateConnectClusterRequest{ConnectCluster: &mkpb.ConnectCluster{Name: ccName, Labels: map[string]string{"env": "b"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
	if err != nil {
		t.Fatalf("UpdateConnectCluster: %v", err)
	}
	if u, err := uop.Wait(ctx); err != nil || u.GetLabels()["env"] != "b" {
		t.Fatalf("UpdateConnectCluster's operation = %v, %v", u, err)
	}

	ps := pubsubClient(t, h)
	st := storageClient(t, h)
	inTopic, outTopic := "projects/"+project+"/topics/kc-in", "projects/"+project+"/topics/kc-out"
	inSub, outSub := "projects/"+project+"/subscriptions/kc-in-sub", "projects/"+project+"/subscriptions/kc-out-sub"
	mkPubSub(t, h, ps, inTopic, inSub)
	mkPubSub(t, h, ps, outTopic, outSub)
	bucket := project + "-kc"
	if err := st.Bucket(bucket).Create(ctx, project, nil); err != nil {
		t.Fatalf("create the bucket: %v", err)
	}
	t.Cleanup(func() { emptyAndDelete(context.Background(), st.Bucket(bucket)) })

	create := func(c *managedkafka.ManagedKafkaConnectClient, id string, configs map[string]string) (*mkpb.Connector, error) {
		return c.CreateConnector(ctx, &mkpb.CreateConnectorRequest{Parent: ccName, ConnectorId: id, Connector: &mkpb.Connector{Configs: configs}})
	}
	_, err = create(cr, "no-sub", map[string]string{"connector.class": "com.google.pubsub.kafka.source.CloudPubSubSourceConnector",
		"cps.project": project, "kafka.topic": "from-pubsub"})
	mkWant(t, "a Pub/Sub source without cps.subscription", err, codes.InvalidArgument)
	_, err = create(cc, "pg", map[string]string{"connector.class": "io.debezium.connector.postgresql.PostgresConnector"})
	mkWant(t, "a PostgreSQL source without database.dbname", err, codes.InvalidArgument)
	_, err = create(cc, "custom", map[string]string{"connector.class": "com.example.Mine"})
	mkWant(t, "a custom plugin", err, codes.InvalidArgument)

	src, err := create(cc, "ps-source", map[string]string{"connector.class": "com.google.pubsub.kafka.source.CloudPubSubSourceConnector",
		"tasks.max": "1", "cps.project": project, "cps.subscription": "kc-in-sub", "kafka.topic": "from-pubsub",
		// Google's Pub/Sub Source sample's converters.
		"key.converter": "org.apache.kafka.connect.storage.StringConverter", "value.converter": "org.apache.kafka.connect.converters.ByteArrayConverter"})
	if err != nil || src.GetName() != ccName+"/connectors/ps-source" {
		t.Fatalf("CreateConnector ps-source = %v, %v", src, err)
	}
	if _, err := create(cr, "ps-sink", map[string]string{"connector.class": "com.google.pubsub.kafka.sink.CloudPubSubSinkConnector",
		"tasks.max": "1", "topics": "to-pubsub", "cps.project": project, "cps.topic": "kc-out",
		"value.converter": "org.apache.kafka.connect.storage.StringConverter"}); err != nil {
		t.Fatalf("CreateConnector ps-sink: %v", err)
	}
	if _, err := create(cc, "gcs-sink", map[string]string{"connector.class": "io.aiven.kafka.connect.gcs.GcsSinkConnector",
		"tasks.max": "1", "topics": "to-gcs", "gcs.bucket.name": bucket, "gcs.credentials.default": "true",
		"format.output.type": "jsonl", "file.flush.size": "1", "file.compression.type": "none",
		"value.converter": "org.apache.kafka.connect.storage.StringConverter"}); err != nil {
		t.Fatalf("CreateConnector gcs-sink: %v", err)
	}
	waitRunning := func(id string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			c, err := cc.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: ccName + "/connectors/" + id})
			if err == nil && c.GetState() == mkpb.Connector_RUNNING {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("connector %s: %v, %v", id, c.GetState(), err)
			}
			time.Sleep(2 * time.Second)
		}
	}
	for _, id := range []string{"ps-source", "ps-sink", "gcs-sink"} {
		waitRunning(id)
	}

	// Pub/Sub to Kafka.
	if _, err := ps.Publisher(inTopic).Publish(ctx, mkMessage("hello from pubsub")).Get(ctx); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	mech, _, _ := mkOAuth(t)
	consumer := mkKafka(t, h, cl, mech, kgo.ConsumeTopics("from-pubsub"), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if v := mkConsumeOne(t, ctx, consumer); v != "hello from pubsub" {
		t.Errorf("Pub/Sub Source: Kafka got %q", v)
	}
	// Kafka to Pub/Sub and to Cloud Storage.
	producer := mkKafka(t, h, cl, mech)
	if err := mkProduce(ctx, producer, "to-pubsub", "hello from kafka"); err != nil {
		t.Fatalf("produce to-pubsub: %v", err)
	}
	if v := mkReceiveOne(t, ctx, ps, outSub); v != "hello from kafka" {
		t.Errorf("Pub/Sub Sink: Pub/Sub got %q", v)
	}
	if err := mkProduce(ctx, producer, "to-gcs", "hello storage"); err != nil {
		t.Fatalf("produce to-gcs: %v", err)
	}
	if obj := mkWaitObject(t, ctx, st, bucket, "hello storage"); obj == "" {
		t.Error("Cloud Storage Sink: no object holds the record")
	}

	// List; pause, resume, stop, restart; update; delete.
	names := map[string]bool{}
	cit := cr.ListConnectors(ctx, &mkpb.ListConnectorsRequest{Parent: ccName})
	for {
		c, err := cit.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatalf("ListConnectors: %v", err)
		}
		names[c.GetName()] = true
	}
	if len(names) != 3 {
		t.Errorf("ListConnectors = %v", names)
	}
	sink := ccName + "/connectors/ps-sink"
	state := func(want mkpb.Connector_State) {
		t.Helper()
		deadline := time.Now().Add(time.Minute)
		for {
			c, err := cr.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: sink})
			if err == nil && c.GetState() == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("connector ps-sink: %v, %v, want %v", c.GetState(), err, want)
			}
			time.Sleep(time.Second)
		}
	}
	if _, err := cc.PauseConnector(ctx, &mkpb.PauseConnectorRequest{Name: sink}); err != nil {
		t.Fatalf("PauseConnector: %v", err)
	}
	state(mkpb.Connector_PAUSED)
	if _, err := cr.ResumeConnector(ctx, &mkpb.ResumeConnectorRequest{Name: sink}); err != nil {
		t.Fatalf("ResumeConnector: %v", err)
	}
	state(mkpb.Connector_RUNNING)
	if _, err := cc.StopConnector(ctx, &mkpb.StopConnectorRequest{Name: sink}); err != nil {
		t.Fatalf("StopConnector: %v", err)
	}
	state(mkpb.Connector_STOPPED)
	if _, err := cr.RestartConnector(ctx, &mkpb.RestartConnectorRequest{Name: sink}); err != nil {
		t.Fatalf("RestartConnector: %v", err)
	}
	state(mkpb.Connector_RUNNING)
	upd, err := cc.UpdateConnector(ctx, &mkpb.UpdateConnectorRequest{Connector: &mkpb.Connector{Name: sink,
		Configs: map[string]string{"connector.class": "com.google.pubsub.kafka.sink.CloudPubSubSinkConnector", "tasks.max": "1",
			"topics": "to-pubsub", "cps.project": project, "cps.topic": "kc-out", "maxBufferSize": "10"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"configs"}}})
	if err != nil || upd.GetConfigs()["maxBufferSize"] != "10" {
		t.Errorf("UpdateConnector = %v, %v", upd, err)
	}
	if err := cr.DeleteConnector(ctx, &mkpb.DeleteConnectorRequest{Name: sink}); err != nil {
		t.Errorf("DeleteConnector: %v", err)
	}
	_, err = cc.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: sink})
	mkWant(t, "GetConnector after delete", err, codes.NotFound)
	dop, err := cc.DeleteConnectCluster(ctx, &mkpb.DeleteConnectClusterRequest{Name: ccName})
	if err != nil {
		t.Fatalf("DeleteConnectCluster: %v", err)
	}
	if err := dop.Wait(ctx); err != nil {
		t.Fatalf("DeleteConnectCluster's operation: %v", err)
	}
	_, err = cc.GetConnectCluster(ctx, &mkpb.GetConnectClusterRequest{Name: ccName})
	mkWant(t, "GetConnectCluster after delete", err, codes.NotFound)
}

// TestManagedKafkaResize (#2358 round 2): Google's sizing. A cluster of 3
// vCPUs runs three brokers; resized to 45 vCPUs (still three brokers, of
// 15 vCPUs each), its brokers restart one at a time, a record produced
// before is still there; 46 vCPUs would need a fourth broker, lowering the
// average vCPU per broker from 15 to 11.5, more than 10%,
// INVALID_ARGUMENT unless allow_broker_downscale_on_cluster_upscale,
// with which the fourth broker joins and serves.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster
// unverified: google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster INVALID_ARGUMENT: the wording of the 10% rule
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/update-cluster.
func TestManagedKafkaResize(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	project := h.Project()
	g := mkClients(t, h)["grpc"]
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	defer cancel()
	cl := mkCreate(t, h, g, project, fmt.Sprintf("rs-%d", time.Now().UnixNano()%1e6))
	if _, err := g.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: "kept",
		Topic: &mkpb.Topic{PartitionCount: 3, ReplicationFactor: 3}}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	mech, _, _ := mkOAuth(t)
	if err := mkProduce(ctx, mkKafka(t, h, cl, mech), "kept", "before"); err != nil {
		t.Fatalf("produce: %v", err)
	}
	brokers := func() int {
		t.Helper()
		adm := kadm.NewClient(mkKafka(t, h, cl, mech))
		defer adm.Close()
		m, err := adm.BrokerMetadata(ctx)
		if err != nil {
			t.Fatalf("BrokerMetadata: %v", err)
		}
		return len(m.Brokers)
	}
	update := func(vcpus int64, allow bool) error {
		if allow {
			// update_options is newer than the pinned Go client: its JSON,
			// as gcloud's --allow-broker-downscale-on-cluster-upscale sends.
			return mkPatchAllowDownscale(t, h, ctx, g, cl.GetName(), vcpus)
		}
		c := &mkpb.Cluster{Name: cl.GetName(), CapacityConfig: &mkpb.CapacityConfig{VcpuCount: vcpus, MemoryBytes: vcpus << 30}}
		op, err := g.UpdateCluster(ctx, &mkpb.UpdateClusterRequest{Cluster: c, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"capacity_config"}}})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	if err := update(45, false); err != nil {
		t.Fatalf("resize to 45 vCPUs: %v", err)
	}
	if n := brokers(); n != 3 {
		t.Errorf("45 vCPUs: %d brokers, want 3", n)
	}
	consumer := mkKafka(t, h, cl, mech, kgo.ConsumeTopics("kept"), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if v := mkConsumeOne(t, ctx, consumer); v != "before" {
		t.Errorf("after the rolling restart, the topic holds %q", v)
	}
	mkWant(t, "46 vCPUs without allow_broker_downscale_on_cluster_upscale", update(46, false), codes.InvalidArgument)
	if err := update(46, true); err != nil {
		t.Fatalf("resize to 46 vCPUs, allowed: %v", err)
	}
	if n := brokers(); n != 4 {
		t.Errorf("46 vCPUs: %d brokers, want 4", n)
	}
	got, err := g.GetCluster(ctx, &mkpb.GetClusterRequest{Name: cl.GetName()})
	if err != nil || got.GetCapacityConfig().GetVcpuCount() != 46 || got.GetState() != mkpb.Cluster_ACTIVE {
		t.Errorf("GetCluster = %v, %v", got, err)
	}
	if err := mkProduce(ctx, mkKafka(t, h, cl, mech), "kept", "after"); err != nil {
		t.Errorf("produce on four brokers: %v", err)
	}
}

// mkConnectClients are the official Managed Kafka Connect client over gRPC
// and over REST.
func mkConnectClients(t *testing.T, h *Harness) (*managedkafka.ManagedKafkaConnectClient, *managedkafka.ManagedKafkaConnectClient) {
	t.Helper()
	addr := h.Endpoint(EnvManagedKafka)
	ctx := h.Context()
	// A Connect cluster's secret files need a credential this instance
	// issued (#3393).
	g, err := managedkafka.NewManagedKafkaConnectClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())), instanceCreds(t, h))
	if err != nil {
		t.Fatal(err)
	}
	r, err := managedkafka.NewManagedKafkaConnectRESTClient(ctx, option.WithEndpoint("http://"+addr), option.WithoutAuthentication(),
		option.WithHTTPClient(instanceHTTPClient(t, h)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close(); _ = r.Close() })
	return g, r
}

// mkPubSub creates a topic and a subscription to it, deleted afterwards.
func mkPubSub(t *testing.T, h *Harness, c *pubsub.Client, topic, sub string) {
	t.Helper()
	if _, err := c.TopicAdminClient.CreateTopic(h.Context(), &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatalf("CreateTopic %s: %v", topic, err)
	}
	if _, err := c.SubscriptionAdminClient.CreateSubscription(h.Context(), &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
		t.Fatalf("CreateSubscription %s: %v", sub, err)
	}
	t.Cleanup(func() {
		_ = c.SubscriptionAdminClient.DeleteSubscription(context.Background(), &pubsubpb.DeleteSubscriptionRequest{Subscription: sub})
		_ = c.TopicAdminClient.DeleteTopic(context.Background(), &pubsubpb.DeleteTopicRequest{Topic: topic})
	})
}

func mkMessage(data string) *pubsub.Message { return &pubsub.Message{Data: []byte(data)} }

// mkConsumeOne is the next record's value a consumer polls, within two
// minutes.
func mkConsumeOne(t *testing.T, ctx context.Context, c *kgo.Client) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		fs := c.PollFetches(ctx)
		if ctx.Err() != nil {
			t.Fatalf("no record within two minutes")
		}
		for _, r := range fs.Records() {
			return string(r.Value)
		}
	}
}

// mkReceiveOne is the next message's data a subscription receives, within
// two minutes.
func mkReceiveOne(t *testing.T, ctx context.Context, c *pubsub.Client, sub string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	got := ""
	err := c.Subscriber(sub).Receive(ctx, func(_ context.Context, m *pubsub.Message) {
		m.Ack()
		if got == "" {
			got = string(m.Data)
			cancel()
		}
	})
	if got == "" {
		t.Fatalf("no message on %s within two minutes: %v", sub, err)
	}
	return got
}

// mkWaitObject is the name of an object of bucket that holds want, within
// two minutes.
func mkWaitObject(t *testing.T, ctx context.Context, c *storage.Client, bucket, want string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		it := c.Bucket(bucket).Objects(ctx, nil)
		for {
			o, err := it.Next()
			if err != nil {
				break
			}
			r, err := c.Bucket(bucket).Object(o.Name).NewReader(ctx)
			if err != nil {
				continue
			}
			var b bytes.Buffer
			_, _ = b.ReadFrom(r)
			_ = r.Close()
			if strings.Contains(b.String(), want) {
				return o.Name
			}
		}
		time.Sleep(3 * time.Second)
	}
	return ""
}

// jsonMarshalString is s as a JSON string.
func jsonMarshalString(s string) (string, error) {
	b, err := json.Marshal(s)
	return string(b), err
}

// mkPatchAllowDownscale resizes a cluster with
// update_options.allow_broker_downscale_on_cluster_upscale, through the
// JSON API, and waits for the operation with the official client.
func mkPatchAllowDownscale(t *testing.T, h *Harness, ctx context.Context, g *managedkafka.Client, name string, vcpus int64) error {
	t.Helper()
	body := fmt.Sprintf(`{"capacityConfig":{"vcpuCount":"%d","memoryBytes":"%d"},"updateOptions":{"allowBrokerDownscaleOnClusterUpscale":true}}`, vcpus, vcpus<<30)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPatch, "http://"+h.Endpoint(EnvManagedKafka)+"/v1/"+name+"?updateMask=capacityConfig,updateOptions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var op struct {
		Name  string `json:"name"`
		Error struct {
			Code    int    `json:"code"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&op)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("PATCH %s: %d %s: %s", name, resp.StatusCode, op.Error.Status, op.Error.Message)
	}
	_, err = g.UpdateClusterOperation(op.Name).Wait(ctx)
	return err
}
