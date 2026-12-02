package managedkafka

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestBrokerCountAndSizing(t *testing.T) {
	t.Parallel()
	for vcpus, want := range map[int64]int{3: 3, 15: 3, 45: 3, 46: 4, 60: 4, 61: 5, 150: 10} {
		if got := BrokerCount(vcpus); got != want {
			t.Errorf("BrokerCount(%d) = %d, want %d", vcpus, got, want)
		}
	}
	s := sized(Spec{}, &mkpb.CapacityConfig{VcpuCount: 60, MemoryBytes: 240 << 30})
	if s.Brokers != 4 || s.VCPUMillis != 15000 || s.MemoryBytes != 60<<30 {
		t.Errorf("sized(60, 240 GiB) = %d brokers, %dm, %d", s.Brokers, s.VCPUMillis, s.MemoryBytes)
	}
	// Brokers are never deleted.
	s = sized(Spec{Brokers: 4}, &mkpb.CapacityConfig{VcpuCount: 6, MemoryBytes: 24 << 30})
	if s.Brokers != 4 || s.VCPUMillis != 1500 {
		t.Errorf("downscale: %d brokers, %dm", s.Brokers, s.VCPUMillis)
	}
	old := &mkpb.CapacityConfig{VcpuCount: 45, MemoryBytes: 45 << 30}
	cases := []struct {
		name  string
		next  *mkpb.CapacityConfig
		n     int
		allow bool
		want  codes.Code
	}{
		{"same brokers", &mkpb.CapacityConfig{VcpuCount: 30, MemoryBytes: 30 << 30}, 3, false, codes.OK},
		{"under 1 vCPU a broker", &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 12 << 30}, 4, false, codes.InvalidArgument},
		{"under 1 GiB a broker", &mkpb.CapacityConfig{VcpuCount: 4, MemoryBytes: 3 << 30}, 4, false, codes.InvalidArgument},
		// 45 -> 46 vCPUs: 4 brokers of 11.5 vCPUs, 25% below 15.
		{"upscale lowers the average", &mkpb.CapacityConfig{VcpuCount: 46, MemoryBytes: 64 << 30}, 3, false, codes.InvalidArgument},
		{"upscale lowers the average, allowed", &mkpb.CapacityConfig{VcpuCount: 46, MemoryBytes: 64 << 30}, 3, true, codes.OK},
		{"upscale within 10%", &mkpb.CapacityConfig{VcpuCount: 60, MemoryBytes: 60 << 30}, 3, false, codes.OK},
	}
	for _, tc := range cases {
		if got := status.Code(checkResize(old, tc.next, tc.n, tc.allow)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	mem, cpu := LocalSize(Spec{MemoryBytes: 1 << 30, VCPUMillis: 1000}, Machine{MemoryBytes: 16 << 30, CPUs: 8})
	if mem != 768 || cpu != 1000 {
		t.Errorf("LocalSize(smallest) = %d MiB, %dm", mem, cpu)
	}
	mem, cpu = LocalSize(Spec{MemoryBytes: 60 << 30, VCPUMillis: 15000}, Machine{MemoryBytes: 16 << 30, CPUs: 8})
	if mem != 1024 || cpu != 4000 {
		t.Errorf("LocalSize(large) = %d MiB, %dm", mem, cpu)
	}
}

func TestAclIDs(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"cluster", "topic/orders", "topicPrefixed/ord", "consumerGroup/g", "consumerGroupPrefixed/g",
		"transactionalId/t", "transactionalIdPrefixed/t", "allTopics", "allConsumerGroups", "allTransactionalIds", "topic/a/b"} {
		p, err := parseAclID(id)
		if err != nil {
			t.Errorf("parseAclID(%q): %v", id, err)
			continue
		}
		if got := p.aclID(); got != id {
			t.Errorf("parseAclID(%q).aclID() = %q", id, got)
		}
	}
	p, _ := parseAclID("cluster")
	if p.typ != kmsg.ACLResourceTypeCluster || p.name != "kafka-cluster" || p.apiType() != "CLUSTER" {
		t.Errorf("cluster: %+v", p)
	}
	p, _ = parseAclID("allTopics")
	if p.name != "*" || p.pat != kmsg.ACLResourcePatternTypeLiteral || p.apiType() != "TOPIC" {
		t.Errorf("allTopics: %+v", p)
	}
	for _, bad := range []string{"", "topic", "topic/", "topics/x", "group/g", "topic/*", "delegationToken/x"} {
		if _, err := parseAclID(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("parseAclID(%q) = %v", bad, err)
		}
	}
}

func TestAclEntries(t *testing.T) {
	t.Parallel()
	ok := &mkpb.AclEntry{Principal: "User:a@p.iam.gserviceaccount.com", PermissionType: "allow", Operation: "read", Host: "*"}
	b, err := checkEntry(ok, 0)
	if err != nil || b.perm != kmsg.ACLPermissionTypeAllow || b.op != kmsg.ACLOperationRead {
		t.Fatalf("checkEntry: %+v, %v", b, err)
	}
	if e := b.entry(); e.GetPermissionType() != "ALLOW" || e.GetOperation() != "READ" {
		t.Errorf("entry() = %v", e)
	}
	for name, e := range map[string]*mkpb.AclEntry{
		"no User:":   {Principal: "a@b.c", PermissionType: "ALLOW", Operation: "READ", Host: "*"},
		"a host":     {Principal: "User:*", PermissionType: "ALLOW", Operation: "READ", Host: "10.0.0.1"},
		"an op":      {Principal: "User:*", PermissionType: "ALLOW", Operation: "CREATE_TOKENS", Host: "*"},
		"a perm":     {Principal: "User:*", PermissionType: "MAYBE", Operation: "READ", Host: "*"},
		"empty User": {Principal: "User:", PermissionType: "ALLOW", Operation: "READ", Host: "*"},
	} {
		if _, err := checkEntry(e, 0); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := checkEntries(nil); status.Code(err) != codes.InvalidArgument {
		t.Errorf("no entries: %v", err)
	}
	many := make([]*mkpb.AclEntry, maxAclEntries+1)
	for i := range many {
		many[i] = ok
	}
	if _, err := checkEntries(many); status.Code(err) != codes.InvalidArgument {
		t.Errorf("101 entries: %v", err)
	}
	bs := []binding{b}
	if etag(bs, false) == etag(nil, false) || etag(bs, true)[len(etag(bs, true))-1] != 'T' {
		t.Error("etag")
	}
}

func TestConnectorConfigs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		c    map[string]string
		want codes.Code
	}{
		{"pubsub source", map[string]string{"connector.class": classPubSubSource, "cps.project": "p", "cps.subscription": "s", "kafka.topic": "t"}, codes.OK},
		{"pubsub source, no subscription", map[string]string{"connector.class": classPubSubSource, "cps.project": "p", "kafka.topic": "t"}, codes.InvalidArgument},
		{"pubsub sink", map[string]string{"connector.class": classPubSubSink, "topics": "t", "cps.topic": "x", "cps.project": "p"}, codes.OK},
		{"gcs sink", map[string]string{"connector.class": classGCSSink, "topics": "t", "gcs.bucket.name": "b", "gcs.credentials.default": "true"}, codes.OK},
		{"gcs sink, no default credentials", map[string]string{"connector.class": classGCSSink, "topics": "t", "gcs.bucket.name": "b"}, codes.InvalidArgument},
		{"mm2 source", map[string]string{"connector.class": classMirrorSource, "source.cluster.alias": "s", "target.cluster.alias": "t",
			"source.cluster.bootstrap.servers": "a:9092", "target.cluster.bootstrap.servers": "b:9092", "topics": ".*"}, codes.OK},
		// Google's PostgreSQL sources (round 4).
		{"postgres, nothing", map[string]string{"connector.class": classPostgres}, codes.InvalidArgument},
		{"cloud sql postgres", map[string]string{"connector.class": classPostgres, "database.dbname": "d", "topic.prefix": "p",
			"driver.cloudSqlInstance": "proj:us-central1:pg", "driver.enableIamAuth": "true", "driver.ipTypes": "PRIVATE,PUBLIC", "plugin.name": "pgoutput"}, codes.OK},
		{"cloud sql postgres, bad instance", map[string]string{"connector.class": classPostgres, "database.dbname": "d", "topic.prefix": "p",
			"driver.cloudSqlInstance": "pg"}, codes.InvalidArgument},
		{"generic postgres", map[string]string{"connector.class": classPostgres, "database.dbname": "d", "topic.prefix": "p",
			"database.hostname": "10.0.0.3", "database.user": "u", "database.password": "${directory:/var/secrets:p-s-1}"}, codes.OK},
		{"generic postgres, plaintext password", map[string]string{"connector.class": classPostgres, "database.dbname": "d", "topic.prefix": "p",
			"database.hostname": "10.0.0.3", "database.user": "u", "database.password": "hunter2"}, codes.InvalidArgument},
		{"generic postgres, no host", map[string]string{"connector.class": classPostgres, "database.dbname": "d", "topic.prefix": "p",
			"database.user": "u"}, codes.InvalidArgument},
		{"debezium mysql", map[string]string{"connector.class": "io.debezium.connector.mysql.MySqlConnector", "database.hostname": "h",
			"database.user": "u", "topic.prefix": "p"}, codes.InvalidArgument},
		{"custom", map[string]string{"connector.class": "com.example.Mine"}, codes.InvalidArgument},
		{"no class", map[string]string{}, codes.InvalidArgument},
		// Google's 200 tasks a connector (round 3).
		{"200 tasks", map[string]string{"connector.class": classMirrorHeartbeat, "source.cluster.alias": "s", "target.cluster.alias": "t", "source.cluster.bootstrap.servers": "a:9092", "target.cluster.bootstrap.servers": "b:9092", "tasks.max": "200"}, codes.OK},
		{"201 tasks", map[string]string{"connector.class": classMirrorHeartbeat, "source.cluster.alias": "s", "target.cluster.alias": "t", "source.cluster.bootstrap.servers": "a:9092", "target.cluster.bootstrap.servers": "b:9092", "tasks.max": "201"}, codes.InvalidArgument},
		{"no tasks", map[string]string{"connector.class": classMirrorHeartbeat, "source.cluster.alias": "s", "target.cluster.alias": "t", "source.cluster.bootstrap.servers": "a:9092", "target.cluster.bootstrap.servers": "b:9092", "tasks.max": "0"}, codes.InvalidArgument},
	}
	for _, tc := range cases {
		if got := status.Code(checkConnectorConfigs(tc.c)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// blockingProvisioner blocks Provision until released, or until its
// context ends.
type blockingProvisioner struct {
	fakeProvisioner
	release chan struct{}
	once    sync.Once
	started chan struct{}
}

func (p *blockingProvisioner) Provision(ctx context.Context, spec Spec) ([]string, string, error) {
	p.once.Do(func() { close(p.started) })
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	return p.fakeProvisioner.Provision(ctx, spec)
}

// An operation a restart cuts short is kept, and finished when the
// instance starts again.
func TestOperationsSurviveRestart(t *testing.T) {
	t.Parallel()
	state := filepath.Join(t.TempDir(), "managedkafka.json")
	p := &blockingProvisioner{fakeProvisioner: fakeProvisioner{addrs: []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}},
		release: make(chan struct{}), started: make(chan struct{})}
	s1, err := NewServer(Options{Provisioner: p, State: state})
	if err != nil {
		t.Fatal(err)
	}
	s1.fakeBrokers = true
	op, err := s1.CreateCluster(context.Background(), &mkpb.CreateClusterRequest{Parent: "projects/p/locations/us-central1", ClusterId: "c1", Cluster: testCluster("p")})
	if err != nil {
		t.Fatal(err)
	}
	<-p.started
	s1.Close() // the instance stops mid-create

	close(p.release)
	s2, err := NewServer(Options{Provisioner: p, State: state})
	if err != nil {
		t.Fatal(err)
	}
	s2.fakeBrokers = true
	t.Cleanup(s2.Close)
	ops := &operationsServer{s: s2}
	got, err := ops.GetOperation(context.Background(), &longrunningpb.GetOperationRequest{Name: op.GetName()})
	if err != nil || got.GetDone() {
		t.Fatalf("after the restart, the operation: %v, %v", got, err)
	}
	c, err := s2.GetCluster(context.Background(), &mkpb.GetClusterRequest{Name: "projects/p/locations/us-central1/clusters/c1"})
	if err != nil || c.GetState() != mkpb.Cluster_CREATING {
		t.Fatalf("after the restart, the cluster: %v, %v", c, err)
	}
	s2.Restore()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s2.WaitDone(ctx, op.GetName())
	got, err = ops.GetOperation(context.Background(), &longrunningpb.GetOperationRequest{Name: op.GetName()})
	if err != nil || !got.GetDone() || got.GetError() != nil {
		t.Fatalf("the restored operation: %v, %v", got, err)
	}
	c, _ = s2.GetCluster(context.Background(), &mkpb.GetClusterRequest{Name: "projects/p/locations/us-central1/clusters/c1"})
	if c.GetState() != mkpb.Cluster_ACTIVE {
		t.Errorf("the restored cluster: %v", c.GetState())
	}
}

// TestTaskRetryDisabled (#2358 round 2): gcloud's connectors create sends
// taskRestartPolicy.taskRetryDisabled, newer than the pinned proto; the
// overlay carries it, and a policy with it set restarts nothing.
func TestTaskRetryDisabled(t *testing.T) {
	p := &mkpb.TaskRetryPolicy{}
	if taskRetryDisabled(p) || taskRetryDisabled(nil) {
		t.Fatal("an unset taskRetryDisabled reads as set")
	}
	d, err := overlay.Copy(p)
	if err != nil {
		t.Fatal(err)
	}
	m := d.ProtoReflect()
	m.Set(m.Descriptor().Fields().ByName(fieldTaskRetryOff), protoreflect.ValueOfBool(true))
	if err := overlay.Back(d, p); err != nil {
		t.Fatal(err)
	}
	if !taskRetryDisabled(p) {
		t.Error("taskRetryDisabled set through the overlay reads as unset")
	}
}

// TestConnectNames (#2358 round 3): Google's internal topic names and three
// workers, worker 0 the API's.
func TestConnectNames(t *testing.T) {
	t.Parallel()
	c := ConnectSpec{Server: "kc-x", GroupID: "g", TopicSuffix: "p-us-central1-c-u", Workers: ConnectWorkers}
	if c.Topic("configs") != "connect-configs-p-us-central1-c-u" || c.Topic("status") != "connect-status-p-us-central1-c-u" {
		t.Errorf("topics: %s, %s", c.Topic("configs"), c.Topic("status"))
	}
	if c.Count() != 3 || c.WorkerName(0) != "kc-x" || c.WorkerName(2) != "kc-x-w2" {
		t.Errorf("workers: %d, %s, %s", c.Count(), c.WorkerName(0), c.WorkerName(2))
	}
	// A round 2 state file's Connect cluster: one worker, its topics.
	old := ConnectSpec{Server: "kc-y", GroupID: "g"}
	if old.Count() != 1 || old.Topic("offsets") != "__managed_kafka_connect_g_offsets" {
		t.Errorf("round 2: %d, %s", old.Count(), old.Topic("offsets"))
	}
}

// The workers' configurations of Google's PostgreSQL sources (round 4):
// the Cloud SQL source signs in as the service agent's IAM database user
// through the socket factory; a generic source's Cloud SQL private IP on
// the Connect cluster's network is the instance's server in the cluster.
func TestPostgresWorkerConfigs(t *testing.T) {
	t.Parallel()
	s := &Server{opts: Options{SQLPrivateHosts: func(network string) map[string]string {
		if network != "projects/p/global/networks/default" {
			return nil
		}
		return map[string]string{"10.20.0.3": "sqlinst-pg.cloudburrow.svc.cluster.local"}
	}}}
	s.initConnect()
	const cc = "projects/p/locations/us-central1/connectClusters/c"
	s.connect[cc] = &connectClusterRecord{C: &mkpb.ConnectCluster{PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: &mkpb.ConnectGcpConfig{
		AccessConfig: &mkpb.ConnectAccessConfig{NetworkConfigs: []*mkpb.ConnectNetworkConfig{{PrimarySubnet: "projects/p/regions/us-central1/subnetworks/default"}}}}}}}
	got := s.workerConfigs(cc, "pg", map[string]string{"connector.class": classPostgres, "driver.cloudSqlInstance": "p:us-central1:pg"})
	if got[pgSocketFactory] != SocketFactoryClass || got["database.user"] != strings.TrimSuffix(serviceAgent("p"), ".gserviceaccount.com") ||
		got["database.hostname"] == "" || got["name"] != "pg" {
		t.Errorf("Cloud SQL source: %v", got)
	}
	got = s.workerConfigs(cc, "gen", map[string]string{"connector.class": classPostgres, "database.hostname": "10.20.0.3"})
	if got["database.hostname"] != "sqlinst-pg.cloudburrow.svc.cluster.local" {
		t.Errorf("generic source on the network: %v", got)
	}
	got = s.workerConfigs(cc, "gen", map[string]string{"connector.class": classPostgres, "database.hostname": "10.20.0.4"})
	if got["database.hostname"] != "10.20.0.4" {
		t.Errorf("generic source elsewhere: %v", got)
	}
}
