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

// TestGKEServiceIPv6AddressAndTierChange2518 (#2518): on a dual-stack
// cluster (stackType IPV4_IPV6) of a dual-stack subnet with external
// IPv6, made with the Go container client, with Services made with
// kubectl and every Compute Engine resource read with the Go compute
// client:
//   - an IPv6 spec.loadBalancerIP is refused with ingress-gce's
//     IPConfigurationError (pkg/l4/address/to_use.go, master 3b16d969d;
//     kubernetes-engine/docs/concepts/service-load-balancer-parameters:
//     "You can't use the spec.loadBalancerIP field to specify an IPv6
//     address"), and so is an IPv4 one on an IPv6-only Service;
//   - a backend service based dual-stack Service's IPv6 address is held:
//     its -ipv6 rule's /96 is of the subnet's external IPv6 range and no
//     address named after the rule is left once the rule holds it;
//   - a static external IPv6 address of endpoint type NETLB, named in
//     networking.gke.io/load-balancer-ip-addresses, is the -ipv6 rule's,
//     and stays reserved, IN_USE by the rule;
//   - the network tier annotation changed from Premium to Standard tears
//     the Premium rule down, then the old address, released with it, is
//     no longer the project's: the sync fails with the user's
//     IPConfigurationError, and the next sync (an annotation change)
//     makes the Standard rule on a new address.
//
// covers: compute.addresses.insert, compute.addresses.get, compute.forwardingRules.get
func TestGKEServiceIPv6AddressAndTierChange2518(t *testing.T) {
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
	n := func(s string) string { return fmt.Sprintf("g7-%s-%d", s, sfx) }
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = frs.Close() })
	addrs, _ := computeapi.NewAddressesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = addrs.Close() })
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
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(n("ext")), IpCidrRange: proto.String("10.78.0.0/24"), Network: proto.String("projects/" + p + "/global/networks/" + n("net")),
		StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String("EXTERNAL")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n("ext")})
	})
	so, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: n("ext")})
	if err != nil {
		t.Fatal(err)
	}
	v6Range, err := netip.ParsePrefix(so.GetExternalIpv6Prefix())
	if err != nil {
		v6Range, err = netip.ParsePrefix(so.GetIpv6CidrRange())
	}
	if err != nil {
		t.Fatalf("the subnetwork's IPv6 range: %v (%v)", err, so)
	}

	// The user's static IPv6 address, a NETLB one, through the Go client.
	v6Name := n("v6")
	wait("the IPv6 address")(addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: &computepb.Address{
		Name: proto.String(v6Name), AddressType: proto.String("EXTERNAL"), IpVersion: proto.String("IPV6"),
		Ipv6EndpointType: proto.String("NETLB"), Subnetwork: proto.String(so.GetSelfLink())}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return addrs.Delete(c, &computepb.DeleteAddressRequest{Project: p, Region: region, Address: v6Name})
	})
	ua, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: v6Name})
	if err != nil {
		t.Fatal(err)
	}
	if ua.GetIpv6EndpointType() != "NETLB" || ua.GetIpVersion() != "IPV6" || ua.GetPrefixLength() != 96 {
		t.Errorf("the IPv6 address %v, want a NETLB /96", ua)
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
	kc := gkeKubeconfig(t, cluster)

	svc := func(name, annotations, families, lbip string, port int) string {
		y := "apiVersion: v1\nkind: Service\nmetadata:\n  name: " + name + "\n  annotations: {cloud.google.com/l4-rbs: enabled" + annotations + "}\n" +
			"spec:\n  type: LoadBalancer\n"
		switch families {
		case "dual":
			y += "  ipFamilyPolicy: RequireDualStack\n  ipFamilies: [IPv4, IPv6]\n"
		case "v6":
			y += "  ipFamilyPolicy: SingleStack\n  ipFamilies: [IPv6]\n"
		}
		if lbip != "" {
			y += "  loadBalancerIP: \"" + lbip + "\"\n"
		}
		return y + fmt.Sprintf("  selector: {app: none}\n  ports:\n  - {name: t, protocol: TCP, port: %d, targetPort: 8080}\n", port)
	}
	v6IP := netip.MustParseAddr(strings.Split(ua.GetAddress(), "/")[0]).Next().String()
	ys := []string{
		svc("v6ip", "", "dual", v6IP, 80),
		svc("v4on6", "", "v6", "203.0.113.41", 81),
		svc("hold6", "", "dual", "", 82),
		svc("named6", ", networking.gke.io/load-balancer-ip-addresses: "+v6Name, "dual", "", 83),
		svc("tier", ", cloud.google.com/network-tier: Premium", "", "", 84),
	}
	if out, err := kubectlRun(kc, strings.Join(ys, "---\n"), time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	events := func(name string) string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name="+name,
			"-o", `go-template={{range .items}}{{.type}} {{.reason}} {{.source.component}}: {{.message}}{{"\n"}}{{end}}`)
		return out
	}
	ingress := func(name string, want int) []string {
		s := lb5Eventually(t, name+"'s addresses", func() string {
			out, _ := kubectlRun(kc, "", time.Minute, "get", "service", name, "-o", `jsonpath={.status.loadBalancer.ingress[*].ip}`)
			return strings.TrimSpace(out)
		}, func(s string) bool { return len(strings.Fields(s)) == want })
		return strings.Fields(s)
	}
	annotation := func(name, key string) string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "service", name, "-o", `jsonpath={.metadata.annotations.`+strings.ReplaceAll(key, ".", `\.`)+`}`)
		return strings.TrimSpace(out)
	}
	const failed = "Warning SyncExternalLoadBalancerFailed loadbalancer-controller: Error ensuring Resource for L4 External LoadBalancer, err: "

	// The IPv6 loadBalancerIP, and an IPv4 one on an IPv6-only Service.
	wantV6 := failed + `IP configuration error: "` + v6IP + `" spec.loadBalancerIP does not support IPv6 addresses; reserve a static IPv6 address and set its name in the "networking.gke.io/load-balancer-ip-addresses" annotation instead`
	lb5Eventually(t, "v6ip's warning", func() string { return events("v6ip") }, func(s string) bool { return strings.Contains(s, wantV6) })
	wantOnly6 := failed + `IP configuration error: "203.0.113.41" spec.loadBalancerIP is not supported on IPv6-only Services (spec.ipFamilies: [IPv6]) because it can only specify an IPv4 address; remove spec.loadBalancerIP, or reserve a static IPv6 address and set its name in the "networking.gke.io/load-balancer-ip-addresses" annotation`
	lb5Eventually(t, "v4on6's warning", func() string { return events("v4on6") }, func(s string) bool { return strings.Contains(s, wantOnly6) })

	// The held IPv6 address: the rule's /96, the hold released.
	ips := ingress("hold6", 2)
	rule6 := annotation("hold6", "service.kubernetes.io/tcp-forwarding-rule-ipv6")
	fr6, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rule6})
	if err != nil {
		t.Fatalf("hold6's IPv6 rule %q: %v", rule6, err)
	}
	held, err := netip.ParseAddr(ips[1])
	if err != nil || fr6.GetIPAddress() != ips[1]+"/96" || !v6Range.Contains(held) || fr6.GetIpVersion() != "IPV6" || fr6.GetNetworkTier() != "PREMIUM" {
		t.Errorf("hold6's IPv6 rule %v (address %s), want a PREMIUM /96 of %s", fr6, ips[1], v6Range)
	}
	if _, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: rule6}); computeCode(err) != 404 {
		t.Errorf("the IPv6 hold %s after the sync: %v, want 404 (released)", rule6, err)
	}

	// The annotation's NETLB address is the -ipv6 rule's, kept IN_USE.
	ips = ingress("named6", 2)
	if ips[1] != strings.Split(ua.GetAddress(), "/")[0] {
		t.Errorf("named6's IPv6 address %s, want the annotation's %s", ips[1], ua.GetAddress())
	}
	ua2, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: v6Name})
	if err != nil || ua2.GetStatus() != "IN_USE" || ua2.GetIpv6EndpointType() != "NETLB" || len(ua2.GetUsers()) != 1 ||
		!strings.HasSuffix(ua2.GetUsers()[0], "/forwardingRules/"+annotation("named6", "service.kubernetes.io/tcp-forwarding-rule-ipv6")) {
		t.Errorf("the annotation's address after the sync: %v, %v; want it IN_USE by named6's IPv6 rule", ua2, err)
	}

	// The network tier change.
	old := ingress("tier", 1)[0]
	tierRule := annotation("tier", "service.kubernetes.io/tcp-forwarding-rule")
	premium, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: tierRule})
	if err != nil || premium.GetNetworkTier() != "PREMIUM" {
		t.Fatalf("tier's rule %s before the tier change: %v, %v; want a PREMIUM one", tierRule, premium, err)
	}
	if out, err := kubectlRun(kc, "", time.Minute, "annotate", "--overwrite", "service", "tier", "cloud.google.com/network-tier=Standard"); err != nil {
		t.Fatalf("kubectl annotate: %v\n%s", err, out)
	}
	wantTier := failed + `IP configuration error: "` + old + `" address not found. Check if the IP is valid and is reserved in your VPC.`
	lb5Eventually(t, "tier's warning", func() string { return events("tier") }, func(s string) bool { return strings.Contains(s, wantTier) })
	// The failed sync tore the Premium rule down before it reserved the
	// address (tearDownRulesIfNetworkTierMismatch comes first). The rule's
	// name may already hold a new STANDARD rule by the time the warning is
	// read: CloudBurrow syncs every Service at each pass of its loop (3 s),
	// so its next pass can make it before this Get. Either way the Premium
	// rule itself (its id) must be gone.
	fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: tierRule})
	if computeCode(err) != 404 && (err != nil || fr.GetId() == premium.GetId() || fr.GetNetworkTier() != "STANDARD") {
		t.Errorf("the Premium rule %s (id %d) after the tier change: %v, %v; want 404 (torn down), or a new STANDARD rule", tierRule, premium.GetId(), fr, err)
	}
	// An annotation change syncs it again (needsUpdate).
	if out, err := kubectlRun(kc, "", time.Minute, "annotate", "service", "tier", "example.com/resync=1"); err != nil {
		t.Fatalf("kubectl annotate: %v\n%s", err, out)
	}
	std := lb5Eventually(t, "tier's Standard rule", func() string {
		fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: tierRule})
		if err != nil {
			return ""
		}
		return fr.GetNetworkTier() + " " + fr.GetIPAddress()
	}, func(s string) bool { return strings.HasPrefix(s, "STANDARD ") })
	t.Logf("tier: %s, then %s", old, std)
	if _, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: tierRule}); computeCode(err) != 404 {
		t.Errorf("the hold %s after the Standard sync: %v, want 404 (released)", tierRule, err)
	}
}
