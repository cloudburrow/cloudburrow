//go:build compat

package compat

import (
	"context"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// hybridSite (#2417) is an onPremLab with one HA VPN tunnel to an
// on-premises site whose LAN is lan, a host "web" at .10 serving
// ONPREM-web on port 80, and a BGP session over the tunnel; the network's
// firewall lets the LAN in. It returns once the session is up and the
// network has learned the LAN.
func hybridSite(ctx context.Context, t *testing.T, h *Harness, prefix, cidr, lan, public, inside string, n int) (*onPremLab, siteStatus) {
	t.Helper()
	// The site's host is the test's own destination for the kind block,
	// for the whole test (#2787); registered first, so it is written
	// after every later cleanup has run.
	expectSiteHost(t, strings.TrimSuffix(lan, ".0/24")+".10")
	l := newOnPremLab(ctx, t, h, prefix, cidr, uint32(64500+n), []string{public})
	l.wait(l.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: l.p, FirewallResource: &computepb.Firewall{
		Name: proto.String(l.network + "-allow"), Network: proto.String(l.netRel()), SourceRanges: []string{lan},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("all")}}}}))
	t.Cleanup(func() {
		if op, err := l.fws.Delete(context.Background(), &computepb.DeleteFirewallRequest{Project: l.p, Firewall: l.network + "-allow"}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	host := strings.TrimSuffix(lan, ".0/24") + ".10"
	l.site = onPremSiteFor(prefix+"-"+l.sfx, public, lan, l.ifIPs[0], "hy-secret", inside, 65000+n, 64500+n)
	l.site["hosts"] = []map[string]any{{"name": "web", "ip": host, "command": onPremWeb}}
	st := l.startSite()
	tn := l.network + "-0"
	l.tunnel(tn, 0, "hy-secret", nil)
	l.waitTunnel(tn, "ESTABLISHED", 4*time.Minute)
	l.bgp([]string{tn}, []string{inside}, uint32(65000+n))
	deadline := time.Now().Add(5 * time.Minute)
	for {
		rs, err := l.routers.GetRouterStatus(ctx, &computepb.GetRouterStatusRouterRequest{Project: l.p, Region: l.region, Router: l.network})
		if err != nil {
			t.Fatal(err)
		}
		learned := false
		for _, b := range rs.GetResult().GetBestRoutes() {
			learned = learned || (b.GetDestRange() == lan && b.GetNextHopVpnTunnel() != "")
		}
		if learned {
			return l, st
		}
		if time.Now().After(deadline) {
			// The Cloud Router's and the site's side of the link (main
			// run 47643502032, gke 2/26: both sessions Idle).
			t.Fatalf("the session with the site: %v; the site: %s%s", rs, l.siteJSON(), l.diagnose())
		}
		time.Sleep(5 * time.Second)
	}
}

// covers: compute.routers.listBgpRoutes, compute.routers.getRouterStatus, google.container.v1.ClusterManager/CreateCluster
//
// TestGKEPodsAndAnOnPremSiteOverHAVPN2417 (#2417), the official
// compute/apiv1 and container/apiv1 clients: a VPC-native Kubernetes
// Engine cluster on a network with an HA VPN tunnel to an on-premises
// site, as on Google, where the nodes follow the network's dynamic routes
// and Cloud Router advertises the pods' range by default:
//   - listBgpRoutes ADVERTISED lists the cluster's pod range
//     (clusterIpv4Cidr) beside the subnet, and the site learns it;
//   - a pod reaches the site's host, which sees the pod's own address
//     (192.168.0.0/16 is a default non-masquerade destination);
//   - the site's host reaches the pod at its address.
func TestGKEPodsAndAnOnPremSiteOverHAVPN2417(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	const lan = "192.168.95.0/24"
	l, st := hybridSite(ctx, t, h, "ct-hg", "10.95.1.0/24", lan, "198.51.100.95", "169.254.95", 95)

	zone := l.region + "-a"
	czone := "projects/" + l.p + "/locations/" + zone
	cname := "hg-" + l.sfx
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
	pods := cluster.GetClusterIpv4Cidr()
	if pods == "" || pods == "10.244.0.0/16" {
		t.Fatalf("the cluster's pods are not on the network: %q", pods)
	}

	// Cloud Router advertises the pods' range by default, and the site
	// learns it.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		it := l.routers.ListBgpRoutes(ctx, &computepb.ListBgpRoutesRoutersRequest{Project: l.p, Region: l.region, Router: l.network,
			Peer: proto.String("peer-" + l.network + "-0"), AddressFamily: proto.String("IPV4"), RouteType: proto.String("ADVERTISED")})
		var got []string
		for {
			r, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatalf("listBgpRoutes: %v", err)
			}
			got = append(got, r.GetDestination().GetPrefix())
		}
		s := " " + strings.Join(got, " ") + " "
		if strings.Contains(s, " "+pods+" ") && strings.Contains(s, " "+l.cidr+" ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("listBgpRoutes ADVERTISED: %v, want %s and %s", got, l.cidr, pods)
		}
		time.Sleep(5 * time.Second)
	}
	st = l.waitSite("the site learns the pods' range", 2*time.Minute, func(st siteStatus) bool {
		return len(st.Tunnels) == 1 && strings.Contains(" "+strings.Join(st.Tunnels[0].Learned, " ")+" ", " "+pods+" ")
	})

	kc := gkeKubeconfig(t, cluster)
	if out, err := kubectlRun(kc, `apiVersion: v1
kind: Pod
metadata: {name: srv}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sh", "-c", "echo POD-srv > /tmp/index.html; httpd -p 8080 -h /tmp; sleep 100000"]}]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	waitPodRunning(t, kc, "srv")
	podIP, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "srv", "-o", "jsonpath={.status.podIP}")
	podIP = strings.TrimSpace(podIP)
	host := "192.168.95.10"
	pod := func(cmd string) string {
		out, _ := kubectlRun(kc, "", time.Minute, "exec", "srv", "--", "sh", "-c", cmd)
		return out
	}
	podEventually := func(what, cmd, want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			out := pod(cmd)
			if strings.Contains(out, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %q gave %q, want %q; the site: %s", what, cmd, out, want, l.siteJSON())
			}
			time.Sleep(3 * time.Second)
		}
	}
	podEventually("the pod reaches the site's host", "wget -q -T 5 -O - http://"+host+"/", "ONPREM-web")
	// The site's host sees the pod's own address.
	if _, err := l.host(st, "web", "nohup sh -c 'nc -lkvn 9000 > /tmp/src9000 2>&1' >/dev/null 2>&1 &"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Minute)
	for {
		pod("echo hi | nc -w 3 " + host + " 9000")
		out, _ := l.host(st, "web", "cat /tmp/src9000")
		if strings.Contains(out, podIP) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the site's host saw %q, want the pod's address %s", out, podIP)
		}
		time.Sleep(3 * time.Second)
	}
	l.hostEventually(st, "the site's host reaches the pod", "web", "curl -s -m 5 http://"+podIP+":8080/", "POD-srv")
}

// covers: google.cloud.run.v2.Services/CreateService, compute.routers.getRouterStatus
//
// TestRunDirectVPCEgressReachesAnOnPremSite2417 (#2417), the official
// run/apiv2 and compute/apiv1 clients: a Cloud Run service with Direct
// VPC egress (private-ranges-only, the default) on a network with an HA
// VPN tunnel to an on-premises site reaches the site's host, its request
// following the network's dynamic route over the tunnel, as on Google,
// and the reply coming back to the egress's address on the subnet, which
// Cloud Router advertises. A service without VPC egress does not reach it.
func TestRunDirectVPCEgressReachesAnOnPremSite2417(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	rc := runClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	loadVPCProbe(ctx, t)
	const lan = "192.168.98.0/24"
	l, _ := hybridSite(ctx, t, h, "ct-hr", "10.98.1.0/24", lan, "198.51.100.98", "169.254.98", 98)
	parent := "projects/" + l.p + "/locations/" + l.region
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
	probe := func(host string) (int, string) {
		return httpGet(t, base, host, "/?"+url.Values{"target": {"192.168.98.10:80"}}.Encode())
	}
	direct := deploy("ct-hr-direct-"+l.sfx, &runpb.VpcAccess{Egress: runpb.VpcAccess_PRIVATE_RANGES_ONLY,
		NetworkInterfaces: []*runpb.VpcAccess_NetworkInterface{{Network: l.network, Subnetwork: l.network}}})
	deadline := time.Now().Add(4 * time.Minute)
	for {
		code, body := probe(direct)
		if code == http.StatusOK && strings.Contains(body, "ONPREM-web") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Direct VPC egress to the site: %d %s; the site: %s", code, body, l.siteJSON())
		}
		time.Sleep(3 * time.Second)
	}
	if code, body := probe(deploy("ct-hr-none-"+l.sfx, nil)); code == http.StatusOK && strings.Contains(body, "ONPREM-") {
		t.Errorf("a service without VPC egress reaches the site: %s", body)
	}
}
