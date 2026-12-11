//go:build compat

package compat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	networkconnectivity "cloud.google.com/go/networkconnectivity/apiv1"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/GetInstance, google.cloud.memorystore.v1.Memorystore/DeleteInstance, google.cloud.networkconnectivity.v1.CrossNetworkAutomationService/CreateServiceConnectionPolicy, google.cloud.networkconnectivity.v1.CrossNetworkAutomationService/GetServiceConnectionPolicy, google.cloud.networkconnectivity.v1.CrossNetworkAutomationService/UpdateServiceConnectionPolicy, compute.forwardingRules.get
//
// TestValkeyPscEndpointsFromAVM2543 (#2543): Memorystore for Valkey's PSC
// auto-created endpoints are Compute Engine forwarding rules that service
// connectivity automation makes in the consumer network, through its
// gcp-memorystore service connection policy ("The service connection
// policy must exist for your project, network, region, and
// gcp-memorystore service class", memorystore/docs/valkey/networking;
// "Endpoint IP addresses come from the policy's subnets", "IPv4-only
// subnets support IPv4 endpoints. Dual-stack subnets support both IPv4
// and IPv6 endpoints. IPv6-only subnets support IPv6 endpoints.", "If the
// service connection policy doesn't have a compatible subnet, the request
// fails, and no endpoint is created", vpc/docs/about-service-connection-
// policies), with the official Go clients (memorystore/apiv1,
// networkconnectivity/apiv1, compute/apiv1):
//   - a network whose policy has an IPv4-only subnetwork alone: an IPV6
//     instance is refused, and nothing is made;
//   - a ULA network with a dual-stack and an IPv6-only subnetwork, its
//     policy both, limit 2: a CLUSTER mode IPV4 instance's discovery
//     connection answers a forwarding rule of the dual-stack subnetwork
//     (the IPv6-only one gives no IPv4 address), its address and
//     pscConnectionId, as discovery_endpoints does; its internal
//     attachment's endpoint is the pair's second; the policy answers both;
//   - a CLUSTER_DISABLED IPV6 instance with a replica past the limit:
//     created, its connections NOT_FOUND without an address; raising the
//     limit makes them, each a /96 of the IPv6-only subnetwork
//     (ipVersion IPV6, IPAddress ADDRESS/96) at the answered address;
//   - a dual-stack VM on the network writes through the CLUSTER mode
//     instance's discovery endpoint with a cluster client, and through
//     the IPV6 instance's primary endpoint and reads through its reader
//     (IPv6 endpoints to IPv4 service attachments), with go-redis;
//   - deleting an instance removes its forwarding rules.
func TestValkeyPscEndpointsFromAVM2543(t *testing.T) {
	h := New(t)
	addr := runShardEndpoint(h, envMemorystoreCompute, EnvCompute) // skips without Compute Engine
	opts := []option.ClientOption{option.WithEndpoint("http://" + addr), option.WithoutAuthentication()}
	vc, project := valkeyAdminClient(t, h) // skips without the admin API
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()
	nc, err := networkconnectivity.NewCrossNetworkAutomationClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nc.Close() })
	const region, zone = "us-central1", "us-central1-a"
	parent := "projects/" + project + "/locations/" + region
	sfx := time.Now().UnixNano() % 1e6

	// The probe, built for the guest.
	probe := t.TempDir() + "/valkeypsc"
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", probe, "./testdata/valkeypsc")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the probe: %v: %s", err, out)
	}
	bin, err := os.ReadFile(probe)
	if err != nil {
		t.Fatal(err)
	}

	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close() })
	subs, err := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = subs.Close() })
	rules, err := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rules.Close() })
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = insts.Close() })
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	network := func(name string, ula bool) string {
		wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
			Name: proto.String(name), AutoCreateSubnetworks: proto.Bool(false), EnableUlaInternalIpv6: proto.Bool(ula)}}))
		t.Cleanup(func() {
			if op, err := nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: project, Network: name}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		return "projects/" + project + "/global/networks/" + name
	}
	subnet := func(nw, name string, s *computepb.Subnetwork) string {
		s.Name, s.Network = proto.String(name), proto.String(nw)
		wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: region, SubnetworkResource: s}))
		t.Cleanup(func() {
			if op, err := subs.Delete(context.Background(), &computepb.DeleteSubnetworkRequest{Project: project, Region: region, Subnetwork: name}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		return "projects/" + project + "/regions/" + region + "/subnetworks/" + name
	}
	policy := func(id, nw string, limit *int64, subnets ...string) *ncpb.ServiceConnectionPolicy {
		op, err := nc.CreateServiceConnectionPolicy(ctx, &ncpb.CreateServiceConnectionPolicyRequest{Parent: parent, ServiceConnectionPolicyId: id,
			ServiceConnectionPolicy: &ncpb.ServiceConnectionPolicy{Network: nw, ServiceClass: "gcp-memorystore",
				PscConfig: &ncpb.ServiceConnectionPolicy_PscConfig{Subnetworks: subnets, Limit: limit}}})
		if err != nil {
			t.Fatal(err)
		}
		p, err := op.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if op, err := nc.DeleteServiceConnectionPolicy(context.Background(), &ncpb.DeleteServiceConnectionPolicyRequest{Name: p.GetName()}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		return p
	}
	// Registered after the policies, so they go first.
	deleteLater := func(name string) {
		t.Cleanup(func() {
			if op, err := vc.DeleteInstance(context.Background(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
				_ = waitLRODone(context.Background(), op)
			}
		})
	}
	create := func(id string, in *memorystorepb.Instance) (*memorystorepb.Instance, error) {
		op, err := vc.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: in})
		if err != nil {
			return nil, err
		}
		deleteLater(parent + "/instances/" + id)
		return op.Wait(ctx)
	}
	auto := func(nw string, v memorystorepb.IpVersion) []*memorystorepb.PscAutoConnection {
		return []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: nw, IpVersion: v}}
	}
	ruleOf := func(p *memorystorepb.PscAutoConnection) *computepb.ForwardingRule {
		t.Helper()
		fr := p.GetForwardingRule()
		if !strings.HasPrefix(fr, "https://www.googleapis.com/compute/v1/projects/"+project+"/regions/"+region+"/forwardingRules/") {
			t.Fatalf("connection %v: forwarding_rule %q", p, fr)
		}
		r, err := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: project, Region: region, ForwardingRule: fr[strings.LastIndex(fr, "/")+1:]})
		if err != nil {
			t.Fatalf("the connection's forwarding rule %s: %v", fr, err)
		}
		return r
	}

	// A policy with an IPv4-only subnetwork alone: IPV6 refused.
	v4net := network(fmt.Sprintf("vkp4-%d", sfx), false)
	v4sub := subnet(v4net, fmt.Sprintf("vkp4-%d-s", sfx), &computepb.Subnetwork{IpCidrRange: proto.String("10.63.0.0/24")})
	policy(fmt.Sprintf("vkp4-%d", sfx), v4net, nil, v4sub)
	refused := fmt.Sprintf("vkp-no-%d", sfx)
	if _, err := create(refused, &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
		NodeType: memorystorepb.Instance_SHARED_CORE_NANO, PscAutoConnections: auto(v4net, memorystorepb.IpVersion_IPV6)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("IPV6 through a policy of an IPv4-only subnetwork: %v; want InvalidArgument", err)
	}
	if _, err := vc.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: parent + "/instances/" + refused}); status.Code(err) != codes.NotFound {
		t.Fatalf("the refused instance: %v; want NotFound", err)
	}

	// The consumer network: a dual-stack and an IPv6-only subnetwork, a
	// policy of both, limit 2.
	nw := network(fmt.Sprintf("vkp-%d", sfx), true)
	ds := subnet(nw, fmt.Sprintf("vkp-%d-ds", sfx), &computepb.Subnetwork{IpCidrRange: proto.String("10.62.0.0/24"),
		StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String("INTERNAL")})
	o6 := subnet(nw, fmt.Sprintf("vkp-%d-o6", sfx), &computepb.Subnetwork{StackType: proto.String("IPV6_ONLY"), Ipv6AccessType: proto.String("INTERNAL")})
	two := int64(2)
	pol := policy(fmt.Sprintf("vkp-%d", sfx), nw, &two, o6, ds)

	// CLUSTER mode, IPv4: the discovery endpoint in the dual-stack
	// subnetwork.
	a, err := create(fmt.Sprintf("vkp-a-%d", sfx), &memorystorepb.Instance{ShardCount: 1, ReplicaCount: proto.Int32(0),
		NodeType: memorystorepb.Instance_SHARED_CORE_NANO, PscAutoConnections: auto(nw, memorystorepb.IpVersion_IPV4)})
	if err != nil {
		t.Fatalf("CLUSTER mode IPV4 instance: %v", err)
	}
	if len(a.GetPscAutoConnections()) != 1 {
		t.Fatalf("CLUSTER mode connections %v; want the discovery one", a.GetPscAutoConnections())
	}
	disc := a.GetPscAutoConnections()[0]
	ip4 := net.ParseIP(disc.GetIpAddress())
	_, dsRange, _ := net.ParseCIDR("10.62.0.0/24")
	// The endpoint serves the instance's port, 6379, not the host's.
	if ip4 == nil || !dsRange.Contains(ip4) || disc.GetPort() != 6379 || disc.GetPscConnectionStatus() != memorystorepb.PscConnectionStatus_ACTIVE ||
		disc.GetConnectionType() != memorystorepb.ConnectionType_CONNECTION_TYPE_DISCOVERY {
		t.Fatalf("discovery connection %v; want ACTIVE, an address of %s", disc, ds)
	}
	if d := a.GetDiscoveryEndpoints(); len(d) != 1 || d[0].GetAddress() != disc.GetIpAddress() || d[0].GetPort() != disc.GetPort() {
		t.Errorf("discovery_endpoints %v; want the discovery connection's %s", d, disc.GetIpAddress())
	}
	fr := ruleOf(disc)
	if fr.GetIPAddress() != disc.GetIpAddress() || relLink(fr.GetTarget()) != disc.GetServiceAttachment() || relLink(fr.GetSubnetwork()) != ds ||
		relLink(fr.GetNetwork()) != nw || fr.GetPscConnectionId() == 0 || strconv.FormatUint(fr.GetPscConnectionId(), 10) != disc.GetPscConnectionId() ||
		fr.GetPscConnectionStatus() != "ACCEPTED" {
		t.Errorf("forwarding rule %v of connection %v", fr, disc)
	}
	pol, err = nc.GetServiceConnectionPolicy(ctx, &ncpb.GetServiceConnectionPolicyRequest{Name: pol.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if pc := pol.GetPscConnections(); len(pc) != 2 || pc[0].GetServiceClass() != "gcp-memorystore" ||
		(pc[0].GetConsumerAddress() != disc.GetIpAddress() && pc[1].GetConsumerAddress() != disc.GetIpAddress()) {
		t.Errorf("the policy's connections %v; want the pair, the discovery endpoint's among them", pc)
	}

	// CLUSTER_DISABLED, IPv6, past the limit: made once it is raised.
	bName := parent + "/instances/" + fmt.Sprintf("vkp-b-%d", sfx)
	b, err := create(fmt.Sprintf("vkp-b-%d", sfx), &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(1),
		NodeType: memorystorepb.Instance_SHARED_CORE_NANO, PscAutoConnections: auto(nw, memorystorepb.IpVersion_IPV6)})
	if err != nil {
		t.Fatalf("CLUSTER_DISABLED IPV6 instance: %v", err)
	}
	for _, p := range b.GetPscAutoConnections() {
		if p.GetIpAddress() != "" || p.GetPscConnectionStatus() != memorystorepb.PscConnectionStatus_NOT_FOUND {
			t.Errorf("past the policy's limit: %v; want NOT_FOUND, no address", p)
		}
	}
	four := int64(4)
	uop, err := nc.UpdateServiceConnectionPolicy(ctx, &ncpb.UpdateServiceConnectionPolicyRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"psc_config.limit"}},
		ServiceConnectionPolicy: &ncpb.ServiceConnectionPolicy{Name: pol.GetName(), PscConfig: &ncpb.ServiceConnectionPolicy_PscConfig{Limit: &four}}})
	if err == nil {
		_, err = uop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("raise the limit: %v", err)
	}
	if b, err = vc.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: bName}); err != nil {
		t.Fatal(err)
	}
	var primary, reader string
	for _, p := range b.GetPscAutoConnections() {
		ip := net.ParseIP(p.GetIpAddress())
		if ip == nil || ip.To4() != nil || p.GetPort() != 6379 || p.GetIpVersion() != memorystorepb.IpVersion_IPV6 || p.GetPscConnectionStatus() != memorystorepb.PscConnectionStatus_ACTIVE {
			t.Fatalf("IPV6 connection %v; want ACTIVE on an IPv6 address", p)
		}
		r := ruleOf(p)
		if r.GetIPAddress() != p.GetIpAddress()+"/96" || r.GetIpVersion() != "IPV6" || relLink(r.GetSubnetwork()) != o6 || relLink(r.GetTarget()) != p.GetServiceAttachment() {
			t.Errorf("IPv6 forwarding rule %v of connection %v; want a /96 of %s", r, p, o6)
		}
		hp := net.JoinHostPort(p.GetIpAddress(), strconv.Itoa(int(p.GetPort())))
		switch p.GetConnectionType() {
		case memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY:
			primary = hp
		case memorystorepb.ConnectionType_CONNECTION_TYPE_READER:
			reader = hp
		}
	}
	if primary == "" || reader == "" {
		t.Fatalf("IPV6 connections %v; want the primary's and the reader's", b.GetPscAutoConnections())
	}

	// A dual-stack VM on the network.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	vm := fmt.Sprintf("vkp-vm-%d", sfx)
	wait(insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: project, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vm),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String(nw), Subnetwork: proto.String(ds), StackType: proto.String("IPV4_IPV6")}},
		Metadata: &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"),
			Value: proto.String("tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester")}}},
	}}))
	t.Cleanup(func() {
		if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: project, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	sshAddr := vmSSHAddress(t, addr, project, zone, vm)
	run := func(cmd string, stdin []byte) (string, error) {
		var out string
		var err error
		for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(2 * time.Second) {
			var cl *ssh.Client
			cl, err = ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
			if err == nil {
				var s *ssh.Session
				if s, err = cl.NewSession(); err == nil {
					if stdin != nil {
						s.Stdin = bytes.NewReader(stdin)
					}
					var o []byte
					o, err = s.CombinedOutput(cmd)
					out = string(o)
				}
				cl.Close()
				if err == nil {
					return out, nil
				}
				if _, exit := err.(*ssh.ExitError); exit {
					return out, err
				}
			}
			if time.Now().After(deadline) {
				return out, err
			}
		}
	}
	if out, err := run("cat > /tmp/valkeypsc && chmod +x /tmp/valkeypsc", bin); err != nil {
		t.Fatalf("copy the probe: %v: %s", err, out)
	}
	probeOn := func(what, args string) {
		t.Helper()
		out, err := run("/tmp/valkeypsc -wait 90s "+args, nil)
		t.Logf("%s, on the VM: %s", what, strings.TrimSpace(out))
		if err != nil || strings.TrimSpace(out) != "OK" {
			t.Errorf("%s: %v: %s", what, err, out)
		}
	}
	probeOn("cluster client at the IPv4 discovery endpoint", "-cluster -addr "+net.JoinHostPort(disc.GetIpAddress(), strconv.Itoa(int(disc.GetPort())))+
		" -set k2543=four -get k2543=four")
	probeOn("the IPv6 primary endpoint", "-addr "+primary+" -set k2543=six -get k2543=six")
	probeOn("the IPv6 reader endpoint", "-addr "+reader+" -get k2543=six")

	// Deleting an instance removes its forwarding rules.
	dop, err := vc.DeleteInstance(ctx, &memorystorepb.DeleteInstanceRequest{Name: a.GetName()})
	if err == nil {
		err = waitLRODone(ctx, dop)
	}
	if err != nil {
		t.Fatalf("delete the CLUSTER mode instance: %v", err)
	}
	name := disc.GetForwardingRule()[strings.LastIndex(disc.GetForwardingRule(), "/")+1:]
	if _, err := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: project, Region: region, ForwardingRule: name}); err == nil {
		t.Errorf("forwarding rule %s outlives its instance", name)
	}
}

// relLink is a Compute Engine link's relative name (projects/...).
func relLink(link string) string {
	if i := strings.Index(link, "/projects/"); i >= 0 {
		return link[i+1:]
	}
	return link
}
