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
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/protobuf/proto"
)

// TestGKEFirewallPolicyFQDNObjects2561 (#2561, gke shard): FQDN objects
// of a global network firewall policy, resolved through a Cloud DNS
// private zone bound to the network, decide a Kubernetes Engine cluster's
// nodes' and pods' traffic as they do a VM's (firewall/docs/
// fqdn-objects-overview: the rule applies to every VM network interface
// it targets, GKE nodes included), through the official Compute,
// Kubernetes Engine and Cloud DNS Go clients:
//   - an ingress allow from srcFqdns vm.ZONE (the VM's address) on 9001
//     and 9003, ahead of a deny of the subnet on 9001-9003 (GKE's own
//     -vms rule allows the subnet to the nodes), admits the VM to a pod
//     (9001) and to a hostNetwork pod on the node (9003); 9002 is denied;
//   - an egress deny to destFqdns blocked.ZONE (the VM's address) on 9002
//     stops the pod's connection to the VM, not its 9001;
//   - both records are changed through the Cloud DNS API to unused
//     addresses (TTL 30 s): after the TTL the VM is no longer admitted to
//     the pod or the node, and the pod reaches the VM's 9002.
//
// covers: compute.networkFirewallPolicies.addRule, dns.resourceRecordSets.patch, google.container.v1.ClusterManager/CreateCluster
func TestGKEFirewallPolicyFQDNObjects2561(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	opts := computeOpts(t, h)
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("gfq-%s-%d", s, sfx) }
	start := time.Now()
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

	// The network (its policies before its VPC rules) and its subnet.
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false),
		NetworkFirewallPolicyEnforcementOrder: proto.String("BEFORE_CLASSIC_FIREWALL")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	netRel := "projects/" + p + "/global/networks/" + n("net")
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(n("sub")), IpCidrRange: proto.String("10.78.0.0/24"), Network: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	})
	// The VM's own VPC allow (its tag only): the pod's connections reach it
	// unless the policy's egress deny stops them first.
	vmTag := n("vmtag")
	wait("the VM's VPC allow")(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
		Name: proto.String(n("vm-allow")), Network: proto.String(netRel), SourceRanges: []string{"10.0.0.0/8"}, TargetTags: []string{vmTag},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"9001-9002"}}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: n("vm-allow")})
	})

	// The VM and the cluster, made side by side.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	script := "#!/bin/bash\nfor p in 9001 9002; do systemd-run --unit=listen-$p nc -lk $p; done\n"
	vm, cname := n("vm"), n("c")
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
			Tags:        &computepb.Tags{Items: []string{vmTag}},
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
			Network: n("net"), Subnetwork: n("sub"),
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
	kc := gkeKubeconfig(t, cluster)
	if out, err := kubectlRun(kc, `apiVersion: v1
kind: Pod
metadata: {name: srv}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sh", "-c", "for p in 9001 9002; do httpd -p $p -h /tmp; done; sleep 100000"]}]
---
apiVersion: v1
kind: Pod
metadata: {name: hsrv}
spec:
  hostNetwork: true
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sh", "-c", "httpd -p 9003 -h /tmp; sleep 100000"]}]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	waitPodRunning(t, kc, "srv")
	waitPodRunning(t, kc, "hsrv")
	podIP, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "srv", "-o", "jsonpath={.status.podIP}")
	nodeOut, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "hsrv", "-o", `jsonpath={.spec.nodeName}`)
	node := strings.TrimSpace(nodeOut)
	nodeIn, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: node})
	if err != nil {
		t.Fatalf("instances.get on the node %q: %v", node, err)
	}
	nodeIP := nodeIn.GetNetworkInterfaces()[0].GetNetworkIP()
	in, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: vm})
	if err != nil {
		t.Fatal(err)
	}
	vmIP := in.GetNetworkInterfaces()[0].GetNetworkIP()

	// The private zone bound to the network: vm.ZONE and blocked.ZONE are
	// the VM.
	domain := fmt.Sprintf("gfq%d.internal.", sfx)
	mz := n("zone")
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: mz, DnsName: domain, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: netRel}}}}).Do(); err != nil {
		t.Fatalf("the zone: %v", err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, mz) })
	for _, name := range []string{"vm.", "blocked."} {
		if _, err := svc.ResourceRecordSets.Create(p, mz, &dnsv1.ResourceRecordSet{Name: name + domain, Type: "A", Ttl: 30,
			Rrdatas: []string{vmIP}}).Do(); err != nil {
			t.Fatal(err)
		}
	}

	// The policy.
	wait("the policy")(gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n("pol"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.Delete(c, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol")})
	})
	allow := fwpRule(100, "INGRESS", "allow", nil, "9001", "9003")
	allow.Match.SrcFqdns = []string{"vm." + strings.TrimSuffix(domain, ".")}
	deny := fwpRule(101, "EGRESS", "deny", nil, "9002")
	deny.Match.DestFqdns = []string{"blocked." + domain}
	// GKE's own -vms rule allows the subnet to the nodes on every port, so
	// the policy denies the subnet on 9001-9003 after the FQDN allow: the
	// allow alone decides whether the VM gets in.
	for _, r := range []*computepb.FirewallPolicyRule{allow, deny, fwpRule(200, "INGRESS", "deny", []string{"10.78.0.0/24"}, "9001-9003")} {
		wait(fmt.Sprintf("the rule %d", r.GetPriority()))(gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol"), FirewallPolicyRuleResource: r}))
	}
	wait("the association")(gfp.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol"),
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("a"), AttachmentTarget: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.RemoveAssociation(c, &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol"), Name: proto.String("a")})
	})
	t.Logf("setup %s (pod %s, node %s %s, VM %s)", time.Since(start).Round(time.Second), podIP, node, nodeIP, vmIP)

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
	for {
		out := run("ss -ltn")
		if strings.Contains(out, ":9001 ") && strings.Contains(out, ":9002 ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the VM never listened: %s", out)
		}
		time.Sleep(3 * time.Second)
	}
	probeCmd := func(ip, port string) string { return "nc -z -w 3 " + ip + " " + port + " && echo OPEN || echo CLOSED" }
	// open is whether the VM reaches to:port ("pod" or "node"), or, from
	// "pod", the pod reaches the VM's port.
	open := func(from, port string) bool {
		t.Helper()
		switch from {
		case "vm>pod":
			return strings.Contains(run(probeCmd(podIP, port)), "OPEN")
		case "vm>node":
			return strings.Contains(run(probeCmd(nodeIP, port)), "OPEN")
		}
		out, _ := kubectlRun(kc, "", time.Minute, "exec", "srv", "--", "sh", "-c", probeCmd(vmIP, port))
		return strings.Contains(out, "OPEN")
	}
	state := func() string {
		nodeFW, _ := exec.Command("docker", "exec", node, "sh", "-c", "nft list table inet cloudburrow").CombinedOutput()
		return fmt.Sprintf("node %s:\n%s\nVM:\n%s", node, nodeFW, run("sudo nft list ruleset"))
	}
	eventually := func(what, from, port string, want bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for open(from, port) != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s %s open=%v, want %v\n%s", what, from, port, !want, want, state())
			}
			time.Sleep(3 * time.Second)
		}
	}
	eventually("srcFqdns admits the VM to the pod", "vm>pod", "9001", true)
	eventually("srcFqdns admits the VM to the node", "vm>node", "9003", true)
	eventually("destFqdns denies the pod's connection to the VM", "pod>vm", "9002", false)
	for _, c := range []struct {
		what, from, port string
		open             bool
	}{
		{"the policy's deny after the FQDN allow stops the VM at the pod's 9002", "vm>pod", "9002", false},
		{"destFqdns does not deny the VM's other port", "pod>vm", "9001", true},
	} {
		if got := open(c.from, c.port); got != c.open {
			t.Errorf("%s: %s %s open=%v, want %v", c.what, c.from, c.port, got, c.open)
		}
	}
	if t.Failed() {
		t.Log(state())
	}
	t.Logf("enforced %s", time.Since(start).Round(time.Second))

	// Both records change to unused addresses.
	for name, to := range map[string]string{"vm.": "10.78.0.250", "blocked.": "10.78.0.251"} {
		if _, err := svc.ResourceRecordSets.Patch(p, mz, name+domain, "A", &dnsv1.ResourceRecordSet{Name: name + domain, Type: "A", Ttl: 30,
			Rrdatas: []string{to}}).Do(); err != nil {
			t.Fatal(err)
		}
	}
	changed := time.Now()
	eventually("after the TTL the VM is no longer admitted to the pod", "vm>pod", "9001", false)
	eventually("after the TTL the VM is no longer admitted to the node", "vm>node", "9003", false)
	eventually("after the TTL the pod reaches the VM's 9002", "pod>vm", "9002", true)
	t.Logf("refreshed %s after the change; total %s", time.Since(changed).Round(time.Second), time.Since(start).Round(time.Second))
}
