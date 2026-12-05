//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
)

// gkeLocalDualStackService2481 is a dual-stack external Service of the
// echo Deployment (TCP and UDP 80) whose externalTrafficPolicy is Local,
// so its pods see their clients' addresses.
const gkeLocalDualStackService2481 = `---
apiVersion: v1
kind: Service
metadata: {name: loc6, annotations: {cloud.google.com/l4-rbs: enabled}}
spec:
  type: LoadBalancer
  externalTrafficPolicy: Local
  ipFamilyPolicy: RequireDualStack
  ipFamilies: [IPv4, IPv6]
  selector: {app: echo}
  ports: [{name: t, protocol: TCP, port: 80, targetPort: 8080}, {name: u, protocol: UDP, port: 80, targetPort: 8081}]
`

// lb6ClientHost is the IPv6 host of netexec's /clientip answer
// ([HOST]:PORT), "" for anything else.
func lb6ClientHost(s string) string {
	m := regexp.MustCompile(`\[([0-9a-fA-F:]+)\]:\d+`).FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return m[1]
}

// TestGcloudContainerDualStackIPv6FromAVM2481 (#2481): gcloud makes a
// dual-stack cluster (container clusters create --stack-type=ipv4-ipv6)
// on an EXTERNAL dual-stack subnet; its pods' IPv6 addresses are of the
// subnet's IPv6 range, as GKE gives them. A dual-stack external Service
// with externalTrafficPolicy Local, made with kubectl, gets an IPv6
// forwarding rule (seen through gcloud compute forwarding-rules list), and
// a dual-stack Compute Engine VM on the same subnet reaches it over IPv6,
// TCP and UDP: the pod sees the VM's own external IPv6 address as the
// client, as Google preserves it for a Local Service.
//
// covers: compute.forwardingRules.list, compute.instances.insert, compute.instances.get
func TestGcloudContainerDualStackIPv6FromAVM2481(t *testing.T) {
	h := New(t)
	cg, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	shardEndpoint(h, "CLOUDBURROW_TEST_GKE_SERVICEUSAGE", EnvServiceUsage)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)
	gdir := t.TempDir()
	cfgName := gcloudSetup(t, cli, gdir)
	gc := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+cfgName,
			"CLOUDSDK_CONTAINER_USE_CLIENT_CERTIFICATE=true", "KUBECONFIG="+filepath.Join(t.TempDir(), "kubeconfig"))
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, b)
		}
		return strings.TrimSpace(string(b))
	}
	b := &gkeLBTestBed{t: t, ctx: ctx, addr: h.Endpoint(EnvCompute), project: h.Project(), zone: "us-central1-c", region: "us-central1"}
	sfx := time.Now().UnixNano() % 1e6
	b.net, b.sub, b.vm = fmt.Sprintf("g6v-net-%d", sfx), fmt.Sprintf("g6v-sub-%d", sfx), fmt.Sprintf("g6v-vm-%d", sfx)
	b.netRel = "projects/" + b.project + "/global/networks/" + b.net
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	b.insts, _ = computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = b.insts.Close() })
	b.wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: b.project, NetworkResource: &computepb.Network{
		Name: proto.String(b.net), AutoCreateSubnetworks: proto.Bool(false), EnableUlaInternalIpv6: proto.Bool(true)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: b.project, Network: b.net})
	})
	b.wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: b.project, Region: b.region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(b.sub), IpCidrRange: proto.String("10.78.0.0/24"), Network: proto.String(b.netRel),
		StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String("EXTERNAL")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: b.project, Region: b.region, Subnetwork: b.sub})
	})
	sub, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: b.project, Region: b.region, Subnetwork: b.sub})
	if err != nil {
		t.Fatal(err)
	}
	subnet6, err := netip.ParsePrefix(sub.GetIpv6CidrRange())
	if err != nil {
		t.Fatalf("the subnet's IPv6 range %q: %v", sub.GetIpv6CidrRange(), err)
	}

	cluster := fmt.Sprintf("g6v-c-%d", sfx)
	full := "projects/" + h.Project() + "/locations/" + b.zone + "/clusters/" + cluster
	t.Cleanup(func() { gkeDeleteCluster(t, cg, h.Project(), b.zone, cluster) })
	gc("container", "clusters", "create", cluster, "--zone", b.zone, "--num-nodes", "1", "--issue-client-certificate",
		"--network", b.net, "--subnetwork", b.sub, "--enable-ip-alias", "--stack-type=ipv4-ipv6")
	if v := gc("container", "clusters", "describe", cluster, "--zone", b.zone,
		"--format=value(ipAllocationPolicy.stackType,ipAllocationPolicy.subnetIpv6CidrBlock)"); v != "IPV4_IPV6\t"+subnet6.String() {
		t.Errorf("ipAllocationPolicy: %q, want IPV4_IPV6 and %s", v, subnet6)
	}
	c, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: full})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, c)
	if out, err := kubectlRun(kc, gkeEchoDeployment(1)+gkeLocalDualStackService2481, time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	// The pod's IPv6 address is of the subnet's IPv6 range (#2481).
	podIPs := lb5Eventually(t, "the echo pod's addresses", func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "pods", "-l", "app=echo", "-o", `jsonpath={.items[0].status.podIPs[*].ip}`)
		return strings.TrimSpace(out)
	}, func(s string) bool { return len(strings.Fields(s)) == 2 })
	pod6, err := netip.ParseAddr(strings.Fields(podIPs)[1])
	if err != nil || !subnet6.Contains(pod6) {
		t.Errorf("the pod's IPv6 address %q is not of the subnet's IPv6 range %s", podIPs, subnet6)
	}
	status := lb5Eventually(t, "loc6's two addresses", func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "service", "loc6", "-o", `jsonpath={.status.loadBalancer.ingress[*].ip}`)
		return strings.TrimSpace(out)
	}, func(s string) bool { return len(strings.Fields(s)) == 2 })
	v6 := strings.Fields(status)[1]
	if a, err := netip.ParseAddr(v6); err != nil || !a.Is6() || !subnet6.Contains(a) {
		t.Fatalf("loc6's IPv6 address %q", v6)
	}
	rules := gc("compute", "forwarding-rules", "list", "--regions", b.region, "--filter", "name~-default-loc6-.*-ipv6$",
		"--format=value(ipVersion,IPAddress,loadBalancingScheme)")
	if rules != "IPV6\t"+v6+"/96\tEXTERNAL" {
		t.Errorf("forwarding-rules list: %q", rules)
	}

	// The dual-stack VM on the same subnet, with its external IPv6 address.
	b.t.Cleanup(func() {
		if op, err := b.insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: b.project, Zone: b.zone, Instance: b.vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	keyLine := b.newSSHKey()
	o, err := b.insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: b.project, Zone: b.zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(b.vm),
		MachineType: proto.String("zones/" + b.zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String("projects/" + b.project + "/regions/" + b.region + "/subnetworks/" + b.sub),
			StackType:         proto.String("IPV4_IPV6"),
			Ipv6AccessConfigs: []*computepb.AccessConfig{{Type: proto.String("DIRECT_IPV6"), NetworkTier: proto.String("PREMIUM")}}}},
		Metadata: &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
	}})
	if err == nil {
		err = o.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("the VM: %v", err)
	}
	inst, err := b.insts.Get(ctx, &computepb.GetInstanceRequest{Project: b.project, Zone: b.zone, Instance: b.vm})
	if err != nil || len(inst.GetNetworkInterfaces()) == 0 || len(inst.GetNetworkInterfaces()[0].GetIpv6AccessConfigs()) == 0 {
		t.Fatalf("the VM's external IPv6 address: %v %v", inst, err)
	}
	vm6 := inst.GetNetworkInterfaces()[0].GetIpv6AccessConfigs()[0].GetExternalIpv6()
	if a, err := netip.ParseAddr(vm6); err != nil || !subnet6.Contains(a) {
		t.Fatalf("the VM's external IPv6 address %q", vm6)
	}
	// TCP and UDP from the VM to the IPv6 rule over IPv6; the pod sees the
	// VM's IPv6 address (externalTrafficPolicy Local).
	got := lb5Eventually(t, "the VM's IPv6 address through the IPv6 rule", func() string {
		return b.run("printf 'GET /clientip HTTP/1.0\\r\\n\\r\\n' | timeout 10 nc -w 5 " + v6 + " 80 || true")
	}, func(s string) bool { return lb6ClientHost(s) == vm6 })
	t.Logf("from VM %s through the IPv6 rule %s: %q", vm6, v6, got[strings.LastIndex(got, "\n")+1:])
	lb5Eventually(t, "UDP from the VM through the IPv6 rule", func() string {
		return b.run("printf 'clientip' | timeout 5 nc -u -w 2 " + v6 + " 80 || true")
	}, func(s string) bool { return lb6ClientHost(s) == vm6 })
}

// TestTerraformContainerDualStackService2481 (#2481): Terraform's
// google_compute_subnetwork (stack_type IPV4_IPV6, ipv6_access_type
// EXTERNAL) and google_container_cluster with
// ip_allocation_policy.stack_type IPV4_IPV6 make a dual-stack cluster; a
// dual-stack LoadBalancer Service made with kubectl (the kubernetes
// provider is not in the tools image) gets an IPv4 and an IPv6 address,
// the IPv6 one read back through the google_compute_forwarding_rule data
// source; the plan stays clean.
//
// covers: compute.forwardingRules.get, compute.subnetworks.insert
func TestTerraformContainerDualStackService2481(t *testing.T) {
	h := New(t)
	c, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	computeOpts(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	sfx := time.Now().UnixNano() % 1e6
	name := fmt.Sprintf("tf6-%d", sfx)
	const zone, region = "us-central1-a", "us-central1"
	clusterName := "projects/" + m.project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		if _, err := c.GetCluster(context.Background(), &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
			if op, err := c.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: clusterName}); err == nil {
				gkeWait(t, c, m.project, zone, op)
			}
		}
	})
	cluster := fmt.Sprintf(`
resource "google_compute_network" "n" {
  project                  = %[1]q
  name                     = "%[2]s-net"
  auto_create_subnetworks  = false
  enable_ula_internal_ipv6 = true
}
resource "google_compute_subnetwork" "s" {
  project          = %[1]q
  name             = "%[2]s-sub"
  region           = %[4]q
  network          = google_compute_network.n.id
  ip_cidr_range    = "10.79.0.0/24"
  stack_type       = "IPV4_IPV6"
  ipv6_access_type = "EXTERNAL"
}
resource "google_container_cluster" "c" {
  project             = %[1]q
  name                = %[2]q
  location            = %[3]q
  initial_node_count  = 1
  deletion_protection = false
  network             = google_compute_network.n.id
  subnetwork          = google_compute_subnetwork.s.id
  ip_allocation_policy {
    stack_type = "IPV4_IPV6"
  }
  master_auth {
    client_certificate_config {
      issue_client_certificate = true
    }
  }
}
`, m.project, name, zone, region)
	m.write(cluster)
	m.must("init", "-input=false", "-no-color")
	m.apply()
	got, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName})
	if err != nil {
		t.Fatal(err)
	}
	ip := got.GetIpAllocationPolicy()
	if ip.GetStackType() != containerpb.StackType_IPV4_IPV6 || ip.GetSubnetIpv6CidrBlock() == "" {
		t.Fatalf("ip_allocation_policy did not reach the cluster: %v", ip)
	}
	kc := gkeKubeconfig(t, got)
	if out, err := kubectlRun(kc, gkeEchoDeployment(1)+gkeLocalDualStackService2481, time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	status := lb5Eventually(t, "loc6's two addresses", func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "service", "loc6", "-o", `jsonpath={.status.loadBalancer.ingress[*].ip}`)
		return strings.TrimSpace(out)
	}, func(s string) bool { return len(strings.Fields(s)) == 2 })
	v6 := strings.Fields(status)[1]
	rule := ""
	for _, line := range strings.Split(regionRuleNames(t, h, m.project, region), "\n") {
		if strings.Contains(line, "-default-loc6-") && strings.HasSuffix(line, "-ipv6") {
			rule = line
		}
	}
	if rule == "" {
		t.Fatalf("no IPv6 rule of default/loc6")
	}
	m.write(cluster + fmt.Sprintf(`
data "google_compute_forwarding_rule" "loc6" {
  project = %[1]q
  region  = %[2]q
  name    = %[3]q
}
output "ip" { value = data.google_compute_forwarding_rule.loc6.ip_address }
output "ip_version" { value = data.google_compute_forwarding_rule.loc6.ip_version }
output "scheme" { value = data.google_compute_forwarding_rule.loc6.load_balancing_scheme }
output "stack_type" { value = google_container_cluster.c.ip_allocation_policy[0].stack_type }
`, m.project, region, rule))
	m.apply()
	for k, want := range map[string]string{"ip": v6 + "/96", "ip_version": "IPV6", "scheme": "EXTERNAL", "stack_type": "IPV4_IPV6"} {
		if v := strings.TrimSpace(m.must("output", "-raw", k)); v != want {
			t.Errorf("output %s = %q, want %q", k, v, want)
		}
	}
	gkePlanClean(t, m)
	if out, err := kubectlRun(kc, "", 3*time.Minute, "delete", "service", "loc6", "--wait=true"); err != nil {
		t.Fatalf("deleting the Service: %v\n%s", err, out)
	}
	m.write(cluster)
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
}
