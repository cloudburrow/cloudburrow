//go:build compat

package compat

import (
	"context"
	"fmt"
	"io"
	"net"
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

// callerScript starts, on a VM, a caller on TCP 7000 (perl, as the
// debian-12 image has it): for each connection, a line "ports P...", it
// dials the address the connection came from on each port P (8 s) and
// answers "from=ADDR P=WHAT...", WHAT the first line read, "refused" or
// "timeout".
const callerScript = `set -e
cat > /tmp/cb-caller.pl <<'PL'
use strict; use warnings; use IO::Socket::INET;
my $l = IO::Socket::INET->new(LocalAddr => '0.0.0.0', LocalPort => 7000, Listen => 8, ReuseAddr => 1, Proto => 'tcp') or die "listen: $!";
while (my $c = $l->accept) {
  my $peer = $c->peerhost;
  my $line = <$c>; next unless defined $line; chomp $line;
  my ($kw, @ports) = split / /, $line;
  my @res;
  for my $p (@ports) {
    my $s = IO::Socket::INET->new(PeerAddr => $peer, PeerPort => $p, Proto => 'tcp', Timeout => 8);
    if (!$s) { push @res, "$p=" . ((($@ // '') . ($! // '')) =~ /refused/i ? 'refused' : 'timeout'); next }
    my $r = <$s>; $r = 'eof' unless defined $r; chomp $r; push @res, "$p=$r"; close $s;
  }
  print $c "from=$peer @res\n"; close $c;
}
PL
sudo systemd-run --unit cb-caller perl /tmp/cb-caller.pl
for i in $(seq 1 30); do (echo > /dev/tcp/127.0.0.1/7000) 2>/dev/null && echo CALLER-UP && exit 0; sleep 1; done
sudo journalctl -u cb-caller --no-pager | tail -20; exit 1`

// covers: google.dataflow.v1beta3.JobsV1Beta3/CreateJob, compute.firewalls.insert
//
// TestPythonDataflowWorkersTakeConnections (#2266): Dataflow's workers
// are VMs of the job's network, which "send and receive network traffic
// on TCP port 12345 for streaming jobs" and "12346 for batch jobs" where
// an ingress rule allows it, Dataflow tagging each worker dataflow for
// the rules' targets (guides/routes-firewall, read 2026-12-01). A Python
// SDK batch job, run with the DataflowRunner on a custom network's
// subnetwork, listens on 12345 and 12346 in a step, and asks a caller on
// a VM of the network to dial it back at the address its connection came
// from. The network's rules admit TCP 7000 to the VM from sourceTags
// dataflow, and TCP 12346-12347 to targetTags dataflow from the
// subnetwork's range: the caller reaches the worker on 12346, is refused
// on 12347 (nothing listens), and times out on 12345 (no rule allows it:
// the implied deny ingress). The address is one of the subnetwork's.
func TestPythonDataflowWorkersTakeConnections(t *testing.T) {
	h, _, c := dataflowEnv(t)
	storageAddr := h.Endpoint(EnvStorage)
	pubsubAddr := h.Endpoint(EnvPubSub)
	bqAddr := h.Endpoint(EnvBigQuery)
	dfAddr := h.Endpoint(EnvDataflow)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-kin-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	vpc := newDFVPC(t, ctx, h, project, "dfin-"+suffix, "10.63.0.0/24",
		&computepb.Firewall{Name: proto.String("dfin-" + suffix + "-caller"), SourceTags: []string{"dataflow"}, Allowed: tcpRule("7000")},
		&computepb.Firewall{Name: proto.String("dfin-" + suffix + "-workers"), SourceRanges: []string{"10.63.0.0/24"},
			TargetTags: []string{"dataflow"}, Allowed: tcpRule("12346-12347")})
	v := newVMServerOn(t, ctx, h, project, "dfin-vm-"+suffix, vpc.Subnet)
	v.script(t, callerScript, "CALLER-UP")

	network := beamNetwork(t, ctx, map[int]string{9000: storageAddr, 9001: pubsubAddr, 9002: bqAddr, 80: dfAddr})
	name := "workers-ingress-" + suffix
	out := runBeamPython(t, ctx, network, project, append([]string{"/flow/vpcingress.py", "--vm=" + v.IP,
		"--output=gs://" + bucket + "/out/callback.txt", "--subnetwork=regions/us-central1/subnetworks/" + vpc.Subnet},
		dataflowRunnerArgs(project, bucket, name)...)...)
	id := jobIDOf(t, out)
	if j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_DONE, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_DONE {
		t.Fatalf("job %s is %s:\n%s\n%s", id, j.CurrentState, out, jobMessages(t, ctx, c, project, id))
	}
	r, err := sc.Bucket(bucket).Object("out/callback.txt").NewReader(ctx)
	if err != nil {
		t.Fatalf("the job's output: %v", err)
	}
	b, _ := io.ReadAll(r)
	r.Close()
	got := strings.Fields(strings.TrimSpace(string(b)))
	if len(got) != 4 || got[1] != "12345=timeout" || got[2] != "12346=worker-12346" || got[3] != "12347=refused" {
		t.Fatalf("the caller's calls to the worker = %q; want from=ADDR 12345=timeout 12346=worker-12346 12347=refused", b)
	}
	from := net.ParseIP(strings.TrimPrefix(got[0], "from="))
	if _, sub, _ := net.ParseCIDR("10.63.0.0/24"); from == nil || !sub.Contains(from) || from.String() == v.IP {
		t.Errorf("the worker's address as the VM saw it = %q; want one of the subnetwork's", got[0])
	}
}
