//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"os/exec"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
)

// gkeRepairDelay2499 sets the instance's auto-repair delay through
// CloudBurrow's extension on the Kubernetes Engine port, POST
// /cloudburrow/v1/autoRepair:setDelay (#2499; Google has no such call:
// its delay is "approximately 10 minutes"), and returns the delay in
// force; "0s" puts GKE's ten minutes back.
func gkeRepairDelay2499(t *testing.T, h *Harness, delay string) string {
	t.Helper()
	addr := h.Endpoint(EnvGKE)
	if addr == "" {
		t.Fatal("no Kubernetes Engine endpoint")
	}
	res, err := instanceHTTP.Post("http://"+strings.TrimPrefix(addr, "http://")+"/cloudburrow/v1/autoRepair:setDelay", "application/json",
		strings.NewReader(fmt.Sprintf(`{"delay": %q}`, delay)))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct {
		RepairAfter string `json:"repairAfter"`
		Default     string `json:"default"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("autoRepair:setDelay %s: %d %v", delay, res.StatusCode, err)
	}
	if out.Default != "600s" {
		t.Errorf("the default repair delay is %s, want GKE's ten minutes (600s)", out.Default)
	}
	return out.RepairAfter
}

// TestGKEDualStackNodeAutoRepairKeepsItsRanges2499 (#2499): a dual-stack
// Standard cluster's pool node (auto-repair on, as every new pool's is)
// whose kubelet stops goes NotReady; once it has been NotReady for the
// instance's repair delay (shortened to 20 s from GKE's "approximately 10
// minutes", kubernetes-engine/docs/how-to/node-auto-repair, through
// CloudBurrow's autoRepair:setDelay) an AUTO_REPAIR_NODES operation on
// its pool re-creates it. It comes back Ready under its own name, as GKE
// documents ("This process preserves the original name of the node"),
// still a dual-stack instance with the same IPv6 /96 and its pods' same
// IPv4 /24 and IPv6 /112.
//
// covers: google.container.v1.ClusterManager/ListOperations, google.container.v1.ClusterManager/GetOperation, compute.instances.get
func TestGKEDualStackNodeAutoRepairKeepsItsRanges2499(t *testing.T) {
	h := New(t)
	cg, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	shardEndpoint(h, "CLOUDBURROW_TEST_GKE_SERVICEUSAGE", EnvServiceUsage)
	for _, tool := range []string{"kubectl", "docker"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is required")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)
	p, zone, region := h.Project(), "us-central1-c", "us-central1"
	czone := "projects/" + p + "/locations/" + zone
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("g6r-%s-%d", s, sfx) }
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = insts.Close() })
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
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(n("sub")), IpCidrRange: proto.String("10.83.0.0/24"), Network: proto.String("projects/" + p + "/global/networks/" + n("net")),
		StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String("EXTERNAL")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	})
	sub, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	if err != nil {
		t.Fatal(err)
	}
	subnet6 := netip.MustParsePrefix(sub.GetIpv6CidrRange())

	cname := n("c")
	t.Cleanup(func() { gkeDeleteCluster(t, cg, p, zone, cname) })
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		Network: n("net"), Subnetwork: n("sub"),
		IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true, StackType: containerpb.StackType_IPV4_IPV6},
		MasterAuth:         &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster %s: %v", cname, err)
	}
	gkeWait(t, cg, p, zone, op)
	cl, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	if len(cl.GetNodePools()) != 1 || !cl.GetNodePools()[0].GetManagement().GetAutoRepair() {
		t.Fatalf("the default pool's management = %v, want auto-repair on", cl.GetNodePools())
	}
	kc := gkeKubeconfig(t, cl)

	// The pool's one node, Ready, and its addresses.
	ready := func(want string) string {
		t.Helper()
		return lb5Eventually(t, "the pool's node "+want, func() string {
			out, _ := kubectlRun(kc, "", time.Minute, "get", "nodes", "-o",
				`jsonpath={range .items[*]}{.metadata.name}={.status.conditions[?(@.type=="Ready")].status}{" "}{end}`)
			for _, x := range strings.Fields(out) {
				if name, st, _ := strings.Cut(x, "="); !strings.HasSuffix(name, "-control-plane") {
					return name + "=" + st
				}
			}
			return ""
		}, func(s string) bool { return strings.HasSuffix(s, "="+want) })
	}
	node := strings.TrimSuffix(ready("True"), "=True")
	addrs := func() gkeNode2495 {
		t.Helper()
		pr, _ := kubectlRun(kc, "", time.Minute, "get", "node", node, "-o", `jsonpath={.spec.podCIDRs[*]}`)
		f := strings.Fields(pr)
		if len(f) != 2 {
			t.Fatalf("node %s's pod ranges: %q", node, pr)
		}
		var nic *computepb.NetworkInterface
		lb5Eventually(t, "node "+node+" as a dual-stack instance", func() string {
			inst, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: node})
			if err != nil || len(inst.GetNetworkInterfaces()) == 0 {
				return ""
			}
			nic = inst.GetNetworkInterfaces()[0]
			if len(nic.GetIpv6AccessConfigs()) == 0 {
				return ""
			}
			return nic.GetStackType()
		}, func(s string) bool { return s == "IPV4_IPV6" })
		a, err := netip.ParseAddr(nic.GetIpv6AccessConfigs()[0].GetExternalIpv6())
		if err != nil || !subnet6.Contains(a) {
			t.Fatalf("node %s's IPv6 address %q is not of %s", node, nic.GetIpv6AccessConfigs()[0].GetExternalIpv6(), subnet6)
		}
		r96, _ := a.Prefix(96)
		pod6, err := netip.ParsePrefix(f[1])
		if err != nil || pod6.Bits() != 112 || !r96.Contains(pod6.Addr()) {
			t.Errorf("node %s's pods' IPv6 range %q is no /112 of its /96 %s", node, f[1], r96)
		}
		got := gkeNode2495{ip4: nic.GetNetworkIP(), r96: r96, pod4: f[0], pod6: pod6}
		got.label = fmt.Sprintf("%s: %s %s, pods %s %s", node, got.ip4, a, got.pod4, got.pod6)
		t.Log(got.label)
		return got
	}
	before := addrs()

	// The repair delay shortened for this test, and GKE's put back after.
	if got := gkeRepairDelay2499(t, h, "20s"); got != "20s" {
		t.Fatalf("the repair delay set to 20s is %s", got)
	}
	t.Cleanup(func() {
		if got := gkeRepairDelay2499(t, h, "0s"); got != "600s" {
			t.Errorf("the repair delay put back is %s, want 600s", got)
		}
	})

	// The node's kubelet stops: it goes NotReady (or Unknown, once its
	// lease runs out), and is repaired.
	if out, err := exec.Command("docker", "exec", node, "systemctl", "stop", "kubelet").CombinedOutput(); err != nil {
		t.Fatalf("stopping node %s's kubelet: %v\n%s", node, err, out)
	}
	lb5Eventually(t, "node "+node+" NotReady", func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "node", node, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
		return strings.TrimSpace(out)
	}, func(s string) bool { return s == "False" || s == "Unknown" })
	var repair *containerpb.Operation
	lb5Eventually(t, "an AUTO_REPAIR_NODES operation on the pool", func() string {
		ops, err := cg.ListOperations(ctx, &containerpb.ListOperationsRequest{Parent: czone})
		if err != nil {
			return err.Error()
		}
		for _, o := range ops.GetOperations() {
			if o.GetOperationType() == containerpb.Operation_AUTO_REPAIR_NODES && strings.HasSuffix(o.GetTargetLink(), "/clusters/"+cname+"/nodePools/default-pool") {
				repair = o
				return o.GetName()
			}
		}
		return ""
	}, func(s string) bool { return repair != nil })
	done := gkeWaitEnd(t, cg, p, zone, repair.GetName())
	if done.GetError() != nil || done.GetStatusMessage() != "" {
		t.Fatalf("the repair %s failed: %v %q", done.GetName(), done.GetError(), done.GetStatusMessage())
	}
	t.Logf("repair %s: %s", done.GetName(), done.GetDetail())

	// Back Ready under its own name, with its ranges.
	if got := strings.TrimSuffix(ready("True"), "=True"); got != node {
		t.Fatalf("the repaired node is %s, want its own name %s", got, node)
	}
	after := addrs()
	if after.r96 != before.r96 || after.pod4 != before.pod4 || after.pod6 != before.pod6 {
		t.Errorf("the repaired node is %s, was %s: want the same /96, pod /24 and /112", after.label, before.label)
	}
	if after.ip4 != before.ip4 {
		// The network's first free address when it comes back (#2499).
		t.Logf("the repaired node's internal IPv4 is %s, was %s", after.ip4, before.ip4)
	}
}
