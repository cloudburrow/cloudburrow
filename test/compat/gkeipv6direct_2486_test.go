//go:build compat

package compat

import (
	"context"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// kubeName matches a Kubernetes object name (a DNS-1123 subdomain, at most
// 253 characters).
var kubeName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// isKubeName is whether s is a Kubernetes object's name, not kubectl's
// error text or nothing.
func isKubeName(s string) bool { return len(s) <= 253 && kubeName.MatchString(s) }

// gkeHostEcho2486 is a hostNetwork netexec on each pool node: it answers
// /hostname with the node's name at the node's own addresses.
const gkeHostEcho2486 = `apiVersion: apps/v1
kind: DaemonSet
metadata: {name: hostecho}
spec:
  selector: {matchLabels: {app: hostecho}}
  template:
    metadata: {labels: {app: hostecho}}
    spec:
      hostNetwork: true
      terminationGracePeriodSeconds: 1
      containers:
      - name: c
        image: "` + gkeEchoImage + `"
        args: ["netexec", "--http-port=18090", "--udp-port=18091"]
        readinessProbe: {httpGet: {path: /hostname, port: 18090}, periodSeconds: 2}
`

// gkeDualStackDirectIPv6_2486 (#2486), on TestGKEDualStackCrossClusterIPv6_2483's
// two dual-stack clusters: direct IPv6 traffic, as on a VPC-native
// dual-stack network, where nodes and pods hold the subnet's IPv6
// addresses. A firewall rule allows TCP from ::/0 (the network's implied
// rules deny ingress). Cluster b's node (a hostNetwork pod) reaches
// cluster a's node at its IPv6 address; a dual-stack VM of the subnet
// reaches cluster a's node, and cluster a's pod at the pod's IPv6
// address, which the VM routes through the node (routevia6). Its calls
// are in that test's covers line.
func gkeDualStackDirectIPv6_2486(t *testing.T, ctx context.Context, h *Harness, opts []option.ClientOption, network, subnet, zone, region string,
	subnet6 netip.Prefix, kcs, podName, nodeName map[string]string, pod6, node6 map[string]netip.Addr) {
	t.Helper()
	b := &gkeLBTestBed{t: t, ctx: ctx, addr: h.Endpoint(EnvCompute), project: h.Project(), zone: zone, region: region,
		net: network, sub: subnet, vm: network + "-vm"}
	b.netRel = "projects/" + b.project + "/global/networks/" + network
	b.fws, _ = computeapi.NewFirewallsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = b.fws.Close() })
	b.insts, _ = computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = b.insts.Close() })
	fw := network + "-v6"
	b.wait("the IPv6 firewall rule")(b.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: b.project, FirewallResource: &computepb.Firewall{
		Name: proto.String(fw), Network: proto.String(b.netRel), Direction: proto.String("INGRESS"), SourceRanges: []string{"::/0"},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp")}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return b.fws.Delete(c, &computepb.DeleteFirewallRequest{Project: b.project, Firewall: fw})
	})
	for _, c := range []string{"a", "b"} {
		if out, err := kubectlRun(kcs[c], gkeHostEcho2486, time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
			t.Fatalf("kubectl apply hostecho: %v\n%s", err, out)
		}
	}
	// The pod's name only once kubectl names one: kubectlRun returns its
	// error text as output, and before the DaemonSet's pod exists that is
	// jsonpath's "array index out of bounds", which this took for the name
	// (main run 49154379545, gke 14/35: the dial below then asked for a pod
	// named by that error for its 2 minutes).
	hostPod := lb5Eventually(t, "cluster b's hostNetwork pod", func() string {
		out, err := kubectlRun(kcs["b"], "", time.Minute, "get", "pods", "-l", "app=hostecho", "--field-selector", "spec.nodeName="+nodeName["b"],
			"-o", `jsonpath={.items[0].metadata.name}`)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(out)
	}, isKubeName)

	// Node to node: cluster b's node dials cluster a's node's IPv6 address.
	q := url.Values{"request": {"hostname"}, "protocol": {"http"}, "host": {node6["a"].String()}, "port": {"18090"}, "tries": {"1"}}
	got := lb5Eventually(t, "cluster b's node to cluster a's node over IPv6", func() string {
		out, _ := kubectlRun(kcs["b"], "", time.Minute, "get", "--raw", "/api/v1/namespaces/default/pods/"+hostPod+":18090/proxy/dial?"+q.Encode())
		return strings.TrimSpace(out)
	}, func(s string) bool { return strings.Contains(s, `"`+nodeName["a"]+`"`) })
	t.Logf("node %s to node %s at %s: %s", nodeName["b"], nodeName["a"], node6["a"], got)

	// The dual-stack VM.
	keyLine := b.newSSHKey()
	t.Cleanup(func() {
		if op, err := b.insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: b.project, Zone: b.zone, Instance: b.vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	b.wait("the VM")(b.insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: b.project, Zone: b.zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(b.vm),
		MachineType: proto.String("zones/" + b.zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String("projects/" + b.project + "/regions/" + b.region + "/subnetworks/" + b.sub),
			StackType:         proto.String("IPV4_IPV6"),
			Ipv6AccessConfigs: []*computepb.AccessConfig{{Type: proto.String("DIRECT_IPV6"), NetworkTier: proto.String("PREMIUM")}}}},
		Metadata: &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
	}}))
	inst, err := b.insts.Get(ctx, &computepb.GetInstanceRequest{Project: b.project, Zone: b.zone, Instance: b.vm})
	if err != nil || len(inst.GetNetworkInterfaces()) == 0 || len(inst.GetNetworkInterfaces()[0].GetIpv6AccessConfigs()) == 0 {
		t.Fatalf("the VM's external IPv6 address: %v %v", inst, err)
	}
	vm6 := inst.GetNetworkInterfaces()[0].GetIpv6AccessConfigs()[0].GetExternalIpv6()
	if a, err := netip.ParseAddr(vm6); err != nil || !subnet6.Contains(a) {
		t.Fatalf("the VM's external IPv6 address %q", vm6)
	}
	get := func(addr netip.Addr, port string) string {
		return b.run("printf 'GET /hostname HTTP/1.0\\r\\n\\r\\n' | timeout 10 nc -w 5 " + addr.String() + " " + port + " || true")
	}
	// VM to node, then VM to pod, each at its own IPv6 address.
	lb5Eventually(t, "the VM to cluster a's node over IPv6", func() string { return get(node6["a"], "18090") },
		func(s string) bool { return strings.HasSuffix(strings.TrimSpace(s), nodeName["a"]) })
	got = lb5Eventually(t, "the VM to cluster a's pod over IPv6", func() string { return get(pod6["a"], "8080") },
		func(s string) bool { return strings.HasSuffix(strings.TrimSpace(s), podName["a"]) })
	t.Logf("VM %s to pod %s at %s: %q", vm6, podName["a"], pod6["a"], got[strings.LastIndex(got, "\n")+1:])
	if routes := b.run("ip -6 route get " + pod6["a"].String()); !strings.Contains(routes, "via "+node6["a"].String()) {
		t.Errorf("the VM's route to pod %s: %q, want one via node %s", pod6["a"], routes, node6["a"])
	}
}
