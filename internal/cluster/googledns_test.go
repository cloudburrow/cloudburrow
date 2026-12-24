package cluster

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// kindCorefile136 is kind's Corefile, as kind v0.31 (CoreDNS 1.14) writes it.
const kindCorefile136 = `.:53 {
    errors
    health {
       lameduck 5s
    }
    ready
    kubernetes cluster.local in-addr.arpa ip6.arpa {
       pods insecure
       fallthrough in-addr.arpa ip6.arpa
       ttl 30
    }
    prometheus :9153
    forward . /etc/resolv.conf {
       max_concurrent 1000
    }
    cache 30 {
       disable success cluster.local
       disable denial cluster.local
    }
    loop
    reload
    loadbalance
}
`

// #2641: metadata.google.internal answered in the cluster, the grpclb and
// p.googleapis.com names NXDOMAIN, idempotently, and the Cloud DNS blocks
// and the Managed Kafka rules left as they are, in either order.
func TestCorefileWithGoogle(t *testing.T) {
	t.Parallel()
	got, err := CorefileWithGoogle(kindCorefile136)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		".:53 {\n    template ANY ANY googleapis.com { " + googleTag + "\n",
		`match "(?i)^_grpclb\._tcp\.([a-z0-9-]+\.)+googleapis\.com\.$" ` + googleTag,
		`match "(?i)^([a-z0-9-]+\.)+p\.googleapis\.com\.$" ` + googleTag,
		"        rcode NXDOMAIN " + googleTag + "\n        fallthrough " + googleTag + "\n",
		googleBlockBegin + "\ngoogle.internal:53 {\n",
		`answer "{{ .Name }} 30 IN A 169.254.169.254"`,
		"    forward . /etc/resolv.conf {\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the Corefile lacks %q:\n%s", want, got)
		}
	}
	again, err := CorefileWithGoogle(got)
	if err != nil || again != got {
		t.Errorf("a second rewrite changed it (%v):\n%s", err, again)
	}
	if strings.Count(got, "google.internal:53") != 1 || strings.Count(got, "template ANY ANY googleapis.com") != 1 {
		t.Errorf("blocks repeated:\n%s", got)
	}

	// Cloud DNS's blocks, after and before.
	f := DNSForward{Zones: []string{"p.googleapis.com.", "corp.example."}, Target: "10.96.0.20:53"}
	withDNS, err := CorefileWithDNS(got, f)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(withDNS, googleBlock) || !strings.Contains(withDNS, "template ANY ANY googleapis.com { "+googleTag) {
		t.Errorf("Cloud DNS's rewrite dropped the google lines:\n%s", withDNS)
	}
	both, err := CorefileWithGoogle(withDNS)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(both, dnsBlockBegin+"\ncorp.example:53 {") || strings.Count(both, "google.internal:53") != 1 {
		t.Errorf("the google rewrite disturbed Cloud DNS's blocks:\n%s", both)
	}
	if !strings.Contains(both, "\np.googleapis.com:53 {") {
		t.Errorf("the network's p.googleapis.com block is gone:\n%s", both)
	}

	if _, err := CorefileWithGoogle("example.:53 {\n}\n"); err == nil {
		t.Error("a Corefile without a main block was accepted")
	}
	if _, err := CorefileWithGoogle(kindCorefile136 + googleBlockBegin + "\n"); err == nil {
		t.Error("a google.internal block without its end marker was accepted")
	}
}

// #2507: the instance cluster's Cloud DNS forwards always name
// google.internal (cmd/cloudburrow's internalZones), and CoreDNS loads no
// Corefile that serves a zone twice: with both blocks it kept its last
// good Corefile, and a peered DNS domain's zone, bound after, never
// reached the cluster's pods (main run 47749768980). Every rewrite, in
// either order, leaves each zone one server block, the Cloud DNS zones'
// blocks forwarding, and google.internal answered by the google block.
func TestCorefileWithGoogleAndCloudDNSZones2507(t *testing.T) {
	t.Parallel()
	before := DNSForward{Zones: []string{"c.p1.internal.", "google.internal."}, Target: "10.96.0.20:53"}
	after := DNSForward{Zones: []string{"c.p1.internal.", "google.internal.", "mrpdcorp1.example."}, Target: "10.96.0.20:53"}
	check := func(name, corefile string, zones ...string) {
		t.Helper()
		seen := map[string]int{}
		for _, m := range serverBlock.FindAllStringSubmatch(corefile, -1) {
			seen[strings.ToLower(strings.TrimSuffix(m[1], "."))+"."]++
		}
		for z, n := range seen {
			if n != 1 {
				t.Errorf("%s: zone %s has %d server blocks; CoreDNS refuses it:\n%s", name, z, n, corefile)
			}
		}
		if !strings.Contains(corefile, googleBlock) {
			t.Errorf("%s: no google.internal block:\n%s", name, corefile)
		}
		for _, z := range zones {
			if !strings.Contains(corefile, dnsBlockBegin) || !strings.Contains(corefile, "\n"+strings.TrimSuffix(z, ".")+":53 {\n    rewrite edns0 subnet set 32 128\n    forward . 10.96.0.20:53 {\n        force_tcp\n        max_fails 0\n        next REFUSED\n    }\n    forward . /etc/resolv.conf {") {
				t.Errorf("%s: no Cloud DNS block forwarding %s:\n%s", name, z, corefile)
			}
		}
	}
	must := func(s string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	// Cloud DNS first, as on a cluster that was up before #2641, then the
	// google lines at up, then a peered DNS domain's zone.
	c := must(CorefileWithDNS(kindCorefile136, before))
	c = must(CorefileWithGoogle(c))
	check("Cloud DNS, then google", c, "c.p1.internal.")
	c = must(CorefileWithDNS(c, after))
	check("Cloud DNS, google, then the peered zone", c, "c.p1.internal.", "mrpdcorp1.example.")
	if again := must(CorefileWithGoogle(c)); again != c {
		t.Errorf("the google rewrite changed an up-to-date Corefile:\n%s", again)
	}
	if again := must(CorefileWithDNS(c, after)); again != c {
		t.Errorf("the Cloud DNS rewrite changed an up-to-date Corefile:\n%s", again)
	}

	// google first, as up runs it on a new cluster, then Cloud DNS.
	c = must(CorefileWithGoogle(kindCorefile136))
	c = must(CorefileWithDNS(c, before))
	check("google, then Cloud DNS", c, "c.p1.internal.")
	c = must(CorefileWithDNS(c, after))
	check("google, Cloud DNS, then the peered zone", c, "c.p1.internal.", "mrpdcorp1.example.")

	// A Corefile that already serves google.internal twice (written by
	// the code before the fix) is repaired by the next google rewrite.
	broken := must(CorefileWithGoogle(kindCorefile136))
	broken = strings.TrimRight(broken, "\n") + "\n" + dnsBlockBegin + "\ngoogle.internal:53 {\n    rewrite edns0 subnet set 32 128\n" +
		forwardTo("    ", "10.96.0.20:53", "") + "    }\n}\nmrpdcorp1.example:53 {\n    rewrite edns0 subnet set 32 128\n" +
		forwardTo("    ", "10.96.0.20:53", "") + "    }\n}\n" + dnsBlockEnd + "\n"
	check("repaired", must(CorefileWithGoogle(broken)), "mrpdcorp1.example.")

	// Without the google block (a Kubernetes Engine cluster's CoreDNS),
	// Cloud DNS keeps forwarding google.internal.
	gke := must(CorefileWithDNS(kindCorefile136, after))
	if !strings.Contains(gke, "\ngoogle.internal:53 {\n    rewrite edns0") {
		t.Errorf("Cloud DNS no longer forwards google.internal without the google block:\n%s", gke)
	}
}

type recordRunner struct {
	corefile string
	calls    []string
}

func (r *recordRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if len(args) > 4 && args[4] == "get" {
		b, _ := json.Marshal(map[string]any{"data": map[string]string{"Corefile": r.corefile}})
		return string(b), nil
	}
	return "", nil
}

// SetGoogleDNS writes and restarts CoreDNS once, and leaves a Corefile
// that has the lines alone.
func TestSetGoogleDNS(t *testing.T) {
	t.Parallel()
	r := &recordRunner{corefile: kindCorefile136}
	changed, err := SetGoogleDNS(context.Background(), r, "/kc", "")
	if err != nil || !changed {
		t.Fatalf("SetGoogleDNS: %v, %v", changed, err)
	}
	joined := strings.Join(r.calls, "\n")
	for _, want := range []string{"patch configmap coredns", coreDNSRestartCall, "--kubeconfig /kc -n kube-system"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no %q in\n%s", want, joined)
		}
	}
	// It returns only once the restart has rolled out, the old pods (which
	// forward metadata.google.internal upstream) gone from the Service
	// (#2641): the last call is the wait, after the restart.
	if n := len(r.calls); n < 2 || !strings.Contains(r.calls[n-2], coreDNSRestartCall) ||
		!strings.Contains(r.calls[n-1], "rollout status deployment coredns --timeout=") {
		t.Errorf("SetGoogleDNS does not wait for CoreDNS's restart to roll out:\n%s", joined)
	}
	done, _ := CorefileWithGoogle(kindCorefile136)
	r2 := &recordRunner{corefile: done}
	if changed, err := SetGoogleDNS(context.Background(), r2, "/kc", ""); err != nil || changed || len(r2.calls) != 1 {
		t.Errorf("an up-to-date Corefile: %v, %v, calls %q", changed, err, r2.calls)
	}
}

// The node script is valid shell.
func TestMetadataNodeScriptParses(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	if out, err := exec.Command(sh, "-n", "-c", MetadataNodeScript).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
	for _, want := range []string{"-I \"$c\" 1 -j CLOUDBURROW-METADATA", "sh " + metadataHoldPath + "\n",
		"ExecStart=/usr/bin/perl " + metadataRelayPath + " $LISTEN $1 " + MetadataRelayTokenPath + "\n",
		"chmod 600 " + MetadataRelayTokenPath + "\n", "systemctl restart " + metadataRelayUnit + "\n",
		"iptables -I CLOUDBURROW-METADATA-HOLD 1 -d 169.254.169.254/32 -p tcp --dport 80 -j RETURN"} {
		if !strings.Contains(MetadataNodeScript, want) {
			t.Errorf("the script lacks %q", want)
		}
	}
	// No address translation to the host any more (#3388): a pod's
	// connection reaches the relay, which says which pod it is.
	if strings.Contains(MetadataNodeScript, "DNAT") {
		t.Error("the node script still translates the metadata address")
	}
	// The relay is not a unit of the node's boot: the hold refuses the
	// address until up has started it, with the destination of this up.
	if strings.Contains(MetadataNodeScript, "WantedBy") || strings.Contains(MetadataNodeScript, "systemctl enable") {
		t.Error("the relay starts with the node")
	}
	// The hold lets port 80 through only after the relay has started.
	if strings.Index(MetadataNodeScript, "systemctl restart") > strings.Index(MetadataNodeScript, "--dport 80 -j RETURN") {
		t.Error("the hold opens port 80 before the relay runs")
	}
}

// The relay (#3388) is a Perl program every kind node can run, and writes
// internal/vmrelay's PROXY header: the signature, version 2 PROXY over
// TCP/IPv4, and the token as a TLV of type 0xE0.
func TestMetadataRelayScript(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"use IO::Socket::INET;", "use IO::Select;", `"\r\n\r\n\x00\r\nQUIT\n"`,
		"pack('CCn', 0x21, 0x11, length $body)", "pack('Cn', 0xE0, length $tok)", "pack('nn', $c->peerport, $c->sockport)"} {
		if !strings.Contains(metadataRelayScript, want) {
			t.Errorf("the relay lacks %q", want)
		}
	}
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("no perl")
	}
	f := filepath.Join(t.TempDir(), "relay.pl")
	if err := os.WriteFile(f, []byte(metadataRelayScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(perl, "-c", f).CombinedOutput(); err != nil {
		t.Errorf("perl -c: %v %s", err, out)
	}
}

// The node's hold (#2687): run by up before the nat chain, and by the
// node's systemd before containerd and the kubelet, which require it.
func TestMetadataHoldIsInstalledBeforeThePods(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	if out, err := exec.Command(sh, "-n", "-c", metadataHoldScript).CombinedOutput(); err != nil {
		t.Fatalf("sh -n the hold: %v %s", err, out)
	}
	for _, want := range []string{"ip addr add 169.254.169.254/32 dev lo",
		"-A CLOUDBURROW-METADATA-HOLD -d 169.254.169.254/32 -p tcp -m conntrack --ctstate NEW -j REJECT --reject-with tcp-reset",
		"-A CLOUDBURROW-METADATA-HOLD -d 169.254.169.254/32 -m conntrack --ctstate NEW -j REJECT\n",
		"for c in INPUT FORWARD OUTPUT; do"} {
		if !strings.Contains(metadataHoldScript, want) {
			t.Errorf("the hold lacks %q", want)
		}
	}
	// DNS to the address (a Cloud DNS node's resolver, #2350) passes,
	// before any refusal, and only after the address is the node's own,
	// so it never leaves the node (main run 49135698956).
	addr := strings.Index(metadataHoldScript, "ip addr add 169.254.169.254/32 dev lo")
	firstReject := strings.Index(metadataHoldScript, "-j REJECT")
	for _, proto := range []string{"udp", "tcp"} {
		rule := "-A CLOUDBURROW-METADATA-HOLD -d 169.254.169.254/32 -p " + proto + " --dport 53 -j RETURN\n"
		at := strings.Index(metadataHoldScript, rule)
		if at < 0 || at > firstReject || at < addr {
			t.Errorf("the hold must pass %s DNS to the address after holding it and before refusing (rule at %d, address at %d, first REJECT at %d)", proto, at, addr, firstReject)
		}
	}
	if strings.Contains(metadataHoldScript, "-j ACCEPT") {
		t.Error("the hold accepts outright; it may only RETURN DNS to the address")
	}
	for _, want := range []string{"DefaultDependencies=no\n", "Before=containerd.service kubelet.service\n",
		"Type=oneshot\n", "ExecStart=/bin/sh " + metadataHoldPath + "\n", "RequiredBy=containerd.service kubelet.service\n"} {
		if !strings.Contains(metadataHoldUnitFile, want) {
			t.Errorf("the unit lacks %q", want)
		}
	}
	// up writes both files whole, enables the unit as `systemctl enable`
	// would (RequiredBy), and holds the address before it redirects it.
	hold := strings.Index(MetadataNodeScript, "\nsh "+metadataHoldPath+"\n")
	relay := strings.Index(MetadataNodeScript, "systemctl restart "+metadataRelayUnit)
	if hold < 0 || relay < 0 || hold > relay {
		t.Errorf("the hold (at %d) must run before the relay starts (at %d)", hold, relay)
	}
	for _, want := range []string{metadataHoldScript + "CLOUDBURROW_EOF\n", metadataHoldUnitFile + "CLOUDBURROW_EOF\n",
		"ln -sf ../" + metadataHoldUnit + " /etc/systemd/system/$u.service.requires/" + metadataHoldUnit} {
		if !strings.Contains(MetadataNodeScript, want) {
			t.Errorf("the node script lacks %q", want)
		}
	}
	// The script really writes them: run with stand-ins for the node's
	// commands and its file system under a directory of the test's.
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"ip", "iptables", "systemctl", "perl", "chown"} {
		if err := os.WriteFile(filepath.Join(bin, c), []byte("#!/bin/sh\necho \"${0##*/} $*\" >> \"$CALLS\"\ncase \" $* \" in *\" -C \"*|*\" show \"*) exit 1;; esac\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(dir, "root")
	// The node's paths under root: the unit's ExecStart too.
	under := strings.NewReplacer("/etc/", root+"/etc/")
	script := under.Replace(MetadataNodeScript)
	if err := os.MkdirAll(root+"/etc/cloudburrow", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root+MetadataRelayTokenPath, []byte("cluster:mac\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// With the metadata server's port as pods of an earlier release dial
	// it (#3388): the relay listens there too, and the hold lets it in.
	cmd := exec.Command(sh, "-c", script, "sh", "10.0.0.1:8080", "9005")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CALLS="+filepath.Join(dir, "calls"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the node script: %v %s", err, out)
	}
	if b, err := os.ReadFile(root + metadataHoldPath); err != nil || string(b) != metadataHoldScript {
		t.Errorf("the hold written: %q %v", b, err)
	}
	if b, err := os.ReadFile(root + "/etc/systemd/system/" + metadataHoldUnit); err != nil || string(b) != under.Replace(metadataHoldUnitFile) {
		t.Errorf("the unit written: %q %v", b, err)
	}
	for _, u := range []string{"containerd", "kubelet"} {
		l := root + "/etc/systemd/system/" + u + ".service.requires/" + metadataHoldUnit
		if target, err := os.Readlink(l); err != nil || target != "../"+metadataHoldUnit {
			t.Errorf("%s: %q %v", l, target, err)
		}
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if !strings.Contains(string(calls), "ip addr add 169.254.169.254/32 dev lo") || !strings.Contains(string(calls), "iptables -I INPUT 1 -j CLOUDBURROW-METADATA-HOLD") ||
		!strings.Contains(string(calls), "systemctl restart "+metadataRelayUnit) ||
		!strings.Contains(string(calls), "iptables -I CLOUDBURROW-METADATA-HOLD 1 -d 169.254.169.254/32 -p tcp --dport 80 -j RETURN") ||
		!strings.Contains(string(calls), "iptables -I CLOUDBURROW-METADATA-HOLD 1 -d 169.254.169.254/32 -p tcp --dport 9005 -j RETURN") {
		t.Errorf("the hold and the relay did not run:\n%s", calls)
	}
	if b, err := os.ReadFile(root + "/etc/systemd/system/" + metadataRelayUnit); err != nil ||
		!strings.Contains(string(b), "ExecStart=/usr/bin/perl "+root+metadataRelayPath+" 169.254.169.254:80,169.254.169.254:9005 10.0.0.1:8080 "+root+MetadataRelayTokenPath+"\n") {
		t.Errorf("the relay's unit: %q %v", b, err)
	}
	if b, err := os.ReadFile(root + metadataRelayPath); err != nil || string(b) != metadataRelayScript {
		t.Errorf("the relay written: %v", err)
	}
	if fi, err := os.Stat(root + MetadataRelayTokenPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the relay token's mode: %v %v, want 0600", fi, err)
	}
}

// The node script refuses a legacy port that is not a number, and with
// none (a GKE cluster's nodes, whose pods never had an account host)
// listens at port 80 alone.
func TestMetadataNodeScriptLegacyPort(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	// Only the case statement, which runs before anything touches the node.
	start := strings.Index(MetadataNodeScript, "LISTEN=")
	end := strings.Index(MetadataNodeScript, "esac\n")
	if start < 0 || end < start {
		t.Fatal("no LISTEN case in the node script")
	}
	part := MetadataNodeScript[start:end+len("esac\n")] + `echo "$LISTEN"`
	for _, tc := range []struct{ port, want string }{{"", "169.254.169.254:80"}, {"80", "169.254.169.254:80"}} {
		out, err := exec.Command(sh, "-c", part, "sh", "x:1", tc.port).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != tc.want {
			t.Errorf("port %q: %q %v, want %s", tc.port, out, err, tc.want)
		}
	}
	if out, err := exec.Command(sh, "-c", part, "sh", "x:1", "9005;id").CombinedOutput(); err == nil {
		t.Errorf("a port with a command in it was taken: %s", out)
	}
}

// The relay itself, run: it listens at every address it is given, and
// begins each connection to its destination with the PROXY header
// internal/vmrelay reads, the token in it, and then the client's bytes.
func TestMetadataRelayRuns(t *testing.T) {
	t.Parallel()
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("no perl")
	}
	dest, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Close()
	var ports []string
	for range 2 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ports = append(ports, l.Addr().String())
		l.Close()
	}
	dir := t.TempDir()
	f, tok := filepath.Join(dir, "relay.pl"), filepath.Join(dir, "token")
	if err := os.WriteFile(f, []byte(metadataRelayScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tok, []byte("cluster:mac\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(perl, f, strings.Join(ports, ","), dest.Addr().String(), tok)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	for _, at := range ports {
		var c net.Conn
		for i := 0; i < 50; i++ {
			if c, err = net.Dial("tcp", at); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("the relay is not listening at %s: %v", at, err)
		}
		if _, err := c.Write([]byte("hello")); err != nil {
			t.Fatal(err)
		}
		_ = dest.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second))
		in, err := dest.Accept()
		if err != nil {
			t.Fatalf("nothing relayed from %s: %v", at, err)
		}
		_ = in.SetReadDeadline(time.Now().Add(10 * time.Second))
		br := bufio.NewReader(in)
		h, err := vmrelay.Read(br)
		if err != nil {
			t.Fatalf("the header from %s: %v", at, err)
		}
		if h.Token != "cluster:mac" || h.Src.Addr().String() != "127.0.0.1" || h.Dst.String() != at {
			t.Errorf("the header from %s = %+v", at, h)
		}
		body := make([]byte, 5)
		if _, err := io.ReadFull(br, body); err != nil || string(body) != "hello" {
			t.Errorf("the bytes after the header: %q %v", body, err)
		}
		in.Close()
		c.Close()
	}
}
