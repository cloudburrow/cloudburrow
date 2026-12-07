//go:build compat

package compat

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// covers: compute.interconnectAttachments.insert, compute.routers.update
//
// TestInterconnectAttachmentMTUsThroughTheGoClient2423 (#2423), the
// official compute/apiv1 REST client: three VPC networks with MTU 8896
// (vpc/docs/mtu), each with a Cloud Router and a Dedicated VLAN
// attachment of one connection to an on-premises site, with mtu 1460,
// 1500 and 8896 (network-connectivity/docs/interconnect/concepts/
// terminology#mtu: "1440, 1460, 1500, or 8896"); the site ends each
// attachment with the same MTU. A VM in each network sends real UDP
// datagrams with DF set (Linux's default for UDP) to a host of the site: one of the attachment's
// MTU crosses whole, and one larger is refused on the way with the
// link's MTU, which the VM learns by path MTU discovery (ip route get
// shows it); over the 8896 attachment a jumbo datagram, 8896 bytes in
// all, arrives whole.
func TestInterconnectAttachmentMTUsThroughTheGoClient2423(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	l := &onPremLab{t: t, ctx: ctx, control: h.Endpoint(EnvControl), p: h.Project(), region: "us-central1",
		sfx: fmt.Sprintf("%d", time.Now().UnixNano()%1e6), wait: vpnWait(ctx, t)}
	const lan = "192.168.93.0/24"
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
	netRel := func(n string) string { return "projects/" + l.p + "/global/networks/" + n }

	ic := "ct-mtu-" + l.sfx
	icRel := "projects/" + l.p + "/global/interconnects/" + ic
	l.wait(ics.Insert(ctx, &computepb.InsertInterconnectRequest{Project: l.p, InterconnectResource: &computepb.Interconnect{
		Name: proto.String(ic), Location: proto.String("projects/" + l.p + "/global/interconnectLocations/ord-zone1-7"),
		LinkType: proto.String("LINK_TYPE_ETHERNET_10G_LR"), InterconnectType: proto.String("DEDICATED"), RequestedLinkCount: proto.Int32(1),
		CustomerName: proto.String("Compat Co")}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return ics.Delete(c, &computepb.DeleteInterconnectRequest{Project: l.p, Interconnect: ic})
	})

	mtus := []int{1460, 1500, 8896}
	names := map[int]string{}
	var attachments []map[string]any
	nics := map[string]*computepb.NetworkInterface{}
	for i, mtu := range mtus {
		n := fmt.Sprintf("ct-mtu%d-%s", mtu, l.sfx)
		names[mtu] = n
		cidr := fmt.Sprintf("10.93.%d.0/24", i+1)
		l.wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: l.p, NetworkResource: &computepb.Network{
			Name: proto.String(n), AutoCreateSubnetworks: proto.Bool(false), Mtu: proto.Int32(8896)}}))
		later(func(c context.Context) (*computeapi.Operation, error) {
			return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: l.p, Network: n})
		})
		l.wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: l.p, Region: l.region, SubnetworkResource: &computepb.Subnetwork{
			Name: proto.String(n), Network: proto.String(netRel(n)), IpCidrRange: proto.String(cidr)}}))
		later(func(c context.Context) (*computeapi.Operation, error) {
			return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: l.p, Region: l.region, Subnetwork: n})
		})
		l.wait(l.routers.Insert(ctx, &computepb.InsertRouterRequest{Project: l.p, Region: l.region, RouterResource: &computepb.Router{
			Name: proto.String(n), Network: proto.String(netRel(n)), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(64514)}}}))
		later(func(c context.Context) (*computeapi.Operation, error) {
			return l.routers.Delete(c, &computepb.DeleteRouterRequest{Project: l.p, Region: l.region, Router: n})
		})
		l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
			Name: proto.String(n), Interconnect: proto.String(icRel), Router: proto.String(l.regional("routers", n)), Type: proto.String("DEDICATED"),
			VlanTag8021Q: proto.Int32(int32(110 + i)), CandidateSubnets: []string{fmt.Sprintf("169.254.93.%d/29", 8*i)}, Mtu: proto.Int32(int32(mtu))}}))
		later(func(c context.Context) (*computeapi.Operation, error) {
			return atts.Delete(c, &computepb.DeleteInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: n})
		})
		a, err := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: n})
		if err != nil || a.GetMtu() != int32(mtu) {
			t.Fatalf("attachment %s: %v %v", n, a, err)
		}
		cr, _, _ := strings.Cut(a.GetCloudRouterIpAddress(), "/")
		customer, _, _ := strings.Cut(a.GetCustomerRouterIpAddress(), "/")
		r, err := l.routers.Get(ctx, &computepb.GetRouterRequest{Project: l.p, Region: l.region, Router: n})
		if err != nil {
			t.Fatal(err)
		}
		r.Interfaces = append(r.Interfaces, &computepb.RouterInterface{Name: proto.String("if-ic"),
			LinkedInterconnectAttachment: proto.String(l.regional("interconnectAttachments", n))})
		r.BgpPeers = append(r.BgpPeers, &computepb.RouterBgpPeer{Name: proto.String("peer-ic"), InterfaceName: proto.String("if-ic"),
			PeerIpAddress: proto.String(customer), PeerAsn: proto.Uint32(65093)})
		l.wait(l.routers.Update(ctx, &computepb.UpdateRouterRequest{Project: l.p, Region: l.region, Router: n, RouterResource: r}))
		attachments = append(attachments, map[string]any{"name": fmt.Sprintf("m%d", mtu), "attachment": l.regional("interconnectAttachments", n),
			"vlan": 110 + i, "insideIp": a.GetCustomerRouterIpAddress(), "cloudRouterIp": cr, "bgpPeerAsn": 64514, "mtu": mtu})
		nics["mtu"+strconv.Itoa(mtu)+"-"+l.sfx] = &computepb.NetworkInterface{Network: proto.String(netRel(n)),
			Subnetwork: proto.String(l.regional("subnetworks", n))}
	}

	v := newVPCVMs(ctx, t, h, "us-central1-a")
	v.make(nics)
	l.site = map[string]any{"name": "ct-mtu-" + l.sfx, "network": lan, "asn": 65093, "crossConnects": []string{icRel}, "attachments": attachments,
		"hosts": []map[string]any{{"name": "sink", "ip": "192.168.93.10"}}}
	st := l.startSite()
	l.waitAttachments("the three attachments' links and sessions", 5*time.Minute, func(s siteAttachments) bool {
		n := 0
		for _, a := range s.Attachments {
			if a.Status == "ESTABLISHED" && a.BGP == "ESTABLISHED" && len(a.Learned) == 1 {
				n++
			}
		}
		return n == 3
	})

	// listen starts a receiver on the site's host on port, which appends
	// the size of each datagram it takes there to /tmp/rx<port> (a child
	// of the receiver for each datagram), and returns once its socket is
	// bound: a datagram sent before that would be refused, not received.
	listen := func(port int, within time.Duration) {
		t.Helper()
		out, err := l.host(st, "sink", fmt.Sprintf("rm -f /tmp/rx%d; nohup setsid timeout %d socat -u -b 65536 UDP-RECVFROM:%d,fork SYSTEM:'wc -c >> /tmp/rx%d' </dev/null >/dev/null 2>&1 & "+
			"for i in {1..100}; do if ss -lun | grep -q ':%d '; then echo bound; exit 0; fi; sleep 0.1; done; ss -lun; echo unready",
			port, int(within.Seconds()), port, port, port))
		if !strings.Contains(out, "bound") {
			t.Fatalf("start the receiver on port %d: %v %s", port, err, out)
		}
	}
	// took is whether the receiver's file, as cat printed it, records a
	// datagram of want bytes: a line that is exactly that size. Not a
	// substring: before anything arrives cat prints "cat: /tmp/rx9100: No
	// such file or directory", which holds "100", so the 1460 case's gate
	// on port 9100 passed at once and its measured datagram went before
	// the VM could reach the host (main run 47703074587), the race the
	// gate was added for (main runs 47605371460 and 47667083504).
	took := func(out string, want int) bool {
		for _, line := range strings.Split(out, "\n") {
			if strings.TrimSpace(line) == strconv.Itoa(want) {
				return true
			}
		}
		return false
	}
	// arrived is what the receiver on port took, once it holds a datagram
	// of want bytes or after 15 seconds.
	arrived := func(port, want int) string {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			out, _ := l.host(st, "sink", fmt.Sprintf("cat /tmp/rx%d 2>&1; echo end", port))
			if took(out, want) || time.Now().After(deadline) {
				return out
			}
			time.Sleep(time.Second)
		}
	}
	// path is the VM's and the site's view of the way between them, for a
	// failure.
	path := func(vm string) string {
		return "\nthe VM: " + v.run(vm, "ip route get 192.168.93.10; ip route show") + "\nthe site: " + l.siteJSON()
	}
	for i, mtu := range mtus {
		vm := "mtu" + strconv.Itoa(mtu) + "-" + l.sfx
		// The VM's interface takes its network's MTU, 8896.
		v.eventually("the VM's MTU", vm, "ip -o link show dev vpc0", "mtu 8896")
		// The VM reaches the site's host over its attachment: a small
		// datagram arrives. The sessions being up is not enough: the route
		// the VM's Cloud Router learned reaches the VM's network a few
		// seconds later (main runs 47605371460 and 47667083504 sent the
		// datagram below before it had, and it was lost).
		reach := 9100 + i
		listen(reach, 4*time.Minute)
		deadline := time.Now().Add(3 * time.Minute)
		for {
			v.run(vm, fmt.Sprintf("head -c 100 /dev/zero | socat -u - UDP:192.168.93.10:%d", reach))
			if took(arrived(reach, 100), 100) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no datagram from %s reached the site's host over the %d attachment in 3 minutes%s", vm, mtu, path(vm))
			}
		}
		// Each datagram below is sent once, and must arrive whole.
		port := 9200 + i
		listen(port, time.Minute)
		if mtu == 8896 {
			// A jumbo datagram, 8896 bytes with its headers, with DF: whole.
			v.run(vm, fmt.Sprintf("head -c 8868 /dev/zero | socat -u -b 65536 - UDP:192.168.93.10:%d; sleep 1", port))
			if got := arrived(port, 8868); !took(got, 8868) {
				t.Fatalf("the 8896-byte datagram over the 8896 attachment: the host received %q%s", got, path(vm))
			}
			if out := v.run(vm, "ip route get 192.168.93.10"); strings.Contains(out, " mtu ") {
				t.Fatalf("a path MTU learned over the 8896 attachment: %s", out)
			}
			continue
		}
		// A datagram of the attachment's MTU crosses whole.
		payload := mtu - 28
		v.run(vm, fmt.Sprintf("head -c %d /dev/zero | socat -u -b 65536 - UDP:192.168.93.10:%d; sleep 1", payload, port))
		if got := arrived(port, payload); !took(got, payload) {
			t.Fatalf("a %d-byte datagram over the %d attachment: the host received %q%s", mtu, mtu, got, path(vm))
		}
		// One 20 bytes larger is refused with the link's MTU, which the VM
		// then routes by.
		v.eventually(fmt.Sprintf("the %d attachment's MTU learned by path MTU discovery", mtu), vm,
			fmt.Sprintf("head -c %d /dev/zero | socat -u - UDP:192.168.93.10:9; sleep 1; ip route get 192.168.93.10", payload+20),
			fmt.Sprintf("mtu %d", mtu))
	}
}
