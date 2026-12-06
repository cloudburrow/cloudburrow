//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
)

// TestGKEILBIPv6HoldAndEndpointType2542 (#2542): with the Go compute
// and container clients and kubectl:
//   - an external IPv6 address of endpoint type VM (the default) is
//     refused on a forwarding rule, and one of type NETLB on a VM's
//     interface, each a 400;
//   - on a dual-stack cluster, a dual-stack internal Service on an
//     internal dual-stack subnet gets its -ipv6 rule on a /96 of that
//     subnet's internal range, held as ingress-gce's
//     L4.EnsureInternalLoadBalancer holds it (pkg/l4/resources/l4.go,
//     master 3b16d969d): no address named after the rule is left once the
//     rule holds it, and a resync (which promotes the rule's /96 and
//     releases it) keeps the address;
//   - the rule's ephemeral /96 promoted with the Go client (address,
//     prefixLength 96, the subnet) is an INTERNAL GCE_ENDPOINT address
//     IN_USE by the rule, with no endpoint type, and the rule keeps the
//     address when the static address is deleted.
//
// covers: compute.addresses.insert, compute.addresses.get, compute.addresses.delete, compute.forwardingRules.insert, compute.forwardingRules.get, compute.instances.insert
func TestGKEILBIPv6HoldAndEndpointType2542(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-c", "us-central1"
	czone := "projects/" + p + "/locations/" + zone
	sc, err := cg.GetServerConfig(ctx, &containerpb.GetServerConfigRequest{Name: czone})
	if err != nil {
		t.Fatal(err)
	}
	version := ""
	for _, v := range sc.GetValidMasterVersions() {
		if version == "" && gkeMinorAtLeast(v, 36) && !strings.HasPrefix(v, "1.36.0") && !strings.HasPrefix(v, "1.36.1-") {
			version = v
		}
	}
	if version == "" {
		t.Skipf("no version of 1.36.2 or later served: %v", sc.GetValidMasterVersions())
	}
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("g8-%s-%d", s, sfx) }
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = frs.Close() })
	addrs, _ := computeapi.NewAddressesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = addrs.Close() })
	hcs, _ := computeapi.NewRegionHealthChecksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = hcs.Close() })
	bss, _ := computeapi.NewRegionBackendServicesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = bss.Close() })
	vms, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = vms.Close() })
	wait := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	// refused is a 400 whose message has want, from a call or its
	// operation.
	refused := func(what, want string, op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if computeCode(err) != 400 || !strings.Contains(fmt.Sprint(err), want) {
			t.Errorf("%s: %v, want 400 with %q", what, err, want)
		}
	}
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false), EnableUlaInternalIpv6: proto.Bool(true)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	netRel := "projects/" + p + "/global/networks/" + n("net")
	for _, s := range []struct{ name, cidr, access string }{{n("ext"), "10.79.0.0/24", "EXTERNAL"}, {n("int"), "10.80.0.0/24", "INTERNAL"}} {
		wait("the subnetwork " + s.name)(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
			Name: proto.String(s.name), IpCidrRange: proto.String(s.cidr), Network: proto.String(netRel),
			StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String(s.access)}}))
		name := s.name
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: name})
		})
	}
	extSub := "projects/" + p + "/regions/" + region + "/subnetworks/" + n("ext")
	intSub := "projects/" + p + "/regions/" + region + "/subnetworks/" + n("int")
	io, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: n("int")})
	if err != nil {
		t.Fatal(err)
	}
	intRange, err := netip.ParsePrefix(io.GetIpv6CidrRange())
	if err != nil {
		t.Fatalf("the internal subnetwork's IPv6 range: %v (%v)", err, io)
	}

	// The endpoint types.
	for _, a := range []struct{ name, et string }{{n("vm6"), ""}, {n("lb6"), "NETLB"}} {
		ad := &computepb.Address{Name: proto.String(a.name), AddressType: proto.String("EXTERNAL"), IpVersion: proto.String("IPV6"),
			Subnetwork: proto.String(extSub)}
		if a.et != "" {
			ad.Ipv6EndpointType = proto.String(a.et)
		}
		wait("the address " + a.name)(addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: ad}))
		name := a.name
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return addrs.Delete(c, &computepb.DeleteAddressRequest{Project: p, Region: region, Address: name})
		})
	}
	vm6, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: n("vm6")})
	if err != nil || vm6.GetIpv6EndpointType() != "VM" {
		t.Fatalf("vm6: %v, %v; want endpoint type VM", vm6, err)
	}
	lb6, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: n("lb6")})
	if err != nil || lb6.GetIpv6EndpointType() != "NETLB" {
		t.Fatalf("lb6: %v, %v; want endpoint type NETLB", lb6, err)
	}
	wait("the health check")(hcs.Insert(ctx, &computepb.InsertRegionHealthCheckRequest{Project: p, Region: region, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String(n("hc")), Type: proto.String("TCP"), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(80)}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return hcs.Delete(c, &computepb.DeleteRegionHealthCheckRequest{Project: p, Region: region, HealthCheck: n("hc")})
	})
	wait("the backend service")(bss.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: p, Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(n("bs")), Protocol: proto.String("TCP"), LoadBalancingScheme: proto.String("EXTERNAL"),
		HealthChecks: []string{"projects/" + p + "/regions/" + region + "/healthChecks/" + n("hc")}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return bss.Delete(c, &computepb.DeleteRegionBackendServiceRequest{Project: p, Region: region, BackendService: n("bs")})
	})
	op, err := frs.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String(n("vmrule")), LoadBalancingScheme: proto.String("EXTERNAL"), IPProtocol: proto.String("TCP"), Ports: []string{"80"},
		IpVersion: proto.String("IPV6"), NetworkTier: proto.String("PREMIUM"), Subnetwork: proto.String(extSub),
		IPAddress:      proto.String("projects/" + p + "/regions/" + region + "/addresses/" + n("vm6")),
		BackendService: proto.String("projects/" + p + "/regions/" + region + "/backendServices/" + n("bs"))}})
	refused("a VM address on a forwarding rule", "endpoint type is VM", op, err)
	op, err = vms.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: "us-central1-a", InstanceResource: &computepb.Instance{
		Name: proto.String(n("vm")), MachineType: proto.String("zones/us-central1-a/machineTypes/e2-micro"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true), InitializeParams: &computepb.AttachedDiskInitializeParams{
			SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String(extSub), StackType: proto.String("IPV4_IPV6"),
			Ipv6AccessConfigs: []*computepb.AccessConfig{{Type: proto.String("DIRECT_IPV6"), ExternalIpv6: proto.String(lb6.GetAddress())}}}}}})
	refused("a NETLB address on a VM", "endpoint type is NETLB", op, err)

	// The cluster and its dual-stack internal Service.
	cname := n("c")
	t.Cleanup(func() { gkeDeleteCluster(t, cg, p, zone, cname) })
	cop, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		InitialClusterVersion: version, Network: n("net"), Subnetwork: n("ext"),
		IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true, StackType: containerpb.StackType_IPV4_IPV6},
		MasterAuth:         &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, p, zone, cop)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, cluster)
	y := "apiVersion: v1\nkind: Service\nmetadata:\n  name: ilb46\n  annotations: {networking.gke.io/load-balancer-type: Internal, networking.gke.io/internal-load-balancer-subnet: " +
		n("int") + "}\nspec:\n  type: LoadBalancer\n  ipFamilyPolicy: RequireDualStack\n  ipFamilies: [IPv4, IPv6]\n  selector: {app: none}\n" +
		"  ports:\n  - {name: t, protocol: TCP, port: 80, targetPort: 8080}\n"
	if out, err := kubectlRun(kc, y, time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	ingress := func() []string {
		s := lb5Eventually(t, "ilb46's addresses", func() string {
			out, _ := kubectlRun(kc, "", time.Minute, "get", "service", "ilb46", "-o", `jsonpath={.status.loadBalancer.ingress[*].ip}`)
			return strings.TrimSpace(out)
		}, func(s string) bool { return len(strings.Fields(s)) == 2 })
		return strings.Fields(s)
	}
	ips := ingress()
	out, _ := kubectlRun(kc, "", time.Minute, "get", "service", "ilb46", "-o", `jsonpath={.metadata.annotations.service\.kubernetes\.io/tcp-forwarding-rule-ipv6}`)
	rule6 := strings.TrimSpace(out)
	fr6, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rule6})
	if err != nil {
		t.Fatalf("ilb46's IPv6 rule %q: %v", rule6, err)
	}
	held, err := netip.ParseAddr(ips[1])
	if err != nil || fr6.GetIPAddress() != ips[1]+"/96" || !intRange.Contains(held) || fr6.GetLoadBalancingScheme() != "INTERNAL" {
		t.Fatalf("ilb46's IPv6 rule %v (address %s), want an INTERNAL /96 of %s", fr6, ips[1], intRange)
	}
	if _, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: rule6}); computeCode(err) != 404 {
		t.Errorf("the IPv6 hold %s after the sync: %v, want 404 (released)", rule6, err)
	}
	// A resync promotes the rule's /96 and releases it: the address stays.
	syncs := func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name=ilb46,reason=SyncLoadBalancerSuccessful",
			"-o", `go-template={{range .items}}{{.count}} {{.lastTimestamp}}{{"\n"}}{{end}}`)
		return strings.TrimSpace(out)
	}
	before := lb5Eventually(t, "ilb46's sync event", syncs, func(s string) bool { return s != "" })
	if out, err := kubectlRun(kc, "", time.Minute, "annotate", "service", "ilb46", "example.com/resync=1"); err != nil {
		t.Fatalf("kubectl annotate: %v\n%s", err, out)
	}
	lb5Eventually(t, "the resync's event", syncs, func(s string) bool { return s != "" && s != before })
	if got := ingress(); got[1] != ips[1] || got[0] != ips[0] {
		t.Errorf("ilb46's addresses after the resync %v, want %v", got, ips)
	}
	if _, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: rule6}); computeCode(err) != 404 {
		t.Errorf("the IPv6 hold %s after the resync: %v, want 404 (released)", rule6, err)
	}

	// The rule's ephemeral /96 promoted with the Go client.
	pname := n("p6")
	wait("the promotion")(addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: &computepb.Address{
		Name: proto.String(pname), AddressType: proto.String("INTERNAL"), Address: proto.String(ips[1]), PrefixLength: proto.Int32(96),
		Subnetwork: proto.String(intSub)}}))
	pa, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: pname})
	if err != nil || pa.GetStatus() != "IN_USE" || pa.GetIpVersion() != "IPV6" || pa.GetPurpose() != "GCE_ENDPOINT" || pa.GetIpv6EndpointType() != "" ||
		len(pa.GetUsers()) != 1 || !strings.HasSuffix(pa.GetUsers()[0], "/forwardingRules/"+rule6) {
		t.Errorf("the promoted address %v, %v; want an INTERNAL GCE_ENDPOINT IPv6 address IN_USE by %s", pa, err, rule6)
	}
	wait("the promoted address's deletion")(addrs.Delete(ctx, &computepb.DeleteAddressRequest{Project: p, Region: region, Address: pname}))
	if fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rule6}); err != nil || fr.GetIPAddress() != ips[1]+"/96" {
		t.Errorf("ilb46's IPv6 rule after the static address went: %v, %v", fr, err)
	}
}
