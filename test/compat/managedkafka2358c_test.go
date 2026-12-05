//go:build compat

package compat

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/kms/apiv1/kmspb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	privateca "cloud.google.com/go/security/privateca/apiv1"
	"cloud.google.com/go/security/privateca/apiv1/privatecapb"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// The managedkafka shard's mTLS listener (#2358 round 3): Google's port
// 9192, on the host.
const EnvManagedKafkaMTLS = "CLOUDBURROW_TEST_MANAGEDKAFKA_MTLS"

// managedKafkaAgent is the project's Managed Kafka service agent.
func managedKafkaAgent(project string) string {
	return aiServiceAgent(project, "gcp-sa-managedkafka.iam.gserviceaccount.com")
}

// mkCreateWith creates a cluster whose request edit changes, waiting for
// it and deleting it when the test ends.
func mkCreateWith(t *testing.T, h *Harness, project, id string, edit func(*mkpb.Cluster)) *mkpb.Cluster {
	t.Helper()
	g := mkClients(t, h)["grpc"]
	parent := "projects/" + project + "/locations/us-central1"
	cl := mkCluster(project, nil)
	edit(cl)
	op, err := g.CreateCluster(h.Context(), &mkpb.CreateClusterRequest{Parent: parent, ClusterId: id, Cluster: cl})
	if err != nil {
		t.Fatalf("CreateCluster %s: %v", id, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()
		_, _ = op.Wait(ctx)
		if op, err := g.DeleteCluster(ctx, &mkpb.DeleteClusterRequest{Name: parent + "/clusters/" + id}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	got, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateCluster %s's operation: %v", id, err)
	}
	return got
}

// TestManagedKafkaCMEK (#2358 round 3): gcp_config.kms_key, a key of the
// instance's Cloud KMS in the cluster's region with the service agent
// granted roles/cloudkms.cryptoKeyEncrypterDecrypter, as Google's
// encryption guide sets it up. A key of another region is
// INVALID_ARGUMENT; the cluster reads its key back and serves; with the
// key's primary version disabled, "message publishing and delivery fails
// with errors" (KAFKA_STORAGE_ERROR); enabled again, it serves again. The
// key cannot be changed. The missing-role refusal, Google's documented
// text, needs IAM enforcement: the unit test TestCMEK checks it.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster, google.cloud.managedkafka.v1.ManagedKafka/GetCluster, google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster
// unverified: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster INVALID_ARGUMENT: the wording of a key of another region
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/encryption.
func TestManagedKafkaCMEK(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	project := h.Project()
	k := kmsClients(t, h)["grpc"]
	agent := managedKafkaAgent(project)
	suffix := time.Now().UnixNano() % 1e7
	key := aiCMEKKey(t, h, k, "us-central1", fmt.Sprintf("mk-cmek-%d", suffix), agent)
	eu := aiCMEKKey(t, h, k, "europe-west1", fmt.Sprintf("mk-cmek-eu-%d", suffix), agent)
	clients := mkClients(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	for transport, c := range clients {
		cl := mkCluster(project, nil)
		cl.GetGcpConfig().KmsKey = eu
		_, err := c.CreateCluster(h.Context(), &mkpb.CreateClusterRequest{Parent: parent, ClusterId: "cmek-eu", Cluster: cl})
		mkWant(t, transport+": a key of another region", err, codes.InvalidArgument)
	}
	cl := mkCreateWith(t, h, project, fmt.Sprintf("cmek-%d", suffix), func(c *mkpb.Cluster) { c.GetGcpConfig().KmsKey = key })
	g := clients["grpc"]
	if got, err := clients["rest"].GetCluster(h.Context(), &mkpb.GetClusterRequest{Name: cl.GetName()}); err != nil || got.GetGcpConfig().GetKmsKey() != key {
		t.Fatalf("GetCluster over REST: kms_key %q, %v", got.GetGcpConfig().GetKmsKey(), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	if _, err := g.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: "sealed",
		Topic: &mkpb.Topic{PartitionCount: 1, ReplicationFactor: 3}}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	mech, _, _ := mkOAuth(t)
	producer := mkKafka(t, h, cl, mech)
	produce := func(v string, within time.Duration) error {
		c, cancel := context.WithTimeout(ctx, within)
		defer cancel()
		return mkProduce(c, producer, "sealed", v)
	}
	if err := produce("before", time.Minute); err != nil {
		t.Fatalf("produce with the key usable: %v", err)
	}
	v1 := key + "/cryptoKeyVersions/1"
	setVersionState(t, h, k, v1, kmspb.CryptoKeyVersion_DISABLED)
	// The key is checked every 15 seconds.
	deadline := time.Now().Add(90 * time.Second)
	for {
		err := produce("blocked", 15*time.Second)
		if err != nil {
			if !errors.Is(err, kerr.KafkaStorageError) && !errors.Is(err, context.DeadlineExceeded) {
				t.Logf("produce with the version disabled: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("produce still succeeds with the key's primary version disabled")
		}
		time.Sleep(3 * time.Second)
	}
	setVersionState(t, h, k, v1, kmspb.CryptoKeyVersion_ENABLED)
	deadline = time.Now().Add(90 * time.Second)
	for {
		err := produce("after", 20*time.Second)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("produce with the version enabled again: %v", err)
		}
		time.Sleep(3 * time.Second)
	}
	consumer := mkKafka(t, h, cl, mech, kgo.ConsumeTopics("sealed"), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if v := mkConsumeOne(t, ctx, consumer); v != "before" {
		t.Errorf("the first record = %q", v)
	}
	_, err := g.UpdateCluster(ctx, &mkpb.UpdateClusterRequest{Cluster: &mkpb.Cluster{Name: cl.GetName(),
		PlatformConfig: &mkpb.Cluster_GcpConfig{GcpConfig: &mkpb.GcpConfig{KmsKey: eu}}},
		UpdateMask: mkMask("gcp_config.kms_key")})
	mkWant(t, "changing the key", err, codes.InvalidArgument)
}

// mkCAS is a CA hierarchy of the instance's Certificate Authority Service
// (a root pool and an issuing pool, sqlCAHierarchy) and a function that
// issues a client certificate for subject from the issuing pool, as
// Google's mTLS guide has clients get theirs.
func mkCAS(t *testing.T, h *Harness, id string) (string, func(subject *privatecapb.Subject) tls.Certificate) {
	t.Helper()
	cas := privateCAClients(t, h)["grpc"]
	// The issuer is called after the cluster is created, which may take
	// minutes (a broker image imported on first use; tens of minutes at
	// Google): h.Context's minute, from here, ran out before the first
	// certificate (main run 47239808392, managedkafka 8/9:
	// TestManagedKafkaMTLS, "issue a client certificate: context deadline
	// exceeded" 83 s in).
	ctx := h.ContextWithin(10 * time.Minute)
	_, pool := sqlCAHierarchy(t, ctx, cas, h.Project(), id)
	return pool, func(subject *privatecapb.Subject) tls.Certificate {
		t.Helper()
		return mkIssue(t, ctx, cas, pool, subject)
	}
}

func mkIssue(t *testing.T, ctx context.Context, cas *privateca.CertificateAuthorityClient, pool string, subject *privatecapb.Subject) tls.Certificate {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	pub := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	c, err := cas.CreateCertificate(ctx, &privatecapb.CreateCertificateRequest{Parent: pool,
		CertificateId: fmt.Sprintf("client-%d", time.Now().UnixNano()%1e9),
		Certificate: &privatecapb.Certificate{Lifetime: durationpb.New(24 * time.Hour), CertificateConfig: &privatecapb.Certificate_Config{
			Config: &privatecapb.CertificateConfig{
				SubjectConfig: &privatecapb.CertificateConfig_SubjectConfig{Subject: subject},
				X509Config: &privatecapb.X509Parameters{KeyUsage: &privatecapb.KeyUsage{
					BaseKeyUsage:     &privatecapb.KeyUsage_KeyUsageOptions{DigitalSignature: true},
					ExtendedKeyUsage: &privatecapb.KeyUsage_ExtendedKeyUsageOptions{ClientAuth: true}}},
				PublicKey: &privatecapb.PublicKey{Key: pub, Format: privatecapb.PublicKey_PEM}}}}})
	if err != nil {
		t.Fatalf("issue a client certificate: %v", err)
	}
	var chain [][]byte
	rest := []byte(c.GetPemCertificate() + "\n" + strings.Join(c.GetPemCertificateChain(), "\n"))
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		chain = append(chain, b.Bytes)
	}
	return tls.Certificate{Certificate: chain, PrivateKey: k}
}

// mkKafkaMTLS is a franz-go client of the cluster at its mTLS port,
// security.protocol=SSL with a client certificate: the bootstrap address
// at 9192, every name dialled at the front's mTLS listener with its TLS
// server name.
func mkKafkaMTLS(t *testing.T, h *Harness, cluster *mkpb.Cluster, cert tls.Certificate, opts ...kgo.Opt) *kgo.Client {
	t.Helper()
	front := h.Endpoint(EnvManagedKafkaMTLS)
	caFile := os.Getenv(EnvManagedKafkaCA)
	if caFile == "" {
		t.Skipf("%s is not set", EnvManagedKafkaCA)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	host := strings.Split(mkBootstrap(t, h, cluster), ":")[0]
	dialer := func(ctx context.Context, network, addr string) (net.Conn, error) {
		name, _, _ := net.SplitHostPort(addr)
		var d net.Dialer
		raw, err := d.DialContext(ctx, network, front)
		if err != nil {
			return nil, err
		}
		c := tls.Client(raw, &tls.Config{ServerName: name, RootCAs: roots, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		if err := c.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return c, nil
	}
	cl, err := kgo.NewClient(append([]kgo.Opt{kgo.SeedBrokers(host + ":9192"), kgo.Dialer(dialer),
		kgo.RequestRetries(2), kgo.RetryTimeout(15 * time.Second)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	return cl
}

// TestManagedKafkaMTLS (#2358 round 3): tls_config, as Google's mTLS guide
// sets it up, through the official client and franz-go over mTLS with
// certificates the instance's Certificate Authority Service issued. A
// malformed rule, a malformed pool, a duplicate pool and 11 pools are
// INVALID_ARGUMENT in Google's words. A cluster trusting an issuing pool,
// with Google's example rule (the CN, lowercased), reads them back; a
// client with a certificate of CN=Order-Processing-App reaches it at port
// 9192 as User:order-processing-app, which an ACL lets write and read
// topic orders, and which no ACL lets write topic secret (another
// principal's), TOPIC_AUTHORIZATION_FAILED; a certificate of an untrusted
// CA is refused at the handshake. Updating the trust config alone keeps the
// rules.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster, google.cloud.managedkafka.v1.ManagedKafka/GetCluster, google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster, google.cloud.managedkafka.v1.ManagedKafka/CreateAcl
func TestManagedKafkaMTLS(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaMTLS)
	project := h.Project()
	clients := mkClients(t, h)
	suffix := time.Now().UnixNano() % 1e7
	pool, issue := mkCAS(t, h, fmt.Sprintf("mk%d", suffix))
	_, stranger := mkCAS(t, h, fmt.Sprintf("mkx%d", suffix))
	parent := "projects/" + project + "/locations/us-central1"
	pools := func(ps ...string) *mkpb.TrustConfig {
		tc := &mkpb.TrustConfig{}
		for _, p := range ps {
			tc.CasConfigs = append(tc.CasConfigs, &mkpb.TrustConfig_CertificateAuthorityServiceConfig{CaPool: p})
		}
		return tc
	}
	var eleven []string
	for i := 0; i < 11; i++ {
		eleven = append(eleven, fmt.Sprintf("%s-%d", pool, i))
	}
	for transport, c := range clients {
		for what, tc := range map[string]struct {
			cfg  *mkpb.TlsConfig
			want string
		}{
			"a malformed rule": {&mkpb.TlsConfig{SslPrincipalMappingRules: "RULE:INVALID-RULE"},
				`The request was invalid: invalid SSL principal mapping rule: "RULE:INVALID-RULE". The rule must be of the format DEFAULT or RULE:pattern/replacement/[LU]`},
			"a malformed pool": {&mkpb.TlsConfig{TrustConfig: pools("project/p/locations/us-central1/test-ca-pool")},
				"The request was invalid: ca_pool: project/p/locations/us-central1/test-ca-pool doesn't match the expected format: projects/{project}/locations/{location}/caPools/{caPool}"},
			"a duplicate pool": {&mkpb.TlsConfig{TrustConfig: pools(pool, pool)}, "The request was invalid: duplicate CA pool: " + pool + ". All CA pools must be unique"},
			"11 pools":         {&mkpb.TlsConfig{TrustConfig: pools(eleven...)}, "The request was invalid: maximum of 10 CA pools can be specified"},
		} {
			cl := mkCluster(project, nil)
			cl.TlsConfig = tc.cfg
			_, err := c.CreateCluster(h.Context(), &mkpb.CreateClusterRequest{Parent: parent, ClusterId: "mtls-bad", Cluster: cl})
			mkWant(t, transport+": "+what, err, codes.InvalidArgument)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: %s: %v, want %q", transport, what, err, tc.want)
			}
		}
	}
	rules := `RULE:^.*[Cc][Nn]=([a-zA-Z0-9.-]*).*$/$1/L,DEFAULT`
	cl := mkCreateWith(t, h, project, fmt.Sprintf("mtls-%d", suffix), func(c *mkpb.Cluster) {
		c.TlsConfig = &mkpb.TlsConfig{TrustConfig: pools(pool), SslPrincipalMappingRules: rules}
	})
	g := clients["grpc"]
	got, err := clients["rest"].GetCluster(h.Context(), &mkpb.GetClusterRequest{Name: cl.GetName()})
	if err != nil || got.GetTlsConfig().GetSslPrincipalMappingRules() != rules || len(got.GetTlsConfig().GetTrustConfig().GetCasConfigs()) != 1 ||
		got.GetTlsConfig().GetTrustConfig().GetCasConfigs()[0].GetCaPool() != pool {
		t.Fatalf("GetCluster over REST: tls_config %v, %v", got.GetTlsConfig(), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	for _, topic := range []string{"orders", "secret"} {
		if _, err := g.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: topic,
			Topic: &mkpb.Topic{PartitionCount: 1, ReplicationFactor: 3}}); err != nil {
			t.Fatalf("CreateTopic %s: %v", topic, err)
		}
	}
	acl := func(id, principal string) {
		if _, err := g.CreateAcl(ctx, &mkpb.CreateAclRequest{Parent: cl.GetName(), AclId: id, Acl: &mkpb.Acl{
			AclEntries: []*mkpb.AclEntry{{Principal: principal, PermissionType: "ALLOW", Operation: "ALL", Host: "*"}}}}); err != nil {
			t.Fatalf("CreateAcl %s: %v", id, err)
		}
	}
	acl("topic/orders", "User:order-processing-app")
	acl("topic/secret", "User:someone-else")
	cert := issue(&privatecapb.Subject{CommonName: "Order-Processing-App", OrganizationalUnit: "marketing", Organization: "company", CountryCode: "US"})
	producer := mkKafkaMTLS(t, h, cl, cert)
	if err := mkProduce(ctx, producer, "orders", "over mTLS"); err != nil {
		t.Fatalf("produce over mTLS: %v", err)
	}
	consumer := mkKafkaMTLS(t, h, cl, cert, kgo.ConsumeTopics("orders"), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if v := mkConsumeOne(t, ctx, consumer); v != "over mTLS" {
		t.Errorf("consume over mTLS = %q", v)
	}
	pc, pcancel := context.WithTimeout(ctx, 30*time.Second)
	err = mkProduce(pc, producer, "secret", "nope")
	pcancel()
	if !errors.Is(err, kerr.TopicAuthorizationFailed) {
		t.Errorf("produce to another principal's topic: %v, want TOPIC_AUTHORIZATION_FAILED", err)
	}
	bad := mkKafkaMTLS(t, h, cl, stranger(&privatecapb.Subject{CommonName: "order-processing-app"}))
	bc, bcancel := context.WithTimeout(ctx, 20*time.Second)
	err = mkProduce(bc, bad, "orders", "untrusted")
	bcancel()
	if err == nil {
		t.Error("a certificate of an untrusted CA produced")
	}
	// The trust config alone: the rules stay.
	op, err := g.UpdateCluster(ctx, &mkpb.UpdateClusterRequest{Cluster: &mkpb.Cluster{Name: cl.GetName(),
		TlsConfig: &mkpb.TlsConfig{TrustConfig: pools(pool)}}, UpdateMask: mkMask("tls_config.trust_config")})
	if err != nil {
		t.Fatalf("UpdateCluster tls_config.trust_config: %v", err)
	}
	if u, err := op.Wait(ctx); err != nil || u.GetTlsConfig().GetSslPrincipalMappingRules() != rules {
		t.Errorf("after the trust config's update: %v, %v", u.GetTlsConfig(), err)
	}
}

// TestManagedKafkaBigQuerySink (#2358 round 3): Google's BigQuery Sink
// connector, its guide's configuration (StringConverter keys, JSON values
// without schemas, defaultDataset), on a Connect cluster of three workers,
// moves JSON records of a topic into a table of the instance's BigQuery
// named after the topic. Plain JSON is the guide's "table-based" mode: the
// connector takes the schema from the table, which "must already exist",
// so the test creates it first and gives the service agent write access
// to its dataset (round 4: the workers act as the agent), and the guide's mode sets
// bigQueryPartitionDecorator=false (create-bq-connector, read 2026-12-02). The
// official BigQuery client reads the records back. A connector of
// 201 tasks is refused: "A connector can have a maximum of 200 tasks."
//
// covers: google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/GetConnector
// unverified: google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnector INVALID_ARGUMENT: the wording of the 200-task limit
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/troubleshoot-kafka-connect.
func TestManagedKafkaBigQuerySink(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	bq, bqProject := bigqueryClient(t, h)
	project := h.Project()
	g := mkClients(t, h)["grpc"]
	cc, cr := mkConnectClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	suffix := time.Now().UnixNano() % 1e6
	cl := mkCreate(t, h, g, project, fmt.Sprintf("bq-%d", suffix))
	if _, err := g.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: "orders_bq",
		Topic: &mkpb.Topic{PartitionCount: 1, ReplicationFactor: 3}}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	dataset := fmt.Sprintf("kafka_sink_%d", suffix)
	ds := bq.Dataset(dataset)
	if err := ds.Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create the dataset: %v", err)
	}
	t.Cleanup(func() { _ = ds.DeleteWithContents(context.Background()) })
	// The workers write as the Managed Kafka service agent, as Google's
	// do (#2358 round 4). Google's guide grants the agent BigQuery Data
	// Editor on the table's project (create-bq-connector, read
	// 2026-12-02); here it is granted on the dataset (WRITER, the same
	// role there), as the shared project's policy is not the test's.
	md, err := ds.Metadata(ctx)
	if err != nil {
		t.Fatalf("read the dataset: %v", err)
	}
	if _, err := ds.Update(ctx, bigquery.DatasetMetadataToUpdate{Access: append(md.Access,
		&bigquery.AccessEntry{Role: bigquery.WriterRole, EntityType: bigquery.UserEmailEntity, Entity: managedKafkaAgent(project)})}, md.ETag); err != nil {
		t.Fatalf("grant the service agent the dataset: %v", err)
	}
	if err := ds.Table("orders_bq").Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "id", Type: bigquery.IntegerFieldType}, {Name: "item", Type: bigquery.StringFieldType}}}); err != nil {
		t.Fatalf("create the table: %v", err)
	}
	parent := "projects/" + project + "/locations/us-central1"
	ccName := parent + "/connectClusters/" + fmt.Sprintf("bq-connect-%d", suffix)
	op, err := cc.CreateConnectCluster(ctx, &mkpb.CreateConnectClusterRequest{Parent: parent, ConnectClusterId: fmt.Sprintf("bq-connect-%d", suffix),
		ConnectCluster: &mkpb.ConnectCluster{KafkaCluster: cl.GetName(), CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
			PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: &mkpb.ConnectGcpConfig{AccessConfig: &mkpb.ConnectAccessConfig{
				NetworkConfigs: []*mkpb.ConnectNetworkConfig{{PrimarySubnet: "projects/" + project + "/regions/us-central1/subnetworks/default"}}}}}}})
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
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("CreateConnectCluster's operation: %v", err)
	}
	configs := func(tasks string) map[string]string {
		return map[string]string{"name": "bq-sink", "project": bqProject, "topics": "orders_bq", "tasks.max": tasks,
			"connector.class": "com.wepay.kafka.connect.bigquery.BigQuerySinkConnector",
			"key.converter":   "org.apache.kafka.connect.storage.StringConverter",
			"value.converter": "org.apache.kafka.connect.json.JsonConverter", "value.converter.schemas.enable": "false",
			"defaultDataset": dataset, "bigQueryPartitionDecorator": "false"}
	}
	_, err = cr.CreateConnector(ctx, &mkpb.CreateConnectorRequest{Parent: ccName, ConnectorId: "too-many", Connector: &mkpb.Connector{Configs: configs("201")}})
	mkWant(t, "a connector of 201 tasks", err, codes.InvalidArgument)
	if _, err := cc.CreateConnector(ctx, &mkpb.CreateConnectorRequest{Parent: ccName, ConnectorId: "bq-sink", Connector: &mkpb.Connector{Configs: configs("3")}}); err != nil {
		t.Fatalf("CreateConnector bq-sink: %v", err)
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		c, err := cc.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: ccName + "/connectors/bq-sink"})
		if err == nil && c.GetState() == mkpb.Connector_RUNNING {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("connector bq-sink: %v, %v", c.GetState(), err)
		}
		time.Sleep(2 * time.Second)
	}
	mech, _, _ := mkOAuth(t)
	producer := mkKafka(t, h, cl, mech)
	for _, v := range []string{`{"id":1,"item":"apple"}`, `{"id":2,"item":"pear"}`} {
		if err := mkProduce(ctx, producer, "orders_bq", v); err != nil {
			t.Fatalf("produce: %v", err)
		}
	}
	type row struct {
		ID   int64  `bigquery:"id"`
		Item string `bigquery:"item"`
	}
	deadline = time.Now().Add(4 * time.Minute)
	for {
		var got []row
		it, err := bq.Query(fmt.Sprintf("SELECT id, item FROM `%s.%s.orders_bq` ORDER BY id", bqProject, dataset)).Read(ctx)
		if err == nil {
			for {
				var r row
				if e := it.Next(&r); errors.Is(e, iterator.Done) {
					break
				} else if e != nil {
					err = e
					break
				}
				got = append(got, r)
			}
		}
		if err == nil && len(got) == 2 && got[0].Item == "apple" && got[1].Item == "pear" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the table orders_bq = %v, %v", got, err)
		}
		time.Sleep(5 * time.Second)
	}
}

// mkMask is a field mask of paths.
func mkMask(paths ...string) *fieldmaskpb.FieldMask { return &fieldmaskpb.FieldMask{Paths: paths} }
