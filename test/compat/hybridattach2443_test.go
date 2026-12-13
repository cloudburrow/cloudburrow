//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/protobuf/proto"
)

// attachLab (#2443) is a network with a Dedicated Interconnect VLAN
// attachment (its connection cross-connected by the site) and a Layer 3
// Partner Interconnect VLAN attachment to one on-premises site, whose LAN
// is lan with a host "web" at .10 serving ONPREM-web on port 80. The
// Cloud Router (Partner Interconnect's ASN 16550) advertises in its
// default mode, so a VPC-native cluster's pod range too. The site's
// attachment devices are ic0 (Dedicated) and ic1 (Partner).
type attachLab struct {
	*onPremLab
	st       siteStatus
	atts     *computeapi.InterconnectAttachmentsClient
	ded, par string
	lan      string
}

func newAttachLab(ctx context.Context, t *testing.T, h *Harness, prefix, cidr, lan string, n int) *attachLab {
	t.Helper()
	opts := computeOpts(t, h)
	l := &onPremLab{t: t, ctx: ctx, control: h.Endpoint(EnvControl), p: h.Project(), region: "us-central1",
		sfx: fmt.Sprintf("%d", time.Now().UnixNano()%1e6), cidr: cidr, wait: vpnWait(ctx, t)}
	l.network = prefix + "-" + l.sfx
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	l.fws, _ = computeapi.NewFirewallsRESTClient(ctx, opts...)
	l.routers, _ = computeapi.NewRoutersRESTClient(ctx, opts...)
	ics, _ := computeapi.NewInterconnectsRESTClient(ctx, opts...)
	atts, _ := computeapi.NewInterconnectAttachmentsRESTClient(ctx, opts...)
	var cleanups []func(context.Context)
	t.Cleanup(func() {
		c := context.Background()
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i](c)
		}
	})
	later := func(f func(c context.Context) (*computeapi.Operation, error)) {
		cleanups = append(cleanups, func(c context.Context) {
			if op, err := f(c); err == nil {
				_ = op.Wait(c)
			}
		})
	}
	l.wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: l.p, NetworkResource: &computepb.Network{
		Name: proto.String(l.network), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: l.p, Network: l.network})
	})
	l.wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: l.p, Region: l.region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(l.network), Network: proto.String(l.netRel()), IpCidrRange: proto.String(cidr)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: l.p, Region: l.region, Subnetwork: l.network})
	})
	l.wait(l.routers.Insert(ctx, &computepb.InsertRouterRequest{Project: l.p, Region: l.region, RouterResource: &computepb.Router{
		Name: proto.String(l.network), Network: proto.String(l.netRel()), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(16550)}}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.routers.Delete(c, &computepb.DeleteRouterRequest{Project: l.p, Region: l.region, Router: l.network})
	})
	l.wait(l.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: l.p, FirewallResource: &computepb.Firewall{
		Name: proto.String(l.network + "-allow"), Network: proto.String(l.netRel()), SourceRanges: []string{lan},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("all")}}}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.fws.Delete(c, &computepb.DeleteFirewallRequest{Project: l.p, Firewall: l.network + "-allow"})
	})
	routerURL := l.regional("routers", l.network)

	ic := l.network
	icRel := "projects/" + l.p + "/global/interconnects/" + ic
	l.wait(ics.Insert(ctx, &computepb.InsertInterconnectRequest{Project: l.p, InterconnectResource: &computepb.Interconnect{
		Name: proto.String(ic), Location: proto.String("projects/" + l.p + "/global/interconnectLocations/ord-zone1-7"),
		LinkType: proto.String("LINK_TYPE_ETHERNET_10G_LR"), InterconnectType: proto.String("DEDICATED"), RequestedLinkCount: proto.Int32(1),
		CustomerName: proto.String("Compat Co")}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return ics.Delete(c, &computepb.DeleteInterconnectRequest{Project: l.p, Interconnect: ic})
	})
	ded, par := l.network+"-ded", l.network+"-par"
	l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(ded), Interconnect: proto.String(icRel), Router: proto.String(routerURL), Type: proto.String("DEDICATED"),
		VlanTag8021Q: proto.Int32(int32(200 + n)), CandidateSubnets: []string{fmt.Sprintf("169.254.%d.0/29", n)}}}))
	l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(par), Router: proto.String(routerURL), Type: proto.String("PARTNER"), EdgeAvailabilityDomain: proto.String("AVAILABILITY_DOMAIN_1")}}))
	for _, a := range []string{par + "-prov", par, ded} {
		a := a
		later(func(c context.Context) (*computeapi.Operation, error) {
			return atts.Delete(c, &computepb.DeleteInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: a})
		})
	}
	getAtt := func(a string) *computepb.InterconnectAttachment {
		t.Helper()
		x, err := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: a})
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	pa := getAtt(par)
	l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(par + "-prov"), Type: proto.String("PARTNER_PROVIDER"), PairingKey: proto.String(pa.GetPairingKey()),
		Bandwidth: proto.String("BPS_1G"), PartnerAsn: proto.Int64(65100),
		PartnerMetadata: &computepb.InterconnectAttachmentPartnerMetadata{PartnerName: proto.String("Compat provider"),
			InterconnectName: proto.String("compat-1"), PortalUrl: proto.String("https://provider.invalid/")}}}))
	l.wait(atts.Patch(ctx, &computepb.PatchInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: par,
		InterconnectAttachmentResource: &computepb.InterconnectAttachment{AdminEnabled: proto.Bool(true)}}))
	pa, da := getAtt(par), getAtt(ded)
	if pa.GetState() != "ACTIVE" {
		t.Fatalf("the Partner attachment: %v", pa)
	}
	// The Dedicated attachment's interface and BGP peer.
	r, err := l.routers.Get(ctx, &computepb.GetRouterRequest{Project: l.p, Region: l.region, Router: l.network})
	if err != nil {
		t.Fatal(err)
	}
	dIn, _, _ := strings.Cut(da.GetCustomerRouterIpAddress(), "/")
	r.Interfaces = append(r.Interfaces, &computepb.RouterInterface{Name: proto.String("if-ded"),
		LinkedInterconnectAttachment: proto.String(l.regional("interconnectAttachments", ded))})
	r.BgpPeers = append(r.BgpPeers, &computepb.RouterBgpPeer{Name: proto.String("peer-ded"), InterfaceName: proto.String("if-ded"),
		PeerIpAddress: proto.String(dIn), PeerAsn: proto.Uint32(uint32(65000 + n))})
	l.wait(l.routers.Update(ctx, &computepb.UpdateRouterRequest{Project: l.p, Region: l.region, Router: l.network, RouterResource: r}))

	inside := func(a *computepb.InterconnectAttachment) (string, string) {
		cr, _, _ := strings.Cut(a.GetCloudRouterIpAddress(), "/")
		return a.GetCustomerRouterIpAddress(), cr
	}
	dInCIDR, dCR := inside(da)
	pIn, pCR := inside(pa)
	host := strings.TrimSuffix(lan, ".0/24") + ".10"
	l.site = map[string]any{"name": prefix + "-" + l.sfx, "network": lan, "asn": 65000 + n, "crossConnects": []string{icRel},
		"attachments": []map[string]any{
			{"name": "ded", "attachment": l.regional("interconnectAttachments", ded), "vlan": da.GetVlanTag8021Q(), "insideIp": dInCIDR, "cloudRouterIp": dCR, "bgpPeerAsn": 16550},
			{"name": "par", "attachment": l.regional("interconnectAttachments", par), "vlan": pa.GetVlanTag8021Q(), "insideIp": pIn, "cloudRouterIp": pCR,
				"bgpPeerAsn": 16550, "localAsn": 65100}},
		"hosts": []map[string]any{{"name": "web", "ip": host, "command": onPremWeb}}}
	st := l.startSite()
	l.waitAttachments("both attachments' links and sessions", 5*time.Minute, func(s siteAttachments) bool {
		n := 0
		for _, a := range s.Attachments {
			if a.Status == "ESTABLISHED" && a.BGP == "ESTABLISHED" && len(a.Learned) > 0 {
				n++
			}
		}
		return n == 2
	})
	// Both sessions are up with the LAN learned, and the network's best
	// route to it is over an attachment (one of them: the two AS paths
	// differ, so they are not equal-cost).
	for deadline := time.Now().Add(4 * time.Minute); ; time.Sleep(5 * time.Second) {
		rs, err := l.routers.GetRouterStatus(ctx, &computepb.GetRouterStatusRouterRequest{Project: l.p, Region: l.region, Router: l.network})
		if err != nil {
			t.Fatal(err)
		}
		up, best := 0, false
		for _, ps := range rs.GetResult().GetBgpPeerStatus() {
			if ps.GetStatus() == "UP" && ps.GetNumLearnedRoutes() >= 1 {
				up++
			}
		}
		for _, b := range rs.GetResult().GetBestRoutes() {
			best = best || (b.GetDestRange() == lan && strings.Contains(b.GetNextHopInterconnectAttachment(), "/interconnectAttachments/"))
		}
		if up == 2 && best {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the network's routes to %s over the attachments: %v; the site: %s", lan, rs, l.siteJSON())
		}
	}
	return &attachLab{onPremLab: l, st: st, atts: atts, ded: ded, par: par, lan: lan}
}

// only leaves the attachment name (a.ded or a.par) enabled, the other
// disabled, and waits until the site routes the network's subnet through
// it alone.
func (a *attachLab) only(name string) {
	a.t.Helper()
	other, dev, otherDev := a.par, "ic0", "ic1"
	if name == a.par {
		other, dev, otherDev = a.ded, "ic1", "ic0"
	}
	for _, x := range []struct {
		att string
		on  bool
	}{{name, true}, {other, false}} {
		a.wait(a.atts.Patch(a.ctx, &computepb.PatchInterconnectAttachmentRequest{Project: a.p, Region: a.region, InterconnectAttachment: x.att,
			InterconnectAttachmentResource: &computepb.InterconnectAttachment{AdminEnabled: proto.Bool(x.on)}}))
	}
	a.waitAttachments(name+" alone carries "+a.cidr, 4*time.Minute, func(s siteAttachments) bool {
		var via []string
		for _, r := range s.Routes {
			if strings.HasPrefix(r, a.cidr+" ") || strings.HasPrefix(r, a.cidr+"\t") {
				via = append(via, r)
			}
		}
		j := strings.Join(via, " | ")
		return strings.Contains(j, dev) && !strings.Contains(j, otherDev)
	})
}

// counters are the site's attachment i's (0 Dedicated, 1 Partner) packet
// counters, in and out.
func (a *attachLab) counters(i int) (uint64, uint64) {
	var st siteAttachments
	a.waitAttachments("the attachments' counters", time.Minute, func(s siteAttachments) bool {
		st = s
		return len(s.Attachments) == 2
	})
	return st.Attachments[i].In, st.Attachments[i].Out
}

// carried waits until the site's attachment i's counters, which its
// status refreshes every few seconds, pass in0 and out0.
func (a *attachLab) carried(what string, i int, in0, out0 uint64) {
	a.t.Helper()
	a.waitAttachments(what+"'s link carries the packets", 90*time.Second, func(s siteAttachments) bool {
		return len(s.Attachments) == 2 && s.Attachments[i].In > in0 && s.Attachments[i].Out > out0
	})
}

// covers: compute.interconnectAttachments.insert, compute.interconnectAttachments.patch, google.cloud.run.v2.Services/CreateService
//
// TestRunDirectVPCEgressOverVLANAttachments2443 (#2443), the official
// run/apiv2 and compute/apiv1 clients: a Cloud Run service with Direct
// VPC egress (PRIVATE_RANGES_ONLY) on a network with a Dedicated and a
// Layer 3 Partner Interconnect VLAN attachment to an on-premises site
// reaches the site's host over each: with only the Dedicated attachment
// enabled, then with only the Partner one, its request following the
// network's dynamic route learned over the attachment, as on Google, and
// the attachment's own link carrying the packets.
func TestRunDirectVPCEgressOverVLANAttachments2443(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	rc := runClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	loadVPCProbe(ctx, t)
	a := newAttachLab(ctx, t, h, "ct-va", "10.71.1.0/24", "192.168.71.0/24", 71)
	parent := "projects/" + a.p + "/locations/" + a.region
	id := "ct-va-" + a.sfx
	name := parent + "/services/" + id
	op, err := rc.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: id, Service: &runpb.Service{
		Template: &runpb.RevisionTemplate{Scaling: &runpb.RevisionScaling{MinInstanceCount: 1},
			VpcAccess: &runpb.VpcAccess{Egress: runpb.VpcAccess_PRIVATE_RANGES_ONLY,
				NetworkInterfaces: []*runpb.VpcAccess_NetworkInterface{{Network: a.network, Subnetwork: a.network}}},
			Containers: []*runpb.Container{{Image: vpcProbeImage}}}}})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	t.Cleanup(func() { _, _ = rc.DeleteService(context.Background(), &runpb.DeleteServiceRequest{Name: name}) })
	svc, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, shost := ingress(t), hostOf(t, svc.GetUri())
	for _, x := range []struct {
		what, att string
		i         int
	}{{"the Dedicated attachment", a.ded, 0}, {"the Partner attachment", a.par, 1}} {
		a.only(x.att)
		in0, out0 := a.counters(x.i)
		deadline := time.Now().Add(4 * time.Minute)
		for {
			code, body := httpGet(t, base, shost, "/?"+url.Values{"target": {"192.168.71.10:80"}}.Encode())
			if code == http.StatusOK && strings.Contains(body, "ONPREM-web") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("Cloud Run over %s: %d %s; the site: %s", x.what, code, body, a.siteJSON())
			}
			time.Sleep(3 * time.Second)
		}
		a.carried(x.what, x.i, in0, out0)
	}
}

// covers: google.container.v1.ClusterManager/CreateCluster, compute.interconnectAttachments.patch, compute.routers.getRouterStatus
//
// TestGKEPodsOverVLANAttachments2443 (#2443), the official container/apiv1
// and compute/apiv1 clients: a VPC-native Kubernetes Engine cluster on a
// network with a Dedicated and a Layer 3 Partner Interconnect VLAN
// attachment to an on-premises site. Cloud Router advertises the pods'
// range over the attachments by default, and a pod reaches the site's
// host over each (only the Dedicated attachment enabled, then only the
// Partner one), the site's host seeing the pod's own address
// (192.168.0.0/16 is a default non-masquerade destination) and reaching
// the pod back.
func TestGKEPodsOverVLANAttachments2443(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	a := newAttachLab(ctx, t, h, "ct-vg", "10.72.1.0/24", "192.168.72.0/24", 72)
	const host = "192.168.72.10"
	zone := a.region + "-a"
	czone := "projects/" + a.p + "/locations/" + zone
	cname := "vg-" + a.sfx
	t.Cleanup(func() {
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cname}); err == nil {
			gkeWait(t, cg, a.p, zone, op)
		}
	})
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		Network: a.network, Subnetwork: a.network,
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, a.p, zone, op)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	pods := cluster.GetClusterIpv4Cidr()
	a.waitAttachments("the site learns the pods' range over both attachments", 3*time.Minute, func(s siteAttachments) bool {
		n := 0
		for _, x := range s.Attachments {
			if strings.Contains(" "+strings.Join(x.Learned, " ")+" ", " "+pods+" ") {
				n++
			}
		}
		return n == 2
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
	pod := func(cmd string) string {
		out, _ := kubectlRun(kc, "", time.Minute, "exec", "srv", "--", "sh", "-c", cmd)
		return out
	}
	if _, err := a.host(a.st, "web", "nohup sh -c 'nc -lkvn 9000 > /tmp/src9000 2>&1' >/dev/null 2>&1 &"); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		what, att string
		i         int
	}{{"the Dedicated attachment", a.ded, 0}, {"the Partner attachment", a.par, 1}} {
		a.only(x.att)
		in0, out0 := a.counters(x.i)
		deadline := time.Now().Add(3 * time.Minute)
		for {
			out := pod("wget -q -T 5 -O - http://" + host + "/")
			if strings.Contains(out, "ONPREM-web") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the pod over %s: %q; the site: %s", x.what, out, a.siteJSON())
			}
			time.Sleep(3 * time.Second)
		}
		_, _ = a.host(a.st, "web", "> /tmp/src9000")
		deadline = time.Now().Add(2 * time.Minute)
		for {
			pod("echo hi | nc -w 3 " + host + " 9000")
			out, _ := a.host(a.st, "web", "cat /tmp/src9000")
			if podIP != "" && strings.Contains(out, podIP) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("over %s the site's host saw %q, want the pod's address %s", x.what, out, podIP)
			}
			time.Sleep(3 * time.Second)
		}
		a.hostEventually(a.st, "the site's host reaches the pod over "+x.what, "web", "curl -s -m 5 http://"+podIP+":8080/", "POD-srv")
		a.carried(x.what, x.i, in0, out0)
	}
}
