//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/vpcaccess/apiv1/vpcaccesspb"
	"google.golang.org/protobuf/proto"
)

// covers: google.container.v1.ClusterManager/CreateCluster, compute.routers.getRouterStatus
//
// TestGKEPodsMasqueradeToAPublicSitePrefix2443 (#2443), the official
// compute/apiv1 and container/apiv1 clients: a VPC-native Kubernetes
// Engine cluster on a network with an HA VPN tunnel to an on-premises
// site whose LAN, 11.0.73.0/24, is outside GKE's default non-masquerade
// destinations. As GKE's IP masquerade agent does with its defaults
// (kubernetes-engine/docs/how-to/ip-masquerade-agent: destinations
// outside the non-masquerade list see the node's address), a pod reaching
// the site's host leaves from its node's address on the subnet, which the
// site's host sees, not the pod's own; the reply comes back over the
// tunnel.
func TestGKEPodsMasqueradeToAPublicSitePrefix2443(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	const lan, host = "11.0.73.0/24", "11.0.73.10"
	l, st := hybridSite(ctx, t, h, "ct-hm", "10.73.1.0/24", lan, "198.51.100.73", "169.254.73", 73)

	zone := l.region + "-a"
	czone := "projects/" + l.p + "/locations/" + zone
	cname := "hm-" + l.sfx
	t.Cleanup(func() {
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cname}); err == nil {
			gkeWait(t, cg, l.p, zone, op)
		}
	})
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		Network: l.network, Subnetwork: l.network,
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, l.p, zone, op)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, cluster)
	if out, err := kubectlRun(kc, `apiVersion: v1
kind: Pod
metadata: {name: cli}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sh", "-c", "sleep 100000"]}]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	waitPodRunning(t, kc, "cli")
	podIP, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "cli", "-o", "jsonpath={.status.podIP}")
	podIP = strings.TrimSpace(podIP)
	pod := func(cmd string) string {
		out, _ := kubectlRun(kc, "", time.Minute, "exec", "cli", "--", "sh", "-c", cmd)
		return out
	}
	// The pod reaches the site's public LAN over the tunnel, and back.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		out := pod("wget -q -T 5 -O - http://" + host + "/")
		if strings.Contains(out, "ONPREM-web") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pod reaches the site's host at %s: %q; the site: %s", host, out, l.siteJSON())
		}
		time.Sleep(3 * time.Second)
	}
	// The site's host sees the node's address on the subnet, not the pod's.
	if _, err := l.host(st, "web", "nohup sh -c 'nc -lkvn 9000 > /tmp/src9000 2>&1' >/dev/null 2>&1 &"); err != nil {
		t.Fatal(err)
	}
	_, subnet, _ := net.ParseCIDR(l.cidr)
	deadline = time.Now().Add(2 * time.Minute)
	for {
		pod("echo hi | nc -w 3 " + host + " 9000")
		out, _ := l.host(st, "web", "cat /tmp/src9000")
		if podIP != "" && strings.Contains(out, podIP) {
			t.Fatalf("the site's host saw the pod's own address %s (%q): %s is not a non-masquerade destination", podIP, out, lan)
		}
		if src := connectSource(out); src != nil && subnet.Contains(src) {
			t.Logf("the site's host saw %s, the node's address on %s (the pod is %s)", src, l.cidr, podIP)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the site's host saw %q, want an address of the node's subnet %s (the pod is %s)", out, l.cidr, podIP)
		}
		time.Sleep(3 * time.Second)
	}
}

// connectSource is the peer address in nc -v's "connect to ... from
// ADDR:PORT" (or "from [ADDR]:PORT") lines, the last one.
func connectSource(out string) net.IP {
	var ip net.IP
	for _, line := range strings.Split(out, "\n") {
		i := strings.Index(line, " from ")
		if i < 0 {
			continue
		}
		f := strings.Fields(line[i+6:])
		if len(f) == 0 {
			continue
		}
		a := strings.Trim(f[0], "[],")
		if j := strings.LastIndex(a, ":"); j > 0 && strings.Count(a, ":") == 1 {
			a = a[:j]
		}
		if p := net.ParseIP(strings.Trim(a, "[]")); p != nil {
			ip = p
		}
	}
	return ip
}

// covers: google.cloud.vpcaccess.v1.VpcAccessService/CreateConnector, google.cloud.run.v2.Services/CreateService, compute.routers.getRouterStatus
//
// TestRunAllTrafficAndAConnectorReachAPublicSitePrefix2443 (#2443), the
// official run/apiv2, vpcaccess/apiv1 and compute/apiv1 clients: a
// network with an HA VPN tunnel to an on-premises site whose LAN,
// 11.0.74.0/24, learned over the tunnel, is outside private-ranges-only's
// ranges. As on Google (run/docs/configuring/vpc-connectors: ALL_TRAFFIC
// routes "all packet destinations" through the VPC network;
// private-ranges-only routes any destination outside RFC 1918, RFC 6598
// and 199.36.153.4/30 and .8/30 "to the internet"):
//   - a service with Direct VPC egress and ALL_TRAFFIC reaches the site's
//     host over the tunnel;
//   - a service with a Serverless VPC Access connector (on a /28 subnet
//     of the network) and ALL_TRAFFIC reaches it too;
//   - a service with Direct VPC egress and PRIVATE_RANGES_ONLY does not.
func TestRunAllTrafficAndAConnectorReachAPublicSitePrefix2443(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	rc := runClient(t, h)
	va := vpcAccessClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	loadVPCProbe(ctx, t)
	const lan, host = "11.0.74.0/24", "11.0.74.10"
	l, _ := hybridSite(ctx, t, h, "ct-ha", "10.74.1.0/24", lan, "198.51.100.74", "169.254.74", 74)

	// The connector's /28 subnet, which Cloud Router advertises with the
	// rest (ALL_SUBNETS), so the site's replies come back to it.
	subs, err := computeapi.NewSubnetworksRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = subs.Close() })
	csub := l.network + "-conn"
	l.wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: l.p, Region: l.region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(csub), Network: proto.String(l.netRel()), IpCidrRange: proto.String("10.74.8.0/28")}}))
	parent := "projects/" + l.p + "/locations/" + l.region
	connID := "ct-ha-" + l.sfx
	t.Cleanup(func() {
		if op, err := va.DeleteConnector(context.Background(), &vpcaccesspb.DeleteConnectorRequest{Name: parent + "/connectors/" + connID}); err == nil {
			_ = op.Wait(context.Background())
		}
		if op, err := subs.Delete(context.Background(), &computepb.DeleteSubnetworkRequest{Project: l.p, Region: l.region, Subnetwork: csub}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	cop, err := va.CreateConnector(ctx, &vpcaccesspb.CreateConnectorRequest{Parent: parent, ConnectorId: connID,
		Connector: &vpcaccesspb.Connector{Subnet: &vpcaccesspb.Connector_Subnet{Name: csub}}})
	if err != nil {
		t.Fatalf("CreateConnector: %v", err)
	}
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatalf("CreateConnector: %v", err)
	}

	base := ingress(t)
	deploy := func(id string, v *runpb.VpcAccess) string {
		t.Helper()
		name := parent + "/services/" + id
		op, err := rc.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: id, Service: &runpb.Service{
			Template: &runpb.RevisionTemplate{VpcAccess: v, Scaling: &runpb.RevisionScaling{MinInstanceCount: 1},
				Containers: []*runpb.Container{{Image: vpcProbeImage}}}}})
		if err != nil {
			t.Fatalf("CreateService(%s): %v", id, err)
		}
		t.Cleanup(func() { _, _ = rc.DeleteService(context.Background(), &runpb.DeleteServiceRequest{Name: name}) })
		svc, err := op.Wait(ctx)
		if err != nil {
			t.Fatalf("waiting for %s: %v", id, err)
		}
		return hostOf(t, svc.GetUri())
	}
	probe := func(svc string) (int, string) {
		return httpGet(t, base, svc, "/?"+url.Values{"target": {host + ":80"}}.Encode())
	}
	reaches := func(what, svc string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Minute)
		for {
			code, body := probe(svc)
			if code == http.StatusOK && strings.Contains(body, "ONPREM-web") {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s to the site's public LAN: %d %s; the site: %s", what, code, body, l.siteJSON())
			}
			time.Sleep(3 * time.Second)
		}
	}
	direct := []*runpb.VpcAccess_NetworkInterface{{Network: l.network, Subnetwork: l.network}}
	reaches("Direct VPC egress with ALL_TRAFFIC", deploy("ct-ha-all-"+l.sfx, &runpb.VpcAccess{Egress: runpb.VpcAccess_ALL_TRAFFIC, NetworkInterfaces: direct}))
	reaches("a connector with ALL_TRAFFIC", deploy("ct-ha-conn-"+l.sfx, &runpb.VpcAccess{Egress: runpb.VpcAccess_ALL_TRAFFIC, Connector: connID}))
	priv := deploy("ct-ha-priv-"+l.sfx, &runpb.VpcAccess{Egress: runpb.VpcAccess_PRIVATE_RANGES_ONLY, NetworkInterfaces: direct})
	// The private-ranges-only service is up (it answers), and its
	// request to the public LAN goes to the internet, not the tunnel.
	for i := 0; i < 3; i++ {
		if code, body := probe(priv); strings.Contains(body, "ONPREM-") {
			t.Fatalf("PRIVATE_RANGES_ONLY reaches the site's public LAN over the tunnel: %d %s", code, body)
		}
		time.Sleep(3 * time.Second)
	}
}

// covers: google.cloud.vpcaccess.v1.VpcAccessService/CreateConnector, google.cloud.run.v2.Services/CreateService
//
// TestRunPrivateRangesOnlyDropsUncoveredPrivateDestinations2443 (#2443),
// the official run/apiv2 and vpcaccess/apiv1 clients. On Google,
// PRIVATE_RANGES_ONLY routes a packet through the VPC network "only if
// [its destination matches] RFC 1918, RFC 6598, 199.36.153.4/30 and
// 199.36.153.8/30" (run/docs/configuring/vpc-connectors), whether or not
// a route of the network covers it; one no route covers is dropped there.
// A host at 10.79.N.10 that the instance's kind nodes reach directly (a
// Docker network they are joined to for the test) stands for such an
// address outside the network: a service without VPC egress reaches it
// (the control: it is reachable from the node), while services with
// Direct VPC egress or a connector on the default network, whose routes
// do not cover it, do not: their packets go into the network and are
// dropped, not sent from the Cloud Run node.
func TestRunPrivateRangesOnlyDropsUncoveredPrivateDestinations2443(t *testing.T) {
	h := New(t)
	va := vpcAccessClient(t, h)
	rc := runClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	loadVPCProbe(ctx, t)
	cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	p := h.Project()
	const region = "us-central1"
	parent := "projects/" + p + "/locations/" + region
	n := time.Now().UnixNano() % 1e5
	sfx := fmt.Sprintf("%d", n)

	// The outside host: an --internal Docker network (no way out of the
	// machine), the probe image serving on it, and the kind nodes joined.
	docker := func(args ...string) (string, error) {
		b, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		return strings.TrimSpace(string(b)), err
	}
	netName := "cb-ct-pr-" + sfx
	var subnet, target string
	for i := int64(0); ; i++ {
		third := (n + i*37) % 250
		subnet = fmt.Sprintf("10.79.%d.0/24", third)
		target = fmt.Sprintf("10.79.%d.10", third)
		out, err := docker("network", "create", "--internal", "--subnet", subnet, "--label", "cloudburrow.dev/owned=true", netName)
		if err == nil {
			break
		}
		if i > 5 {
			t.Fatalf("docker network create: %v %s", err, out)
		}
	}
	t.Cleanup(func() { _, _ = exec.Command("docker", "network", "rm", netName).CombinedOutput() })
	nodesOut, err := docker("ps", "--filter", "label=io.x-k8s.kind.cluster="+cluster, "--format", "{{.Names}}")
	if err != nil || nodesOut == "" {
		t.Fatalf("the cluster %s's nodes: %v %s", cluster, err, nodesOut)
	}
	for _, node := range strings.Fields(nodesOut) {
		if out, err := docker("network", "connect", netName, node); err != nil {
			t.Fatalf("docker network connect %s: %v %s", node, err, out)
		}
		t.Cleanup(func() { _, _ = exec.Command("docker", "network", "disconnect", "-f", netName, node).CombinedOutput() })
	}
	srv := "cb-ct-pr-srv-" + sfx
	if out, err := docker("run", "-d", "--name", srv, "--label", "cloudburrow.dev/owned=true", "--network", netName, "--ip", target,
		"-e", "PORT=80", vpcProbeImage); err != nil {
		t.Fatalf("docker run: %v %s", err, out)
	}
	t.Cleanup(func() { _, _ = exec.Command("docker", "rm", "-f", "-v", srv).CombinedOutput() })

	connID := "ct-pr-" + sfx
	op, err := va.CreateConnector(ctx, &vpcaccesspb.CreateConnectorRequest{Parent: parent, ConnectorId: connID,
		Connector: &vpcaccesspb.Connector{Network: "default", IpCidrRange: "10.8.244.0/28"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := va.DeleteConnector(context.Background(), &vpcaccesspb.DeleteConnectorRequest{Name: parent + "/connectors/" + connID}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	base := ingress(t)
	deploy := func(id string, v *runpb.VpcAccess) string {
		t.Helper()
		name := parent + "/services/" + id
		op, err := rc.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: id, Service: &runpb.Service{
			Template: &runpb.RevisionTemplate{VpcAccess: v, Scaling: &runpb.RevisionScaling{MinInstanceCount: 1},
				Containers: []*runpb.Container{{Image: vpcProbeImage}}}}})
		if err != nil {
			t.Fatalf("CreateService(%s): %v", id, err)
		}
		t.Cleanup(func() { _, _ = rc.DeleteService(context.Background(), &runpb.DeleteServiceRequest{Name: name}) })
		svc, err := op.Wait(ctx)
		if err != nil {
			t.Fatalf("waiting for %s: %v", id, err)
		}
		return hostOf(t, svc.GetUri())
	}
	probe := func(svc string) (int, string) {
		return httpGet(t, base, svc, "/?"+url.Values{"target": {target + ":80"}}.Encode())
	}
	reached := func(body string) bool { return strings.Contains(body, "VPC PROBE: 200 VPC PROBE: give") }

	// The control: from the node, the host is reachable.
	none := deploy("ct-pr-none-"+sfx, nil)
	deadline := time.Now().Add(3 * time.Minute)
	for {
		code, body := probe(none)
		if code == http.StatusOK && reached(body) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a service without VPC egress reaches %s from the node: %d %s", target, code, body)
		}
		time.Sleep(3 * time.Second)
	}
	// With VPC egress the packets go into the network, which has no route
	// to 10.79.N.0/24: they are dropped. The nodes' routes follow a new
	// pod within seconds; the probe must then stay unreachable.
	for _, tc := range []struct {
		what string
		v    *runpb.VpcAccess
	}{
		{"Direct VPC egress", &runpb.VpcAccess{Egress: runpb.VpcAccess_PRIVATE_RANGES_ONLY,
			NetworkInterfaces: []*runpb.VpcAccess_NetworkInterface{{Network: "default", Subnetwork: "default"}}}},
		{"a connector", &runpb.VpcAccess{Egress: runpb.VpcAccess_PRIVATE_RANGES_ONLY, Connector: connID}},
	} {
		svc := deploy(fmt.Sprintf("ct-pr-%s-%s", map[bool]string{true: "conn", false: "direct"}[tc.v.GetConnector() != ""], sfx), tc.v)
		deadline := time.Now().Add(2 * time.Minute)
		misses := 0
		for misses < 4 {
			code, body := probe(svc)
			switch {
			case reached(body):
				misses = 0
			case code == http.StatusBadGateway && strings.Contains(body, "VPC PROBE:"):
				misses++ // the service answers; its request did not arrive
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s with PRIVATE_RANGES_ONLY: %s, outside every route of the network, is still reached from the Cloud Run node (last: %d %s)", tc.what, target, code, body)
			}
			time.Sleep(3 * time.Second)
		}
		if out, _ := docker("logs", "--tail", "1", srv); out != "" {
			t.Logf("the outside host's log: %s", out)
		}
	}
}
