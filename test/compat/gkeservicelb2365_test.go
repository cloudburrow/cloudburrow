//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// TestGKELoadBalancerServices2365 (#2365, round 4): with the official Go
// clients and kubectl, a Kubernetes Engine cluster of two nodes, a VM in
// its subnet and three LoadBalancer Services of one Deployment:
//   - an external one (a target pool based passthrough Network Load
//     Balancer, GKE's default before 1.37), an external one with
//     cloud.google.com/l4-rbs (backend service based, on port 81: both
//     external ones' ephemeral address is 127.0.0.1 here, so on one port
//     each one's allow rule would admit the other's, docs/gaps.md) and an
//     internal one
//     (networking.gke.io/load-balancer-type: Internal; GKE subsetting's
//     k8s2- names on 1.36 and later, cloud-provider's before);
//   - each gets its forwarding rule, backend, health check and firewall
//     rules in Compute Engine under GKE's names, and its address in the
//     Service's status, with GKE's finalizer on the Service;
//   - this machine reaches the pods through the external ones (at each
//     forwarding rule's listener), the VM through the internal one's
//     address;
//   - loadBalancerSourceRanges becomes the allow rule's sources: a range
//     without the client closes its connection (deny), and the range back
//     opens it (allow);
//   - deleting the Services removes every resource they made.
//
// covers: compute.forwardingRules.list, compute.firewalls.list, compute.targetPools.get, compute.regionBackendServices.get
func TestGKELoadBalancerServices2365(t *testing.T) {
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
	n := func(s string) string { return fmt.Sprintf("glb-%s-%d", s, sfx) }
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
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = frs.Close() })
	pools, _ := computeapi.NewTargetPoolsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = pools.Close() })
	rbs, _ := computeapi.NewRegionBackendServicesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = rbs.Close() })

	const cidr = "10.68.0.0/24"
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
	subsetting := gkeMinorAtLeast(cluster.GetCurrentMasterVersion(), 36)
	nodeTag := "gke-" + cname + "-" + cluster.GetId()[:8] + "-node"

	kc := gkeKubeconfig(t, cluster)
	apply := func(yaml string) {
		t.Helper()
		if out, err := kubectlRun(kc, yaml, time.Minute, "apply", "-f", "-"); err != nil {
			t.Fatalf("kubectl apply: %v\n%s", err, out)
		}
	}
	apply(`apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  replicas: 2
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      terminationGracePeriodSeconds: 1
      containers:
      - name: c
        image: "busybox:1.36"
        command: ["sh", "-c", "mkdir -p /w && echo hello-from-web > /w/index.html && httpd -f -p 8080 -h /w"]
---
apiVersion: v1
kind: Service
metadata: {name: ext}
spec: {type: LoadBalancer, selector: {app: web}, ports: [{port: 80, targetPort: 8080}]}
---
apiVersion: v1
kind: Service
metadata: {name: rbs, annotations: {cloud.google.com/l4-rbs: enabled}}
spec: {type: LoadBalancer, selector: {app: web}, ports: [{port: 81, targetPort: 8080}]}
---
apiVersion: v1
kind: Service
metadata: {name: int, annotations: {networking.gke.io/load-balancer-type: Internal}}
spec: {type: LoadBalancer, selector: {app: web}, ports: [{port: 80, targetPort: 8080}]}
`)
	// Each Service's address in its status, and its finalizer.
	svcIP := func(name string) string {
		t.Helper()
		deadline := time.Now().Add(4 * time.Minute)
		for {
			ip, _ := kubectlRun(kc, "", time.Minute, "get", "service", name, "-o", "jsonpath={.status.loadBalancer.ingress[0].ip}")
			if ip = strings.TrimSpace(ip); ip != "" {
				return ip
			}
			if time.Now().After(deadline) {
				out, _ := kubectlRun(kc, "", time.Minute, "get", "service", name, "-o", "yaml")
				t.Fatalf("Service %s has no load balancer address:\n%s", name, out)
			}
			time.Sleep(3 * time.Second)
		}
	}
	uid := func(name string) string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "service", name, "-o", "jsonpath={.metadata.uid}")
		return strings.TrimSpace(out)
	}
	finalizers := func(name string) string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "service", name, "-o", "jsonpath={.metadata.finalizers}")
		return out
	}
	extIP, rbsIP, intIP := svcIP("ext"), svcIP("rbs"), svcIP("int")
	if extIP != "127.0.0.1" || rbsIP != "127.0.0.1" || !strings.HasPrefix(intIP, "10.68.0.") {
		t.Fatalf("addresses: ext %s, rbs %s, int %s", extIP, rbsIP, intIP)
	}
	if f := finalizers("ext"); !strings.Contains(f, "service.kubernetes.io/load-balancer-cleanup") {
		t.Errorf("ext's finalizers %s", f)
	}
	if f := finalizers("rbs"); !strings.Contains(f, "gke.networking.io/l4-netlb-v2") {
		t.Errorf("rbs's finalizers %s", f)
	}

	// The Compute Engine resources, with GKE's names.
	legacy := func(name string) string { return ("a" + strings.ReplaceAll(uid(name), "-", ""))[:32] }
	extLB := legacy("ext")
	k8s2 := func(svc string) *regexp.Regexp {
		return regexp.MustCompile(`^k8s2-tcp-[0-9a-z]{8}-default-` + svc + `-[0-9a-z]{8}$`)
	}
	rules := map[string]*computepb.ForwardingRule{}
	it := frs.List(ctx, &computepb.ListForwardingRulesRequest{Project: p, Region: region})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("forwardingRules.list: %v", err)
		}
		rules[r.GetName()] = r
	}
	find := func(re *regexp.Regexp) *computepb.ForwardingRule {
		for name, r := range rules {
			if re.MatchString(name) {
				return r
			}
		}
		return nil
	}
	extRule := rules[extLB]
	rbsRule := find(k8s2("rbs"))
	intRule := find(k8s2("int"))
	if !subsetting {
		intRule = rules[legacy("int")]
	}
	if extRule == nil || rbsRule == nil || intRule == nil {
		var names []string
		for k := range rules {
			names = append(names, k)
		}
		t.Fatalf("forwarding rules (ext %s, subsetting %v): %v", extLB, subsetting, names)
	}
	if extRule.GetPortRange() != "80-80" || extRule.GetLoadBalancingScheme() != "EXTERNAL" || !strings.HasSuffix(extRule.GetTarget(), "/targetPools/"+extLB) {
		t.Errorf("ext's rule: %v", extRule)
	}
	if intRule.GetLoadBalancingScheme() != "INTERNAL" || intRule.GetIPAddress() != intIP || strings.Join(intRule.GetPorts(), ",") != "80" {
		t.Errorf("int's rule: %v", intRule)
	}
	tp, err := pools.Get(ctx, &computepb.GetTargetPoolRequest{Project: p, Region: region, TargetPool: extLB})
	if err != nil || len(tp.GetInstances()) != 2 || len(tp.GetHealthChecks()) != 1 ||
		!strings.HasSuffix(tp.GetHealthChecks()[0], "/httpHealthChecks/k8s-"+cluster.GetId()+"-node") {
		t.Errorf("ext's target pool: %v %v", tp, err)
	}
	bs, err := rbs.Get(ctx, &computepb.GetRegionBackendServiceRequest{Project: p, Region: region, BackendService: lastSegment(rbsRule.GetBackendService())})
	if err != nil || bs.GetLoadBalancingScheme() != "EXTERNAL" || len(bs.GetBackends()) == 0 ||
		!strings.Contains(bs.GetBackends()[0].GetGroup(), "/networkEndpointGroups/") {
		t.Errorf("rbs's backend service: %v %v", bs, err)
	}
	firewalls := func() map[string]*computepb.Firewall {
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
			if strings.HasPrefix(f.GetName(), "k8s") {
				out[f.GetName()] = f
			}
		}
	}
	fw := firewalls()
	allowOf := map[string]string{"ext": "k8s-fw-" + extLB, "rbs": lastSegment(rbsRule.GetBackendService())}
	if subsetting {
		allowOf["int"] = lastSegment(intRule.GetBackendService())
	} else {
		allowOf["int"] = "k8s-fw-" + legacy("int")
	}
	for svc, name := range allowOf {
		f := fw[name]
		ip := map[string]string{"ext": extIP, "rbs": rbsIP, "int": intIP}[svc]
		port := map[string]string{"ext": "80", "rbs": "81", "int": "80"}[svc]
		if f == nil || strings.Join(f.GetSourceRanges(), ",") != "0.0.0.0/0" || strings.Join(f.GetDestinationRanges(), ",") != ip ||
			strings.Join(f.GetTargetTags(), ",") != nodeTag || len(f.GetAllowed()) != 1 || strings.Join(f.GetAllowed()[0].GetPorts(), ",") != port {
			t.Errorf("%s's allow rule %s: %v", svc, name, f)
		}
	}
	for _, name := range []string{"k8s-fw-" + extLB + "-deny", allowOf["rbs"] + "-deny", "k8s-" + cluster.GetId() + "-node-http-hc"} {
		if fw[name] == nil {
			t.Errorf("no firewall rule %s", name)
		}
	}
	var fwNames []string
	for k := range fw {
		fwNames = append(fwNames, k)
	}
	sort.Strings(fwNames)
	t.Logf("GKE's firewall rules: %v", fwNames)

	// This machine through the external ones, the VM through the
	// internal one.
	hostGet := func(rule string) string {
		a := ruleAddress(t, addr, p, "regions/"+region+"/forwardingRules/"+rule)
		c, err := net.DialTimeout("tcp", a, 5*time.Second)
		if err != nil {
			return "dial: " + err.Error()
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(c, "GET / HTTP/1.0\r\n\r\n")
		b, _ := io.ReadAll(c)
		return string(b)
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
	vmGet := func(ip string) string {
		return run("printf 'GET / HTTP/1.0\\r\\n\\r\\n' | timeout 10 nc -w 5 " + ip + " 80 || true")
	}
	eventually := func(what string, get func() string, want bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			got := get()
			if strings.Contains(got, "hello-from-web") == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: got %q, want reached=%v", what, got, want)
			}
			time.Sleep(3 * time.Second)
		}
	}
	eventually("this machine through ext", func() string { return hostGet(extLB) }, true)
	eventually("this machine through rbs", func() string { return hostGet(rbsRule.GetName()) }, true)
	eventually("the VM through int", func() string { return vmGet(intIP) }, true)

	// loadBalancerSourceRanges: the allow rule's sources. Without the
	// client the connection is closed; with it, open again.
	ranges := func(svc, r string) {
		t.Helper()
		if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", svc, "--type=merge", "-p",
			`{"spec":{"loadBalancerSourceRanges":["`+r+`"]}}`); err != nil {
			t.Fatalf("patch %s: %v\n%s", svc, err, out)
		}
	}
	ranges("ext", "203.0.113.0/24")
	ranges("int", "192.0.2.0/24")
	eventually("ext from outside its source ranges (deny)", func() string { return hostGet(extLB) }, false)
	eventually("int from outside its source ranges (deny)", func() string { return vmGet(intIP) }, false)
	if f := firewalls()[allowOf["ext"]]; strings.Join(f.GetSourceRanges(), ",") != "203.0.113.0/24" {
		t.Errorf("ext's allow rule after the patch: %v", f)
	}
	ranges("ext", "127.0.0.1/32")
	ranges("int", cidr)
	eventually("ext from inside its source ranges (allow)", func() string { return hostGet(extLB) }, true)
	eventually("int from inside its source ranges (allow)", func() string { return vmGet(intIP) }, true)

	// Deleting the Services deletes what they made, and the Services.
	if out, err := kubectlRun(kc, "", 3*time.Minute, "delete", "service", "ext", "rbs", "int", "--wait=true"); err != nil {
		t.Fatalf("deleting the Services: %v\n%s", err, out)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		var left []string
		it := frs.List(ctx, &computepb.ListForwardingRulesRequest{Project: p, Region: region})
		for {
			r, err := it.Next()
			if err != nil {
				break
			}
			if r.GetName() == extLB || strings.HasPrefix(r.GetName(), "k8s2-") || r.GetName() == intRule.GetName() {
				left = append(left, r.GetName())
			}
		}
		for k := range firewalls() {
			left = append(left, k)
		}
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the Services' deletion: %v", left)
		}
		time.Sleep(3 * time.Second)
	}
}

// gkeMinorAtLeast is whether version (1.MINOR.PATCH-gke.N) is 1.minor or
// later.
func gkeMinorAtLeast(version string, minor int) bool {
	var major, m int
	if _, err := fmt.Sscanf(version, "%d.%d", &major, &m); err != nil {
		return false
	}
	return major > 1 || m >= minor
}
