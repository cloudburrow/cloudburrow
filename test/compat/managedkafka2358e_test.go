//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster, google.cloud.managedkafka.v1.ManagedKafka/CreateTopic, google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnectCluster, compute.instances.insert, compute.subnetworks.insert
// unverified: google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnectCluster INVALID_ARGUMENT: the wording of a worker subnet's refusal
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/connect-cluster/create-connect-cluster.
//
// TestManagedKafkaFromVMs (#2358 round 5): a cluster's connected
// subnet reaches it as Google's does. Google "creates a Private Service
// Connect endpoint for the bootstrap address and one endpoint for each
// broker" in each connected network, its addresses "allocated in each
// subnet", with "DNS entries for these IP addresses ... created in the
// corresponding VPC networks" (networking-kafka, create-cluster). From a
// VM on the cluster's subnet (default, us-central1), through the guest's
// own resolver (Cloud DNS), the bootstrap name and each broker's resolve
// to distinct addresses of the subnet's range, none of them the VM's;
// and franz-go on the VM (testdata/kafkaprobe), over SASL_SSL with
// OAUTHBEARER, produces a record through them and reads it back. A
// Connect cluster whose worker subnet is smaller than /22, or in another
// VPC network than the Kafka cluster's subnets, is INVALID_ARGUMENT.
func TestManagedKafkaFromVMs(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvManagedKafkaBrokers)
	if os.Getenv(EnvCompute) == "" {
		t.Skip("needs --services compute")
	}
	h.Endpoint(EnvCompute)
	caFile := os.Getenv(EnvManagedKafkaCA)
	if caFile == "" {
		t.Skipf("%s is not set", EnvManagedKafkaCA)
	}
	project := h.Project()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	probe := buildKafkaProbe(ctx, t)
	g := mkClients(t, h)["grpc"]
	id := fmt.Sprintf("vm-%d", time.Now().UnixNano()%1e6)
	cl := mkCreate(t, h, g, project, id)
	domain := id + ".us-central1.managedkafka." + project + ".cloud.goog"
	bootstrap := "bootstrap." + domain

	const zone = "us-central1-a"
	vms := newVPCVMs(ctx, t, h, zone)
	vm := "mk-vm-" + id
	ips := vms.make(map[string]*computepb.NetworkInterface{vm: {Network: proto.String("global/networks/default")}})
	_, subnet, _ := net.ParseCIDR("10.128.0.0/20") // default's us-central1 range

	resolve := func(name string) string {
		return strings.TrimSpace(vms.run(vm, "getent ahostsv4 "+name+" | awk 'NR==1{print $1}'"))
	}
	seen := map[string]string{}
	for _, name := range []string{bootstrap, "broker-0." + domain, "broker-1." + domain, "broker-2." + domain} {
		var ip string
		deadline := time.Now().Add(2 * time.Minute)
		for {
			ip = resolve(name)
			if a := net.ParseIP(ip); a != nil && subnet.Contains(a) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s resolves to %q on the VM; want an address of the subnet %s", name, ip, subnet)
			}
			time.Sleep(3 * time.Second)
		}
		if ip == ips[vm] {
			t.Errorf("%s resolves to the VM's own address %s", name, ip)
		}
		if other, dup := seen[ip]; dup {
			t.Errorf("%s and %s both resolve to %s", name, other, ip)
		}
		seen[ip] = name
	}

	// A Connect cluster's worker subnet: at least /22, and in the VPC
	// network of one of the Kafka cluster's subnets (create-connect-cluster).
	subs, err := computeapi.NewSubnetworksRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	other := dnsNetwork(ctx, t, h, "mk-oth-"+id)
	mkSubnet := func(name, network, cidr string) string {
		t.Helper()
		op, err := subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: "us-central1", SubnetworkResource: &computepb.Subnetwork{
			Name: proto.String(name), Network: proto.String(network), IpCidrRange: proto.String(cidr)}})
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("subnetworks.insert %s: %v", name, err)
		}
		t.Cleanup(func() {
			if op, err := subs.Delete(context.Background(), &computepb.DeleteSubnetworkRequest{Project: project, Region: "us-central1", Subnetwork: name}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		return "projects/" + project + "/regions/us-central1/subnetworks/" + name
	}
	small := mkSubnet("mk-small-"+id, "projects/"+project+"/global/networks/default", "10.60.0.0/24")
	elsewhere := mkSubnet("mk-else-"+id, other, "10.61.0.0/22")
	_, cr := mkConnectClients(t, h)
	for what, sn := range map[string]string{"a /24 worker subnet": small, "a worker subnet of another network": elsewhere} {
		_, err := cr.CreateConnectCluster(ctx, &mkpb.CreateConnectClusterRequest{Parent: "projects/" + project + "/locations/us-central1",
			ConnectClusterId: "cc-" + id, ConnectCluster: &mkpb.ConnectCluster{KafkaCluster: cl.GetName(),
				CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
				PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: &mkpb.ConnectGcpConfig{
					AccessConfig: &mkpb.ConnectAccessConfig{NetworkConfigs: []*mkpb.ConnectNetworkConfig{{PrimarySubnet: sn}}}}}}})
		mkWant(t, what, err, codes.InvalidArgument)
	}

	// franz-go on the VM, through the endpoints.
	email, ts := instanceAccount(t)
	tok, err := ts.Token()
	if err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte(googleKafkaToken(email, tok.AccessToken, tok.Expiry)), 0o600); err != nil {
		t.Fatal(err)
	}
	vms.push(vm, caFile, "/tmp/kafka-ca.pem", "true")
	vms.push(vm, tokFile, "/tmp/kafka-token", "true")
	vms.push(vm, probe, "/tmp/kafkaprobe", "true")
	if _, err := g.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cl.GetName(), TopicId: "vm-probe",
		Topic: &mkpb.Topic{PartitionCount: 1, ReplicationFactor: 3}}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	value := "from-" + vm
	out := vms.run(vm, "/tmp/kafkaprobe -bootstrap "+bootstrap+":9092 -ca /tmp/kafka-ca.pem -token /tmp/kafka-token -topic vm-probe -value "+value+" 2>&1; true")
	if !strings.Contains(out, "ok "+value) {
		t.Fatalf("franz-go on the VM, cluster %s: %s", cl.GetName(), out)
	}
}

// buildKafkaProbe compiles testdata/kafkaprobe for the VMs.
func buildKafkaProbe(ctx context.Context, t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "kafkaprobe")
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", out, "./testdata/kafkaprobe")
	build.Dir = moduleRoot(t)
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile kafkaprobe: %v\n%s", err, b)
	}
	return out
}
