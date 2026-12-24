//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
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

// TestGKEAutomaticFirewallRulesAndLogging2365 (#2365, round 2): with the
// official Go clients, a private Kubernetes Engine cluster with network
// policy enforcement, two nodes and a VM in its subnet:
//   - creating the cluster makes GKE's rules in its network
//     (gke-CLUSTER-HASH-vms, -all, -master, -inkubelet, -exkubelet), with
//     the node tag as target and GKE's sources (the subnet's range, the
//     pod range, the control plane /28); deleting it removes them;
//   - with no rule of the user's, the VM reaches a pod (the -vms rule)
//     and a pod a pod on the other node (the -all rule);
//   - a VPC deny of the pod range (logging on) at priority 900 stops the
//     pods' traffic between the nodes, and writes a DENIED record of the
//     node's instance, while the VM still reaches the pod;
//   - a NetworkPolicy denying the pod's ingress stops the VM that the
//     -vms rule allows: both must allow;
//   - an egress deny of 203.0.113.0/24 (logging on) is applied to a pod's
//     connection to that internet address, which its DENIED record shows;
//   - logging turned on in -vms writes the VM's connection to the pod as
//     ALLOWED;
//   - privateClusterConfig's privateEndpoint is an address of the /28.
//
// covers: compute.firewalls.list, compute.firewalls.patch, google.container.v1.ClusterManager/DeleteCluster, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestGKEAutomaticFirewallRulesAndLogging2365(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute) // skips without it
	logAddr := h.Endpoint(EnvLogging)
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	start := time.Now()
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("gfa-%s-%d", s, sfx) }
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

	const cidr, master = "10.67.0.0/24", "172.16.9.0/28"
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

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	vm, cname := n("vm"), n("c")
	czone := "projects/" + p + "/locations/" + zone
	t.Cleanup(func() {
		if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	clusterGone := false
	t.Cleanup(func() {
		if clusterGone {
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
		op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 2,
			Network: n("net"), Subnetwork: n("sub"),
			NetworkPolicy:        &containerpb.NetworkPolicy{Enabled: true},
			AddonsConfig:         &containerpb.AddonsConfig{NetworkPolicyConfig: &containerpb.NetworkPolicyConfig{Disabled: false}},
			PrivateClusterConfig: &containerpb.PrivateClusterConfig{EnablePrivateNodes: true, MasterIpv4CidrBlock: master},
			MasterAuth:           &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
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
	podRange := cluster.GetClusterIpv4Cidr()
	if pe := cluster.GetPrivateClusterConfig().GetPrivateEndpoint(); !strings.HasPrefix(pe, "172.16.9.") {
		t.Errorf("privateEndpoint %q is not in %s", pe, master)
	}

	// GKE's rules, through firewalls.list.
	prefix := "gke-" + cname + "-" + cluster.GetId()[:8]
	nodeTag := prefix + "-node"
	auto := func() map[string]*computepb.Firewall {
		out := map[string]*computepb.Firewall{}
		it := fws.List(ctx, &computepb.ListFirewallsRequest{Project: p, Filter: proto.String(`network = "` + netRel + `"`)})
		for {
			f, err := it.Next()
			if err == iterator.Done {
				return out
			}
			if err != nil {
				t.Fatalf("firewalls.list: %v", err)
			}
			if strings.HasPrefix(f.GetName(), prefix+"-") {
				out[f.GetName()] = f
			}
		}
	}
	rules := auto()
	var names []string
	for k := range rules {
		names = append(names, strings.TrimPrefix(k, prefix))
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "-all,-exkubelet,-inkubelet,-master,-vms" {
		t.Fatalf("GKE's rules: %v", names)
	}
	entries := func(f *computepb.Firewall) string {
		var l []string
		for _, a := range f.GetAllowed() {
			l = append(l, a.GetIPProtocol()+":"+strings.Join(a.GetPorts(), " "))
		}
		for _, d := range f.GetDenied() {
			l = append(l, "deny "+d.GetIPProtocol()+":"+strings.Join(d.GetPorts(), " "))
		}
		return strings.Join(l, ",")
	}
	for _, c := range []struct {
		sfx, src, entries string
		prio              int32
	}{
		{"-vms", cidr, "icmp:,tcp:1-65535,udp:1-65535", 1000},
		{"-all", podRange, "tcp:,udp:,icmp:,esp:,ah:,sctp:", 1000},
		{"-master", master, "tcp:443 10250", 1000},
		{"-inkubelet", podRange, "tcp:10255", 999},
		{"-exkubelet", "0.0.0.0/0", "deny tcp:10255", 1000},
	} {
		f := rules[prefix+c.sfx]
		if strings.Join(f.GetSourceRanges(), ",") != c.src || entries(f) != c.entries || f.GetPriority() != c.prio ||
			strings.Join(f.GetTargetTags(), ",") != nodeTag || f.GetDirection() != "INGRESS" {
			t.Errorf("%s: %v", c.sfx, f)
		}
	}

	// Two pods, one on each node.
	kc := gkeKubeconfig(t, cluster)
	nodesOut, _ := kubectlRun(kc, "", time.Minute, "get", "nodes", "-l", "cloud.google.com/gke-nodepool=default-pool", "-o",
		`jsonpath={range .items[*]}{.metadata.name}{" "}{end}`)
	nodes := strings.Fields(nodesOut)
	if len(nodes) != 2 {
		t.Fatalf("the pool's nodes: %q", nodesOut)
	}
	for i, node := range nodes {
		if out, err := kubectlRun(kc, fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: p%d, labels: {app: p%d}}
spec:
  nodeName: %s
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sh", "-c", "httpd -p 8080 -h /tmp; httpd -p 8081 -h /tmp; sleep 100000"]}]
`, i, i, node), time.Minute, "apply", "-f", "-"); err != nil {
			t.Fatalf("kubectl apply: %v\n%s", err, out)
		}
	}
	waitPodRunning(t, kc, "p0")
	waitPodRunning(t, kc, "p1")
	p1IP, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "p1", "-o", "jsonpath={.status.podIP}")
	if p1IP == "" {
		t.Fatal("p1 has no address")
	}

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
	probe := func(ip, port string) string { return "nc -z -w 3 " + ip + " " + port + " && echo OPEN || echo CLOSED" }
	// open is whether from ("vm" or "p0") connects to ip:port.
	open := func(from, ip, port string) bool {
		t.Helper()
		if from == "vm" {
			return strings.Contains(run(probe(ip, port)), "OPEN")
		}
		out, _ := kubectlRun(kc, "", time.Minute, "exec", from, "--", "sh", "-c", probe(ip, port))
		return strings.Contains(out, "OPEN")
	}
	state := func() string {
		var b strings.Builder
		for _, node := range nodes {
			out, _ := exec.Command("docker", "exec", node, "nft", "list", "table", "inet", "cloudburrow").CombinedOutput()
			fmt.Fprintf(&b, "node %s:\n%s\n", node, out)
		}
		return b.String()
	}
	eventually := func(what, from, ip, port string, want bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for open(from, ip, port) != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s -> %s:%s open=%v, want %v\n%s", what, from, ip, port, !want, want, state())
			}
			time.Sleep(3 * time.Second)
		}
	}
	eventually("the -vms rule, VM to pod", "vm", p1IP, "8080", true)
	eventually("the -all rule, pod to a pod on the other node", "p0", p1IP, "8080", true)

	firewall := func(f *computepb.Firewall) {
		t.Helper()
		f.Network = proto.String(netRel)
		wait("the rule " + f.GetName())(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: f}))
		name := f.GetName()
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: name})
		})
	}
	logOn := &computepb.FirewallLogConfig{Enable: proto.Bool(true)}
	// The pods' traffic between the nodes is the VPC's.
	firewall(&computepb.Firewall{Name: proto.String(n("deny-pods")), Priority: proto.Int32(900), SourceRanges: []string{podRange},
		TargetTags: []string{nodeTag}, Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp"), Ports: []string{"8080"}}}, LogConfig: logOn})
	eventually("the VPC deny of the pod range, pod to pod", "p0", p1IP, "8080", false)
	if !open("vm", p1IP, "8080") {
		t.Errorf("the pod range's deny stopped the VM too")
	}

	// NetworkPolicy and the firewall: both must allow.
	if out, err := kubectlRun(kc, `apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: deny-p1}
spec:
  podSelector: {matchLabels: {app: p1}}
  policyTypes: [Ingress]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("the NetworkPolicy: %v\n%s", err, out)
	}
	eventually("the NetworkPolicy's deny under the -vms allow, VM to pod", "vm", p1IP, "8081", false)
	if out, err := kubectlRun(kc, "", time.Minute, "delete", "networkpolicy", "deny-p1"); err != nil {
		t.Fatalf("deleting the NetworkPolicy: %v\n%s", err, out)
	}
	eventually("without the NetworkPolicy, VM to pod", "vm", p1IP, "8081", true)

	// Egress to the internet, and the -vms rule's logging.
	firewall(&computepb.Firewall{Name: proto.String(n("deny-out")), Direction: proto.String("EGRESS"), Priority: proto.Int32(900),
		DestinationRanges: []string{"203.0.113.0/24"}, TargetTags: []string{nodeTag},
		Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp"), Ports: []string{"443"}}}, LogConfig: logOn})
	wait("logging on -vms")(fws.Patch(ctx, &computepb.PatchFirewallRequest{Project: p, Firewall: prefix + "-vms",
		FirewallResource: &computepb.Firewall{LogConfig: logOn}}))

	ac, err := logadmin.NewClient(ctx, "projects/"+p, option.WithEndpoint(logAddr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ac.Close() })
	read := func(rule, disposition string) []map[string]any {
		filter := `logName = "projects/` + p + `/logs/compute.googleapis.com%2Ffirewall" AND resource.type = "gce_subnetwork" AND ` +
			`jsonPayload.rule_details.reference = "network:` + n("net") + `/firewall:` + rule + `" AND jsonPayload.disposition = "` + disposition +
			`" AND timestamp >= "` + start.Add(-time.Minute).UTC().Format(time.RFC3339) + `"`
		var out []map[string]any
		it := ac.Entries(ctx, logadmin.Filter(filter))
		for {
			e, err := it.Next()
			if err == iterator.Done {
				return out
			}
			if err != nil {
				t.Fatalf("the firewall log: %v", err)
			}
			switch v := e.Payload.(type) {
			case map[string]any:
				out = append(out, v)
			case *structpb.Struct:
				out = append(out, v.AsMap())
			}
		}
	}
	// record waits for a record of rule whose connection goes to dst:port,
	// probing again meanwhile.
	record := func(what, rule, disposition, dst string, port float64, probeAgain func()) map[string]any {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for {
			for _, r := range read(rule, disposition) {
				c, _ := r["connection"].(map[string]any)
				if c["dest_ip"] == dst && c["dest_port"] == port {
					return r
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: no %s record of %s to %s:%v\n%s", what, disposition, rule, dst, port, state())
			}
			probeAgain()
			time.Sleep(3 * time.Second)
		}
	}
	nodeOf := func(r map[string]any) string {
		inst, _ := r["instance"].(map[string]any)
		s, _ := inst["vm_name"].(string)
		return s
	}
	r := record("the pod range's deny", n("deny-pods"), "DENIED", p1IP, 8080, func() { open("p0", p1IP, "8080") })
	if nodeOf(r) != nodes[1] || r["rule_details"].(map[string]any)["direction"] != "INGRESS" {
		t.Errorf("the pod range's deny's record (want the instance %s): %v", nodes[1], r)
	}
	if open("p0", "203.0.113.10", "443") {
		t.Errorf("a pod reached 203.0.113.10:443")
	}
	r = record("the egress deny", n("deny-out"), "DENIED", "203.0.113.10", 443, func() { open("p0", "203.0.113.10", "443") })
	if c := r["connection"].(map[string]any); nodeOf(r) != nodes[0] || !strings.HasPrefix(fmt.Sprint(c["src_ip"]), strings.Split(podRange, ".")[0]+".") {
		t.Errorf("the egress deny's record (want the instance %s, a pod's source): %v", nodes[0], r)
	}
	r = record("the -vms rule's logging", prefix+"-vms", "ALLOWED", p1IP, 8081, func() { open("vm", p1IP, "8081") })
	if nodeOf(r) != nodes[1] {
		t.Errorf("the -vms rule's record (want the instance %s): %v", nodes[1], r)
	}
	if t.Failed() {
		t.Log(state())
	}

	// Deleting the cluster removes GKE's rules.
	op, err := cg.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, cg, p, zone, op)
	clusterGone = true
	if left := auto(); len(left) != 0 {
		t.Errorf("GKE's rules after the cluster's deletion: %v", left)
	}
}
