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

// TestGKEIPMasqAgentAndPodSecondaryRange2444 (#2444), with the official
// Go clients:
//   - a VPC-native cluster's pod range is a secondary range of its subnet
//     (gke-CLUSTER-pods-HASH), named by ipAllocationPolicy's
//     clusterSecondaryRangeName, that subnetworks.get lists while the
//     cluster exists and no longer once it is deleted;
//   - with no ip-masq-agent ConfigMap a pod keeps its address to a VM of
//     the subnet (in 10.0.0.0/8, a default non-masquerade destination);
//   - with the ip-masq-agent DaemonSet in kube-system and its ConfigMap
//     listing only the pod range, the VM (now outside the non-masquerade
//     destinations) sees the node's address: the pod's packets are SNATed;
//   - with the subnet's range added to the list, the VM sees the pod's
//     address again.
//
// covers: compute.subnetworks.get, google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/DeleteCluster
func TestGKEIPMasqAgentAndPodSecondaryRange2444(t *testing.T) {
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
	n := func(s string) string { return fmt.Sprintf("gmq-%s-%d", s, sfx) }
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

	const cidr = "10.67.0.0/24"
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false)}}))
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
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"8090"}}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: n("allow")})
	})

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	script := "#!/bin/bash\nsystemd-run --unit=listen-8090 nc -lk 8090\n"
	vm, cname := n("vm"), n("c")
	czone := "projects/" + p + "/locations/" + zone
	t.Cleanup(func() {
		if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	deleted := false
	t.Cleanup(func() {
		if deleted {
			return
		}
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
			Network: n("net"), Subnetwork: n("sub"), IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true},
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

	// The pod range is a secondary range of the subnet.
	podRange := cluster.GetClusterIpv4Cidr()
	rangeName := cluster.GetIpAllocationPolicy().GetClusterSecondaryRangeName()
	if !strings.HasPrefix(rangeName, "gke-"+cname+"-pods-") || len(rangeName) != len("gke-"+cname+"-pods-")+8 ||
		cluster.GetIpAllocationPolicy().GetClusterIpv4CidrBlock() != podRange || !cluster.GetIpAllocationPolicy().GetUseIpAliases() {
		t.Errorf("ipAllocationPolicy: %v (clusterIpv4Cidr %s)", cluster.GetIpAllocationPolicy(), podRange)
	}
	secondary := func() map[string]string {
		t.Helper()
		sn, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
		if err != nil {
			t.Fatalf("subnetworks.get: %v", err)
		}
		m := map[string]string{}
		for _, r := range sn.GetSecondaryIpRanges() {
			m[r.GetRangeName()] = r.GetIpCidrRange()
		}
		return m
	}
	if got := secondary(); got[rangeName] != podRange || len(got) != 1 {
		t.Errorf("the subnet's secondary ranges: %v, want %s=%s", got, rangeName, podRange)
	}

	kc := gkeKubeconfig(t, cluster)
	if out, err := kubectlRun(kc, `apiVersion: v1
kind: Pod
metadata: {name: cli}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sleep", "100000"]}]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	waitPodRunning(t, kc, "cli")
	podIP, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "cli", "-o", "jsonpath={.status.podIP}")
	node, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "cli", "-o", "jsonpath={.spec.nodeName}")
	nodeZone, _ := kubectlRun(kc, "", time.Minute, "get", "node", node, "-o", `jsonpath={.metadata.labels.topology\.kubernetes\.io/zone}`)
	ni, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: nodeZone, Instance: node})
	if err != nil {
		t.Fatalf("instances.get on the node %s: %v", node, err)
	}
	nodeIP := ni.GetNetworkInterfaces()[0].GetNetworkIP()
	in, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: vm})
	if err != nil {
		t.Fatal(err)
	}
	vmIP := in.GetNetworkInterfaces()[0].GetNetworkIP()
	t.Logf("pod %s on node %s (%s), VM %s, pod range %s", podIP, node, nodeIP, vmIP, podRange)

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
	deadline := time.Now().Add(3 * time.Minute)
	for !strings.Contains(run("ss -ltn"), ":8090 ") {
		if time.Now().After(deadline) {
			t.Fatal("the VM never listened on 8090")
		}
		time.Sleep(3 * time.Second)
	}
	// source is the address the VM sees the pod's connection come from.
	source := func() string {
		t.Helper()
		cmd := exec.Command("kubectl", "--kubeconfig", kc, "exec", "cli", "--", "sh", "-c", "sleep 12 | nc "+vmIP+" 8090")
		if err := cmd.Start(); err != nil {
			t.Fatalf("kubectl exec: %v", err)
		}
		defer func() { _ = cmd.Wait() }()
		for i := 0; i < 8; i++ {
			time.Sleep(time.Second)
			out := run("ss -Htn state established '( sport = :8090 )'")
			for _, l := range strings.Split(out, "\n") {
				f := strings.Fields(l)
				if len(f) >= 4 {
					peer := f[len(f)-1]
					return peer[:strings.LastIndex(peer, ":")]
				}
			}
		}
		return ""
	}
	eventually := func(what, want string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Minute)
		got := ""
		for {
			if got = source(); got == want {
				return
			}
			if time.Now().After(deadline) {
				out, _ := exec.Command("docker", "exec", node, "sh", "-c", "iptables -t nat -S CLOUDBURROW-MASQ").CombinedOutput()
				t.Fatalf("%s: the VM sees %q, want %q\nnode %s:\n%s", what, got, want, node, out)
			}
			time.Sleep(5 * time.Second)
		}
	}
	eventually("no ConfigMap: a default non-masquerade destination", podIP)

	// The agent's DaemonSet (its pods scheduled nowhere: what counts is
	// that it is deployed) and a ConfigMap listing only the pod range.
	if out, err := kubectlRun(kc, `apiVersion: apps/v1
kind: DaemonSet
metadata: {name: ip-masq-agent, namespace: kube-system}
spec:
  selector: {matchLabels: {k8s-app: ip-masq-agent}}
  template:
    metadata: {labels: {k8s-app: ip-masq-agent}}
    spec:
      nodeSelector: {cloudburrow.test/none: "true"}
      containers: [{name: c, image: "busybox:1.36", command: ["sleep", "100000"]}]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("the DaemonSet: %v\n%s", err, out)
	}
	cm := func(cidrs ...string) {
		t.Helper()
		y := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: ip-masq-agent, namespace: kube-system}\ndata:\n  config: |\n    nonMasqueradeCIDRs:\n"
		for _, c := range cidrs {
			y += "      - " + c + "\n"
		}
		y += "    masqLinkLocal: false\n    resyncInterval: 5s\n"
		if out, err := kubectlRun(kc, y, time.Minute, "apply", "-f", "-"); err != nil {
			t.Fatalf("the ConfigMap: %v\n%s", err, out)
		}
	}
	cm(podRange)
	eventually("the ConfigMap lists the pod range only: SNAT to the node", nodeIP)
	cm(podRange, cidr)
	eventually("the ConfigMap lists the subnet: the pod's address", podIP)

	// The range goes with the cluster.
	op, err := cg.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatalf("DeleteCluster: %v", err)
	}
	gkeWait(t, cg, p, zone, op)
	deleted = true
	if got := secondary(); len(got) != 0 {
		t.Errorf("the subnet's secondary ranges after the cluster's deletion: %v", got)
	}
}
