package main

import (
	"context"
	"net/netip"
	"strings"
	"testing"
)

// TestEveryRefusalOfMainRun49123174743IsAttributed2756: the refused lines
// of main run 49123174743 that named no pod or process ("the node" with
// nothing more, "pod ?"), as the sink now writes them, each name what sent
// them once tail has put the source before " from": the kernel's port
// unreachable (the 1,024-packet bursts to 127.0.0.11), Docker's resolver
// forwarding from inside the node, a process of the node, and a Kubernetes
// Engine node's own IPv6 address.
func TestEveryRefusalOfMainRun49123174743IsAttributed2756(t *testing.T) {
	n := &node_{
		addr: netip.MustParsePrefix("172.18.0.2/16"),
		net6: []netip.Prefix{netip.MustParsePrefix("fc00:f853:ccd:e793::4/64")},
	}
	source := func(ip string) string { return n.source(context.Background(), ip) }
	// No pod lookups: every source here is the node's.
	for _, c := range []struct {
		in, want string
		packets  int
	}{
		{"EGRESS refused-icmp 127.0.0.11 type 3 code 3 answering udp 127.0.0.11:46322 packets 1007 the kernel from 172.18.0.2",
			"EGRESS refused-icmp 127.0.0.11 type 3 code 3 answering udp 127.0.0.11:46322 packets 1007 the kernel the node from 172.18.0.2", 1007},
		{"EGRESS refused-udp 168.63.129.16:53 packets 2 process outside the node from 172.18.0.2",
			"EGRESS refused-udp 168.63.129.16:53 packets 2 process outside the node the node from 172.18.0.2", 2},
		{"EGRESS refused-udp 127.0.0.11:58794 packets 1 process containerd[201] from 172.18.0.2",
			"EGRESS refused-udp 127.0.0.11:58794 packets 1 process containerd[201] the node from 172.18.0.2", 1},
		{"EGRESS refused-tcp [fc00:f853:ccd:e793::3]:6443 packets 8 dns cloudburrow-ci-gke-d6788dd9-control-plane process kubelet[812] from fc00:f853:ccd:e793::4",
			"EGRESS refused-tcp [fc00:f853:ccd:e793::3]:6443 packets 8 dns cloudburrow-ci-gke-d6788dd9-control-plane process kubelet[812] the node from fc00:f853:ccd:e793::4", 8},
	} {
		got, packets := attribute(c.in, source)
		if got != c.want || packets != c.packets {
			t.Errorf("%q:\n got %q (%d packets)\nwant %q (%d)", c.in, got, packets, c.want, c.packets)
		}
		if strings.Contains(got, "pod ?") {
			t.Errorf("%q is unattributed", got)
		}
	}
	if !n.isNode("fc00:f853:ccd:e793::4") || n.isNode("fc00:f853:ccd:e793::3") || n.isNode("10.244.0.5") {
		t.Error("isNode: the node's IPv6 address is not the node's, or another's is")
	}
}

// TestTheKindNetworksIPv6SubnetIsTheNodes2756: CBKBF6 lets the node's own
// IPv6 subnet of the kind network by, out of eth0, before its NFLOG and
// REJECTs, as the IPv4 chain lets the kind network's subnet by; nothing
// else is let by that was not before, and a node without IPv6 on the kind
// network gets no such line.
func TestTheKindNetworksIPv6SubnetIsTheNodes2756(t *testing.T) {
	without := (&node_{}).ruleLines6()
	n := &node_{net6: globalPrefixes6("fc00:f853:ccd:e793::4/64\nfe80::1/64\n2001:db8::4/64\n")}
	with := n.ruleLines6()
	if len(n.net6) != 2 {
		t.Fatalf("globalPrefixes6 = %v, want the two global addresses", n.net6)
	}
	if len(with) != len(without)+2 {
		t.Fatalf("%d lines with the node's IPv6 subnets, %d without; want two more:\n%s", len(with), len(without), strings.Join(with, "\n"))
	}
	nflog := -1
	for i, l := range with {
		if strings.Contains(l, "-j NFLOG") {
			nflog = i
		}
	}
	for _, want := range []string{
		"ip6tables -A CBKBF6 -d fc00:f853:ccd:e793::/64 -o eth0 -j RETURN",
		"ip6tables -A CBKBF6 -d 2001:db8::/64 -o eth0 -j RETURN",
	} {
		at := -1
		for i, l := range with {
			if strings.TrimSpace(l) == want {
				at = i
			}
		}
		if at < 0 || nflog < 0 || at > nflog {
			t.Errorf("%q at %d, the NFLOG rule at %d: want it before", want, at, nflog)
		}
	}
	if last := strings.TrimSpace(with[len(with)-1]); last != "ip6tables -A CBKBF6 -j REJECT" {
		t.Errorf("the chain ends %q, want its REJECT", last)
	}
}

// TestADNSForwardToGooglesServerIsGoogle2756: the sink's line for a query
// Docker's resolver forwarded to the host's upstream server ("to
// ADDR:PORT") is GOOGLE when that server is Google's, whatever the name.
func TestADNSForwardToGooglesServerIsGoogle2756(t *testing.T) {
	for line, want := range map[string]bool{
		"EGRESS dns nosuchhost type 1 to 8.8.8.8:53 from 172.18.0.2":          true,
		"EGRESS dns nosuchhost type 1 to 168.63.129.16:53 from 172.18.0.2":    false,
		"EGRESS dns storage.googleapis.com type 1 to 1.1.1.1:53 from 1.2.3.4": true,
		"EGRESS dns nosuchhost type 1 from 10.244.0.5":                        false,
	} {
		if got := isGoogle(line); got != want {
			t.Errorf("isGoogle(%q) = %v, want %v", line, got, want)
		}
	}
}
