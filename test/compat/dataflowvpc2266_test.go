//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"google.golang.org/protobuf/proto"
)

// A Dataflow job's workers on its VPC network, as Google's are (#2266):
// Compute Engine VMs on the job's network and subnetwork
// (dataflow/docs/guides/specifying-networks), with the network tag
// dataflow (guides/routes-firewall), running as the job's worker service
// account (concepts/security-and-permissions), resolving the network's
// VMs by their internal DNS names (compute/docs/internal-dns: the zonal
// INSTANCE.ZONE.c.PROJECT.internal, and the instance's name through the
// search domains). Google's Kafka templates read and write "a Kafka
// cluster ... reachable from the Dataflow workers' subnetwork"
// (templates/provided/kafka-to-kafka, read 2026-11-30).

// dfVPC is a custom-mode network with one subnetwork in us-central1 and
// the firewall rules given, made with the official Compute client and
// deleted with the test.
type dfVPC struct {
	Network, Subnet string
}

func newDFVPC(t *testing.T, ctx context.Context, h *Harness, project, name, cidr string, rules ...*computepb.Firewall) dfVPC {
	t.Helper()
	opts := computeOpts(t, h)
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	v := dfVPC{Network: name, Subnet: name + "-sub"}
	wait := a1Waiter(ctx, t)
	// Registered first, so it runs last: after the VMs' cleanups.
	t.Cleanup(func() {
		c := context.Background()
		for _, r := range rules {
			if op, err := fws.Delete(c, &computepb.DeleteFirewallRequest{Project: project, Firewall: r.GetName()}); err == nil {
				_ = op.Wait(c)
			}
		}
		if op, err := subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: project, Region: "us-central1", Subnetwork: v.Subnet}); err == nil {
			_ = op.Wait(c)
		}
		if op, err := nets.Delete(c, &computepb.DeleteNetworkRequest{Project: project, Network: name}); err == nil {
			_ = op.Wait(c)
		}
		nets.Close()
		subs.Close()
		fws.Close()
	})
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
		Name: proto.String(name), AutoCreateSubnetworks: proto.Bool(false)}}))
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: "us-central1", SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(v.Subnet), Network: proto.String("global/networks/" + name), IpCidrRange: proto.String(cidr)}}))
	for _, r := range rules {
		r.Network = proto.String("global/networks/" + name)
		wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: project, FirewallResource: r}))
	}
	return v
}

// tcpRule is a firewall rule's entry for TCP ports.
func tcpRule(ports ...string) []*computepb.Allowed {
	return []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: ports}}
}

// launchKafkaToKafka launches Google's Kafka_to_Kafka on subnet, as
// account ("" the default), from src to dst ("host:port;topic").
func launchKafkaToKafka(t *testing.T, ctx context.Context, c dataflowClients, project, job, bucket, subnet, account, src, dst string) string {
	t.Helper()
	env := &dataflowpb.FlexTemplateRuntimeEnvironment{TempLocation: "gs://" + bucket + "/tmp",
		Subnetwork: "regions/us-central1/subnetworks/" + subnet, ServiceAccountEmail: account}
	resp, err := c.flex.LaunchFlexTemplate(ctx, &dataflowpb.LaunchFlexTemplateRequest{ProjectId: project, Location: "us-central1",
		LaunchParameter: &dataflowpb.LaunchFlexTemplateParameter{JobName: job,
			Template: &dataflowpb.LaunchFlexTemplateParameter_ContainerSpecGcsPath{ContainerSpecGcsPath: "gs://dataflow-templates-us-central1/latest/flex/Kafka_to_Kafka"},
			Parameters: map[string]string{"readBootstrapServerAndTopic": src, "kafkaReadAuthenticationMode": "NONE",
				"kafkaReadOffset": "earliest", "writeBootstrapServerAndTopic": dst, "kafkaWriteAuthenticationMethod": "NONE"},
			Environment: env}})
	if err != nil {
		t.Fatalf("LaunchFlexTemplate(Kafka_to_Kafka %s): %v", job, err)
	}
	return resp.GetJob().GetId()
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate, compute.networks.insert, compute.subnetworks.insert, compute.firewalls.insert
//
// TestDataflowProvidedKafkaToKafkaOnItsVPC (#2266): Google's
// Kafka_to_Kafka, launched through LaunchFlexTemplate on a subnetwork of
// a custom network and as a service account of the project, copies a
// topic from a broker on a VM of the network to a broker on another VM,
// where every way a VM's server is reached on Google is the only way:
//   - the network's one rule admits TCP 9092 from sourceServiceAccounts
//     the job's account, and nothing else (no range, no tag): the
//     launcher and the workers are admitted as that account;
//   - each broker's PLAINTEXT listener is bound to its VM's internal IP
//     only (and its test listener to its loopback), nothing on every
//     address;
//   - the source broker is given by its zonal internal DNS name
//     (INSTANCE.ZONE.c.PROJECT.internal), the sink by the instance's
//     name, and each advertises the name it is given, so the clients
//     reconnect by name;
//   - the sink's VM is made, and its broker started, after the job is
//     running, and a record produced then reaches it.
func TestDataflowProvidedKafkaToKafkaOnItsVPC(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-kvpc-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	account := buildServiceAccount(t, h, project, "dfw").GetEmail()
	vpc := newDFVPC(t, ctx, h, project, "dfvpc-"+suffix, "10.61.0.0/24", &computepb.Firewall{
		Name: proto.String("dfvpc-" + suffix + "-workers"), SourceServiceAccounts: []string{account}, Allowed: tcpRule("9092")})
	srcVM, dstVM := "kafka-vsrc-"+suffix, "kafka-vdst-"+suffix
	src := newKafkaBrokerWith(t, ctx, h, project, srcVM, kafkaOpts{Subnet: vpc.Subnet, BindInternal: true,
		Host: func(*vmServer) string { return srcVM + "." + vmServerZone + ".c." + project + ".internal" }})
	src.Start(t, ctx)
	src.topic(t, ctx, "orders")
	src.produce(t, ctx, "orders", [2]string{"fruit", "apple"})

	id := launchKafkaToKafka(t, ctx, c, project, "provided-kafka-vpc-"+suffix, bucket, vpc.Subnet, account,
		src.Bootstrap+";orders", dstVM+":9092;copied")
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Kafka_to_Kafka", id)
	if j, err := c.jobs.GetJob(ctx, &dataflowpb.GetJobRequest{ProjectId: project, Location: "us-central1", JobId: id, View: dataflowpb.JobView_JOB_VIEW_ALL}); err != nil ||
		j.GetEnvironment().GetServiceAccountEmail() != account {
		t.Errorf("the job's serviceAccountEmail = %q (%v); want %s", j.GetEnvironment().GetServiceAccountEmail(), err, account)
	}

	// The sink: a VM made, and a broker started, while the job runs.
	dst := newKafkaBrokerWith(t, ctx, h, project, dstVM, kafkaOpts{Subnet: vpc.Subnet, BindInternal: true,
		Host: func(*vmServer) string { return dstVM }})
	dst.Start(t, ctx)
	dst.ensureTopic(t, ctx, "copied")
	src.produce(t, ctx, "orders", [2]string{"veg", "leek"})
	kafkaWait(t, ctx, c, project, id, "the sink's topic", "fruit=apple,veg=leek", 5*time.Minute, func() string {
		return strings.Join(dst.consume(t, ctx, "copied", 2, 10*time.Second), ",")
	})
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate, compute.firewalls.insert
//
// TestDataflowProvidedKafkaToKafkaFirewallDenies (#2266): on a network
// whose rule admits TCP 9092 from sourceServiceAccounts one account, and
// where an EGRESS rule of higher priority denies TCP 9092 to that same
// account's instances (targetServiceAccounts), Google's Kafka_to_Kafka
// reaches the broker (on a VM of the network, bound to its internal IP)
// neither as that account (its egress denied) nor as the project's
// default worker account (no rule admits it): each launcher times out
// fetching the topic's metadata, each job fails, and nothing is copied.
// The test's own client, through the VM's loopback, reads the topic all
// along.
func TestDataflowProvidedKafkaToKafkaFirewallDenies(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-kdeny-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	account := buildServiceAccount(t, h, project, "dfd").GetEmail()
	vpc := newDFVPC(t, ctx, h, project, "dfdeny-"+suffix, "10.62.0.0/24",
		&computepb.Firewall{Name: proto.String("dfdeny-" + suffix + "-in"), SourceServiceAccounts: []string{account}, Allowed: tcpRule("9092")},
		&computepb.Firewall{Name: proto.String("dfdeny-" + suffix + "-out"), Direction: proto.String("EGRESS"), Priority: proto.Int32(900),
			TargetServiceAccounts: []string{account}, DestinationRanges: []string{"10.62.0.0/24"},
			Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp"), Ports: []string{"9092"}}}})
	k := newKafkaBrokerWith(t, ctx, h, project, "kafka-deny-"+suffix, kafkaOpts{Subnet: vpc.Subnet, BindInternal: true})
	k.Start(t, ctx)
	k.topic(t, ctx, "src")
	k.topic(t, ctx, "dst")
	k.produce(t, ctx, "src", [2]string{"fruit", "apple"})

	ids := map[string]string{}
	for who, sa := range map[string]string{"its account": account, "the default account": ""} {
		job := "provided-kafka-deny-" + strings.ReplaceAll(strings.TrimPrefix(who, "the "), " ", "-") + "-" + suffix
		ids[who] = launchKafkaToKafka(t, ctx, c, project, job, bucket, vpc.Subnet, sa, k.Bootstrap+";src", k.Bootstrap+";dst")
		cancelOnFailure(t, c, project, ids[who])
	}
	// Both were launched together; each is waited for in turn.
	for who, id := range ids {
		j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_FAILED, dataflowpb.JobState_JOB_STATE_RUNNING)
		if msgs := jobMessages(t, ctx, c, project, id); j.CurrentState != dataflowpb.JobState_JOB_STATE_FAILED ||
			!strings.Contains(msgs, "Timeout expired while fetching topic metadata") {
			t.Errorf("the job as %s is %s; want FAILED, its launcher unable to reach the broker:\n%s", who, j.CurrentState, msgs)
		}
		if j.CurrentState == dataflowpb.JobState_JOB_STATE_RUNNING {
			endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
		}
	}
	if got := k.consume(t, ctx, "dst", 1, 5*time.Second); len(got) != 0 {
		t.Errorf("a denied job copied %v", got)
	}
	if got := k.consume(t, ctx, "src", 1, 10*time.Second); len(got) != 1 {
		t.Errorf("the topic through the VM's loopback: %v", got)
	}
}
