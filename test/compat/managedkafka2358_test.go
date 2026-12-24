//go:build compat

package compat

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	managedkafka "cloud.google.com/go/managedkafka/apiv1"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/oauth"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"golang.org/x/oauth2"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// The Managed Service for Apache Kafka variables (#2358): the API, gRPC
// and JSON on one port; the clusters' SASL_SSL listener; and the CA its
// certificates are signed by.
const (
	EnvManagedKafka        = "CLOUDBURROW_TEST_MANAGEDKAFKA"
	EnvManagedKafkaBrokers = "CLOUDBURROW_TEST_MANAGEDKAFKA_BROKERS"
	EnvManagedKafkaCA      = "CLOUDBURROW_TEST_MANAGEDKAFKA_CA"
)

// mkClients are the official client over gRPC and over REST, pointed at
// the local endpoint.
func mkClients(t *testing.T, h *Harness) map[string]*managedkafka.Client {
	t.Helper()
	addr := h.Endpoint(EnvManagedKafka)
	ctx := h.Context()
	g, err := managedkafka.NewClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	r, err := managedkafka.NewRESTClient(ctx, option.WithEndpoint("http://"+addr), instanceREST())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close(); _ = r.Close() })
	return map[string]*managedkafka.Client{"grpc": g, "rest": r}
}

func mkWant(t *testing.T, what string, err error, code codes.Code) {
	t.Helper()
	if got := mkCode(err); got != code {
		t.Errorf("%s: %v, want %v", what, err, code)
	}
}

// mkCode is err's code, gRPC or REST alike (501 is UNIMPLEMENTED).
func mkCode(err error) codes.Code {
	if err != nil && strings.Contains(err.Error(), "Error 501") {
		return codes.Unimplemented
	}
	if err != nil && strings.Contains(err.Error(), "Error 503") {
		return codes.Unavailable
	}
	return pmCode(err)
}

// mkCluster is a cluster's request body: Google's smallest, 3 vCPUs and
// 3 GiB, on the default subnetwork of us-central1.
func mkCluster(project string, labels map[string]string) *mkpb.Cluster {
	return &mkpb.Cluster{Labels: labels,
		CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
		PlatformConfig: &mkpb.Cluster_GcpConfig{GcpConfig: &mkpb.GcpConfig{AccessConfig: &mkpb.AccessConfig{
			NetworkConfigs: []*mkpb.NetworkConfig{{Subnet: "projects/" + project + "/regions/us-central1/subnetworks/default"}}}}}}
}

// mkCreate creates a cluster through c and waits for it, deleting it when
// the test ends.
func mkCreate(t *testing.T, h *Harness, c *managedkafka.Client, project, id string) *mkpb.Cluster {
	t.Helper()
	parent := "projects/" + project + "/locations/us-central1"
	op, err := c.CreateCluster(h.Context(), &mkpb.CreateClusterRequest{Parent: parent, ClusterId: id, Cluster: mkCluster(project, map[string]string{"env": "a"})})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()
		_, _ = op.Wait(ctx) // a cluster being created cannot be deleted
		if op, err := c.DeleteCluster(ctx, &mkpb.DeleteClusterRequest{Name: parent + "/clusters/" + id}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	// Brokers take a minute or two to start (Google's take 20 to 30), and
	// the first cluster pulls the image.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cl, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateCluster's operation: %v", err)
	}
	return cl
}

// googleKafkaToken is the OAUTHBEARER token Google's
// GcpLoginCallbackHandler sends (docs.cloud.google.com/
// managed-service-for-apache-kafka/docs/authentication-kafka, its
// open-source managed-kafka-auth-login-handler, read 2026-12-02):
// base64url, unpadded, of {"typ":"JWT","alg":"GOOG_OAUTH2_TOKEN"}, of the
// claims (exp, iat, iss "Google", sub the principal's email) and of the
// access token itself.
func googleKafkaToken(email, access string, exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{"exp": exp.Unix(), "iat": time.Now().Unix(), "iss": "Google", "sub": email,
		"scope": "kafka"})
	return enc([]byte(`{"typ":"JWT","alg":"GOOG_OAUTH2_TOKEN"}`)) + "." + enc(claims) + "." + enc([]byte(access))
}

// mkKafka is a franz-go client of the cluster through the SASL_SSL
// listener: its bootstrap address, the names the host cannot resolve
// dialled at the listener with their TLS server name, as /etc/hosts
// entries would; the instance's CA trusted, as ssl.truststore.
func mkKafka(t *testing.T, h *Harness, cluster *mkpb.Cluster, mech sasl.Mechanism, opts ...kgo.Opt) *kgo.Client {
	t.Helper()
	front := h.Endpoint(EnvManagedKafkaBrokers)
	caFile := os.Getenv(EnvManagedKafkaCA) // a file, not an endpoint
	if caFile == "" {
		t.Skipf("%s is not set", EnvManagedKafkaCA)
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatalf("the CA: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatal("the CA file holds no certificate")
	}
	_, port, _ := net.SplitHostPort(front)
	bootstrap := mkBootstrap(t, h, cluster)
	if !strings.HasSuffix(bootstrap, ":"+port) {
		bootstrap = strings.Split(bootstrap, ":")[0] + ":" + port
	}
	dialer := func(ctx context.Context, network, host string) (net.Conn, error) {
		name, _, _ := net.SplitHostPort(host)
		var d net.Dialer
		raw, err := d.DialContext(ctx, network, front)
		if err != nil {
			return nil, err
		}
		c := tls.Client(raw, &tls.Config{ServerName: name, RootCAs: pool, MinVersion: tls.VersionTLS12})
		if err := c.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return c, nil
	}
	all := append([]kgo.Opt{kgo.SeedBrokers(bootstrap), kgo.Dialer(dialer), kgo.SASL(mech),
		kgo.RequestRetries(2), kgo.RetryTimeout(20 * time.Second)}, opts...)
	cl, err := kgo.NewClient(all...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	return cl
}

// mkBootstrap is the bootstrap address the JSON API answers, as gcloud
// reads it (bootstrapAddress, the host; gcloud appends :9092).
func mkBootstrap(t *testing.T, h *Harness, cluster *mkpb.Cluster) string {
	t.Helper()
	resp, err := instanceHTTP.Get("http://" + h.Endpoint(EnvManagedKafka) + "/v1/" + cluster.GetName())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var c struct {
		BootstrapAddress string `json:"bootstrapAddress"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil || c.BootstrapAddress == "" {
		t.Fatalf("GET %s: no bootstrapAddress (%v)", cluster.GetName(), err)
	}
	return c.BootstrapAddress + ":9092"
}

// mkOAuth is the OAUTHBEARER mechanism with the ADC fixture's account's
// token, as GcpLoginCallbackHandler makes it from Application Default
// Credentials.
func mkOAuth(t *testing.T) (sasl.Mechanism, string, oauth2.TokenSource) {
	t.Helper()
	email, ts := instanceAccount(t)
	tok, err := ts.Token()
	if err != nil {
		t.Fatalf("the fixture's access token: %v", err)
	}
	return oauth.Auth{Token: googleKafkaToken(email, tok.AccessToken, tok.Expiry)}.AsMechanism(), email, ts
}

// TestManagedKafkaValidation (#2358): Google's documented limits, through
// both transports, before anything is provisioned: at least 3 vCPUs, at
// least 3 GiB, 1 to 8 GiB per vCPU; one to ten subnets of the cluster's
// region; a cluster ID of 1 to 63 lowercase letters, digits and hyphens;
// a request ID that is a UUID; a CA pool of mTLS's trust config named as
// Google names one (round 3).
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster, google.cloud.managedkafka.v1.ManagedKafka/GetCluster, google.cloud.managedkafka.v1.ManagedKafka/ListClusters, google.cloud.managedkafka.v1.ManagedKafka/ListAcls
// unverified: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster INVALID_ARGUMENT: the limits' wording
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/create-cluster.
func TestManagedKafkaValidation(t *testing.T) {
	h := New(t)
	project := h.Project()
	parent := "projects/" + project + "/locations/us-central1"
	for transport, c := range mkClients(t, h) {
		t.Run(transport, func(t *testing.T) {
			ctx := h.Context()
			create := func(id string, edit func(*mkpb.Cluster), req func(*mkpb.CreateClusterRequest)) error {
				cl := mkCluster(project, nil)
				if edit != nil {
					edit(cl)
				}
				r := &mkpb.CreateClusterRequest{Parent: parent, ClusterId: id, Cluster: cl}
				if req != nil {
					req(r)
				}
				_, err := c.CreateCluster(ctx, r)
				return err
			}
			id := "v-" + transport
			mkWant(t, "2 vCPUs", create(id, func(c *mkpb.Cluster) { c.CapacityConfig.VcpuCount = 2 }, nil), codes.InvalidArgument)
			mkWant(t, "2 GiB", create(id, func(c *mkpb.Cluster) { c.CapacityConfig.MemoryBytes = 2 << 30 }, nil), codes.InvalidArgument)
			mkWant(t, "9 GiB per vCPU", create(id, func(c *mkpb.Cluster) { c.CapacityConfig.MemoryBytes = 27 << 30 }, nil), codes.InvalidArgument)
			mkWant(t, "no capacity", create(id, func(c *mkpb.Cluster) { c.CapacityConfig = nil }, nil), codes.InvalidArgument)
			mkWant(t, "no subnets", create(id, func(c *mkpb.Cluster) { c.GetGcpConfig().AccessConfig.NetworkConfigs = nil }, nil), codes.InvalidArgument)
			mkWant(t, "a subnet of another region", create(id, func(c *mkpb.Cluster) {
				c.GetGcpConfig().AccessConfig.NetworkConfigs[0].Subnet = "projects/" + project + "/regions/europe-west1/subnetworks/default"
			}, nil), codes.InvalidArgument)
			mkWant(t, "a cluster ID with capitals", create("Bad_ID", nil, nil), codes.InvalidArgument)
			mkWant(t, "a request ID that is no UUID", create(id, nil, func(r *mkpb.CreateClusterRequest) { r.RequestId = "not-a-uuid" }), codes.InvalidArgument)
			mkWant(t, "an unknown region", func() error {
				_, err := c.CreateCluster(ctx, &mkpb.CreateClusterRequest{Parent: "projects/" + project + "/locations/mars-north1", ClusterId: id, Cluster: mkCluster(project, nil)})
				return err
			}(), codes.InvalidArgument)
			mkWant(t, "a CA pool of the wrong form", create(id, func(c *mkpb.Cluster) {
				c.TlsConfig = &mkpb.TlsConfig{TrustConfig: &mkpb.TrustConfig{CasConfigs: []*mkpb.TrustConfig_CertificateAuthorityServiceConfig{{CaPool: "projects/" + project + "/locations/us-central1/p"}}}}
			}, nil), codes.InvalidArgument)
			_, err := c.GetCluster(ctx, &mkpb.GetClusterRequest{Name: parent + "/clusters/none"})
			mkWant(t, "GetCluster of none", err, codes.NotFound)
			it := c.ListClusters(ctx, &mkpb.ListClustersRequest{Parent: parent})
			for {
				cl, err := it.Next()
				if errors.Is(err, iterator.Done) {
					break
				}
				if err != nil {
					t.Fatalf("ListClusters: %v", err)
				}
				if strings.HasSuffix(cl.GetName(), "/"+id) {
					t.Errorf("a refused cluster was kept: %v", cl)
				}
			}
			// ACLs of a cluster that does not exist.
			_, err = c.ListAcls(ctx, &mkpb.ListAclsRequest{Parent: parent + "/clusters/none"}).Next()
			mkWant(t, "ListAcls of no cluster", err, codes.NotFound)
		})
	}
}

// TestManagedKafkaClusterTopicsAndGroups (#2358): a cluster's whole life
// through the official client, gRPC for the cluster and both transports
// for its topics and consumer groups, and a real Kafka client through the
// cluster's bootstrap address: the brokers serve, OAUTHBEARER with
// Google's token and PLAIN with the access token authenticate, a bad
// token does not; a topic's partitions and configurations change; a
// consumer's group shows its offsets, which UpdateConsumerGroup resets.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster, google.cloud.managedkafka.v1.ManagedKafka/GetCluster, google.cloud.managedkafka.v1.ManagedKafka/ListClusters, google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster, google.cloud.managedkafka.v1.ManagedKafka/DeleteCluster, google.cloud.managedkafka.v1.ManagedKafka/CreateTopic, google.cloud.managedkafka.v1.ManagedKafka/GetTopic, google.cloud.managedkafka.v1.ManagedKafka/ListTopics, google.cloud.managedkafka.v1.ManagedKafka/UpdateTopic, google.cloud.managedkafka.v1.ManagedKafka/DeleteTopic, google.cloud.managedkafka.v1.ManagedKafka/ListConsumerGroups, google.cloud.managedkafka.v1.ManagedKafka/GetConsumerGroup, google.cloud.managedkafka.v1.ManagedKafka/UpdateConsumerGroup, google.cloud.managedkafka.v1.ManagedKafka/DeleteConsumerGroup
func TestManagedKafkaClusterTopicsAndGroups(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	project := h.Project()
	clients := mkClients(t, h)
	g := clients["grpc"]
	// A cluster takes minutes to create: longer than h.Context.
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	id := fmt.Sprintf("mk-%d", time.Now().UnixNano()%1e6)
	cl := mkCreate(t, h, g, project, id)
	if cl.GetState() != mkpb.Cluster_ACTIVE || cl.GetRebalanceConfig().GetMode() != mkpb.RebalanceConfig_NO_REBALANCE ||
		cl.GetCapacityConfig().GetVcpuCount() != 3 || cl.GetLabels()["env"] != "a" {
		t.Fatalf("the created cluster: %v", cl)
	}
	if _, err := g.CreateCluster(ctx, &mkpb.CreateClusterRequest{Parent: "projects/" + project + "/locations/us-central1", ClusterId: id,
		Cluster: mkCluster(project, nil)}); mkCode(err) != codes.AlreadyExists {
		t.Errorf("a second create = %v, want ALREADY_EXISTS", err)
	}

	// The JSON API's fields the proto lacks: the bootstrap address, and
	// with the FULL view the Kafka version and the brokers.
	full := struct {
		BootstrapAddress string `json:"bootstrapAddress"`
		KafkaVersion     string `json:"kafkaVersion"`
		BrokerDetails    []struct {
			BrokerIndex string `json:"brokerIndex"`
			Rack        string `json:"rack"`
		} `json:"brokerDetails"`
	}{}
	resp, err := instanceHTTP.Get("http://" + h.Endpoint(EnvManagedKafka) + "/v1/" + cl.GetName() + "?view=CLUSTER_VIEW_FULL")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err := json.Unmarshal(body, &full); err != nil || full.BootstrapAddress != "bootstrap."+id+".us-central1.managedkafka."+project+".cloud.goog" ||
		full.KafkaVersion == "" || len(full.BrokerDetails) != 3 || full.BrokerDetails[0].Rack != "us-central1-a" {
		t.Errorf("the FULL view: %s (%v)", body, err)
	}

	// The cluster's update, a long-running operation.
	uop, err := g.UpdateCluster(ctx, &mkpb.UpdateClusterRequest{Cluster: &mkpb.Cluster{Name: cl.GetName(), Labels: map[string]string{"env": "b"},
		CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 4, MemoryBytes: 4 << 30}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels", "capacity_config"}}})
	if err != nil {
		t.Fatalf("UpdateCluster: %v", err)
	}
	if cl, err = uop.Wait(ctx); err != nil || cl.GetLabels()["env"] != "b" || cl.GetCapacityConfig().GetVcpuCount() != 4 {
		t.Fatalf("the updated cluster: %v, %v", cl, err)
	}
	found := false
	it := clients["rest"].ListClusters(ctx, &mkpb.ListClustersRequest{Parent: "projects/" + project + "/locations/-"})
	for {
		c, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatalf("ListClusters: %v", err)
		}
		found = found || c.GetName() == cl.GetName()
	}
	if !found {
		t.Errorf("ListClusters of every location lacks %s", cl.GetName())
	}

	// Topics, through both transports.
	for transport, c := range clients {
		topic := "orders-" + transport
		tn := cl.GetName() + "/topics/" + topic
		got, err := c.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: topic,
			Topic: &mkpb.Topic{PartitionCount: 3, ReplicationFactor: 3, Configs: map[string]string{"cleanup.policy": "compact"}}})
		if err != nil || got.GetName() != tn || got.GetPartitionCount() != 3 || got.GetConfigs()["cleanup.policy"] != "compact" {
			t.Fatalf("%s CreateTopic: %v, %v", transport, got, err)
		}
		_, err = c.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: topic, Topic: &mkpb.Topic{PartitionCount: 1, ReplicationFactor: 3}})
		mkWant(t, transport+" a second CreateTopic", err, codes.AlreadyExists)
		_, err = c.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: "rf4", Topic: &mkpb.Topic{PartitionCount: 1, ReplicationFactor: 4}})
		mkWant(t, transport+" a replication factor over the brokers", err, codes.InvalidArgument)
		got, err = c.UpdateTopic(ctx, &mkpb.UpdateTopicRequest{Topic: &mkpb.Topic{Name: tn, PartitionCount: 5, Configs: map[string]string{"retention.ms": "3600000"}},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"partition_count", "configs"}}})
		if err != nil || got.GetPartitionCount() != 5 || got.GetConfigs()["retention.ms"] != "3600000" || got.GetConfigs()["cleanup.policy"] != "" {
			t.Fatalf("%s UpdateTopic: %v, %v", transport, got, err)
		}
		_, err = c.UpdateTopic(ctx, &mkpb.UpdateTopicRequest{Topic: &mkpb.Topic{Name: tn, PartitionCount: 2},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"partition_count"}}})
		mkWant(t, transport+" fewer partitions", err, codes.InvalidArgument)
		if got, err := c.GetTopic(ctx, &mkpb.GetTopicRequest{Name: tn}); err != nil || got.GetPartitionCount() != 5 || got.GetReplicationFactor() != 3 {
			t.Fatalf("%s GetTopic: %v, %v", transport, got, err)
		}
		_, err = c.GetTopic(ctx, &mkpb.GetTopicRequest{Name: cl.GetName() + "/topics/none"})
		mkWant(t, transport+" GetTopic of none", err, codes.NotFound)
	}
	var topics []string
	tit := g.ListTopics(ctx, &mkpb.ListTopicsRequest{Parent: cl.GetName()})
	for {
		tp, err := tit.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatalf("ListTopics: %v", err)
		}
		topics = append(topics, tp.GetName())
	}
	if len(topics) != 2 {
		t.Errorf("ListTopics = %v, want the two topics", topics)
	}

	// A Kafka client through the bootstrap address: OAUTHBEARER as
	// Google's login handler does it.
	mech, email, ts := mkOAuth(t)
	topic := "orders-grpc"
	group := "billing"
	prod := mkKafka(t, h, cl, mech)
	for i := 0; i < 10; i++ {
		if err := prod.ProduceSync(ctx, &kgo.Record{Topic: topic, Key: []byte(fmt.Sprint(i % 3)), Value: []byte(fmt.Sprintf("order-%d", i))}).FirstErr(); err != nil {
			t.Fatalf("produce over OAUTHBEARER: %v", err)
		}
	}
	tok, _ := ts.Token()
	cons := mkKafka(t, h, cl, plain.Auth{User: email, Pass: tok.AccessToken}.AsMechanism(),
		kgo.ConsumeTopics(topic), kgo.ConsumerGroup(group), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), kgo.DisableAutoCommit())
	seen := map[string]bool{}
	pctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	for len(seen) < 10 && pctx.Err() == nil {
		fs := cons.PollFetches(pctx)
		for _, e := range fs.Errors() {
			// A retriable error, such as COORDINATOR_LOAD_IN_PROGRESS while
			// a new cluster's group coordinator loads, is one the client
			// retries itself, as every Kafka client does; it only reports it
			// (main CI 46893405408, managedkafka 3/4). The records must
			// still all arrive within the deadline.
			if !errors.Is(e.Err, context.DeadlineExceeded) && !kerr.IsRetriable(e.Err) {
				t.Fatalf("consume over PLAIN: %v", e.Err)
			}
		}
		fs.EachRecord(func(r *kgo.Record) { seen[string(r.Value)] = true })
	}
	cancel()
	if len(seen) != 10 {
		t.Fatalf("consumed %d of 10 records", len(seen))
	}
	if err := cons.CommitUncommittedOffsets(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	cons.Close()

	// A token the instance did not mint, and a PLAIN user who is not its
	// principal, are refused.
	for what, m := range map[string]sasl.Mechanism{
		"a bad token":    oauth.Auth{Token: googleKafkaToken(email, "not-a-token", time.Now().Add(time.Hour))}.AsMechanism(),
		"another's name": plain.Auth{User: "someone@example.com", Pass: tok.AccessToken}.AsMechanism(),
	} {
		bad := mkKafka(t, h, cl, m)
		if _, err := kadm.NewClient(bad).ListTopics(ctx); err == nil {
			t.Errorf("%s was let in", what)
		}
	}

	// The consumer group, through both transports.
	gn := cl.GetName() + "/consumerGroups/" + group
	tn := cl.GetName() + "/topics/" + topic
	for transport, c := range clients {
		cg, err := c.GetConsumerGroup(ctx, &mkpb.GetConsumerGroupRequest{Name: gn})
		if err != nil {
			t.Fatalf("%s GetConsumerGroup: %v", transport, err)
		}
		var sum int64
		for _, p := range cg.GetTopics()[tn].GetPartitions() {
			sum += p.GetOffset()
		}
		if sum != 10 {
			t.Errorf("%s the group's offsets sum to %d, want 10: %v", transport, sum, cg)
		}
		cit := c.ListConsumerGroups(ctx, &mkpb.ListConsumerGroupsRequest{Parent: cl.GetName()})
		listed := false
		for {
			g, err := cit.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				t.Fatalf("%s ListConsumerGroups: %v", transport, err)
			}
			listed = listed || g.GetName() == gn
		}
		if !listed {
			t.Errorf("%s ListConsumerGroups lacks %s", transport, gn)
		}
	}
	reset := &mkpb.ConsumerGroup{Name: gn, Topics: map[string]*mkpb.ConsumerTopicMetadata{tn: {
		Partitions: map[int32]*mkpb.ConsumerPartitionMetadata{0: {Offset: 0}}}}}
	cg, err := clients["rest"].UpdateConsumerGroup(ctx, &mkpb.UpdateConsumerGroupRequest{ConsumerGroup: reset,
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"topics"}}})
	if err != nil || cg.GetTopics()[tn].GetPartitions()[0].GetOffset() != 0 {
		t.Fatalf("UpdateConsumerGroup: %v, %v", cg, err)
	}
	if err := clients["rest"].DeleteConsumerGroup(ctx, &mkpb.DeleteConsumerGroupRequest{Name: gn}); err != nil {
		t.Fatalf("DeleteConsumerGroup: %v", err)
	}
	_, err = g.GetConsumerGroup(ctx, &mkpb.GetConsumerGroupRequest{Name: gn})
	mkWant(t, "GetConsumerGroup after delete", err, codes.NotFound)
	for transport, c := range clients {
		if err := c.DeleteTopic(ctx, &mkpb.DeleteTopicRequest{Name: cl.GetName() + "/topics/orders-" + transport}); err != nil {
			t.Fatalf("%s DeleteTopic: %v", transport, err)
		}
	}

	dop, err := g.DeleteCluster(ctx, &mkpb.DeleteClusterRequest{Name: cl.GetName()})
	if err != nil {
		t.Fatalf("DeleteCluster: %v", err)
	}
	if err := dop.Wait(ctx); err != nil {
		t.Fatalf("DeleteCluster's operation: %v", err)
	}
	_, err = g.GetCluster(ctx, &mkpb.GetClusterRequest{Name: cl.GetName()})
	mkWant(t, "GetCluster after delete", err, codes.NotFound)
}
