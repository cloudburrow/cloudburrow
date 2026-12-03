//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
)

// TestGKEFirewallPoliciesOnNodesAndPods2365 (#2365): a Kubernetes Engine
// cluster's nodes are on its VPC network, as GKE's VMs are on Google, so
// the network's firewall rules and policies decide what passes between
// the cluster's pods and the network's VMs, with the official Go clients:
//   - with the VPC rule allowing 8080-8082 from 10.0.0.0/8, a pod reaches
//     the VM and the VM the pod at the pod's address;
//   - the network's global firewall policy (BEFORE_CLASSIC_FIREWALL)
//     denies 8082: neither the pod reaches the VM nor the VM the pod;
//   - its goto_next on 8080 falls through to the VPC allow, both ways;
//   - a VPC deny of 8081 targeting the node pool's network tag stops the
//     VM's connections to the pod, not the pod's to the VM;
//   - instances.get and instances.getEffectiveFirewalls answer the node's
//     instance (its name kubectl's), with the pool's rule and the policy,
//     which the VM's effective firewalls hold without the pool's rule.
//
// covers: compute.instances.getEffectiveFirewalls, compute.instances.get, google.container.v1.ClusterManager/CreateCluster
func TestGKEFirewallPoliciesOnNodesAndPods2365(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("gfw-%s-%d", s, sfx) }
	wait := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if err := op.Wait(ctx); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = fws.Close() })
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = insts.Close() })
	gfp, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = gfp.Close() })

	// The network, its policies before its VPC rules, and its subnet.
	const cidr = "10.66.0.0/24"
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false),
		NetworkFirewallPolicyEnforcementOrder: proto.String("BEFORE_CLASSIC_FIREWALL")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	netRel := "projects/" + p + "/global/networks/" + n("net")
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(n("sub")), IpCidrRange: proto.String(cidr), Network: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	})
	wait("the VPC allow")(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
		Name: proto.String(n("allow")), Network: proto.String(netRel), SourceRanges: []string{"10.0.0.0/8"},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"8080-8082"}}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: n("allow")})
	})

	// The VM and the cluster, made side by side.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	ports := []string{"8080", "8081", "8082"}
	script := "#!/bin/bash\nfor p in " + strings.Join(ports, " ") + "; do systemd-run --unit=listen-$p nc -lk $p; done\n"
	vm, poolTag := n("vm"), n("pool")
	cname := n("c")
	czone := "projects/" + p + "/locations/" + zone
	t.Cleanup(func() {
		if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	t.Cleanup(func() {
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cname}); err == nil {
			gkeWait(t, cg, p, zone, op)
		}
	})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		o, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
			Name:        proto.String(vm),
			MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
			Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
				InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
			NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String("projects/" + p + "/regions/" + region + "/subnetworks/" + n("sub"))}},
			Metadata: &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String(script)},
				{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
		}})
		if err == nil {
			err = o.Wait(ctx)
		}
		if err != nil {
			t.Errorf("the VM: %v", err)
		}
	}()
	var cluster *containerpb.Cluster
	go func() {
		defer wg.Done()
		op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
			Network: n("net"), Subnetwork: n("sub"), NodeConfig: &containerpb.NodeConfig{Tags: []string{poolTag}},
			MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
		if err != nil {
			t.Errorf("CreateCluster: %v", err)
			return
		}
		gkeWait(t, cg, p, zone, op)
		cluster, err = cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
		if err != nil {
			t.Errorf("GetCluster: %v", err)
		}
	}()
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	t.Logf("the cluster's pods: %s", cluster.GetClusterIpv4Cidr())
	kc := gkeKubeconfig(t, cluster)
	if out, err := kubectlRun(kc, `apiVersion: v1
kind: Pod
metadata: {name: srv}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sh", "-c", "for p in 8080 8081 8082; do httpd -p $p -h /tmp; done; sleep 100000"]}]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	waitPodRunning(t, kc, "srv")
	podIP, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "srv", "-o", "jsonpath={.status.podIP}")
	nodeOut, _ := kubectlRun(kc, "", time.Minute, "get", "nodes", "-l", "cloud.google.com/gke-nodepool=default-pool", "-o",
		`jsonpath={.items[0].metadata.name} {.items[0].metadata.labels.topology\.kubernetes\.io/zone}`)
	nf := strings.Fields(nodeOut)
	if len(nf) != 2 {
		t.Fatalf("the pool's node: %q", nodeOut)
	}
	node, nodeZone := nf[0], nf[1]
	in, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: vm})
	if err != nil {
		t.Fatal(err)
	}
	vmIP := in.GetNetworkInterfaces()[0].GetNetworkIP()

	run := func(cmd string) string {
		t.Helper()
		sshAddr := vmSSHAddress(t, addr, p, zone, vm)
		var out string
		deadline := time.Now().Add(3 * time.Minute)
		for {
			c, err := ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
			if err == nil {
				s, err2 := c.NewSession()
				if err2 == nil {
					b, err3 := s.CombinedOutput(cmd)
					out, err = string(b), err3
				} else {
					err = err2
				}
				c.Close()
				if err == nil {
					return out
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("ssh %s %q: %v: %s", vm, cmd, err, out)
			}
			time.Sleep(2 * time.Second)
		}
	}
	probeCmd := func(ip, port string) string { return "nc -z -w 3 " + ip + " " + port + " && echo OPEN || echo CLOSED" }
	// open is whether from ("pod" or "vm") connects to the other on port.
	open := func(from, port string) bool {
		t.Helper()
		if from == "vm" {
			return strings.Contains(run(probeCmd(podIP, port)), "OPEN")
		}
		out, _ := kubectlRun(kc, "", time.Minute, "exec", "srv", "--", "sh", "-c", probeCmd(vmIP, port))
		return strings.Contains(out, "OPEN")
	}
	state := func() string {
		nodeFW, _ := exec.Command("docker", "exec", node, "sh", "-c", "ip -4 route; ip neigh show dev vpc0; nft list table inet cloudburrow").CombinedOutput()
		return fmt.Sprintf("node %s:\n%s\nVM:\n%s", node, nodeFW, run("ip -4 route; sudo nft list ruleset"))
	}
	eventually := func(what, from, port string, want bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for open(from, port) != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s -> %s open=%v, want %v (pod %s, VM %s)\n%s", what, from, port, !want, want, podIP, vmIP, state())
			}
			time.Sleep(3 * time.Second)
		}
	}
	// The VM's listeners first.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		out := run("ss -ltn")
		if strings.Contains(out, ":8080 ") && strings.Contains(out, ":8081 ") && strings.Contains(out, ":8082 ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the VM never listened: %s", out)
		}
		time.Sleep(3 * time.Second)
	}
	eventually("the VPC allow, pod to VM", "pod", "8082", true)
	eventually("the VPC allow, VM to pod", "vm", "8082", true)

	// The global policy: deny 8082, goto_next 8080.
	wait("the global policy")(gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n("g"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.Delete(c, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g")})
	})
	for _, r := range []*computepb.FirewallPolicyRule{
		fwpRule(100, "INGRESS", "deny", []string{"10.0.0.0/8"}, "8082"),
		fwpRule(101, "INGRESS", "goto_next", []string{"10.0.0.0/8"}, "8080"),
	} {
		wait("a global rule")(gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), FirewallPolicyRuleResource: r}))
	}
	wait("the association")(gfp.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"),
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("g"), AttachmentTarget: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.RemoveAssociation(c, &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), Name: proto.String("g")})
	})
	// The VPC deny of 8081 to the node pool's tag.
	wait("the pool's deny")(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
		Name: proto.String(n("pool-deny")), Network: proto.String(netRel), SourceRanges: []string{"10.0.0.0/8"}, Priority: proto.Int32(900),
		TargetTags: []string{poolTag}, Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp"), Ports: []string{"8081"}}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: n("pool-deny")})
	})

	eventually("the policy's deny, pod to VM", "pod", "8082", false)
	eventually("the policy's deny, VM to pod", "vm", "8082", false)
	eventually("the pool tag's deny, VM to pod", "vm", "8081", false)
	for _, c := range []struct {
		what, from, port string
		open             bool
	}{
		{"goto_next falls through to the VPC allow, pod to VM", "pod", "8080", true},
		{"goto_next falls through to the VPC allow, VM to pod", "vm", "8080", true},
		{"the pool tag's deny is not the VM's", "pod", "8081", true},
	} {
		if got := open(c.from, c.port); got != c.open {
			t.Errorf("%s: %s -> %s open=%v, want %v", c.what, c.from, c.port, got, c.open)
		}
	}
	if t.Failed() {
		t.Log(state())
	}

	// The node's instance.
	ni, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: nodeZone, Instance: node})
	if err != nil {
		t.Fatalf("instances.get on the node %s: %v", node, err)
	}
	if nic := ni.GetNetworkInterfaces()[0]; !strings.HasPrefix(nic.GetNetworkIP(), "10.66.0.") || !strings.HasSuffix(nic.GetNetwork(), "/networks/"+n("net")) ||
		!strings.Contains(strings.Join(ni.GetTags().GetItems(), ","), poolTag) {
		t.Errorf("the node's instance: %v", ni)
	}
	effOf := func(name, z string) (vpc []string, policyRules map[string]int) {
		e, err := insts.GetEffectiveFirewalls(ctx, &computepb.GetEffectiveFirewallsInstanceRequest{Project: p, Zone: z, Instance: name, NetworkInterface: "nic0"})
		if err != nil {
			t.Fatalf("getEffectiveFirewalls %s: %v", name, err)
		}
		for _, f := range e.GetFirewalls() {
			if !strings.HasPrefix(f.GetName(), "gke-") { // GKE's own rules (TestGKEAutomaticFirewallRulesAndLogging2365)
				vpc = append(vpc, f.GetName())
			}
		}
		policyRules = map[string]int{}
		for _, f := range e.GetFirewallPolicys() {
			for _, r := range f.GetRules() {
				if r.GetPriority() == 100 || r.GetPriority() == 101 {
					policyRules[f.GetType()]++
				}
			}
		}
		return vpc, policyRules
	}
	if vpc, pol := effOf(node, nodeZone); strings.Join(vpc, ",") != n("allow")+","+n("pool-deny") || pol["NETWORK"] != 2 {
		t.Errorf("the node's effective firewalls: VPC %v, policy rules %v", vpc, pol)
	}
	if vpc, pol := effOf(vm, zone); strings.Join(vpc, ",") != n("allow") || pol["NETWORK"] != 2 {
		t.Errorf("the VM's effective firewalls: VPC %v, policy rules %v", vpc, pol)
	}
}
