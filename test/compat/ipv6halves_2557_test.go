//go:build compat

package compat

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// TestExternalIPv6SubnetHalves2557 (#2557), with the Go compute client:
// on a subnet with a Google-provided external IPv6 /64, "IP addresses for
// VMs must be from the first half (/65) ... and IP addresses for load
// balancing must be from the second half (/65)"
// (vpc/docs/reserve-static-external-ip-address, re-read 2026-12-05):
//   - a VM-type address and a dual-stack VM's DIRECT_IPV6 address are of
//     the first /65, a NETLB-type address and an external IPv6
//     forwarding rule's ephemeral /96 of the second;
//   - a VM-type address given in the second half, a NETLB one given in
//     the first and a forwarding rule given a first-half /96 are each
//     refused, 400 ("otherwise, Google Cloud returns an error",
//     vpc/docs/subnets);
//   - an internal subnet has no halves, and its first and last /96
//     cannot be given ("reserved for system use", vpc/docs/subnets).
//
// covers: compute.addresses.insert, compute.addresses.get, compute.forwardingRules.insert, compute.forwardingRules.get, compute.instances.insert, compute.instances.get
func TestExternalIPv6SubnetHalves2557(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without Compute Engine
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("h57-%s-%d", s, sfx) }
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = frs.Close() })
	addrs, _ := computeapi.NewAddressesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = addrs.Close() })
	hcs, _ := computeapi.NewRegionHealthChecksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = hcs.Close() })
	bss, _ := computeapi.NewRegionBackendServicesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = bss.Close() })
	vms, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = vms.Close() })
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
	refused := func(what, want string, op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if computeCode(err) != 400 || !strings.Contains(fmt.Sprint(err), want) {
			t.Errorf("%s: %v, want 400 with %q", what, err, want)
		}
	}

	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false), EnableUlaInternalIpv6: proto.Bool(true)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	netRel := "projects/" + p + "/global/networks/" + n("net")
	ranges := map[string]netip.Prefix{}
	for _, s := range []struct{ name, cidr, access string }{{n("ext"), "10.91.0.0/24", "EXTERNAL"}, {n("int"), "10.92.0.0/24", "INTERNAL"}} {
		wait("the subnetwork " + s.name)(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
			Name: proto.String(s.name), IpCidrRange: proto.String(s.cidr), Network: proto.String(netRel),
			StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String(s.access)}}))
		name := s.name
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: name})
		})
		so, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: s.name})
		if err != nil {
			t.Fatal(err)
		}
		r, err := netip.ParsePrefix(so.GetIpv6CidrRange())
		if err != nil || r.Bits() != 64 {
			t.Fatalf("%s's IPv6 range: %q %v", s.name, so.GetIpv6CidrRange(), err)
		}
		ranges[s.access] = r
	}
	extSub := "projects/" + p + "/regions/" + region + "/subnetworks/" + n("ext")
	intSub := "projects/" + p + "/regions/" + region + "/subnetworks/" + n("int")
	// at is the i-th /96 (its first address) of the /64 r.
	at := func(r netip.Prefix, i uint32) string {
		b := r.Addr().As16()
		binary.BigEndian.PutUint32(b[8:12], i)
		return netip.AddrFrom16(b).String()
	}
	ext := ranges["EXTERNAL"]
	first := netip.PrefixFrom(ext.Addr(), 65)
	second := netip.PrefixFrom(netip.MustParseAddr(at(ext, 1<<31)), 65)
	inHalf := func(what, addr string, half netip.Prefix) {
		t.Helper()
		a, err := netip.ParseAddr(strings.TrimSuffix(addr, "/96"))
		if err != nil || !half.Contains(a) {
			t.Errorf("%s: %q, want an address of %s", what, addr, half)
		}
	}

	// The addresses chosen.
	for _, a := range []struct{ name, et string }{{n("vm6"), ""}, {n("lb6"), "NETLB"}} {
		ad := &computepb.Address{Name: proto.String(a.name), AddressType: proto.String("EXTERNAL"), IpVersion: proto.String("IPV6"), Subnetwork: proto.String(extSub)}
		if a.et != "" {
			ad.Ipv6EndpointType = proto.String(a.et)
		}
		wait("the address " + a.name)(addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: ad}))
		name := a.name
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return addrs.Delete(c, &computepb.DeleteAddressRequest{Project: p, Region: region, Address: name})
		})
	}
	vm6, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: n("vm6")})
	if err != nil || vm6.GetIpv6EndpointType() != "VM" {
		t.Fatalf("vm6: %v %v", vm6, err)
	}
	inHalf("a VM-type address", vm6.GetAddress(), first)
	lb6, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: n("lb6")})
	if err != nil || lb6.GetIpv6EndpointType() != "NETLB" {
		t.Fatalf("lb6: %v %v", lb6, err)
	}
	inHalf("a NETLB-type address", lb6.GetAddress(), second)

	// An external forwarding rule's ephemeral /96.
	wait("the health check")(hcs.Insert(ctx, &computepb.InsertRegionHealthCheckRequest{Project: p, Region: region, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String(n("hc")), Type: proto.String("TCP"), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(80)}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return hcs.Delete(c, &computepb.DeleteRegionHealthCheckRequest{Project: p, Region: region, HealthCheck: n("hc")})
	})
	wait("the backend service")(bss.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: p, Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(n("bs")), Protocol: proto.String("TCP"), LoadBalancingScheme: proto.String("EXTERNAL"),
		HealthChecks: []string{"projects/" + p + "/regions/" + region + "/healthChecks/" + n("hc")}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return bss.Delete(c, &computepb.DeleteRegionBackendServiceRequest{Project: p, Region: region, BackendService: n("bs")})
	})
	rule := func(name, port, ip string) *computepb.InsertForwardingRuleRequest {
		fr := &computepb.ForwardingRule{Name: proto.String(name), LoadBalancingScheme: proto.String("EXTERNAL"), IPProtocol: proto.String("TCP"),
			Ports: []string{port}, IpVersion: proto.String("IPV6"), NetworkTier: proto.String("PREMIUM"), Subnetwork: proto.String(extSub),
			BackendService: proto.String("projects/" + p + "/regions/" + region + "/backendServices/" + n("bs"))}
		if ip != "" {
			fr.IPAddress = proto.String(ip)
		}
		return &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: fr}
	}
	wait("the ephemeral rule")(frs.Insert(ctx, rule(n("eph"), "80", "")))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return frs.Delete(c, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: n("eph")})
	})
	eph, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: n("eph")})
	if err != nil {
		t.Fatal(err)
	}
	inHalf("an external rule's ephemeral /96", eph.GetIPAddress(), second)

	// The wrong halves refused.
	op, err := addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: &computepb.Address{
		Name: proto.String(n("vmwrong")), AddressType: proto.String("EXTERNAL"), IpVersion: proto.String("IPV6"), Subnetwork: proto.String(extSub),
		Address: proto.String(at(ext, 1<<31+7))}})
	refused("a VM-type address of the second half", "first half", op, err)
	op, err = addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: &computepb.Address{
		Name: proto.String(n("lbwrong")), AddressType: proto.String("EXTERNAL"), IpVersion: proto.String("IPV6"), Subnetwork: proto.String(extSub),
		Ipv6EndpointType: proto.String("NETLB"), Address: proto.String(at(ext, 7))}})
	refused("a NETLB-type address of the first half", "second half", op, err)
	op, err = frs.Insert(ctx, rule(n("rulewrong"), "81", at(ext, 8)))
	refused("an external rule given a first-half /96", "second half", op, err)

	// The internal subnet's first and last /96.
	intR := ranges["INTERNAL"]
	for _, i := range []uint32{0, 1<<32 - 1} {
		op, err = addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: &computepb.Address{
			Name: proto.String(n("inres")), AddressType: proto.String("INTERNAL"), IpVersion: proto.String("IPV6"), Subnetwork: proto.String(intSub),
			Address: proto.String(at(intR, i))}})
		refused(fmt.Sprintf("the internal subnet's /96 %d", i), "reserved for system use", op, err)
	}

	// A dual-stack VM's external IPv6 address.
	wait("the VM")(vms.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: a1VM(n("vm"), zone,
		&computepb.NetworkInterface{Subnetwork: proto.String(extSub), StackType: proto.String("IPV4_IPV6")}, nil)}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return vms.Delete(c, &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: n("vm")})
	})
	vm, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: n("vm")})
	if err != nil || len(vm.GetNetworkInterfaces()) != 1 || len(vm.GetNetworkInterfaces()[0].GetIpv6AccessConfigs()) != 1 {
		t.Fatalf("the VM: %v %v", vm, err)
	}
	inHalf("a VM's DIRECT_IPV6 address", vm.GetNetworkInterfaces()[0].GetIpv6AccessConfigs()[0].GetExternalIpv6(), first)
}
