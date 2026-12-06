//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/protobuf/proto"
)

// onPremLab is a VPC network with a subnet, a Cloud Router and an HA VPN
// gateway, and an on-premises site of CloudBurrow's (#2383, round 2,
// cmd/cloudburrow/onprem.go) behind an external VPN gateway naming its
// public addresses: what network-connectivity/docs/vpn/how-to/
// creating-ha-vpn sets up toward a peer VPN gateway, the site standing in
// for the customer's network and router.
type onPremLab struct {
	t       *testing.T
	ctx     context.Context
	control string
	p       string
	region  string
	sfx     string
	network string // name
	cidr    string
	site    map[string]any
	wait    func(*computeapi.Operation, error)
	routers *computeapi.RoutersClient
	gws     *computeapi.VpnGatewaysClient
	tuns    *computeapi.VpnTunnelsClient
	fws     *computeapi.FirewallsClient
	ifIPs   []string // the HA gateway's interfaces' addresses
}

func (l *onPremLab) netRel() string { return "projects/" + l.p + "/global/networks/" + l.network }
func (l *onPremLab) regional(coll, name string) string {
	return "projects/" + l.p + "/regions/" + l.region + "/" + coll + "/" + name
}

// newOnPremLab makes the network side: network, subnet cidr, a router of
// asn, an HA VPN gateway and an external VPN gateway with the site's
// public addresses.
func newOnPremLab(ctx context.Context, t *testing.T, h *Harness, prefix, cidr string, asn uint32, sitePublic []string) *onPremLab {
	opts := computeOpts(t, h)
	l := &onPremLab{t: t, ctx: ctx, control: h.Endpoint(EnvControl), p: h.Project(), region: "us-central1",
		sfx: fmt.Sprintf("%d", time.Now().UnixNano()%1e6), cidr: cidr, wait: vpnWait(ctx, t)}
	l.network = prefix + "-" + l.sfx
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	l.fws, _ = computeapi.NewFirewallsRESTClient(ctx, opts...)
	l.routers, _ = computeapi.NewRoutersRESTClient(ctx, opts...)
	l.gws, _ = computeapi.NewVpnGatewaysRESTClient(ctx, opts...)
	l.tuns, _ = computeapi.NewVpnTunnelsRESTClient(ctx, opts...)
	ext, _ := computeapi.NewExternalVpnGatewaysRESTClient(ctx, opts...)
	later := func(f func(c context.Context) (*computeapi.Operation, error)) {
		t.Cleanup(func() {
			if op, err := f(context.Background()); err == nil {
				_ = op.Wait(context.Background())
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
		Name: proto.String(l.network), Network: proto.String(l.netRel()), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(asn)}}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.routers.Delete(c, &computepb.DeleteRouterRequest{Project: l.p, Region: l.region, Router: l.network})
	})
	l.wait(l.gws.Insert(ctx, &computepb.InsertVpnGatewayRequest{Project: l.p, Region: l.region, VpnGatewayResource: &computepb.VpnGateway{
		Name: proto.String(l.network), Network: proto.String(l.netRel())}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.gws.Delete(c, &computepb.DeleteVpnGatewayRequest{Project: l.p, Region: l.region, VpnGateway: l.network})
	})
	red := "SINGLE_IP_INTERNALLY_REDUNDANT"
	if len(sitePublic) == 2 {
		red = "TWO_IPS_REDUNDANCY"
	}
	var ifs []*computepb.ExternalVpnGatewayInterface
	for i, ip := range sitePublic {
		ifs = append(ifs, &computepb.ExternalVpnGatewayInterface{Id: proto.Uint32(uint32(i)), IpAddress: proto.String(ip)})
	}
	l.wait(ext.Insert(ctx, &computepb.InsertExternalVpnGatewayRequest{Project: l.p, ExternalVpnGatewayResource: &computepb.ExternalVpnGateway{
		Name: proto.String(l.network), RedundancyType: proto.String(red), Interfaces: ifs}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return ext.Delete(c, &computepb.DeleteExternalVpnGatewayRequest{Project: l.p, ExternalVpnGateway: l.network})
	})
	g, err := l.gws.Get(ctx, &computepb.GetVpnGatewayRequest{Project: l.p, Region: l.region, VpnGateway: l.network})
	if err != nil || len(g.GetVpnInterfaces()) != 2 {
		t.Fatalf("the HA VPN gateway: %v %v", g, err)
	}
	for _, i := range g.GetVpnInterfaces() {
		l.ifIPs = append(l.ifIPs, i.GetIpAddress())
	}
	// Last made, first gone: the routers' interfaces link the tunnels.
	t.Cleanup(func() {
		c := context.Background()
		r, err := l.routers.Get(c, &computepb.GetRouterRequest{Project: l.p, Region: l.region, Router: l.network})
		if err != nil {
			return
		}
		r.Interfaces, r.BgpPeers = nil, nil
		if op, err := l.routers.Update(c, &computepb.UpdateRouterRequest{Project: l.p, Region: l.region, Router: l.network, RouterResource: r}); err == nil {
			_ = op.Wait(c)
		}
	})
	return l
}

// tunnel makes HA tunnel name on interface iface to the external
// gateway's interface iface.
func (l *onPremLab) tunnel(name string, iface int32, secret string, cs *computepb.VpnTunnelCipherSuite) {
	l.t.Helper()
	l.wait(l.tuns.Insert(l.ctx, &computepb.InsertVpnTunnelRequest{Project: l.p, Region: l.region, VpnTunnelResource: &computepb.VpnTunnel{
		Name: proto.String(name), IkeVersion: proto.Int32(2), VpnGateway: proto.String(l.regional("vpnGateways", l.network)),
		VpnGatewayInterface: proto.Int32(iface), PeerExternalGateway: proto.String("projects/" + l.p + "/global/externalVpnGateways/" + l.network),
		PeerExternalGatewayInterface: proto.Int32(iface), SharedSecret: proto.String(secret), CipherSuite: cs,
		Router: proto.String(l.regional("routers", l.network))}}))
	l.t.Cleanup(func() {
		if op, err := l.tuns.Delete(context.Background(), &computepb.DeleteVpnTunnelRequest{Project: l.p, Region: l.region, VpnTunnel: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
}

// waitTunnel waits for tunnel name's status.
func (l *onPremLab) waitTunnel(name, want string, within time.Duration) *computepb.VpnTunnel {
	l.t.Helper()
	deadline := time.Now().Add(within)
	for {
		tu, err := l.tuns.Get(l.ctx, &computepb.GetVpnTunnelRequest{Project: l.p, Region: l.region, VpnTunnel: name})
		if err != nil {
			l.t.Fatal(err)
		}
		if tu.GetStatus() == want {
			return tu
		}
		if time.Now().After(deadline) {
			l.t.Fatalf("tunnel %s is %s (%s), want %s; the site: %s%s", name, tu.GetStatus(), tu.GetDetailedStatus(), want, l.siteJSON(), l.diagnose())
		}
		time.Sleep(3 * time.Second)
	}
}

// putSite creates or replaces the site through the admin API.
func (l *onPremLab) putSite() {
	l.t.Helper()
	name := l.site["name"].(string)
	raw, _ := json.Marshal(l.site)
	code, body := adminDo(l.t, http.MethodPut, "http://"+l.control+"/admin/onprem/sites/"+name, "application/json", bytes.NewReader(raw))
	if code != http.StatusOK {
		l.t.Fatalf("PUT the site: %d %s", code, body)
	}
}

func (l *onPremLab) siteJSON() string {
	_, body := adminDo(l.t, http.MethodGet, "http://"+l.control+"/admin/onprem/sites/"+l.site["name"].(string), "", nil)
	return body
}

// siteStatus is the site as the admin API reports it.
type siteStatus struct {
	State   string `json:"state"`
	Error   string `json:"error"`
	Tunnels []struct {
		Name    string   `json:"Name"`
		Status  string   `json:"status"`
		BGP     string   `json:"bgp"`
		Learned []string `json:"learned"`
		ESP     string   `json:"esp"`
		In      uint64   `json:"inPackets"`
		Out     uint64   `json:"outPackets"`
	} `json:"tunnelStatus"`
	Hosts []struct {
		Name      string `json:"name"`
		Container string `json:"container"`
		Netns     string `json:"netns"`
		State     string `json:"state"`
	} `json:"hostStatus"`
	Routes []string `json:"routes"`
}

// waitSite waits until ok holds of the site's status.
func (l *onPremLab) waitSite(what string, within time.Duration, ok func(siteStatus) bool) siteStatus {
	l.t.Helper()
	deadline := time.Now().Add(within)
	for {
		raw := l.siteJSON()
		var st siteStatus
		if json.Unmarshal([]byte(raw), &st) == nil && ok(st) {
			return st
		}
		if time.Now().After(deadline) {
			l.t.Fatalf("%s: the site reads %s%s", what, raw, l.diagnose())
		}
		time.Sleep(3 * time.Second)
	}
}

// diagnose is what a failed wait reports beside the site's status: the
// Cloud Router's status, and each side's view of the link (main run
// 47605371460, vpcvms 13/17: the site's BGP session stayed ACTIVE over an
// ESTABLISHED tunnel, and the failure showed the site's side alone). For
// each Cloud VPN tunnel endpoint pod (cmd/cloudburrow/computebgp.go) and
// the site's router: vpn0, the BGP sockets, gobgpd's sessions and the
// containers' last log lines. Best effort: what cannot be read is said.
func (l *onPremLab) diagnose() string {
	var b strings.Builder
	run := func(name string, args ...string) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		fmt.Fprintf(&b, "\n$ %s %s\n%s", name, strings.Join(args, " "), strings.TrimSpace(string(out)))
		if err != nil {
			fmt.Fprintf(&b, "\n(%v)", err)
		}
	}
	b.WriteString("\n--- diagnostics")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	rs, err := l.routers.GetRouterStatus(ctx, &computepb.GetRouterStatusRouterRequest{Project: l.p, Region: l.region, Router: l.network})
	cancel()
	if err != nil {
		fmt.Fprintf(&b, "\nthe router's status: %v", err)
	} else {
		raw, _ := json.Marshal(rs.GetResult())
		fmt.Fprintf(&b, "\nthe router's status: %s", raw)
	}
	if kc := strings.TrimSpace(os.Getenv(envKubeconfig)); kc != "" {
		k := func(args ...string) { run("kubectl", append([]string{"--kubeconfig", kc}, args...)...) }
		k("get", "pods", "-A", "-l", "cloudburrow.dev/bgp-speaker", "-o", "wide")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		out, _ := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kc, "get", "pods", "-A", "-l", "cloudburrow.dev/bgp-speaker",
			"-o", "jsonpath={range .items[*]}{.metadata.namespace}/{.metadata.name}{\"\\n\"}{end}").Output()
		cancel()
		for _, p := range strings.Fields(string(out)) {
			ns, pod, _ := strings.Cut(p, "/")
			k("-n", ns, "exec", pod, "-c", "vpc", "--", "sh", "-c", "ip -4 addr show dev vpn0; ip -4 route show dev vpn0; ss -tan | grep -w 179; tail -n 5 /run/cbvpn/state.json")
			k("-n", ns, "exec", pod, "-c", "bgp", "--", "/usr/bin/gobgp", "neighbor")
			for _, c := range []string{"vpc", "ike", "bgp"} {
				k("-n", ns, "logs", pod, "-c", c, "--tail", "25")
			}
		}
	} else {
		b.WriteString("\n(no " + envKubeconfig + ": the tunnel endpoints are not shown)")
	}
	var st struct {
		Container string `json:"container"`
	}
	if json.Unmarshal([]byte(l.siteJSON()), &st) == nil && st.Container != "" {
		run("docker", "exec", st.Container, "sh", "-c", "ip -4 addr show; ip -4 route show; ss -tan | grep -w 179; gobgp neighbor")
		run("docker", "logs", "--tail", "40", st.Container)
	}
	return b.String()
}

// startSite puts the site and waits for its router and hosts; the site
// is deleted at cleanup.
func (l *onPremLab) startSite() siteStatus {
	l.t.Helper()
	l.putSite()
	name := l.site["name"].(string)
	l.t.Cleanup(func() {
		adminDo(l.t, http.MethodDelete, "http://"+l.control+"/admin/onprem/sites/"+name, "", nil)
	})
	hosts, _ := l.site["hosts"].([]map[string]any)
	return l.waitSite("the site's router and hosts run", 8*time.Minute, func(st siteStatus) bool {
		running := 0
		for _, h := range st.Hosts {
			if h.State == "RUNNING" {
				running++
			}
		}
		return st.State == "RUNNING" && running == len(hosts)
	})
}

// host runs cmd on the site's host name (a network namespace of the
// site's router container), with bash.
func (l *onPremLab) host(st siteStatus, name, cmd string) (string, error) {
	l.t.Helper()
	for _, h := range st.Hosts {
		if h.Name == name {
			ctx, cancel := context.WithTimeout(l.ctx, 30*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, "docker", "exec", h.Container, "ip", "netns", "exec", h.Netns, "bash", "-c", cmd).CombinedOutput()
			return string(out), err
		}
	}
	l.t.Fatalf("no host %s in the site", name)
	return "", nil
}

// hostEventually runs cmd on host until its output has want.
func (l *onPremLab) hostEventually(st siteStatus, what, name, cmd, want string) string {
	l.t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		out, _ := l.host(st, name, cmd)
		if strings.Contains(out, want) {
			return out
		}
		if time.Now().After(deadline) {
			l.t.Fatalf("%s: %s on %s gave %q, want %q; the site: %s", what, cmd, name, out, want, l.siteJSON())
		}
		time.Sleep(3 * time.Second)
	}
}

// bgp configures the router's interface and peer over each tunnel: the
// router at inside[i].1, the site at .2.
func (l *onPremLab) bgp(tunnels []string, inside []string, peerASN uint32) {
	l.t.Helper()
	var ifs []*computepb.RouterInterface
	var peers []*computepb.RouterBgpPeer
	for i, tn := range tunnels {
		ifs = append(ifs, &computepb.RouterInterface{Name: proto.String("if-" + tn), LinkedVpnTunnel: proto.String(l.regional("vpnTunnels", tn)),
			IpRange: proto.String(inside[i] + ".1/30")})
		peers = append(peers, &computepb.RouterBgpPeer{Name: proto.String("peer-" + tn), InterfaceName: proto.String("if-" + tn),
			PeerIpAddress: proto.String(inside[i] + ".2"), PeerAsn: proto.Uint32(peerASN)})
	}
	l.wait(l.routers.Patch(l.ctx, &computepb.PatchRouterRequest{Project: l.p, Region: l.region, Router: l.network,
		RouterResource: &computepb.Router{Interfaces: ifs, BgpPeers: peers}}))
}

// onPremWeb is a site host's command: an HTTP server on port 80 answering
// ONPREM-<hostname>, as the VMs' lbWebScript does.
const onPremWeb = `cat > /usr/local/bin/web <<'EOF'
#!/bin/bash
body="ONPREM-$(hostname)"
while true; do printf 'HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s' ${#body} "$body" | nc -lN 80 >/dev/null 2>&1; done
EOF
chmod +x /usr/local/bin/web; nohup /usr/local/bin/web >/dev/null 2>&1 &`

// covers: compute.externalVpnGateways.insert, compute.vpnTunnels.insert, compute.vpnTunnels.get, compute.vpnTunnels.delete, compute.vpnGateways.getStatus, compute.routers.patch, compute.routers.getRouterStatus
//
// TestHAVPNToAnOnPremSiteThroughTheGoClient2383 (#2383, round 2), the
// official compute/apiv1 REST clients, as network-connectivity/docs/vpn/
// how-to/creating-ha-vpn sets up HA VPN to a peer VPN gateway with two
// interfaces: an on-premises site on this machine, its router answering
// IKEv2 and carrying ESP. A tunnel whose cipherSuite the site's router
// does not offer is NEGOTIATION_FAILURE and one whose shared secret it
// does not share AUTHORIZATION_ERROR, both as the router answered them;
// with both right, both tunnels are ESTABLISHED (getStatus: redundancy
// met), the BGP sessions over them come up and each side learns the
// other's range. A VM reaches a host of the site and the host the VM,
// which the VPC firewall then denies on port 80 but not on 22.
func TestHAVPNToAnOnPremSiteThroughTheGoClient2383(t *testing.T) {
	h := New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	public := []string{"198.51.100.86", "198.51.100.87"}
	l := newOnPremLab(ctx, t, h, "ct-op", "10.86.1.0/24", 64520, public)
	const lan = "192.168.86.0/24"
	// The site's network may reach the VMs on 22 and 80.
	l.wait(l.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: l.p, FirewallResource: &computepb.Firewall{
		Name: proto.String(l.network + "-allow"), Network: proto.String(l.netRel()), SourceRanges: []string{lan},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80", "22"}}}}}))
	t.Cleanup(func() {
		for _, n := range []string{l.network + "-allow", l.network + "-deny"} {
			if op, err := l.fws.Delete(context.Background(), &computepb.DeleteFirewallRequest{Project: l.p, Firewall: n}); err == nil {
				_ = op.Wait(context.Background())
			}
		}
	})
	v := newVPCVMs(ctx, t, h, "us-central1-a")
	vm := "ct-opvm-" + l.sfx
	ips := v.make(map[string]*computepb.NetworkInterface{vm: {Network: proto.String(l.netRel()),
		Subnetwork: proto.String(l.regional("subnetworks", l.network))}})

	// The site: t1's secret is not the tunnel's yet.
	tsite := func(name, iface, peer, secret, inside string) map[string]any {
		return map[string]any{"name": name, "interface": iface, "peerIp": peer, "sharedSecret": secret,
			"insideIp": inside + ".2/30", "bgpPeerIp": inside + ".1", "bgpPeerAsn": 64520}
	}
	l.site = map[string]any{"name": "ct-op-" + l.sfx, "interfaces": public, "network": lan, "asn": 65086,
		"tunnels": []map[string]any{tsite("t0", public[0], l.ifIPs[0], "op-secret-0", "169.254.86"),
			tsite("t1", public[1], l.ifIPs[1], "not-the-secret", "169.254.87")},
		"hosts": []map[string]any{{"name": "web", "ip": "192.168.86.10", "command": onPremWeb}}}
	st := l.startSite()

	t0, t1 := l.network+"-0", l.network+"-1"
	// A proposal the site's router does not offer: AES-CBC-128 with
	// Group-14 (its defaults are AES-256's).
	l.tunnel(t0, 0, "op-secret-0", &computepb.VpnTunnelCipherSuite{Phase1: &computepb.VpnTunnelPhase1Algorithms{
		Encryption: []string{"AES-CBC-128"}, Integrity: []string{"HMAC-SHA2-256-128"}, Prf: []string{"PRF-HMAC-SHA2-256"}, Dh: []string{"Group-14"}}})
	l.tunnel(t1, 1, "op-secret-1", nil)
	l.waitTunnel(t0, "NEGOTIATION_FAILURE", 5*time.Minute)
	l.waitTunnel(t1, "AUTHORIZATION_ERROR", 3*time.Minute)
	l.wait(l.tuns.Delete(ctx, &computepb.DeleteVpnTunnelRequest{Project: l.p, Region: l.region, VpnTunnel: t0}))
	l.tunnel(t0, 0, "op-secret-0", nil)
	l.site["tunnels"].([]map[string]any)[1]["sharedSecret"] = "op-secret-1"
	l.putSite()
	l.waitTunnel(t0, "ESTABLISHED", 3*time.Minute)
	if tu := l.waitTunnel(t1, "ESTABLISHED", 4*time.Minute); tu.GetDetailedStatus() != "Tunnel is up and running." ||
		!strings.HasSuffix(tu.GetPeerExternalGateway(), "/externalVpnGateways/"+l.network) || tu.GetPeerIp() != public[1] {
		t.Fatalf("t1: %v", tu)
	}
	gs, err := l.gws.GetStatus(ctx, &computepb.GetStatusVpnGatewayRequest{Project: l.p, Region: l.region, VpnGateway: l.network})
	if err != nil {
		t.Fatal(err)
	}
	if vc := gs.GetResult().GetVpnConnections(); len(vc) != 1 || vc[0].GetState().GetState() != "CONNECTION_REDUNDANCY_MET" ||
		!strings.HasSuffix(vc[0].GetPeerExternalGateway(), "/externalVpnGateways/"+l.network) {
		t.Fatalf("getStatus: %v", gs)
	}
	// The site's router: real ESP SAs, AES-GCM by default.
	l.waitSite("both tunnels up at the site", time.Minute, func(st siteStatus) bool {
		return len(st.Tunnels) == 2 && st.Tunnels[0].Status == "ESTABLISHED" && st.Tunnels[1].Status == "ESTABLISHED" &&
			strings.Contains(st.Tunnels[0].ESP, "gcm")
	})

	// BGP over both tunnels.
	l.bgp([]string{t0, t1}, []string{"169.254.86", "169.254.87"}, 65086)
	deadline := time.Now().Add(5 * time.Minute)
	for {
		rs, err := l.routers.GetRouterStatus(ctx, &computepb.GetRouterStatusRouterRequest{Project: l.p, Region: l.region, Router: l.network})
		if err != nil {
			t.Fatal(err)
		}
		up := 0
		for _, ps := range rs.GetResult().GetBgpPeerStatus() {
			if ps.GetStatus() == "UP" && ps.GetNumLearnedRoutes() == 1 {
				up++
			}
		}
		learned := 0
		for _, b := range rs.GetResult().GetBestRoutes() {
			if b.GetDestRange() == lan && b.GetNextHopVpnTunnel() != "" {
				learned++
			}
		}
		if up == 2 && learned >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sessions with the site: %v; the site: %s", rs, l.siteJSON())
		}
		time.Sleep(5 * time.Second)
	}
	st = l.waitSite("the site learns the subnet over both tunnels", 2*time.Minute, func(st siteStatus) bool {
		n := 0
		for _, tu := range st.Tunnels {
			if tu.BGP == "ESTABLISHED" && len(tu.Learned) == 1 && tu.Learned[0] == l.cidr {
				n++
			}
		}
		return n == 2 && len(st.Routes) == 1 && strings.HasPrefix(st.Routes[0], l.cidr)
	})

	// Traffic both ways, through the encrypted tunnels.
	v.eventually("the VM reaches the site's host", vm, "curl -s -m 5 http://192.168.86.10/", "ONPREM-web")
	l.hostEventually(st, "the site's host reaches the VM", "web", "curl -s -m 5 http://"+ips[vm]+"/", "VM-"+vm)
	sshOpen := "timeout 5 bash -c '</dev/tcp/" + ips[vm] + "/22' && echo OPEN"
	l.hostEventually(st, "TCP 22 from the site", "web", sshOpen, "OPEN")
	// The VPC firewall denies the site port 80 now; 22 stays allowed.
	l.wait(l.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: l.p, FirewallResource: &computepb.Firewall{
		Name: proto.String(l.network + "-deny"), Network: proto.String(l.netRel()), SourceRanges: []string{lan}, Priority: proto.Int32(100),
		Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}}))
	l.hostEventually(st, "port 80 denied by the VPC firewall", "web", "curl -s -m 5 http://"+ips[vm]+"/ || echo DENIED", "DENIED")
	l.hostEventually(st, "TCP 22 still allowed", "web", sshOpen, "OPEN")
	v.eventually("the VM still reaches the site", vm, "curl -s -m 5 http://192.168.86.10/", "ONPREM-web")
	// The packets went in ESP: both tunnels' counters moved.
	l.waitSite("ESP counters", time.Minute, func(st siteStatus) bool {
		var in, out uint64
		for _, tu := range st.Tunnels {
			in += tu.In
			out += tu.Out
		}
		return in > 10 && out > 10
	})
}

// covers: dns.managedZones.create, dns.policies.create, dns.resourceRecordSets.create, compute.routers.patch
//
// TestCloudDNSOverVPNToAnOnPremSite2383 (#2383 round 2, #2350), the
// official compute/apiv1 and dns/v1 clients: Cloud DNS across an HA VPN
// tunnel to an on-premises site, as dns/docs/zones/forwarding-zones and
// dns/docs/policies#create-in describe it. A forwarding zone's target on
// the site's network is asked from 35.199.192.0/19 through the tunnel,
// and its answer comes back only once the site has a route to that range
// through the tunnel: without the Cloud Router's custom advertisement of
// 35.199.192.0/19 the VM gets no answer though the site's DNS server saw
// the query; with it, the VM gets the site's answer. A host of the site
// queries the network's inbound server policy entry point across the
// tunnel, over UDP and TCP, and gets the private zone's record.
func TestCloudDNSOverVPNToAnOnPremSite2383(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	public := []string{"198.51.100.88"}
	l := newOnPremLab(ctx, t, h, "ct-od", "10.88.1.0/24", 64521, public)
	dnsd := buildDNSD(ctx, t)
	addrs, _ := computeapi.NewAddressesRESTClient(ctx, computeOpts(t, h)...)

	// The zones and the inbound policy on the network.
	fwd, priv := "corp"+l.sfx+".example.", "gcp"+l.sfx+".internal."
	vis := &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: l.netRel()}}}
	for _, z := range []*dnsv1.ManagedZone{
		{Name: "ct-odf-" + l.sfx, DnsName: fwd, Description: "", Visibility: "private", PrivateVisibilityConfig: vis,
			ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{
				{Ipv4Address: "192.168.88.53"}}}},
		{Name: "ct-odp-" + l.sfx, DnsName: priv, Description: "", Visibility: "private", PrivateVisibilityConfig: vis},
	} {
		if _, err := svc.ManagedZones.Create(l.p, z).Do(); err != nil {
			t.Fatal(err)
		}
		name := z.Name
		t.Cleanup(func() { dnsDeleteZone(svc, l.p, name) })
	}
	if _, err := svc.Changes.Create(l.p, "ct-odp-"+l.sfx, &dnsv1.Change{Additions: []*dnsv1.ResourceRecordSet{
		{Name: "db." + priv, Type: "A", Ttl: 5, Rrdatas: []string{"10.88.1.99"}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	pol := "ct-odi-" + l.sfx
	if _, err := svc.Policies.Create(l.p, &dnsv1.Policy{Name: pol, Description: "", EnableInboundForwarding: true,
		Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: l.netRel()}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = svc.Policies.Patch(l.p, pol, &dnsv1.Policy{Networks: []*dnsv1.PolicyNetwork{}, ForceSendFields: []string{"Networks"}}).Do()
		_ = svc.Policies.Delete(l.p, pol).Do()
	})
	v := newVPCVMs(ctx, t, h, "us-central1-a")
	vm := "ct-odvm-" + l.sfx
	v.make(map[string]*computepb.NetworkInterface{vm: {Network: proto.String(l.netRel()),
		Subnetwork: proto.String(l.regional("subnetworks", l.network))}})

	// The site: one tunnel, a DNS server host.
	l.site = map[string]any{"name": "ct-od-" + l.sfx, "interfaces": public, "network": "192.168.88.0/24", "asn": 65088,
		"tunnels": []map[string]any{{"name": "t0", "peerIp": l.ifIPs[0], "sharedSecret": "od-secret",
			"insideIp": "169.254.88.2/30", "bgpPeerIp": "169.254.88.1", "bgpPeerAsn": 64521}},
		"hosts": []map[string]any{{"name": "ns", "ip": "192.168.88.53"}}}
	st := l.startSite()
	var ns, nsNetns string
	for _, hs := range st.Hosts {
		ns, nsNetns = hs.Container, hs.Netns
	}
	if b, err := exec.CommandContext(ctx, "docker", "cp", dnsd, ns+":/usr/local/bin/dnsd").CombinedOutput(); err != nil {
		t.Fatalf("copy dnsd to the site: %v %s", err, b)
	}
	if b, err := exec.CommandContext(ctx, "docker", "exec", "-d", ns, "ip", "netns", "exec", nsNetns, "bash", "-c", "dnsd -ip 10.99.88.1 > /tmp/dnsd.log 2>&1").CombinedOutput(); err != nil {
		t.Fatalf("start dnsd: %v %s", err, b)
	}
	tn := l.network + "-0"
	l.tunnel(tn, 0, "od-secret", nil)
	l.waitTunnel(tn, "ESTABLISHED", 5*time.Minute)
	l.bgp([]string{tn}, []string{"169.254.88"}, 65088)
	st = l.waitSite("the site learns the subnet", 5*time.Minute, func(st siteStatus) bool {
		return len(st.Tunnels) == 1 && st.Tunnels[0].BGP == "ESTABLISHED" && len(st.Tunnels[0].Learned) == 1
	})

	// The forwarding zone without the return route: the query reaches the
	// site, from 35.199.192.0/19, and the answer does not come back.
	v.push(vm, dnsd, "/tmp/dnsd", "true")
	dig := func(args string) string { return strings.TrimSpace(v.run(vm, "/tmp/dnsd -dig "+args+" 2>&1 || true")) }
	var got string
	if !dnsEventually(90*time.Second, func() bool {
		got = dig("www." + fwd)
		log, _ := l.host(st, "ns", "cat /tmp/dnsd.log")
		return strings.Contains(log, "query from 35.199.")
	}) {
		log, _ := l.host(st, "ns", "cat /tmp/dnsd.log")
		t.Fatalf("Cloud DNS's query did not reach the site's server from 35.199.192.0/19: the VM got %q; dnsd: %s", got, log)
	}
	if got = dig("www2." + fwd); strings.Contains(got, "10.99.88.1") {
		t.Fatalf("answered without a route back to 35.199.192.0/19: %q", got)
	}
	// The Cloud Router advertises 35.199.192.0/19 to the site.
	r, err := l.routers.Get(ctx, &computepb.GetRouterRequest{Project: l.p, Region: l.region, Router: l.network})
	if err != nil {
		t.Fatal(err)
	}
	r.Bgp.AdvertiseMode = proto.String("CUSTOM")
	r.Bgp.AdvertisedGroups = []string{"ALL_SUBNETS"}
	r.Bgp.AdvertisedIpRanges = []*computepb.RouterAdvertisedIpRange{{Range: proto.String("35.199.192.0/19"), Description: proto.String("Cloud DNS")}}
	l.wait(l.routers.Update(ctx, &computepb.UpdateRouterRequest{Project: l.p, Region: l.region, Router: l.network, RouterResource: r}))
	l.waitSite("the site learns 35.199.192.0/19", 2*time.Minute, func(st siteStatus) bool {
		for _, rt := range st.Routes {
			if strings.HasPrefix(rt, "35.199.192.0/19 ") {
				return true
			}
		}
		return false
	})
	if !dnsEventually(90*time.Second, func() bool { got = dig("www3." + fwd); return strings.Contains(got, "10.99.88.1") }) {
		t.Fatalf("the forwarding zone with the return route: %q", got)
	}

	// The inbound entry point, from the site.
	var entry string
	if !dnsEventually(60*time.Second, func() bool {
		it := addrs.List(ctx, &computepb.ListAddressesRequest{Project: l.p, Region: l.region})
		for {
			ad, err := it.Next()
			if err != nil {
				return false
			}
			if ad.GetPurpose() == "DNS_RESOLVER" && strings.HasSuffix(ad.GetSubnetwork(), "/subnetworks/"+l.network) {
				entry = ad.GetAddress()
				return true
			}
		}
	}) {
		t.Fatal("no DNS_RESOLVER address in the subnet")
	}
	l.hostEventually(st, "the entry point over UDP from the site", "ns", "dnsd -dig db."+priv+" -server "+entry, "10.88.1.99")
	l.hostEventually(st, "the entry point over TCP from the site", "ns", "dnsd -dig db."+priv+" -tcp -server "+entry, "10.88.1.99")
	// A name the private zone lacks is not answered with its record.
	if out, _ := l.host(st, "ns", "dnsd -dig nothing."+priv+" -server "+entry+" 2>&1 || true"); strings.Contains(out, "10.88.1.99") {
		t.Errorf("a name the private zone lacks: %q", out)
	}
}

// onPremSiteFor is a one-tunnel site behind public, answering the HA VPN
// interface gwIP with secret, BGP at inside.2 (asn) to the router at
// inside.1 (routerASN).
func onPremSiteFor(name, public, lan, gwIP, secret, inside string, asn, routerASN int) map[string]any {
	return map[string]any{"name": name, "interfaces": []string{public}, "network": lan, "asn": asn,
		"tunnels": []map[string]any{{"name": "t0", "peerIp": gwIP, "sharedSecret": secret,
			"insideIp": inside + ".2/30", "bgpPeerIp": inside + ".1", "bgpPeerAsn": routerASN}}}
}

// covers: compute.externalVpnGateways.insert, compute.vpnTunnels.insert, compute.routers.patch, compute.routers.getRouterStatus
//
// TestGcloudHAVPNToAnOnPremSite2383 (#2383, round 2), gcloud's compute
// commands as creating-ha-vpn runs them toward a peer VPN gateway:
// vpn-gateways create, external-vpn-gateways create with the on-premises
// site's address, vpn-tunnels create to it, routers add-interface and
// add-bgp-peer; the site's router answers, so the tunnel is ESTABLISHED
// and get-status shows the session UP with the site's range learned.
func TestGcloudHAVPNToAnOnPremSite2383(t *testing.T) {
	h := New(t)
	computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	control := h.Endpoint(EnvControl)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	gdir := t.TempDir()
	cfg := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+cfg)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	pr, rg := "--project="+h.Project(), "--region=us-central1"
	n := fmt.Sprintf("gop-%d", time.Now().UnixNano()%1e6)
	t.Cleanup(func() {
		_, _ = run("compute", "routers", "remove-bgp-peer", n, "--peer-name=peer-0", rg, pr)
		_, _ = run("compute", "routers", "remove-interface", n, "--interface-name=if-0", rg, pr)
		_, _ = run("compute", "vpn-tunnels", "delete", n, rg, pr)
		_, _ = run("compute", "routers", "delete", n, rg, pr)
		_, _ = run("compute", "vpn-gateways", "delete", n, rg, pr)
		_, _ = run("compute", "external-vpn-gateways", "delete", n, pr)
		_, _ = run("compute", "networks", "subnets", "delete", n, rg, pr)
		_, _ = run("compute", "networks", "delete", n, pr)
	})
	gc("compute", "networks", "create", n, "--subnet-mode=custom", pr)
	gc("compute", "networks", "subnets", "create", n, "--network="+n, "--range=10.90.1.0/24", rg, pr)
	gc("compute", "vpn-gateways", "create", n, "--network="+n, rg, pr)
	gwIP := strings.TrimSpace(gc("compute", "vpn-gateways", "describe", n, rg, "--format=value(vpnInterfaces[0].ipAddress)", pr))
	gc("compute", "external-vpn-gateways", "create", n, "--interfaces=0=198.51.100.90", pr)
	gc("compute", "routers", "create", n, "--network="+n, "--asn=64530", rg, pr)
	l := &onPremLab{t: t, ctx: ctx, control: control,
		site: onPremSiteFor(n, "198.51.100.90", "192.168.90.0/24", gwIP, "gcloud-op-secret", "169.254.90", 65090, 64530)}
	l.startSite()
	gc("compute", "vpn-tunnels", "create", n, "--vpn-gateway="+n, "--interface=0", "--peer-external-gateway="+n,
		"--peer-external-gateway-interface=0", "--ike-version=2", "--shared-secret=gcloud-op-secret", "--router="+n, rg, pr)
	gc("compute", "routers", "add-interface", n, "--interface-name=if-0", "--ip-address=169.254.90.1", "--mask-length=30", "--vpn-tunnel="+n, rg, pr)
	gc("compute", "routers", "add-bgp-peer", n, "--peer-name=peer-0", "--interface=if-0", "--peer-ip-address=169.254.90.2", "--peer-asn=65090", rg, pr)
	var got string
	for deadline := time.Now().Add(6 * time.Minute); ; time.Sleep(5 * time.Second) {
		got = gc("compute", "vpn-tunnels", "describe", n, rg, "--format=value(status)", pr)
		if strings.Contains(got, "ESTABLISHED") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("vpn-tunnels describe: %q; the site: %s", got, l.siteJSON())
		}
	}
	for deadline := time.Now().Add(4 * time.Minute); ; time.Sleep(5 * time.Second) {
		got = gc("compute", "routers", "get-status", n, rg, "--format=value(result.bgpPeerStatus[0].status,result.bestRoutes[0].destRange)", pr)
		if strings.Contains(got, "UP") && strings.Contains(got, "192.168.90.0/24") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("routers get-status: %q; the site: %s", got, l.siteJSON())
		}
	}
}

// TestTerraformHAVPNToAnOnPremSite2383 (#2383, round 2), the Google
// provider's resources as its google_compute_ha_vpn_gateway example has
// them toward a peer gateway: a network and subnet, an HA VPN gateway, a
// router, a google_compute_external_vpn_gateway with the on-premises
// site's address, a tunnel to it, the router's interface and BGP peer.
// The site's router answers: the tunnel is ESTABLISHED and the session UP
// with the site's range learned; a second plan is empty; destroy removes
// them.
func TestTerraformHAVPNToAnOnPremSite2383(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	control := h.Endpoint(EnvControl)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	tuns, _ := computeapi.NewVpnTunnelsRESTClient(ctx, opts...)
	routers, _ := computeapi.NewRoutersRESTClient(ctx, opts...)
	gws, _ := computeapi.NewVpnGatewaysRESTClient(ctx, opts...)
	m := newTFModule(t)
	name := fmt.Sprintf("tfop-%d", time.Now().UnixNano()%1e6)
	m.write(fmt.Sprintf(`
resource "google_compute_network" "n" {
  project                 = %[1]q
  name                    = %[2]q
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "s" {
  project       = %[1]q
  region        = "us-central1"
  name          = %[2]q
  network       = google_compute_network.n.id
  ip_cidr_range = "10.91.1.0/24"
}
resource "google_compute_ha_vpn_gateway" "g" {
  project = %[1]q
  region  = "us-central1"
  name    = %[2]q
  network = google_compute_network.n.id
}
resource "google_compute_external_vpn_gateway" "e" {
  project         = %[1]q
  name            = %[2]q
  redundancy_type = "SINGLE_IP_INTERNALLY_REDUNDANT"
  interface {
    id         = 0
    ip_address = "198.51.100.91"
  }
}
resource "google_compute_router" "r" {
  project = %[1]q
  region  = "us-central1"
  name    = %[2]q
  network = google_compute_network.n.name
  bgp {
    asn = 64531
  }
}
resource "google_compute_vpn_tunnel" "t" {
  project                         = %[1]q
  region                          = "us-central1"
  name                            = %[2]q
  vpn_gateway                     = google_compute_ha_vpn_gateway.g.id
  vpn_gateway_interface           = 0
  peer_external_gateway           = google_compute_external_vpn_gateway.e.id
  peer_external_gateway_interface = 0
  shared_secret                   = "terraform-op-secret"
  router                          = google_compute_router.r.id
}
resource "google_compute_router_interface" "i" {
  project    = %[1]q
  region     = "us-central1"
  name       = "if-0"
  router     = google_compute_router.r.name
  ip_range   = "169.254.91.1/30"
  vpn_tunnel = google_compute_vpn_tunnel.t.name
}
resource "google_compute_router_peer" "p" {
  project                   = %[1]q
  region                    = "us-central1"
  name                      = "peer-0"
  router                    = google_compute_router.r.name
  peer_ip_address           = "169.254.91.2"
  peer_asn                  = 65091
  advertised_route_priority = 100
  interface                 = google_compute_router_interface.i.name
}
`, m.project, name))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	g, err := gws.Get(ctx, &computepb.GetVpnGatewayRequest{Project: m.project, Region: "us-central1", VpnGateway: name})
	if err != nil || len(g.GetVpnInterfaces()) == 0 {
		t.Fatalf("the gateway Terraform made: %v %v", g, err)
	}
	l := &onPremLab{t: t, ctx: ctx, control: control, p: m.project, region: "us-central1", tuns: tuns,
		site: onPremSiteFor(name, "198.51.100.91", "192.168.91.0/24", g.GetVpnInterfaces()[0].GetIpAddress(), "terraform-op-secret", "169.254.91", 65091, 64531)}
	l.startSite()
	l.waitTunnel(name, "ESTABLISHED", 6*time.Minute)
	for deadline := time.Now().Add(4 * time.Minute); ; time.Sleep(5 * time.Second) {
		rs, err := routers.GetRouterStatus(ctx, &computepb.GetRouterStatusRouterRequest{Project: m.project, Region: "us-central1", Router: name})
		if err != nil {
			t.Fatal(err)
		}
		up, learned := false, false
		for _, ps := range rs.GetResult().GetBgpPeerStatus() {
			up = up || ps.GetStatus() == "UP"
		}
		for _, b := range rs.GetResult().GetBestRoutes() {
			learned = learned || b.GetDestRange() == "192.168.91.0/24"
		}
		if up && learned {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the session with the site: %v; the site: %s", rs, l.siteJSON())
		}
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := tuns.Get(ctx, &computepb.GetVpnTunnelRequest{Project: m.project, Region: "us-central1", VpnTunnel: name}); err == nil {
		t.Fatal("the tunnel outlived destroy")
	}
}
