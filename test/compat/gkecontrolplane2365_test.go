//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	container "cloud.google.com/go/container/apiv1"
	"cloud.google.com/go/container/apiv1/containerpb"
	"cloud.google.com/go/logging/logadmin"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// cpEnv is a network with two subnets, a VM in the second, and helpers
// to run commands in the VM and the cluster's pods (#2365, round 3).
type cpEnv struct {
	t                *testing.T
	ctx              context.Context
	p, zone, region  string
	net, netRel      string
	nodeSub, vmSub   string
	vm               string
	addr             string
	signer           ssh.Signer
	nets             *computeapi.NetworksClient
	fws              *computeapi.FirewallsClient
	insts            *computeapi.InstancesClient
	kc               string
	nodes            []string
	firewallStateFor func() string
}

func (e *cpEnv) wait(what string) func(*computeapi.Operation, error) {
	return func(op *computeapi.Operation, err error) {
		e.t.Helper()
		if err != nil {
			e.t.Fatalf("%s: %v", what, err)
		}
		if err := op.Wait(e.ctx); err != nil {
			e.t.Fatalf("%s: %v", what, err)
		}
	}
}

// ssh runs cmd in the VM.
func (e *cpEnv) ssh(cmd string) string {
	e.t.Helper()
	sshAddr := vmSSHAddress(e.t, e.addr, e.p, e.zone, e.vm)
	var out string
	deadline := time.Now().Add(3 * time.Minute)
	for {
		c, err := ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(e.signer)},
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
			e.t.Fatalf("ssh %s %q: %v: %s", e.vm, cmd, err, out)
		}
		time.Sleep(2 * time.Second)
	}
}

// open is whether from ("vm" or a pod) connects to ip:port.
func (e *cpEnv) open(from, ip, port string) bool {
	e.t.Helper()
	probe := "nc -z -w 3 " + ip + " " + port + " && echo OPEN || echo CLOSED"
	if from == "vm" {
		return strings.Contains(e.ssh(probe), "OPEN")
	}
	out, _ := kubectlRun(e.kc, "", time.Minute, "exec", from, "--", "sh", "-c", probe)
	return strings.Contains(out, "OPEN")
}

// state is the nodes' tables, for a failure's message.
func (e *cpEnv) state() string {
	var b strings.Builder
	for _, node := range e.nodes {
		out, _ := exec.Command("docker", "exec", node, "nft", "list", "table", "inet", "cloudburrow").CombinedOutput()
		fmt.Fprintf(&b, "node %s:\n%s\n", node, out)
	}
	if e.firewallStateFor != nil {
		b.WriteString(e.firewallStateFor())
	}
	return b.String()
}

// eventually waits for check to report want.
func (e *cpEnv) eventually(what string, check func() bool, want bool) {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for check() != want {
		if time.Now().After(deadline) {
			e.t.Fatalf("%s: got %v, want %v\n%s", what, !want, want, e.state())
		}
		time.Sleep(3 * time.Second)
	}
}

func (e *cpEnv) firewall(f *computepb.Firewall) {
	e.t.Helper()
	f.Network = proto.String(e.netRel)
	e.wait("the rule " + f.GetName())(e.fws.Insert(e.ctx, &computepb.InsertFirewallRequest{Project: e.p, FirewallResource: f}))
	name := f.GetName()
	later(e.t, func(c context.Context) (*computeapi.Operation, error) {
		return e.fws.Delete(c, &computepb.DeleteFirewallRequest{Project: e.p, Firewall: name})
	})
}

func (e *cpEnv) deleteFirewall(name string) {
	e.t.Helper()
	e.wait("deleting " + name)(e.fws.Delete(e.ctx, &computepb.DeleteFirewallRequest{Project: e.p, Firewall: name}))
}

// newCPEnv makes the network, its two subnets and the VM (tagged "cpvm")
// in vmCIDR's subnet, and the cluster with create, in parallel.
func newCPEnv(t *testing.T, h *Harness, cg *container.ClusterManagerClient, prefix, zone, nodeCIDR, vmCIDR string,
	create func(net, sub string) (*containerpb.Cluster, error)) (*cpEnv, *containerpb.Cluster) {
	addr := h.Endpoint(EnvCompute)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("%s-%s-%d", prefix, s, sfx) }
	e := &cpEnv{t: t, ctx: ctx, p: p, zone: zone, region: zone[:len(zone)-2], net: n("net"), nodeSub: n("nodes"), vmSub: n("vms"), vm: n("vm"), addr: addr}
	e.netRel = "projects/" + p + "/global/networks/" + e.net
	e.nets, _ = computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = e.nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	e.fws, _ = computeapi.NewFirewallsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = e.fws.Close() })
	e.insts, _ = computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = e.insts.Close() })

	e.wait("the network")(e.nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(e.net), AutoCreateSubnetworks: proto.Bool(false),
		// The network firewall policy's logged rule (TestGKEPrivateControlPlaneOnTheVPC2365)
		// is met before GKE's -vms rule would allow the connection.
		NetworkFirewallPolicyEnforcementOrder: proto.String("BEFORE_CLASSIC_FIREWALL")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return e.nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: e.net})
	})
	for _, s := range [][2]string{{e.nodeSub, nodeCIDR}, {e.vmSub, vmCIDR}} {
		if s[1] == "" {
			continue
		}
		name := s[0]
		e.wait("the subnetwork " + name)(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: e.region, SubnetworkResource: &computepb.Subnetwork{
			Name: proto.String(name), IpCidrRange: proto.String(s[1]), Network: proto.String(e.netRel)}}))
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: e.region, Subnetwork: name})
		})
	}
	if vmCIDR == "" {
		e.vmSub = e.nodeSub
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	e.signer, _ = ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	t.Cleanup(func() {
		if op, err := e.insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: e.vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		o, err := e.insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
			Name:        proto.String(e.vm),
			MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
			Tags:        &computepb.Tags{Items: []string{"cpvm"}},
			Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
				InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
			NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String("projects/" + p + "/regions/" + e.region + "/subnetworks/" + e.vmSub)}},
			Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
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
		var err error
		cluster, err = create(e.net, e.nodeSub)
		if err != nil {
			t.Errorf("the cluster: %v", err)
		}
	}()
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	e.kc = gkeKubeconfig(t, cluster)
	return e, cluster
}

// reachEndpoint is whether the VM reaches the API server at ip:443 with a
// certificate the cluster's CA signed for that address.
func (e *cpEnv) reachEndpoint(ca, ip string) bool {
	e.t.Helper()
	pem, err := base64.StdEncoding.DecodeString(ca)
	if err != nil {
		e.t.Fatal(err)
	}
	out := e.ssh("printf '%s' '" + string(pem) + "' > /tmp/ca.crt; curl -s --cacert /tmp/ca.crt -m 5 -o /dev/null -w 'code=%{http_code}' https://" + ip + "/version; echo")
	return strings.Contains(out, "code=") && !strings.Contains(out, "code=000")
}

// hostReaches is whether this machine's kubectl reaches the cluster's
// endpoint through kc.
func hostReaches(kc string) bool {
	_, err := kubectlRun(kc, "", 20*time.Second, "get", "--raw", "/version", "--request-timeout=8s")
	return err == nil
}

// TestGKEPrivateControlPlaneOnTheVPC2365 (#2365, round 3): with the
// official Go clients, a private cluster with a control plane /28 and two
// nodes, a VM in another subnet of its network:
//   - the network gets GKE's peering (privateClusterConfig.peeringName,
//     ACTIVE), and the nodes are in instances.list;
//   - the VM reaches the API server at the private endpoint on 443, with
//     the cluster's CA for that address; a VM egress deny of the /28 stops
//     it;
//   - a node's own traffic to the other node, at its address on the
//     node's network (hostNetwork pods), is allowed by -vms and stopped by
//     a deny of the node subnet; a pod's and a node's traffic to a private
//     address outside the VPC (the VM's pod address) is stopped by an
//     egress deny;
//   - a network firewall policy rule with enableLogging writes a record
//     with remote_instance naming the VM;
//   - authorized networks enforced on the private endpoint stop the VM
//     until its subnet is listed; without 127.0.0.1 the public endpoint
//     stops this machine; enablePrivateEndpoint makes the private one the
//     cluster's endpoint;
//   - deleting the cluster removes the peering.
//
// covers: google.container.v1.ClusterManager/UpdateCluster, compute.networks.get, compute.instances.list, compute.networkFirewallPolicies.insert, compute.networkFirewallPolicies.addRule, compute.networkFirewallPolicies.addAssociation
func TestGKEPrivateControlPlaneOnTheVPC2365(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute)
	logAddr := h.Endpoint(EnvLogging)
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	start := time.Now()
	const zone, nodeCIDR, vmCIDR, master = "us-central1-a", "10.68.0.0/24", "10.69.0.0/24", "172.16.10.0/28"
	cname := fmt.Sprintf("gcp-%d", time.Now().UnixNano()%1e6)
	czone := "projects/" + h.Project() + "/locations/" + zone
	full := czone + "/clusters/" + cname
	clusterGone := false
	t.Cleanup(func() {
		if clusterGone {
			return
		}
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: full}); err == nil {
			gkeWait(t, cg, h.Project(), zone, op)
		}
	})
	e, cluster := newCPEnv(t, h, cg, "gcp", zone, nodeCIDR, vmCIDR, func(net, sub string) (*containerpb.Cluster, error) {
		op, err := cg.CreateCluster(context.Background(), &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 2,
			Network: net, Subnetwork: sub,
			PrivateClusterConfig: &containerpb.PrivateClusterConfig{EnablePrivateNodes: true, MasterIpv4CidrBlock: master},
			MasterAuthorizedNetworksConfig: &containerpb.MasterAuthorizedNetworksConfig{Enabled: true,
				CidrBlocks: []*containerpb.MasterAuthorizedNetworksConfig_CidrBlock{{DisplayName: "this machine", CidrBlock: "127.0.0.1/32"}}},
			MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
		if err != nil {
			return nil, err
		}
		gkeWait(t, cg, h.Project(), zone, op)
		return cg.GetCluster(context.Background(), &containerpb.GetClusterRequest{Name: full})
	})
	ctx, p := e.ctx, e.p
	pc := cluster.GetPrivateClusterConfig()
	pe, peering := pc.GetPrivateEndpoint(), pc.GetPeeringName()
	if !strings.HasPrefix(pe, "172.16.10.") || peering == "" {
		t.Fatalf("privateClusterConfig %v", pc)
	}
	// GKE's peering, made as the cluster's control plane joins the
	// network (within seconds of its creation).
	e.eventually("GKE's peering "+peering, func() bool {
		nw, err := e.nets.Get(ctx, &computepb.GetNetworkRequest{Project: p, Network: e.net})
		if err != nil {
			t.Fatal(err)
		}
		ps := nw.GetPeerings()
		return len(ps) == 1 && ps[0].GetName() == peering && ps[0].GetState() == "ACTIVE"
	}, true)
	prefix := "gke-" + cname + "-" + cluster.GetId()[:8]
	nodeTag := prefix + "-node"

	// The nodes in instances.list.
	listed := map[string]bool{}
	list := func() {
		it := e.insts.List(ctx, &computepb.ListInstancesRequest{Project: p, Zone: zone})
		for {
			i, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatalf("instances.list: %v", err)
			}
			listed[i.GetName()] = true
		}
	}
	nodesOut, _ := kubectlRun(e.kc, "", time.Minute, "get", "nodes", "-l", "cloud.google.com/gke-nodepool=default-pool", "-o",
		`jsonpath={range .items[*]}{.metadata.name}{" "}{.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}`)
	var nodeIPs []string
	for _, l := range strings.Split(nodesOut, "\n") {
		if f := strings.Fields(l); len(f) == 2 {
			e.nodes = append(e.nodes, f[0])
			nodeIPs = append(nodeIPs, f[1])
		}
	}
	if len(e.nodes) != 2 {
		t.Fatalf("the pool's nodes: %q", nodesOut)
	}
	e.eventually("both nodes in instances.list", func() bool {
		list()
		return listed[e.nodes[0]] && listed[e.nodes[1]]
	}, true)

	// Pods: p0 and p1 on the nodes; h0 and h1 on the nodes' own network.
	for i, node := range e.nodes {
		for _, host := range []bool{false, true} {
			name, port := fmt.Sprintf("p%d", i), "8080"
			if host {
				name, port = fmt.Sprintf("h%d", i), "18080"
			}
			if out, err := kubectlRun(e.kc, fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: %s, labels: {app: %s}}
spec:
  nodeName: %s
  hostNetwork: %v
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sh", "-c", "httpd -p %s -h /tmp; sleep 100000"]}]
`, name, name, node, host, port), time.Minute, "apply", "-f", "-"); err != nil {
				t.Fatalf("kubectl apply: %v\n%s", err, out)
			}
		}
	}
	for _, pod := range []string{"p0", "p1", "h0", "h1"} {
		waitPodRunning(t, e.kc, pod)
	}
	p1IP, _ := kubectlRun(e.kc, "", time.Minute, "get", "pod", "p1", "-o", "jsonpath={.status.podIP}")
	ca := cluster.GetMasterAuth().GetClusterCaCertificate()

	// The private endpoint from the VM, and a VM egress deny of it.
	e.eventually("the VM reaches the private endpoint "+pe, func() bool { return e.reachEndpoint(ca, pe) }, true)
	e.firewall(&computepb.Firewall{Name: proto.String(e.net + "-deny-cp"), Direction: proto.String("EGRESS"), Priority: proto.Int32(900),
		DestinationRanges: []string{master}, TargetTags: []string{"cpvm"}, Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp"), Ports: []string{"443"}}}})
	e.eventually("a VM egress deny of the control plane range", func() bool { return e.reachEndpoint(ca, pe) }, false)
	e.deleteFirewall(e.net + "-deny-cp")
	e.eventually("the VM reaches the private endpoint again", func() bool { return e.reachEndpoint(ca, pe) }, true)

	// A node's own traffic to the other node, at its node address.
	e.eventually("-vms allows node to node", func() bool { return e.open("h0", nodeIPs[1], "18080") }, true)
	e.firewall(&computepb.Firewall{Name: proto.String(e.net + "-deny-nodes"), Priority: proto.Int32(900), SourceRanges: []string{nodeCIDR},
		TargetTags: []string{nodeTag}, Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp"), Ports: []string{"18080"}}}})
	e.eventually("a deny of the node subnet, node to node", func() bool { return e.open("h0", nodeIPs[1], "18080") }, false)

	ac, err := logadmin.NewClient(ctx, "projects/"+p, option.WithEndpoint(logAddr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ac.Close() })
	// record waits for a firewall record matching cond, calling probe
	// meanwhile.
	record := func(what, cond string, probe func()) map[string]any {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			probe()
			filter := `logName = "projects/` + p + `/logs/compute.googleapis.com%2Ffirewall" AND ` + cond +
				` AND timestamp >= "` + start.Add(-time.Minute).UTC().Format(time.RFC3339) + `"`
			it := ac.Entries(ctx, logadmin.Filter(filter))
			for {
				en, err := it.Next()
				if err != nil {
					break
				}
				switch v := en.Payload.(type) {
				case map[string]any:
					return v
				case *structpb.Struct:
					return v.AsMap()
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: no firewall record (%s)\n%s", what, cond, e.state())
			}
			time.Sleep(3 * time.Second)
		}
	}

	// A private address outside the VPC: the VM's pod address, on the
	// instance's own pod network. Its guest takes nothing but VXLAN there,
	// so the firewall's decisions are read from their records: an egress
	// allow, then a deny above it, of that address alone.
	vmPod := strings.TrimSpace(e.ssh(`ip -4 -o addr show dev eth0 | sed -n 's/.* inet \([0-9.]*\)\/.*/\1/p' | head -n 1`))
	if !strings.Contains(vmPod, ".") || strings.HasPrefix(vmPod, "10.69.") {
		t.Fatalf("the VM's pod address: %q", vmPod)
	}
	logOn := &computepb.FirewallLogConfig{Enable: proto.Bool(true)}
	e.firewall(&computepb.Firewall{Name: proto.String(e.net + "-allow-priv"), Direction: proto.String("EGRESS"), Priority: proto.Int32(800),
		DestinationRanges: []string{vmPod + "/32"}, TargetTags: []string{nodeTag}, LogConfig: logOn,
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"18082"}}}})
	r := record("the egress allow of a private address outside the VPC", `jsonPayload.rule_details.reference = "network:`+e.net+`/firewall:`+e.net+
		`-allow-priv" AND jsonPayload.disposition = "ALLOWED" AND jsonPayload.connection.dest_ip = "`+vmPod+`"`, func() { e.open("p0", vmPod, "18082") })
	if inst, _ := r["instance"].(map[string]any); inst["vm_name"] != e.nodes[0] {
		t.Errorf("the allow's record (want the instance %s): %v", e.nodes[0], r)
	}
	e.firewall(&computepb.Firewall{Name: proto.String(e.net + "-deny-priv"), Direction: proto.String("EGRESS"), Priority: proto.Int32(700),
		DestinationRanges: []string{vmPod + "/32"}, TargetTags: []string{nodeTag}, LogConfig: logOn,
		Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp")}}})
	record("the egress deny of a private address outside the VPC, from a pod", `jsonPayload.rule_details.reference = "network:`+e.net+`/firewall:`+e.net+
		`-deny-priv" AND jsonPayload.disposition = "DENIED" AND jsonPayload.connection.dest_ip = "`+vmPod+`"`, func() { e.open("p0", vmPod, "18082") })
	record("the egress deny of a private address outside the VPC, from the node", `jsonPayload.rule_details.reference = "network:`+e.net+`/firewall:`+e.net+
		`-deny-priv" AND jsonPayload.disposition = "DENIED" AND jsonPayload.connection.dest_ip = "`+vmPod+`" AND jsonPayload.instance.vm_name = "`+e.nodes[0]+
		`" AND NOT jsonPayload.connection.src_ip = "`+fmt.Sprint(r["connection"].(map[string]any)["src_ip"])+`"`, func() { e.open("h0", vmPod, "18082") })

	// A network firewall policy rule with logging: remote_instance.
	pols, err := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pols.Close() })
	pol := e.net + "-pol"
	e.wait("the policy")(pols.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(pol)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return pols.Delete(c, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: pol})
	})
	e.wait("the policy's rule")(pols.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: pol,
		FirewallPolicyRuleResource: &computepb.FirewallPolicyRule{Priority: proto.Int32(100), Direction: proto.String("INGRESS"), Action: proto.String("allow"),
			EnableLogging: proto.Bool(true), Match: &computepb.FirewallPolicyRuleMatcher{SrcIpRanges: []string{vmCIDR},
				Layer4Configs: []*computepb.FirewallPolicyRuleMatcherLayer4Config{{IpProtocol: proto.String("tcp"), Ports: []string{"8080"}}}}}}))
	e.wait("the association")(pols.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: pol,
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("a"), AttachmentTarget: proto.String(e.netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return pols.RemoveAssociation(c, &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: pol, Name: proto.String("a")})
	})
	var rec map[string]any
	deadline := time.Now().Add(3 * time.Minute)
	for rec == nil {
		e.open("vm", p1IP, "8080")
		filter := `logName = "projects/` + p + `/logs/compute.googleapis.com%2Ffirewall" AND jsonPayload.rule_details.priority = 100 AND jsonPayload.connection.dest_ip = "` + p1IP +
			`" AND timestamp >= "` + start.Add(-time.Minute).UTC().Format(time.RFC3339) + `"`
		it := ac.Entries(ctx, logadmin.Filter(filter))
		for {
			en, err := it.Next()
			if err != nil {
				break
			}
			switch v := en.Payload.(type) {
			case map[string]any:
				rec = v
			case *structpb.Struct:
				rec = v.AsMap()
			}
		}
		if rec == nil && time.Now().After(deadline) {
			t.Fatalf("no firewall policy record of the VM's connection to %s:8080\n%s", p1IP, e.state())
		}
		time.Sleep(3 * time.Second)
	}
	rd, _ := rec["rule_details"].(map[string]any)
	ri, _ := rec["remote_instance"].(map[string]any)
	if !strings.HasPrefix(fmt.Sprint(rd["reference"]), "network:"+e.net+"/firewallPolicy:") || rd["action"] != "ALLOW" || ri["vm_name"] != e.vm {
		t.Errorf("the policy rule's record: %v", rec)
	}

	// Authorized networks on the private endpoint, and the public one.
	update := func(what string, u *containerpb.ClusterUpdate) *containerpb.Cluster {
		t.Helper()
		op, err := cg.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: full, Update: u})
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		gkeWait(t, cg, p, zone, op)
		c, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: full})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	auth := func(enforce bool, cidrs ...string) *containerpb.ClusterUpdate {
		a := &containerpb.MasterAuthorizedNetworksConfig{Enabled: true, PrivateEndpointEnforcementEnabled: proto.Bool(enforce)}
		for _, c := range cidrs {
			a.CidrBlocks = append(a.CidrBlocks, &containerpb.MasterAuthorizedNetworksConfig_CidrBlock{CidrBlock: c})
		}
		return &containerpb.ClusterUpdate{DesiredControlPlaneEndpointsConfig: &containerpb.ControlPlaneEndpointsConfig{
			IpEndpointsConfig: &containerpb.ControlPlaneEndpointsConfig_IPEndpointsConfig{AuthorizedNetworksConfig: a}}}
	}
	c := update("enforced on the private endpoint", auth(true, "127.0.0.1/32"))
	if !c.GetMasterAuthorizedNetworksConfig().GetPrivateEndpointEnforcementEnabled() {
		t.Errorf("masterAuthorizedNetworksConfig after the update: %v", c.GetMasterAuthorizedNetworksConfig())
	}
	e.eventually("enforced authorized networks without the VM's subnet", func() bool { return e.reachEndpoint(ca, pe) }, false)
	if !hostReaches(e.kc) {
		t.Errorf("127.0.0.1/32 authorized, this machine does not reach the public endpoint")
	}
	update("the VM's subnet authorized", auth(true, "127.0.0.1/32", vmCIDR))
	e.eventually("enforced authorized networks with the VM's subnet", func() bool { return e.reachEndpoint(ca, pe) }, true)
	update("without this machine", auth(true, vmCIDR))
	e.eventually("authorized networks without 127.0.0.1, this machine", func() bool { return hostReaches(e.kc) }, false)
	c = update("the private endpoint on", &containerpb.ClusterUpdate{DesiredEnablePrivateEndpoint: proto.Bool(true)})
	if c.GetEndpoint() != pe || c.GetPrivateClusterConfig().GetPublicEndpoint() != "" {
		t.Errorf("with the private endpoint on, endpoint %q, publicEndpoint %q", c.GetEndpoint(), c.GetPrivateClusterConfig().GetPublicEndpoint())
	}
	if !e.reachEndpoint(ca, pe) {
		t.Errorf("the VM lost the private endpoint")
	}
	c = update("the public endpoint back", &containerpb.ClusterUpdate{DesiredEnablePrivateEndpoint: proto.Bool(false)})
	update("this machine again", auth(false, "127.0.0.1/32"))
	e.eventually("127.0.0.1/32 authorized again, this machine", func() bool { return hostReaches(e.kc) }, true)
	if c.GetEndpoint() == pe {
		t.Errorf("with the public endpoint back, endpoint %q", c.GetEndpoint())
	}

	// Deleting the cluster removes the peering.
	op, err := cg.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: full})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, cg, p, zone, op)
	clusterGone = true
	deadline = time.Now().Add(time.Minute)
	for {
		nw, err := e.nets.Get(ctx, &computepb.GetNetworkRequest{Project: p, Network: e.net})
		if err == nil && len(nw.GetPeerings()) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("the peering outlived the cluster: %v %v", nw.GetPeerings(), err)
			break
		}
		time.Sleep(3 * time.Second)
	}
}

// TestGKEAutopilotPrivateServiceConnectOnTheVPC2365 (#2365, round 3):
// with the official Go clients, a private Autopilot cluster without a
// control plane range (Private Service Connect based) and a VM in its
// subnet: the private endpoint is an address of the subnet and no peering
// is made; the Autopilot node is in instances.list with GKE's node tag;
// the VM reaches the API server at the private endpoint and a pod on the
// node, and a VPC deny of the VM's subnet to the node tag stops the pod.
//
// covers: google.container.v1.ClusterManager/CreateCluster, compute.instances.list
func TestGKEAutopilotPrivateServiceConnectOnTheVPC2365(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute)
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	const region, zone, cidr = "us-central1", "us-central1-a", "10.71.0.0/24"
	cname := fmt.Sprintf("gap-%d", time.Now().UnixNano()%1e6)
	parent := "projects/" + h.Project() + "/locations/" + region
	full := parent + "/clusters/" + cname
	t.Cleanup(func() {
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: full}); err == nil {
			gkeWait(t, cg, h.Project(), region, op)
		}
	})
	e, cluster := newCPEnv(t, h, cg, "gap", zone, cidr, "", func(net, sub string) (*containerpb.Cluster, error) {
		op, err := cg.CreateCluster(context.Background(), &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{Name: cname,
			Autopilot: &containerpb.Autopilot{Enabled: true}, Network: net, Subnetwork: sub, Locations: []string{zone},
			PrivateClusterConfig: &containerpb.PrivateClusterConfig{EnablePrivateNodes: true},
			MasterAuth:           &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
		if err != nil {
			return nil, err
		}
		gkeWait(t, cg, h.Project(), region, op)
		return cg.GetCluster(context.Background(), &containerpb.GetClusterRequest{Name: full})
	})
	ctx, p := e.ctx, e.p
	pc := cluster.GetPrivateClusterConfig()
	pe := pc.GetPrivateEndpoint()
	if !strings.HasPrefix(pe, "10.71.0.") || pc.GetPeeringName() != "" {
		t.Fatalf("a Private Service Connect cluster's privateClusterConfig: %v", pc)
	}
	if nw, err := e.nets.Get(ctx, &computepb.GetNetworkRequest{Project: p, Network: e.net}); err != nil || len(nw.GetPeerings()) != 0 {
		t.Errorf("peerings of a Private Service Connect cluster's network: %v %v", nw.GetPeerings(), err)
	}
	nodeTag := "gke-" + cname + "-" + cluster.GetId()[:8] + "-node"
	nodesOut, _ := kubectlRun(e.kc, "", time.Minute, "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
	e.nodes = strings.Fields(nodesOut)
	if len(e.nodes) != 1 {
		t.Fatalf("the Autopilot cluster's nodes: %q", nodesOut)
	}
	var node *computepb.Instance
	deadline := time.Now().Add(2 * time.Minute)
	for node == nil {
		it := e.insts.List(ctx, &computepb.ListInstancesRequest{Project: p, Zone: zone})
		for {
			i, err := it.Next()
			if err != nil {
				break
			}
			if i.GetName() == e.nodes[0] {
				node = i
			}
		}
		if node == nil && time.Now().After(deadline) {
			t.Fatalf("instances.list lacks the Autopilot node %s", e.nodes[0])
		}
		time.Sleep(3 * time.Second)
	}
	if !strings.Contains(strings.Join(node.GetTags().GetItems(), ","), nodeTag) || !strings.HasPrefix(node.GetNetworkInterfaces()[0].GetNetworkIP(), "10.71.0.") {
		t.Errorf("the Autopilot node's instance: tags %v, interfaces %v", node.GetTags().GetItems(), node.GetNetworkInterfaces())
	}
	if out, err := kubectlRun(e.kc, `apiVersion: v1
kind: Pod
metadata: {name: a0}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sh", "-c", "httpd -p 8080 -h /tmp; sleep 100000"]}]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	waitPodRunning(t, e.kc, "a0")
	a0, _ := kubectlRun(e.kc, "", time.Minute, "get", "pod", "a0", "-o", "jsonpath={.status.podIP}")
	ca := cluster.GetMasterAuth().GetClusterCaCertificate()
	e.eventually("the VM reaches the private endpoint "+pe, func() bool { return e.reachEndpoint(ca, pe) }, true)
	e.eventually("-vms allows the VM to the Autopilot node's pod", func() bool { return e.open("vm", a0, "8080") }, true)
	e.firewall(&computepb.Firewall{Name: proto.String(e.net + "-deny"), Priority: proto.Int32(900), SourceRanges: []string{cidr},
		TargetTags: []string{nodeTag}, Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp"), Ports: []string{"8080"}}}})
	e.eventually("a VPC deny on the Autopilot node", func() bool { return e.open("vm", a0, "8080") }, false)
	if !e.reachEndpoint(ca, pe) {
		t.Errorf("the deny of 8080 stopped the private endpoint too")
	}
}
