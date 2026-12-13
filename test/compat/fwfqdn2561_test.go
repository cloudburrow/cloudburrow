//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"golang.org/x/crypto/ssh"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/protobuf/proto"
)

// TestFirewallPolicyFQDNObjectsOnVMs2561 (#2561): a global network
// firewall policy's rules name hosts by FQDN, resolved through a Cloud DNS
// private zone bound to the network, through the official Compute Go
// client:
//   - a malformed name (a wildcard) and an ingress rule's destFqdns are
//     refused with 400; the rules keep their names as given, with 64 rule
//     attributes each;
//   - an ingress allow from srcFqdns client.ZONE admits cli1, whose
//     address the record holds, and not cli2 (the implied deny);
//   - an egress deny to destFqdns blocked.ZONE (srv's address) stops cli1's
//     connection to srv, and not to cli2;
//   - the record changed through the Cloud DNS API to cli2's address
//     (TTL 30 s): after its TTL cli2 is admitted, and cli1, whose address
//     the name no longer returns, is not.
func TestFirewallPolicyFQDNObjectsOnVMs2561(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute) // skips without it
	opts := computeOpts(t, h)
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("fwq-%s-%d", s, sfx) }
	start := time.Now()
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
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = insts.Close() })
	gfp, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = gfp.Close() })

	netRel := "projects/" + p + "/global/networks/" + n("net")
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(n("sub")), Network: proto.String(netRel), IpCidrRange: proto.String("10.76.0.0/24")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	})

	// The VMs, each listening on 9001 and 9002.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	ports := []string{"9001", "9002"}
	script := "#!/bin/bash\nfor p in " + strings.Join(ports, " ") + "; do systemd-run --unit=listen-$p nc -lk $p; done\n"
	srv, cli1, cli2 := n("srv"), n("cli1"), n("cli2")
	vms := []string{srv, cli1, cli2}
	t.Cleanup(func() {
		var wg sync.WaitGroup
		for _, v := range vms {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: v}); err == nil {
					_ = op.Wait(context.Background())
				}
			}()
		}
		wg.Wait()
	})
	var wg sync.WaitGroup
	for _, v := range vms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
				Name:        proto.String(v),
				MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
				Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
					InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
				NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String("regions/" + region + "/subnetworks/" + n("sub"))}},
				Metadata: &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String(script)},
					{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
			}})
			if err == nil {
				err = o.Wait(ctx)
			}
			if err != nil {
				t.Errorf("the instance %s: %v", v, err)
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	ip := map[string]string{}
	for _, v := range vms {
		in, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: v})
		if err != nil {
			t.Fatal(err)
		}
		ip[v] = in.GetNetworkInterfaces()[0].GetNetworkIP()
	}

	// The private zone bound to the network: client.ZONE is cli1,
	// blocked.ZONE is srv.
	domain := fmt.Sprintf("fq%d.internal.", sfx)
	mz := n("zone")
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: mz, DnsName: domain, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: netRel}}}}).Do(); err != nil {
		t.Fatalf("the zone: %v", err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, mz) })
	for name, target := range map[string]string{"client.": cli1, "blocked.": srv} {
		if _, err := svc.ResourceRecordSets.Create(p, mz, &dnsv1.ResourceRecordSet{Name: name + domain, Type: "A", Ttl: 30,
			Rrdatas: []string{ip[target]}}).Do(); err != nil {
			t.Fatal(err)
		}
	}
	client, blocked := "client."+strings.TrimSuffix(domain, "."), "blocked."+strings.TrimSuffix(domain, ".")

	// The policy.
	wait("the policy")(gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n("pol"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.Delete(c, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol")})
	})
	bad := fwpRule(90, "INGRESS", "allow", nil, "9001")
	bad.Match.SrcFqdns = []string{"*." + strings.TrimSuffix(domain, ".")}
	if _, err := gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol"), FirewallPolicyRuleResource: bad}); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("a wildcard name: %v, want 400", err)
	}
	bad = fwpRule(91, "INGRESS", "allow", []string{"10.0.0.0/8"}, "9001")
	bad.Match.DestFqdns = []string{client}
	if _, err := gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol"), FirewallPolicyRuleResource: bad}); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("destFqdns in an ingress rule: %v, want 400", err)
	}
	allow := fwpRule(100, "INGRESS", "allow", nil, "9001")
	allow.Match.SrcFqdns = []string{client}
	deny := fwpRule(101, "EGRESS", "deny", nil, "9002")
	deny.Match.DestFqdns = []string{blocked + "."}
	for _, r := range []*computepb.FirewallPolicyRule{allow, deny, fwpRule(102, "INGRESS", "allow", []string{"10.0.0.0/8"}, "9002")} {
		wait(fmt.Sprintf("the rule %d", r.GetPriority()))(gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol"), FirewallPolicyRuleResource: r}))
	}
	got, err := gfp.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol"), Priority: proto.Int32(101)})
	if err != nil {
		t.Fatal(err)
	}
	if fq := got.GetMatch().GetDestFqdns(); len(fq) != 1 || fq[0] != blocked+"." || got.GetRuleTupleCount() != 64+2 {
		t.Errorf("the egress rule: %v", got)
	}
	wait("the association")(gfp.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol"),
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("a"), AttachmentTarget: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.RemoveAssociation(c, &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("pol"), Name: proto.String("a")})
	})
	t.Logf("setup %s", time.Since(start).Round(time.Second))

	run := func(vm, cmd string) string {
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
	for _, v := range vms {
		deadline := time.Now().Add(3 * time.Minute)
		for {
			out := run(v, "ss -ltn")
			if strings.Contains(out, ":9001 ") && strings.Contains(out, ":9002 ") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never listened: %s", v, out)
			}
			time.Sleep(3 * time.Second)
		}
	}
	probe := func(from, to, port string) bool {
		t.Helper()
		return strings.Contains(run(from, "nc -z -w 3 "+ip[to]+" "+port+" && echo OPEN || echo CLOSED"), "OPEN")
	}
	eventually := func(what, from, to, port string, want bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for probe(from, to, port) != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s -> %s:%s open=%v, want %v\n%s:\n%s\n%s:\n%s", what, from, to, port, !want, want,
					to, run(to, "sudo nft list ruleset"), from, run(from, "sudo nft list ruleset"))
			}
			time.Sleep(3 * time.Second)
		}
	}
	eventually("srcFqdns admits the address its name resolves to", cli1, srv, "9001", true)
	eventually("destFqdns denies the address its name resolves to", cli1, srv, "9002", false)
	for _, c := range []struct {
		what     string
		from, to string
		port     string
		open     bool
	}{
		{"srcFqdns does not admit another address", cli2, srv, "9001", false},
		{"destFqdns does not deny another address", cli1, cli2, "9002", true},
	} {
		if got := probe(c.from, c.to, c.port); got != c.open {
			t.Errorf("%s: %s -> %s:%s open=%v, want %v", c.what, c.from, c.to, c.port, got, c.open)
		}
	}
	t.Logf("enforced %s", time.Since(start).Round(time.Second))

	// The record changes: client.ZONE is cli2 now.
	if _, err := svc.ResourceRecordSets.Patch(p, mz, "client."+domain, "A", &dnsv1.ResourceRecordSet{Name: "client." + domain, Type: "A", Ttl: 30,
		Rrdatas: []string{ip[cli2]}}).Do(); err != nil {
		t.Fatal(err)
	}
	changed := time.Now()
	eventually("after the TTL the name's new address is admitted", cli2, srv, "9001", true)
	eventually("after the TTL the address the name no longer returns is not", cli1, srv, "9001", false)
	t.Logf("refreshed %s after the change; total %s", time.Since(changed).Round(time.Second), time.Since(start).Round(time.Second))
}
