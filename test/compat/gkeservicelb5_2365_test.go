//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"github.com/cloudburrow/cloudburrow/test/sampleimage"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// gkeEchoImage answers its client's address: netexec's /clientip over
// HTTP on 8080 and "clientip" over UDP on 8081 (Kubernetes' e2e test
// image), pinned: the gke node-image group a harness behind an egress
// block imports holds it (test/sampleimage.OnDemandGroups).
const gkeEchoImage = sampleimage.Agnhost

// gkeEchoDeployment is a Deployment of gkeEchoImage.
func gkeEchoDeployment(replicas int) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata: {name: echo}
spec:
  replicas: %d
  selector: {matchLabels: {app: echo}}
  template:
    metadata: {labels: {app: echo}}
    spec:
      terminationGracePeriodSeconds: 1
      containers:
      - name: c
        image: %q
        args: ["netexec", "--http-port=8080", "--udp-port=8081"]
        readinessProbe: {httpGet: {path: /hostname, port: 8080}, periodSeconds: 2}
`, replicas, gkeEchoImage)
}

// gkeLBTestBed is a VPC network with a subnet, a VM on it reached over
// SSH, and the Compute Engine clients.
type gkeLBTestBed struct {
	t                *testing.T
	ctx              context.Context
	addr, project    string
	net, sub, netRel string
	frs              *computeapi.ForwardingRulesClient
	rbs              *computeapi.RegionBackendServicesClient
	fws              *computeapi.FirewallsClient
	insts            *computeapi.InstancesClient
	signer           ssh.Signer
	vm, zone, region string
}

func newGKELBTestBed(t *testing.T, h *Harness, ctx context.Context, prefix, cidr string) *gkeLBTestBed {
	t.Helper()
	opts := computeOpts(t, h)
	b := &gkeLBTestBed{t: t, ctx: ctx, addr: h.Endpoint(EnvCompute), project: h.Project(), zone: "us-central1-a", region: "us-central1"}
	sfx := time.Now().UnixNano() % 1e6
	b.net, b.sub, b.vm = fmt.Sprintf("%s-net-%d", prefix, sfx), fmt.Sprintf("%s-sub-%d", prefix, sfx), fmt.Sprintf("%s-vm-%d", prefix, sfx)
	b.netRel = "projects/" + b.project + "/global/networks/" + b.net
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	b.fws, _ = computeapi.NewFirewallsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = b.fws.Close() })
	b.insts, _ = computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = b.insts.Close() })
	b.frs, _ = computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = b.frs.Close() })
	b.rbs, _ = computeapi.NewRegionBackendServicesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = b.rbs.Close() })
	b.wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: b.project, NetworkResource: &computepb.Network{
		Name: proto.String(b.net), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: b.project, Network: b.net})
	})
	b.wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: b.project, Region: b.region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(b.sub), IpCidrRange: proto.String(cidr), Network: proto.String(b.netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: b.project, Region: b.region, Subnetwork: b.sub})
	})
	return b
}

func (b *gkeLBTestBed) wait(what string) func(*computeapi.Operation, error) {
	return func(op *computeapi.Operation, err error) {
		b.t.Helper()
		if err != nil {
			b.t.Fatalf("%s: %v", what, err)
		}
		if err := op.Wait(b.ctx); err != nil {
			b.t.Fatalf("%s: %v", what, err)
		}
	}
}

// newSSHKey makes the bed's SSH key and returns its ssh-keys line.
func (b *gkeLBTestBed) newSSHKey() string {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	b.signer, _ = ssh.NewSignerFromKey(priv)
	return "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
}

// makeVM makes the VM on the subnet.
func (b *gkeLBTestBed) makeVM() error {
	keyLine := b.newSSHKey()
	b.t.Cleanup(func() {
		if op, err := b.insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: b.project, Zone: b.zone, Instance: b.vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	o, err := b.insts.Insert(b.ctx, &computepb.InsertInstanceRequest{Project: b.project, Zone: b.zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(b.vm),
		MachineType: proto.String("zones/" + b.zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String("projects/" + b.project + "/regions/" + b.region + "/subnetworks/" + b.sub)}},
		Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
	}})
	if err == nil {
		err = o.Wait(b.ctx)
	}
	return err
}

// vmIP is the VM's internal address.
func (b *gkeLBTestBed) vmIP() string {
	b.t.Helper()
	inst, err := b.insts.Get(b.ctx, &computepb.GetInstanceRequest{Project: b.project, Zone: b.zone, Instance: b.vm})
	if err != nil || len(inst.GetNetworkInterfaces()) == 0 {
		b.t.Fatalf("the VM: %v %v", inst, err)
	}
	return inst.GetNetworkInterfaces()[0].GetNetworkIP()
}

// run runs cmd on the VM over SSH.
func (b *gkeLBTestBed) run(cmd string) string {
	b.t.Helper()
	sshAddr := vmSSHAddress(b.t, b.addr, b.project, b.zone, b.vm)
	var out string
	deadline := time.Now().Add(3 * time.Minute)
	for {
		c, err := ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(b.signer)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
		if err == nil {
			s, err2 := c.NewSession()
			if err2 == nil {
				bs, err3 := s.CombinedOutput(cmd)
				out, err = string(bs), err3
			} else {
				err = err2
			}
			c.Close()
			if err == nil {
				return out
			}
		}
		if time.Now().After(deadline) {
			b.t.Fatalf("ssh %s %q: %v: %s", b.vm, cmd, err, out)
		}
		time.Sleep(2 * time.Second)
	}
}

// rules are the region's forwarding rules by name.
func (b *gkeLBTestBed) rules() map[string]*computepb.ForwardingRule {
	b.t.Helper()
	out := map[string]*computepb.ForwardingRule{}
	it := b.frs.List(b.ctx, &computepb.ListForwardingRulesRequest{Project: b.project, Region: b.region})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			b.t.Fatalf("forwardingRules.list: %v", err)
		}
		out[r.GetName()] = r
	}
}

// ruleOf is the forwarding rule whose address is ip.
func (b *gkeLBTestBed) ruleOf(ip string) *computepb.ForwardingRule {
	b.t.Helper()
	for _, r := range b.rules() {
		if r.GetIPAddress() == ip {
			return r
		}
	}
	b.t.Fatalf("no forwarding rule has the address %s", ip)
	return nil
}

// lb5Eventually retries get until it holds want.
func lb5Eventually(t *testing.T, what string, get func() string, want func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		got := get()
		if want(got) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: got %q", what, got)
		}
		time.Sleep(3 * time.Second)
	}
}

// lb5ClientHost is the host of netexec's /clientip answer (HOST:PORT), ""
// for anything else.
func lb5ClientHost(s string) string {
	m := regexp.MustCompile(`(\d+\.\d+\.\d+\.\d+):\d+`).FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return m[1]
}

// lb5HostTCP sends an HTTP GET for path to addr from this machine and returns
// the body.
func lb5HostTCP(addr, path string) string {
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return "dial: " + err.Error()
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.WriteString(c, "GET "+path+" HTTP/1.0\r\n\r\n")
	b, _ := io.ReadAll(c)
	return string(b)
}

// lb5HostUDP sends msg to addr from this machine and returns the answer.
func lb5HostUDP(addr, msg string) string {
	c, err := net.Dial("udp", addr)
	if err != nil {
		return "dial: " + err.Error()
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(c, msg); err != nil {
		return err.Error()
	}
	buf := make([]byte, 1024)
	n, _ := c.Read(buf)
	return string(buf[:n])
}

// TestGKELoadBalancerClientsUDPAndMixed2365 (#2365, round 5): with the
// official Go clients and kubectl, a cluster of two nodes, a VM on its
// subnet and LoadBalancer Services of an echo Deployment (netexec, which
// answers its client's address):
//   - an internal externalTrafficPolicy Local Service: the pods see the
//     VM's own address as the client, as Google's passthrough load
//     balancer keeps it; a Cluster one: they see a node's, as kube-proxy
//     masquerades it;
//   - an internal UDP Service: the VM's datagrams reach the pods (from the
//     VM's address) and the answers come back;
//   - an internal mixed-protocol Service (TCP and UDP on one port): one
//     L3_DEFAULT forwarding rule for every port, an UNSPECIFIED backend
//     service, an allow rule of both protocols; the VM reaches it over
//     both;
//   - two external Services on port 80 (a target pool based one closed to
//     this machine by loadBalancerSourceRanges, a backend service based
//     mixed-protocol one open): each has an address of its own, so the
//     closed one stays closed while the open one carries TCP and UDP.
//
// covers: compute.forwardingRules.list, compute.regionBackendServices.get, compute.firewalls.get
func TestGKELoadBalancerClientsUDPAndMixed2365(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	b := newGKELBTestBed(t, h, ctx, "glb5", "10.69.0.0/24")
	cname := fmt.Sprintf("glb5-c-%d", time.Now().UnixNano()%1e6)
	czone := "projects/" + b.project + "/locations/" + b.zone
	t.Cleanup(func() {
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cname}); err == nil {
			gkeWait(t, cg, b.project, b.zone, op)
		}
	})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := b.makeVM(); err != nil {
			t.Errorf("the VM: %v", err)
		}
	}()
	var cluster *containerpb.Cluster
	go func() {
		defer wg.Done()
		op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 2,
			Network: b.net, Subnetwork: b.sub,
			MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
		if err != nil {
			t.Errorf("CreateCluster: %v", err)
			return
		}
		gkeWait(t, cg, b.project, b.zone, op)
		if cluster, err = cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname}); err != nil {
			t.Errorf("GetCluster: %v", err)
		}
	}()
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	if !gkeMinorAtLeast(cluster.GetCurrentMasterVersion(), 36) {
		t.Skipf("mixed protocols need 1.36.2-gke.1498000; the cluster is %s", cluster.GetCurrentMasterVersion())
	}
	kc := gkeKubeconfig(t, cluster)
	if out, err := kubectlRun(kc, gkeEchoDeployment(2)+`---
apiVersion: v1
kind: Service
metadata: {name: loc, annotations: {networking.gke.io/load-balancer-type: Internal}}
spec: {type: LoadBalancer, externalTrafficPolicy: Local, selector: {app: echo}, ports: [{port: 80, targetPort: 8080}]}
---
apiVersion: v1
kind: Service
metadata: {name: clu, annotations: {networking.gke.io/load-balancer-type: Internal}}
spec: {type: LoadBalancer, selector: {app: echo}, ports: [{port: 81, targetPort: 8080}]}
---
apiVersion: v1
kind: Service
metadata: {name: dns, annotations: {networking.gke.io/load-balancer-type: Internal}}
spec: {type: LoadBalancer, externalTrafficPolicy: Local, selector: {app: echo}, ports: [{name: u, protocol: UDP, port: 53, targetPort: 8081}]}
---
apiVersion: v1
kind: Service
metadata: {name: mix}
spec:
  type: LoadBalancer
  loadBalancerClass: networking.gke.io/l4-regional-internal
  selector: {app: echo}
  ports: [{name: t, protocol: TCP, port: 80, targetPort: 8080}, {name: u, protocol: UDP, port: 80, targetPort: 8081}]
---
apiVersion: v1
kind: Service
metadata: {name: ea}
spec: {type: LoadBalancer, selector: {app: echo}, loadBalancerSourceRanges: ["192.0.2.0/24"], ports: [{port: 80, targetPort: 8080}]}
---
apiVersion: v1
kind: Service
metadata: {name: eb, annotations: {cloud.google.com/l4-rbs: enabled}}
spec:
  type: LoadBalancer
  selector: {app: echo}
  ports: [{name: t, protocol: TCP, port: 80, targetPort: 8080}, {name: u, protocol: UDP, port: 80, targetPort: 8081}]
`, time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	if out, err := kubectlRun(kc, "", 4*time.Minute, "rollout", "status", "deployment/echo", "--timeout=4m"); err != nil {
		t.Fatalf("the echo Deployment: %v\n%s", err, out)
	}
	locIP, cluIP, dnsIP, mixIP := gkeServiceAddress(t, kc, "loc"), gkeServiceAddress(t, kc, "clu"), gkeServiceAddress(t, kc, "dns"), gkeServiceAddress(t, kc, "mix")
	eaIP, ebIP := gkeServiceAddress(t, kc, "ea"), gkeServiceAddress(t, kc, "eb")
	vmIP := b.vmIP()
	t.Logf("VM %s; loc %s clu %s dns %s mix %s ea %s eb %s", vmIP, locIP, cluIP, dnsIP, mixIP, eaIP, ebIP)

	// The pods see the client: the VM's own address through a Local
	// Service, a node's through a Cluster one.
	vmHTTP := func(ip, port, path string) func() string {
		return func() string {
			return b.run("printf 'GET " + path + " HTTP/1.0\\r\\n\\r\\n' | timeout 10 nc -w 5 " + ip + " " + port + " || true")
		}
	}
	vmUDP := func(ip, port, msg string) func() string {
		return func() string {
			return b.run("printf '" + msg + "' | timeout 5 nc -u -w 2 " + ip + " " + port + " || true")
		}
	}
	lb5Eventually(t, "the VM's address through the Local Service", vmHTTP(locIP, "80", "/clientip"), func(s string) bool { return lb5ClientHost(s) == vmIP })
	got := lb5Eventually(t, "a node's address through the Cluster Service", vmHTTP(cluIP, "81", "/clientip"), func(s string) bool { return lb5ClientHost(s) != "" })
	if lb5ClientHost(got) == vmIP {
		t.Errorf("a Cluster Service's pods saw the client %s: kube-proxy masquerades it", vmIP)
	}
	// UDP, from the VM's address.
	lb5Eventually(t, "UDP through the internal Service", vmUDP(dnsIP, "53", "clientip"), func(s string) bool { return lb5ClientHost(s) == vmIP })

	// The mixed-protocol Service: one L3_DEFAULT rule, both protocols.
	mix := b.ruleOf(mixIP)
	if mix.GetIPProtocol() != "L3_DEFAULT" || !mix.GetAllPorts() || !strings.HasPrefix(mix.GetName(), "k8s2-l3-") || mix.GetLoadBalancingScheme() != "INTERNAL" {
		t.Errorf("mix's rule: %v", mix)
	}
	bs, err := b.rbs.Get(ctx, &computepb.GetRegionBackendServiceRequest{Project: b.project, Region: b.region, BackendService: lastSegment(mix.GetBackendService())})
	if err != nil || bs.GetProtocol() != "UNSPECIFIED" {
		t.Errorf("mix's backend service: %v %v", bs, err)
	}
	fw, err := b.fws.Get(ctx, &computepb.GetFirewallRequest{Project: b.project, Firewall: lastSegment(mix.GetBackendService())})
	if err != nil || len(fw.GetAllowed()) != 2 || fw.GetAllowed()[0].GetIPProtocol() != "tcp" || fw.GetAllowed()[1].GetIPProtocol() != "udp" ||
		strings.Join(fw.GetDestinationRanges(), ",") != mixIP {
		t.Errorf("mix's allow rule: %v %v", fw, err)
	}
	lb5Eventually(t, "TCP through the mixed-protocol Service", vmHTTP(mixIP, "80", "/hostname"), func(s string) bool { return strings.Contains(s, "echo-") })
	lb5Eventually(t, "UDP through the mixed-protocol Service", vmUDP(mixIP, "80", "hostname"), func(s string) bool { return strings.Contains(s, "echo-") })

	// Two external Services on port 80, each at an address of its own.
	pool := regexp.MustCompile(`^203\.0\.113\.\d+$`)
	if eaIP == ebIP || !pool.MatchString(eaIP) || !pool.MatchString(ebIP) {
		t.Fatalf("the external Services' addresses: ea %s, eb %s", eaIP, ebIP)
	}
	ea, eb := b.ruleOf(eaIP), b.ruleOf(ebIP)
	if eb.GetIPProtocol() != "L3_DEFAULT" || eb.GetLoadBalancingScheme() != "EXTERNAL" {
		t.Errorf("eb's rule: %v", eb)
	}
	eaAt := ruleAddress(t, b.addr, b.project, "regions/"+b.region+"/forwardingRules/"+ea.GetName())
	ebAt := ruleAddress(t, b.addr, b.project, "regions/"+b.region+"/forwardingRules/"+eb.GetName())
	lb5Eventually(t, "this machine through eb over TCP", func() string { return lb5HostTCP(ebAt, "/hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })
	lb5Eventually(t, "this machine through eb over UDP", func() string { return lb5HostUDP(ebAt, "hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })
	// ea's allow rule (192.0.2.0/24 to ea's address) and eb's (anywhere
	// to eb's) do not cross: ea stays closed.
	for range 3 {
		if got := lb5HostTCP(eaAt, "/hostname"); strings.Contains(got, "echo-") {
			t.Fatalf("ea, closed to this machine, answered %q", got)
		}
	}
}

// TestGKEInternalServiceFromAnotherCluster2365 (#2365, round 5): with the
// official Go clients and kubectl, two clusters on one network: a pod of
// the second reaches the first's internal externalTrafficPolicy Local
// Service at its address, and the first's pods see the pod's own address
// as the client, as a VPC-native pod's address is kept on Google; the
// second cluster's nodes' egress firewall decides it (a deny to the
// Service's address closes it, and deleting the deny opens it again).
//
// covers: compute.firewalls.insert, compute.firewalls.delete
func TestGKEInternalServiceFromAnotherCluster2365(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute)
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	b := newGKELBTestBed(t, h, ctx, "glbx", "10.70.0.0/24")
	sfx := time.Now().UnixNano() % 1e6
	czone := "projects/" + b.project + "/locations/" + b.zone
	names := []string{fmt.Sprintf("glbx-a-%d", sfx), fmt.Sprintf("glbx-b-%d", sfx)}
	clusters := make([]*containerpb.Cluster, 2)
	var wg sync.WaitGroup
	for i, name := range names {
		t.Cleanup(func() {
			if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + name}); err == nil {
				gkeWait(t, cg, b.project, b.zone, op)
			}
		})
		wg.Add(1)
		go func() {
			defer wg.Done()
			op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: name, InitialNodeCount: 1,
				Network: b.net, Subnetwork: b.sub,
				MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
			if err != nil {
				t.Errorf("CreateCluster %s: %v", name, err)
				return
			}
			gkeWait(t, cg, b.project, b.zone, op)
			if clusters[i], err = cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + name}); err != nil {
				t.Errorf("GetCluster %s: %v", name, err)
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	ka, kb := gkeKubeconfig(t, clusters[0]), gkeKubeconfig(t, clusters[1])
	if out, err := kubectlRun(ka, gkeEchoDeployment(1)+`---
apiVersion: v1
kind: Service
metadata: {name: loc, annotations: {networking.gke.io/load-balancer-type: Internal}}
spec: {type: LoadBalancer, externalTrafficPolicy: Local, selector: {app: echo}, ports: [{port: 80, targetPort: 8080}]}
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply (a): %v\n%s", err, out)
	}
	if out, err := kubectlRun(kb, `apiVersion: v1
kind: Pod
metadata: {name: client}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sleep", "100000"]}]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply (b): %v\n%s", err, out)
	}
	for _, k := range []struct{ kc, what string }{{ka, "deployment/echo"}, {kb, "pod/client"}} {
		args := []string{"rollout", "status", k.what, "--timeout=4m"}
		if strings.HasPrefix(k.what, "pod/") {
			args = []string{"wait", "--for=condition=Ready", k.what, "--timeout=4m"}
		}
		if out, err := kubectlRun(k.kc, "", 5*time.Minute, args...); err != nil {
			t.Fatalf("%s: %v\n%s", k.what, err, out)
		}
	}
	vip := gkeServiceAddress(t, ka, "loc")
	podIP, _ := kubectlRun(kb, "", time.Minute, "get", "pod", "client", "-o", "jsonpath={.status.podIP}")
	podIP = strings.TrimSpace(podIP)
	get := func() string {
		out, _ := kubectlRun(kb, "", time.Minute, "exec", "client", "--", "wget", "-qO-", "-T", "5", "http://"+vip+"/clientip")
		return out
	}
	lb5Eventually(t, "the other cluster's pod through the internal Service, as itself", get, func(s string) bool { return lb5ClientHost(s) == podIP })

	// The second cluster's nodes' egress rules decide it.
	tagB := "gke-" + names[1] + "-" + clusters[1].GetId()[:8] + "-node"
	deny := "glbx-deny-" + fmt.Sprint(sfx)
	b.wait("the egress deny")(b.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: b.project, FirewallResource: &computepb.Firewall{
		Name: proto.String(deny), Network: proto.String(b.netRel), Direction: proto.String("EGRESS"), Priority: proto.Int32(900),
		TargetTags: []string{tagB}, DestinationRanges: []string{vip + "/32"}, Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp")}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return b.fws.Delete(c, &computepb.DeleteFirewallRequest{Project: b.project, Firewall: deny})
	})
	lb5Eventually(t, "the egress deny closes it", get, func(s string) bool { return lb5ClientHost(s) == "" })
	b.wait("deleting the deny")(b.fws.Delete(ctx, &computepb.DeleteFirewallRequest{Project: b.project, Firewall: deny}))
	lb5Eventually(t, "open again", get, func(s string) bool { return lb5ClientHost(s) == podIP })
}

// gkeMixedExternal is the echo Deployment and an external mixed-protocol
// Service of it, TCP and UDP on port 80, its load balancer chosen by
// spec.
func gkeMixedExternal(spec string) string {
	return gkeEchoDeployment(1) + `---
apiVersion: v1
kind: Service
metadata: {name: mix` + spec + `
  selector: {app: echo}
  ports: [{name: t, protocol: TCP, port: 80, targetPort: 8080}, {name: u, protocol: UDP, port: 80, targetPort: 8081}]
`
}

// TestGcloudContainerMixedProtocolService2365 (#2365, round 5): gcloud
// makes a cluster; an external mixed-protocol Service made with kubectl
// (loadBalancerClass networking.gke.io/l4-regional-external) is seen
// through gcloud compute as GKE makes it: one k8s2-l3- forwarding rule
// (L3_DEFAULT, every port, an address of its own), an UNSPECIFIED backend
// service, an allow rule of tcp:80 and udp:80; this machine reaches the
// pods through it over TCP and UDP.
//
// covers: compute.forwardingRules.list, compute.regionBackendServices.get, compute.firewalls.get
func TestGcloudContainerMixedProtocolService2365(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h)
	computeOpts(t, h)
	addr := h.Endpoint(EnvCompute)
	shardEndpoint(h, "CLOUDBURROW_TEST_GKE_SERVICEUSAGE", EnvServiceUsage)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	gc := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name,
			"CLOUDSDK_CONTAINER_USE_CLIENT_CERTIFICATE=true", "KUBECONFIG="+filepath.Join(t.TempDir(), "kubeconfig"))
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, b)
		}
		return strings.TrimSpace(string(b))
	}
	const zone, region = "us-central1-c", "us-central1"
	cluster := fmt.Sprintf("gc-mix-%d", time.Now().UnixNano()%1e6)
	full := "projects/" + h.Project() + "/locations/" + zone + "/clusters/" + cluster
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: full}); err == nil {
			gkeWait(t, g, h.Project(), zone, op)
		}
	})
	gc("container", "clusters", "create", cluster, "--zone", zone, "--num-nodes", "1", "--issue-client-certificate")
	c, err := g.GetCluster(context.Background(), &containerpb.GetClusterRequest{Name: full})
	if err != nil {
		t.Fatal(err)
	}
	if !gkeMinorAtLeast(c.GetCurrentMasterVersion(), 36) {
		t.Skipf("mixed protocols need 1.36.2-gke.1498000; the cluster is %s", c.GetCurrentMasterVersion())
	}
	kc := gkeKubeconfig(t, c)
	if out, err := kubectlRun(kc, gkeMixedExternal("}\nspec:\n  type: LoadBalancer\n  loadBalancerClass: networking.gke.io/l4-regional-external"),
		time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	ip := gkeServiceAddress(t, kc, "mix")
	rules := gc("compute", "forwarding-rules", "list", "--regions", region, "--filter", "name~^k8s2-l3-.*-default-mix-",
		"--format=value(name,IPAddress,IPProtocol,allPorts,loadBalancingScheme,backendService.basename())")
	f := strings.Split(rules, "\t")
	if len(f) != 6 || f[1] != ip || !strings.HasPrefix(ip, "203.0.113.") || f[2] != "L3_DEFAULT" || f[3] != "True" || f[4] != "EXTERNAL" {
		t.Fatalf("forwarding-rules list: %q", rules)
	}
	if p := gc("compute", "backend-services", "describe", f[5], "--region", region, "--format=value(protocol)"); p != "UNSPECIFIED" {
		t.Errorf("backend-services describe: protocol %q", p)
	}
	if a := gc("compute", "firewall-rules", "describe", f[5], "--format=value(allowed[].map().firewall_rule().list())"); a != "tcp:80,udp:80" {
		t.Errorf("firewall-rules describe: allowed %q", a)
	}
	at := ruleAddress(t, addr, h.Project(), "regions/"+region+"/forwardingRules/"+f[0])
	lb5Eventually(t, "TCP through the Service", func() string { return lb5HostTCP(at, "/hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })
	lb5Eventually(t, "UDP through the Service", func() string { return lb5HostUDP(at, "hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })
	if out, err := kubectlRun(kc, "", 3*time.Minute, "delete", "service", "mix", "--wait=true"); err != nil {
		t.Fatalf("deleting the Service: %v\n%s", err, out)
	}
}

// TestTerraformContainerMixedProtocolService2365 (#2365, round 5):
// Terraform's google_container_cluster, an external mixed-protocol
// Service with cloud.google.com/l4-rbs made with kubectl (the kubernetes
// provider is not in the tools image), and the google provider's
// google_compute_forwarding_rule and google_compute_region_backend_service
// data sources reading its load balancer: L3_DEFAULT on every port at the
// Service's own address, an UNSPECIFIED backend service; this machine
// reaches it over TCP and UDP, and the plan stays clean.
func TestTerraformContainerMixedProtocolService2365(t *testing.T) {
	h := New(t)
	c, _ := gkeClients(t, h)
	computeOpts(t, h)
	addr := h.Endpoint(EnvCompute)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	name := fmt.Sprintf("tfmix-%d", time.Now().UnixNano()%1e6)
	const zone, region = "us-central1-a", "us-central1"
	clusterName := "projects/" + m.project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		if _, err := c.GetCluster(context.Background(), &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
			if op, err := c.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: clusterName}); err == nil {
				gkeWait(t, c, m.project, zone, op)
			}
		}
	})
	cluster := fmt.Sprintf(`
resource "google_container_cluster" "c" {
  project             = %q
  name                = %q
  location            = %q
  initial_node_count  = 1
  deletion_protection = false
  master_auth {
    client_certificate_config {
      issue_client_certificate = true
    }
  }
}
`, m.project, name, zone)
	m.write(cluster)
	m.must("init", "-input=false", "-no-color")
	m.apply()
	got, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName})
	if err != nil {
		t.Fatal(err)
	}
	if !gkeMinorAtLeast(got.GetCurrentMasterVersion(), 36) {
		t.Skipf("mixed protocols need 1.36.2-gke.1498000; the cluster is %s", got.GetCurrentMasterVersion())
	}
	kc := gkeKubeconfig(t, got)
	if out, err := kubectlRun(kc, gkeMixedExternal(", annotations: {cloud.google.com/l4-rbs: enabled}}\nspec:\n  type: LoadBalancer"),
		time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	ip := gkeServiceAddress(t, kc, "mix")
	rule := ""
	for _, line := range strings.Split(regionRuleNames(t, h, m.project, region), "\n") {
		if strings.HasPrefix(line, "k8s2-l3-") && strings.Contains(line, "-default-mix-") {
			rule = line
		}
	}
	if rule == "" {
		t.Fatalf("no k8s2-l3- rule of default/mix")
	}
	m.write(cluster + fmt.Sprintf(`
data "google_compute_forwarding_rule" "mix" {
  project = %[1]q
  region  = %[2]q
  name    = %[3]q
}
data "google_compute_region_backend_service" "mix" {
  project = %[1]q
  region  = %[2]q
  name    = basename(data.google_compute_forwarding_rule.mix.backend_service)
}
output "ip" { value = data.google_compute_forwarding_rule.mix.ip_address }
output "protocol" { value = data.google_compute_forwarding_rule.mix.ip_protocol }
output "all_ports" { value = tostring(data.google_compute_forwarding_rule.mix.all_ports) }
output "scheme" { value = data.google_compute_forwarding_rule.mix.load_balancing_scheme }
output "backend_protocol" { value = data.google_compute_region_backend_service.mix.protocol }
`, m.project, region, rule))
	m.apply()
	for k, want := range map[string]string{"ip": ip, "protocol": "L3_DEFAULT", "all_ports": "true", "scheme": "EXTERNAL", "backend_protocol": "UNSPECIFIED"} {
		if v := strings.TrimSpace(m.must("output", "-raw", k)); v != want {
			t.Errorf("output %s = %q, want %q", k, v, want)
		}
	}
	if !strings.HasPrefix(ip, "203.0.113.") {
		t.Errorf("the Service's address %s is not its own", ip)
	}
	at := ruleAddress(t, addr, m.project, "regions/"+region+"/forwardingRules/"+rule)
	lb5Eventually(t, "TCP through the Service", func() string { return lb5HostTCP(at, "/hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })
	lb5Eventually(t, "UDP through the Service", func() string { return lb5HostUDP(at, "hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })
	gkePlanClean(t, m)
	if out, err := kubectlRun(kc, "", 3*time.Minute, "delete", "service", "mix", "--wait=true"); err != nil {
		t.Fatalf("deleting the Service: %v\n%s", err, out)
	}
	m.write(cluster)
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
}
