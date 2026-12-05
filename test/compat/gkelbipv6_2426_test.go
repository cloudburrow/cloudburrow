//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// gkeDualStackServices2426 are a dual-stack external mixed-protocol
// Service (TCP and UDP 80, RequireDualStack, IPv4 then IPv6) and an
// IPv6-only internal one on the internal dual-stack subnet sub.
func gkeDualStackServices2426(sub string) string {
	return gkeEchoDeployment(1) + `---
apiVersion: v1
kind: Service
metadata: {name: mix6, annotations: {cloud.google.com/l4-rbs: enabled}}
spec:
  type: LoadBalancer
  ipFamilyPolicy: RequireDualStack
  ipFamilies: [IPv4, IPv6]
  selector: {app: echo}
  ports: [{name: t, protocol: TCP, port: 80, targetPort: 8080}, {name: u, protocol: UDP, port: 80, targetPort: 8081}]
---
apiVersion: v1
kind: Service
metadata: {name: ilb6, annotations: {networking.gke.io/load-balancer-type: Internal, networking.gke.io/internal-load-balancer-subnet: ` + sub + `}}
spec:
  type: LoadBalancer
  ipFamilyPolicy: SingleStack
  ipFamilies: [IPv6]
  selector: {app: echo}
  ports: [{name: t, protocol: TCP, port: 8080, targetPort: 8080}]
`
}

// TestGKEDualStackLoadBalancerServices2426 (#2426): on a dual-stack
// cluster (stackType IPV4_IPV6) of a dual-stack subnet with external
// IPv6, made with the Go container client, a RequireDualStack
// mixed-protocol external Service made with kubectl gets, seen through
// the Go compute client, its IPv4 k8s2-l3- rule and a k8s2-l3-…-ipv6 rule
// (ipVersion IPV6, L3_DEFAULT, a /96 of the subnet's IPv6 range), the
// -ipv6 and -deny-ipv6 firewall rules, the *-ipv6 resource annotations,
// both addresses in its status (IPv4 first) and the "Successfully ensured
// IPv4 IPv6" Event; an IPv6-only internal Service on an internal
// dual-stack subnet gets the IPv6 INTERNAL rule alone. TCP and UDP from
// this machine reach the pods through the IPv6 rule, and a pod sees the
// TCP connection come over IPv6.
//
// covers: compute.forwardingRules.list, compute.forwardingRules.get, compute.firewalls.get, compute.subnetworks.insert
func TestGKEDualStackLoadBalancerServices2426(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	opts := computeOpts(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-c", "us-central1"
	czone := "projects/" + p + "/locations/" + zone
	sc, err := cg.GetServerConfig(ctx, &containerpb.GetServerConfigRequest{Name: czone})
	if err != nil {
		t.Fatal(err)
	}
	// One L3_DEFAULT rule a family: 1.36.2-gke.1498000 or later.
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
	n := func(s string) string { return fmt.Sprintf("g6-%s-%d", s, sfx) }
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = frs.Close() })
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = fws.Close() })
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
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false), EnableUlaInternalIpv6: proto.Bool(true)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	netRel := "projects/" + p + "/global/networks/" + n("net")
	for _, s := range []struct{ name, cidr, access string }{{n("ext"), "10.76.0.0/24", "EXTERNAL"}, {n("int"), "10.77.0.0/24", "INTERNAL"}} {
		wait("the subnetwork " + s.name)(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
			Name: proto.String(s.name), IpCidrRange: proto.String(s.cidr), Network: proto.String(netRel),
			StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String(s.access)}}))
		name := s.name
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: name})
		})
	}
	cname := n("c")
	t.Cleanup(func() { gkeDeleteCluster(t, cg, p, zone, cname) })
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		InitialClusterVersion: version, Network: n("net"), Subnetwork: n("ext"),
		IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true, StackType: containerpb.StackType_IPV4_IPV6},
		MasterAuth:         &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, p, zone, op)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cluster %s, version %s, subnetIpv6CidrBlock %s", cname, cluster.GetCurrentMasterVersion(), cluster.GetIpAllocationPolicy().GetSubnetIpv6CidrBlock())
	kc := gkeKubeconfig(t, cluster)
	if out, err := kubectlRun(kc, gkeDualStackServices2426(n("int")), time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	// Both addresses in the status, IPv4 first; the internal one's IPv6.
	status := lb5Eventually(t, "mix6's two addresses", func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "service", "mix6", "-o", `jsonpath={.status.loadBalancer.ingress[*].ip}`)
		return strings.TrimSpace(out)
	}, func(s string) bool { return len(strings.Fields(s)) == 2 })
	ips := strings.Fields(status)
	if a, err := netip.ParseAddr(ips[0]); err != nil || !a.Is4() {
		t.Fatalf("mix6's first address %q is not IPv4", ips[0])
	}
	v6, err := netip.ParseAddr(ips[1])
	if err != nil || !v6.Is6() {
		t.Fatalf("mix6's second address %q is not IPv6", ips[1])
	}
	ilbIP := lb5Eventually(t, "ilb6's address", func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "service", "ilb6", "-o", `jsonpath={.status.loadBalancer.ingress[*].ip}`)
		return strings.TrimSpace(out)
	}, func(s string) bool { return strings.Contains(s, ":") })

	// The forwarding rules, through the Go compute client.
	rules := map[string]*computepb.ForwardingRule{}
	it := frs.List(ctx, &computepb.ListForwardingRulesRequest{Project: p, Region: region})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(r.GetName(), "k8s2-") && (strings.Contains(r.GetName(), "-default-mix6-") || strings.Contains(r.GetName(), "-default-ilb6-")) {
			rules[r.GetName()] = r
		}
	}
	var l3v4, l3v6, ilbv6 *computepb.ForwardingRule
	for name, r := range rules {
		switch {
		case strings.HasPrefix(name, "k8s2-l3-") && strings.HasSuffix(name, "-ipv6"):
			l3v6 = r
		case strings.HasPrefix(name, "k8s2-l3-"):
			l3v4 = r
		case strings.HasPrefix(name, "k8s2-tcp-") && strings.HasSuffix(name, "-ipv6") && strings.Contains(name, "-ilb6-"):
			ilbv6 = r
		default:
			t.Errorf("unexpected rule %s", name)
		}
	}
	if l3v4 == nil || l3v6 == nil || ilbv6 == nil {
		t.Fatalf("forwarding rules %v", rules)
	}
	if l3v6.GetIpVersion() != "IPV6" || l3v6.GetIPProtocol() != "L3_DEFAULT" || !l3v6.GetAllPorts() || l3v6.GetLoadBalancingScheme() != "EXTERNAL" ||
		l3v6.GetIPAddress() != v6.String()+"/96" || !strings.HasSuffix(l3v6.GetSubnetwork(), "/subnetworks/"+n("ext")) {
		t.Errorf("the IPv6 rule %v", l3v6)
	}
	if l3v4.GetIPAddress() != ips[0] || l3v4.GetIpVersion() == "IPV6" {
		t.Errorf("the IPv4 rule %v", l3v4)
	}
	if ilbv6.GetIpVersion() != "IPV6" || ilbv6.GetLoadBalancingScheme() != "INTERNAL" || ilbv6.GetIPAddress() != ilbIP+"/96" ||
		!strings.HasSuffix(ilbv6.GetSubnetwork(), "/subnetworks/"+n("int")) {
		t.Errorf("the internal IPv6 rule %v", ilbv6)
	}

	// The *-ipv6 annotations name the rules and the IPv6 firewall rules.
	ann, _ := kubectlRun(kc, "", time.Minute, "get", "service", "mix6", "-o", `go-template={{range $k, $v := .metadata.annotations}}{{$k}}={{$v}}{{"\n"}}{{end}}`)
	annotation := func(k string) string {
		m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(k) + `=(.*)$`).FindStringSubmatch(ann)
		if m == nil {
			t.Fatalf("no %s in\n%s", k, ann)
		}
		return m[1]
	}
	if annotation("service.kubernetes.io/l3-forwarding-rule-ipv6") != l3v6.GetName() || annotation("service.kubernetes.io/l3-forwarding-rule") != l3v4.GetName() {
		t.Errorf("forwarding rule annotations\n%s", ann)
	}
	fw6 := annotation("service.kubernetes.io/firewall-rule-ipv6")
	deny6 := annotation("service.kubernetes.io/firewall-rule-deny-ipv6")
	hc6 := annotation("service.kubernetes.io/firewall-rule-for-hc-ipv6")
	if !strings.HasSuffix(fw6, "-ipv6") || !strings.HasSuffix(deny6, "-deny-ipv6") || !strings.HasSuffix(hc6, "-l4-shared-hc-fw-ipv6") {
		t.Errorf("firewall annotations %s %s %s", fw6, deny6, hc6)
	}
	allow, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: fw6})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(allow.GetSourceRanges()) != "[::/0]" || fmt.Sprint(allow.GetDestinationRanges()) != "["+v6.String()+"/96]" || allow.GetPriority() != 999 {
		t.Errorf("the IPv6 allow rule %v", allow)
	}
	deny, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: deny6})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(deny.GetSourceRanges()) != "[::/0]" || len(deny.GetDenied()) != 1 || deny.GetPriority() != 1000 {
		t.Errorf("the IPv6 deny rule %v", deny)
	}

	// The success Event names both families.
	lb5Eventually(t, "the dual-stack sync Event", func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name=mix6",
			"-o", `go-template={{range .items}}{{.type}} {{.reason}} {{.source.component}}: {{.message}}{{"\n"}}{{end}}`)
		return out
	}, func(s string) bool {
		return strings.Contains(s, "Normal SyncLoadBalancerSuccessful loadbalancer-controller: Successfully ensured IPv4 IPv6 External LoadBalancer resources")
	})

	// Traffic through the IPv6 rule: TCP and UDP reach the pods, and the
	// pod sees the TCP connection over IPv6 (the node's IPv6 address,
	// kube-proxy's masquerade of a Cluster Service).
	at := lb5Eventually(t, "the IPv6 rule's listener", func() string {
		return strings.Join(ruleAddresses2427(t, addr, p, "regions/"+region+"/forwardingRules/"+l3v6.GetName()), " ")
	}, func(s string) bool { return strings.HasPrefix(s, "80=") })
	hostAt := strings.TrimPrefix(strings.Fields(at)[0], "80=")
	lb5Eventually(t, "TCP through the IPv6 rule", func() string { return lb5HostTCP(hostAt, "/hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })
	lb5Eventually(t, "UDP through the IPv6 rule", func() string { return lb5HostUDP(hostAt, "hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })
	client := lb5HostTCP(hostAt, "/clientip")
	if !strings.Contains(client, "[") || !strings.Contains(client, "]:") {
		t.Errorf("the pod saw the connection through the IPv6 rule from %q, want an IPv6 client", client)
	}
	t.Logf("through the IPv6 rule %s (%s), the pod saw %q", l3v6.GetName(), hostAt, client[strings.LastIndex(client, "\n")+1:])
}
