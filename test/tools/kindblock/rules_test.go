package main

import (
	"encoding/binary"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// packet is what a rule matches on: the destination, the protocol and
// whether the sink's mark is on it.
type packet struct {
	dst    string // ip:port
	proto  string // tcp or udp
	marked bool
	// local is a destination that is an address of the node (addrtype's
	// LOCAL): one on its loopback interface.
	local bool
}

// verdict evaluates chain's rules among lines, as iptables would for a new
// outbound packet that is not on the loopback interface and is not a reply,
// and returns the first matching rule's target ("RETURN", "ACCEPT",
// "REJECT", or "DNAT ip:port"), or "" when none matches. An NFLOG rule
// does not end the chain (verdictLogged).
func verdict(t *testing.T, lines []string, chain string, p packet) string {
	t.Helper()
	v, _ := verdictLogged(t, lines, chain, p)
	return v
}

// verdictLogged is verdict, and whether an NFLOG rule of nflogGroup
// matched the packet before it.
func verdictLogged(t *testing.T, lines []string, chain string, p packet) (string, bool) {
	t.Helper()
	logged := false
	host, port, err := net.SplitHostPort(p.dst)
	if err != nil {
		t.Fatal(err)
	}
	dst := netip.MustParseAddr(host)
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 4 || f[0] != "iptables" {
			continue
		}
		i := 1
		if f[i] == "-t" {
			i += 2
		}
		if f[i] != "-A" || f[i+1] != chain {
			continue
		}
		f = f[i+2:]
		match, target := true, ""
		for j := 0; j < len(f); j++ {
			switch f[j] {
			case "-d":
				j++
				if !netip.MustParsePrefix(f[j]).Contains(dst) {
					match = false
				}
			case "-p":
				j++
				if f[j] != p.proto {
					match = false
				}
			case "--dport":
				j++
				if f[j] != port {
					match = false
				}
			case "-o", "--ctdir":
				j++
				match = false // the loopback interface, a reply: not this packet
			case "-m":
				j++
			case "--dst-type":
				j++
				if f[j] != "LOCAL" || !p.local {
					match = false
				}
			case "!":
				j++ // "! --mark X": the next flag is negated
				if f[j] == "--mark" {
					j++
					if p.marked {
						match = false
					}
				}
			case "--mark":
				j++
				if !p.marked {
					match = false
				}
			case "-j":
				j++
				target = f[j]
			case "--to-destination":
				j++
				target += " " + f[j]
			case "--reject-with", "--nflog-prefix", "--nflog-size":
				j++
			case "--nflog-group":
				j++
				if f[j] != strconv.Itoa(nflogGroup) {
					t.Errorf("%q: NFLOG group %s, want %d", l, f[j], nflogGroup)
				}
			}
		}
		if match && target == "NFLOG" {
			logged = true
			continue
		}
		if match {
			return target, logged
		}
	}
	return "", logged
}

// The instance's own ports on the host's gateway and the cluster's
// addresses pass both tables; DNS but the cluster's, every address off the
// machine, Google's metadata server and the sink's own 198.18.0.1 go to
// the sink, and the filter table refuses what the nat table let by off the
// machine (#2390; main run 47127606197's 8080, 9007 and 9031).
func TestRulesPassTheInstanceAndSinkTheRest(t *testing.T) {
	const sinkTCP, sinkUDP, sinkDNS = "DNAT 172.18.0.2:25999", "DNAT 172.18.0.2:25998", "DNAT 172.18.0.2:25353"
	engine := &node_{
		addr: netip.MustParsePrefix("172.18.0.2/16"), resolver: "172.18.0.1",
		hosts: []string{"172.18.0.1"}, cluster: []string{"10.244.0.0/16", "10.96.0.0/16"},
	}
	desktop := &node_{
		addr: netip.MustParsePrefix("172.18.0.2/16"), resolver: "192.168.65.7",
		hosts: []string{"192.168.65.7", "192.168.65.254"}, cluster: []string{"10.244.0.0/16", "10.96.0.0/16"},
	}
	for _, c := range []struct {
		name      string
		n         *node_
		p         packet
		nat, filt string
	}{
		{"the instance's front on the host's gateway", engine, packet{"172.18.0.1:8080", "tcp", false, false}, "RETURN", "RETURN"},
		{"the instance's port 9007 on the host's gateway", engine, packet{"172.18.0.1:9007", "tcp", false, false}, "RETURN", "RETURN"},
		{"the instance's port 9031 on the host's gateway", engine, packet{"172.18.0.1:9031", "tcp", false, false}, "RETURN", "RETURN"},
		{"a Service of the cluster", engine, packet{"10.96.0.20:9031", "tcp", false, false}, "RETURN", "RETURN"},
		{"a pod", engine, packet{"10.244.0.14:8080", "tcp", false, false}, "RETURN", "RETURN"},
		{"another container on the kind network", engine, packet{"172.18.0.5:5000", "tcp", false, false}, "RETURN", "RETURN"},
		{"the cluster's DNS", engine, packet{"10.96.0.10:53", "udp", false, false}, "RETURN", "RETURN"},
		{"Docker's resolver, unmarked", engine, packet{"172.18.0.1:53", "udp", false, false}, sinkDNS, ""},
		{"Docker's resolver over TCP, unmarked", engine, packet{"172.18.0.1:53", "tcp", false, false}, sinkDNS, ""},
		{"the sink's relayed query", engine, packet{"172.18.0.1:53", "udp", true, false}, "RETURN", ""},
		{"a public resolver", engine, packet{"8.8.8.8:53", "udp", false, false}, sinkDNS, "REJECT"},
		{"the sink's answer, 198.18.0.1", engine, packet{"198.18.0.1:8080", "tcp", false, false}, sinkTCP, "REJECT"},
		{"a Google address", engine, packet{"142.250.80.10:443", "tcp", false, false}, sinkTCP, "REJECT"},
		{"Docker Hub", engine, packet{"44.208.254.194:443", "tcp", false, false}, sinkTCP, "REJECT"},
		{"QUIC off the machine", engine, packet{"142.250.80.10:443", "udp", false, false}, sinkUDP, "REJECT"},
		{"Google's metadata server", engine, packet{"169.254.169.254:80", "tcp", false, false}, sinkTCP, "REJECT"},
		{"Google's metadata server's DNS", engine, packet{"169.254.169.254:53", "udp", false, false}, sinkDNS, "REJECT"},
		// A Cloud DNS cluster's node DNS server, on the node's loopback
		// (PR #2456's run 47181621262, gke 10: kube-proxy's lookups).
		{"the node DNS server on the metadata address", engine, packet{dst: "169.254.169.254:53", proto: "udp", local: true}, "RETURN", ""},
		{"the node DNS server over TCP", engine, packet{dst: "169.254.169.254:53", proto: "tcp", local: true}, "RETURN", ""},
		{"NodeLocal DNSCache's address on the node", engine, packet{dst: "169.254.20.10:53", proto: "udp", local: true}, "RETURN", ""},
		// Private Google Access addresses at 443 and 80 are left to
		// kube-proxy, which sends them to the Google API relay's Service
		// (#2689); not DNATed there, the filter refuses them. Any other
		// port goes to the sink.
		{"private.googleapis.com at 443", engine, packet{"199.36.153.8:443", "tcp", false, false}, "RETURN", "REJECT"},
		{"restricted.googleapis.com at 80", engine, packet{"199.36.153.6:80", "tcp", false, false}, "RETURN", "REJECT"},
		{"private.googleapis.com at another port", engine, packet{"199.36.153.9:8443", "tcp", false, false}, sinkTCP, "REJECT"},
		{"private.googleapis.com over QUIC", engine, packet{"199.36.153.8:443", "udp", false, false}, sinkUDP, "REJECT"},
		{"Docker Desktop's host gateway", desktop, packet{"192.168.65.254:8080", "tcp", false, false}, "RETURN", "RETURN"},
		{"Docker Desktop's HTTP proxy", desktop, packet{"192.168.65.5:3128", "tcp", false, false}, sinkTCP, "REJECT"},
	} {
		lines := c.n.ruleLines()
		for _, l := range lines {
			if strings.Contains(l, " CBKBF ") && strings.HasSuffix(l, "-j ACCEPT") {
				t.Fatalf("%q: an ACCEPT ends FORWARD and OUTPUT before kube-proxy's REJECT of a Service with no endpoint", l)
			}
		}
		if got := verdict(t, lines, "CBKB", c.p); got != c.nat {
			t.Errorf("%s (%s %s): the nat table's verdict = %q, want %q", c.name, c.p.proto, c.p.dst, got, c.nat)
		}
		if c.filt == "" {
			continue // DNAT'd to the node's own sink: INPUT, not FORWARD or OUTPUT
		}
		got, logged := verdictLogged(t, lines, "CBKBF", c.p)
		if got != c.filt {
			t.Errorf("%s (%s %s): the filter table's verdict = %q, want %q", c.name, c.p.proto, c.p.dst, got, c.filt)
		}
		// Every refusal is copied to the sink first (#2756), and nothing
		// the table lets by is.
		if logged != (got == "REJECT") {
			t.Errorf("%s (%s %s): NFLOG before the verdict %q = %v, want %v", c.name, c.p.proto, c.p.dst, got, logged, got == "REJECT")
		}
	}
}

func TestSearchDomainsAreTheRunnersCloudsOnly(t *testing.T) {
	got := strings.Join(searchDomains("abc.cx.internal.cloudapp.net\nAbc.cx.internal.cloudapp.net.\ncluster.local\nsvc.cluster.local\nlan\n.\n"), ",")
	if want := "abc.cx.internal.cloudapp.net"; got != want {
		t.Errorf("searchDomains = %q, want %q", got, want)
	}
}

// The sink, as kindblock starts it on a node, answers a name under the
// node's search domains NXDOMAIN, unlogged, so the resolver goes on to the
// name itself; it still answers and logs every other name, Google's among
// them, and relays nothing it should not.
func TestSinkEndsNoSearchWalk(t *testing.T) {
	dir := t.TempDir()
	bin := os.Getenv("KINDBLOCK_TEST_SINK") // a prebuilt linux sink
	if bin == "" {
		if runtime.GOOS != "linux" {
			t.Skip("the sink is Linux's (SO_MARK): run on Linux, or with KINDBLOCK_TEST_SINK in a Linux container")
		}
		bin = filepath.Join(dir, "sink")
		build := exec.Command("go", "build", "-o", bin, "../../compat/testdata/egress/sink")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build the sink: %v\n%s", err, out)
		}
	}
	u, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dnsAddr := u.LocalAddr().String()
	u.Close()
	logPath, ready := filepath.Join(dir, "egress.log"), filepath.Join(dir, "ready")
	sink := exec.Command(bin, "-log", logPath, "-ready", ready, "-dns-listen", dnsAddr,
		"-tcp-listen", "127.0.0.1:0", "-udp-listen", "127.0.0.1:0",
		"-dns-nxdomain-under", "abc.cx.internal.cloudapp.net")
	if err := sink.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Process.Kill(); _ = sink.Wait() })
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the sink did not start")
		}
	}
	const nx, answered = 3, 0
	for name, want := range map[string]int{
		"storage.cloudburrow.svc.cluster.local.abc.cx.internal.cloudapp.net":          nx,
		"cloudburrow-host.cloudburrow.svc.cluster.local.abc.cx.internal.cloudapp.net": nx,
		"host.docker.internal.abc.cx.internal.cloudapp.net":                           nx,
		"metadata.google.internal.abc.cx.internal.cloudapp.net":                       nx,
		"metadata.google.internal":                                                    answered,
		"oauth2.googleapis.com":                                                       answered,
		"registry-1.docker.io":                                                        answered,
		"abc.cx.internal.cloudapp.net":                                                answered,
		"notabc.cx.internal.cloudapp.net":                                             answered,
	} {
		rcode, a := query(t, dnsAddr, name)
		if rcode != want {
			t.Errorf("%s: rcode %d, want %d", name, rcode, want)
		}
		if want == answered && a != "198.18.0.1" {
			t.Errorf("%s: answered %q, want 198.18.0.1", name, a)
		}
	}
	time.Sleep(200 * time.Millisecond)
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(b)
	for _, l := range []string{"metadata.google.internal", "oauth2.googleapis.com", "registry-1.docker.io", "abc.cx.internal.cloudapp.net", "notabc.cx.internal.cloudapp.net"} {
		if !strings.Contains(log, "EGRESS dns "+l+" type 1") {
			t.Errorf("the sink logged no lookup of %s:\n%s", l, log)
		}
	}
	if strings.Contains(log, "svc.cluster.local.abc") || strings.Contains(log, "host.docker.internal.abc") || strings.Contains(log, "google.internal.abc") {
		t.Errorf("the sink logged a search-walk name:\n%s", log)
	}
	if !isGoogle("EGRESS dns metadata.google.internal type 1 from 10.244.0.3") {
		t.Error("the name itself is no longer a Google line")
	}
}

// query sends an A query for name and returns the answer's rcode and its
// first A record.
func query(t *testing.T, server, name string) (int, string) {
	t.Helper()
	q := []byte{0x12, 0x34, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, l := range strings.Split(name, ".") {
		q = append(q, byte(len(l)))
		q = append(q, l...)
	}
	q = append(q, 0, 0, 1, 0, 1)
	c, err := net.Dial("udp", server)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(q); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	r := buf[:n]
	rcode := int(r[3] & 0x0f)
	if binary.BigEndian.Uint16(r[6:]) == 0 || n < len(q)+16 {
		return rcode, ""
	}
	a := r[n-4:]
	return rcode, netip.AddrFrom4([4]byte{a[0], a[1], a[2], a[3]}).String()
}

// RFC 5737's ranges are judged by the node's own filter first, CloudBurrow's
// VPC egress firewall on a Kubernetes Engine node, and refused after it:
// a packet the firewall denies never reaches the sink, and one it lets by
// is rejected at a later priority, never forwarded out (PR #2456's run
// 47197909045, gke 8/18: the sink took a pod's connection to
// 203.0.113.10:443 before the egress deny saw it). Checked on a kind node
// too: a deny dropped and counted by a stand-in VPC chain, the allowed
// addresses reset by docRangesScript, no packet out of eth0, no DNAT.
func TestDocumentationRangesMeetTheVPCFirewallFirst(t *testing.T) {
	const sinkDNS = "DNAT 172.18.0.2:25353"
	n := &node_{addr: netip.MustParsePrefix("172.18.0.2/16"), resolver: "172.18.0.1",
		hosts: []string{"172.18.0.1"}, cluster: []string{"10.244.0.0/16", "10.96.0.0/16"}}
	lines := n.ruleLines()
	for _, dst := range []string{"192.0.2.1:443", "198.51.100.7:80", "203.0.113.10:443"} {
		for _, proto := range []string{"tcp", "udp"} {
			p := packet{dst, proto, false, false}
			// Neither the sink nor a refusal at the filter hook's own
			// priority, where the VPC firewall's chain may come after.
			if got := verdict(t, lines, "CBKB", p); got != "RETURN" {
				t.Errorf("%s %s: the nat table's verdict = %q, want RETURN (the VPC firewall judges it, not the sink)", proto, dst, got)
			}
			if got := verdict(t, lines, "CBKBF", p); got != "RETURN" {
				t.Errorf("%s %s: the filter table's verdict = %q, want RETURN (refused after the VPC firewall)", proto, dst, got)
			}
		}
		// A lookup sent to such an address is still the sink's.
		if got := verdict(t, lines, "CBKB", packet{strings.Split(dst, ":")[0] + ":53", "udp", false, false}); got != sinkDNS {
			t.Errorf("DNS to %s: the nat table's verdict = %q, want the sink", dst, got)
		}
	}
	// What the VPC firewall lets by is rejected after it, on both hooks a
	// node's packet leaves by, for exactly these ranges.
	if !strings.Contains(docRangesScript, "elements = { "+strings.Join(docRanges, ", ")+" }") {
		t.Errorf("docRangesScript's set is not docRanges (%v)", docRanges)
	}
	for _, hook := range []string{"forward", "output"} {
		i := strings.Index(docRangesScript, "chain "+hook+" {")
		if i < 0 {
			t.Fatalf("docRangesScript has no %s chain", hook)
		}
		chain := docRangesScript[i:]
		chain = chain[:strings.Index(chain, "}")]
		if !strings.Contains(chain, "type filter hook "+hook+" priority filter + 10;") {
			t.Errorf("the %s chain does not come after the filter priority's chains (the VPC firewall's):\n%s", hook, chain)
		}
		// A reply (a VM's connection out through Cloud NAT, whose NAT IP
		// is in 203.0.113.0/24) is let by first (PR #2456's run
		// 47228442488, vpcvms 6 and 8).
		r := strings.Index(chain, "ct direction reply return")
		if r < 0 || r > strings.Index(chain, "ip daddr @doc") {
			t.Errorf("the %s chain does not let a reply by before its rejects:\n%s", hook, chain)
		}
		if !strings.Contains(chain, `ip daddr @doc meta l4proto tcp counter name "docrefused" reject with tcp reset`) ||
			!strings.Contains(chain, `ip daddr @doc counter name "docrefused" reject`) {
			t.Errorf("the %s chain does not reject and count every packet to the ranges:\n%s", hook, chain)
		}
	}
}
