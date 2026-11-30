//go:build compat

package compat

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The network-layer block around a pod in the instance's cluster (#2284),
// for a test that drives a client in the pod, as the console terminal's do.
// The tools container (toolscontainer_test.go) cannot hold such a client:
// the pod is the client's place, in the cluster, on the kind node. So the
// block goes round the pod instead, in its own network namespace, entered
// from the kind node (which is privileged) with nsenter. It is the tools
// container's block, with the cluster where the host's loopback is there.
// No proxy variable is part of it:
//
//   - the sink (testdata/egress/sink) runs in the pod's network namespace;
//   - the nat table sends every DNS query, to any server, to the sink, which
//     relays a name under cluster.local to the cluster's DNS and logs and
//     answers every other name with 198.18.0.1, routed nowhere; every other
//     TCP connection and UDP datagram outside the loopback, the service
//     range and the pod ranges goes to the sink, which logs and refuses it;
//   - the filter table then refuses anything the nat table let by that is
//     not for the loopback, or TCP for the service range or the pod ranges,
//     or the sink's own marked queries to the cluster's DNS: should the nat
//     rules miss a case, the attempt fails, and fails the test (the sink
//     counts; the filter refuses);
//   - IPv6 is refused but for the loopback.
//
// Each attempt is an EGRESS line, which fails the test that made it unless
// the test expected it (expect). The rules are in chains of their own,
// removed when the test ends, with the sink, so the pod is as it was.

// podBlockMark is the SO_MARK of the sink's relayed DNS queries, the one
// packet the rules let out of the pod to the cluster's DNS.
const podBlockMark = 0x2284

type podBlock struct {
	node, dir string // the kind node's container, and the block's directory on it
	nsPID     string // a process in the pod's network namespace
	accepted  map[int]bool
}

// blockPodEgress blocks the pod's egress at the network layer, as above,
// until the test ends, and fails the test then on any escape it did not
// expect. It needs the instance's kubeconfig and kind cluster
// (CLOUDBURROW_TEST_KUBECONFIG, CLOUDBURROW_TEST_CLUSTER) and docker, and
// fails without them: the pod is never driven unblocked. An empty namespace
// is the one namespace holding a pod of that name.
func blockPodEgress(t *testing.T, namespace, pod, container string) *podBlock {
	t.Helper()
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" || strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER")) == "" {
		t.Fatalf("the network-layer block round %s/%s needs %s and CLOUDBURROW_TEST_CLUSTER: the pod is not driven unblocked",
			namespace, pod, envKubeconfig)
	}
	kubectl := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...).Output()
		if err != nil {
			var stderr []byte
			if ee, ok := err.(*exec.ExitError); ok {
				stderr = ee.Stderr
			}
			t.Fatalf("kubectl %v: %v\n%s", args, err, stderr)
		}
		return strings.TrimSpace(string(out))
	}
	if namespace == "" {
		ns := strings.Fields(kubectl("get", "pods", "-A", "--field-selector", "metadata.name="+pod, "-o", "jsonpath={.items[*].metadata.namespace}"))
		if len(ns) != 1 {
			t.Fatalf("pod %s: want it in one namespace, found it in %q", pod, ns)
		}
		namespace = ns[0]
	}
	f := strings.Fields(kubectl("get", "-n", namespace, "pod/"+pod, "-o",
		`jsonpath={.spec.nodeName} {.status.containerStatuses[?(@.name=="`+container+`")].containerID}`))
	if len(f) != 2 {
		t.Fatalf("pod %s/%s: want its node and running container, got %q", namespace, pod, f)
	}
	b := &podBlock{node: f[0]}
	_, id, ok := strings.Cut(f[1], "://")
	if !ok || id == "" {
		t.Fatalf("pod %s/%s: container ID %q is not runtime://id", namespace, pod, f[1])
	}
	dns := kubectl("get", "-n", "kube-system", "svc/kube-dns", "-o", "jsonpath={.spec.clusterIP}")
	podCIDRs := strings.Fields(kubectl("get", "nodes", "-o", "jsonpath={.items[*].spec.podCIDRs[*]}"))
	manifest := b.exec(t, "cat", "/etc/kubernetes/manifests/kube-apiserver.yaml")
	var svcCIDRs []string
	for _, l := range strings.Split(manifest, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "- --service-cluster-ip-range="); ok {
			svcCIDRs = strings.Split(strings.Trim(v, `"'`), ",")
		}
	}
	var cluster []string
	for _, c := range append(svcCIDRs, podCIDRs...) {
		if c != "" && !strings.Contains(c, ":") { // the IPv6 ranges of a dual-stack cluster are refused with the rest of IPv6
			cluster = append(cluster, c)
		}
	}
	if dns == "" || len(svcCIDRs) == 0 || len(podCIDRs) == 0 {
		t.Fatalf("the cluster's DNS %q, service ranges %q and pod ranges %q: want each", dns, svcCIDRs, podCIDRs)
	}
	b.nsPID = b.exec(t, "crictl", "inspect", "--output", "go-template", "--template", "{{.info.pid}}", id)

	// The sink, for the node's architecture, in a directory of the block's
	// own on the node.
	goarch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[b.exec(t, "uname", "-m")]
	if goarch == "" {
		t.Fatalf("the kind node's architecture is not amd64 or arm64")
	}
	local := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(local, "sink"), "./testdata/egress/sink")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+goarch, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the sink: %v\n%s", err, out)
	}
	tok := make([]byte, 6)
	_, _ = rand.Read(tok)
	b.dir = "/cb-podblock-" + hex.EncodeToString(tok)
	b.exec(t, "mkdir", b.dir)
	t.Cleanup(func() { _ = exec.Command("docker", "exec", b.node, "rm", "-r", "-f", "--", b.dir).Run() })
	if out, err := exec.Command("docker", "cp", filepath.Join(local, "sink"), b.node+":"+b.dir+"/sink").CombinedOutput(); err != nil {
		t.Fatalf("copy the sink to %s: %v\n%s", b.node, err, out)
	}
	// The sink's pid is recorded, and it is stopped by that pid alone.
	if out, err := exec.Command("docker", "exec", "-d", b.node, "sh", "-c",
		`echo $$ > "$0/pid"; exec nsenter -t "$1" -n "$0/sink" -log "$0/egress.log" -ready "$0/ready" `+
			`-dns-listen 127.0.0.1:53 -dns-forward "cluster.local=$2:53" -mark "$3" > "$0/sink.out" 2>&1`,
		b.dir, b.nsPID, dns, fmt.Sprint(podBlockMark)).CombinedOutput(); err != nil {
		t.Fatalf("start the sink in the pod's network namespace: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "exec", b.node, "sh", "-c", `[ -s "$0/pid" ] && kill "$(cat "$0/pid")"`, b.dir).Run()
	})
	for deadline := time.Now().Add(time.Minute); exec.Command("docker", "exec", b.node, "test", "-f", b.dir+"/ready").Run() != nil; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			out, _ := exec.Command("docker", "exec", b.node, "cat", b.dir+"/sink.out").CombinedOutput()
			t.Fatalf("the sink did not come up in the pod's network namespace:\n%s", out)
		}
	}

	mark := fmt.Sprintf("0x%x", podBlockMark)
	rules := []string{
		"iptables -t nat -N CBPODBLOCK",
		"iptables -t nat -A CBPODBLOCK -m mark --mark " + mark + " -j RETURN",
		"iptables -t nat -A CBPODBLOCK -d 127.0.0.0/8 -j RETURN",
		"iptables -t nat -A CBPODBLOCK -p udp --dport 53 -j REDIRECT --to-ports 53",
		"iptables -t nat -A CBPODBLOCK -p tcp --dport 53 -j REDIRECT --to-ports 53",
	}
	for _, c := range cluster {
		rules = append(rules, "iptables -t nat -A CBPODBLOCK -d "+c+" -p tcp -j RETURN")
	}
	rules = append(rules,
		"iptables -t nat -A CBPODBLOCK -p tcp -j REDIRECT --to-ports 9999",
		"iptables -t nat -A CBPODBLOCK -p udp -j REDIRECT --to-ports 9998",
		"iptables -N CBPODBLOCK",
		"iptables -A CBPODBLOCK -o lo -j ACCEPT",
		// What the nat table redirected to the sink: the filter table sees
		// it before it is rerouted onto lo.
		"iptables -A CBPODBLOCK -m conntrack --ctstate DNAT -j ACCEPT",
		"iptables -A CBPODBLOCK -m mark --mark "+mark+" -d "+dns+" -p udp --dport 53 -j ACCEPT",
	)
	for _, c := range cluster {
		rules = append(rules, "iptables -A CBPODBLOCK -d "+c+" -p tcp -j ACCEPT")
	}
	rules = append(rules,
		"iptables -A CBPODBLOCK -p tcp -j REJECT --reject-with tcp-reset",
		"iptables -A CBPODBLOCK -j REJECT",
		"iptables -t nat -I OUTPUT 1 -j CBPODBLOCK",
		"iptables -I OUTPUT 1 -j CBPODBLOCK",
	)
	t.Cleanup(func() {
		_ = exec.Command("docker", "exec", b.node, "nsenter", "-t", b.nsPID, "-n", "sh", "-c",
			"iptables -t nat -D OUTPUT -j CBPODBLOCK; iptables -D OUTPUT -j CBPODBLOCK; "+
				"iptables -t nat -F CBPODBLOCK; iptables -t nat -X CBPODBLOCK; iptables -F CBPODBLOCK; iptables -X CBPODBLOCK; "+
				"ip6tables -D OUTPUT -j CBPODBLOCK; ip6tables -F CBPODBLOCK; ip6tables -X CBPODBLOCK").Run()
	})
	b.nsenter(t, "set -e\n"+strings.Join(rules, "\n"))
	// IPv6, where the pod's namespace has it: refused but for the loopback.
	// The refusals travel over lo themselves, hence the ACCEPT before them.
	b.nsenter(t, `if [ -e /proc/net/if_inet6 ]; then set -e
ip6tables -N CBPODBLOCK
ip6tables -A CBPODBLOCK -o lo -j ACCEPT
ip6tables -A CBPODBLOCK -p tcp -j REJECT --reject-with tcp-reset
ip6tables -A CBPODBLOCK -j REJECT
ip6tables -I OUTPUT 1 -j CBPODBLOCK
fi`)
	// The first rule after the policy line, in each table.
	if got := b.nsenter(t, "iptables -S OUTPUT | sed -n 2p; iptables -t nat -S OUTPUT | sed -n 2p"); strings.Count(got, "-A OUTPUT -j CBPODBLOCK") != 2 {
		t.Fatalf("the block is not first in the pod's OUTPUT chains:\n%s", got)
	}
	t.Logf("pod %s/%s blocked at the network layer on %s: only the loopback and %s, and the cluster's DNS at %s through the sink",
		namespace, pod, b.node, strings.Join(cluster, ", "), dns)

	t.Cleanup(func() {
		if lines := b.unexpected(t); len(lines) > 0 {
			t.Errorf("a client in pod %s/%s tried to leave the cluster (stopped in the pod's network namespace, at the network layer):\n  %s",
				namespace, pod, strings.Join(lines, "\n  "))
		}
	})
	return b
}

// exec runs a command on the kind node and returns its trimmed output.
func (b *podBlock) exec(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", append([]string{"exec", b.node}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker exec %s %v: %v\n%s", b.node, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// nsenter runs a shell script in the pod's network namespace, with the
// node's iptables.
func (b *podBlock) nsenter(t *testing.T, script string) string {
	t.Helper()
	return b.exec(t, "nsenter", "-t", b.nsPID, "-n", "sh", "-c", script)
}

// lines are the sink's EGRESS lines so far.
func (b *podBlock) lines(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("docker", "exec", b.node, "cat", b.dir+"/egress.log").Output()
	if err != nil {
		t.Fatalf("read the sink's log on %s: %v", b.node, err)
	}
	var l []string
	for _, s := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if s != "" {
			l = append(l, s)
		}
	}
	return l
}

func (b *podBlock) count(t *testing.T) int { return len(b.lines(t)) }

// expect marks as expected the escapes logged since the count start that
// are a DNS query for host (or for host with a search domain after it) or,
// once there is one, a TCP connection to the sink's answer on one of
// ports; or a TCP connection to one of addrs, dialled without a lookup. It
// returns them, for the test to assert on. Every other line stays
// unexpected and fails the test.
func (b *podBlock) expect(t *testing.T, start int, host string, ports []int, addrs ...string) []string {
	t.Helper()
	if b.accepted == nil {
		b.accepted = map[int]bool{}
	}
	l := b.lines(t)
	var got []string
	looked := false
	for i := start; i < len(l); i++ {
		ok := false
		if host != "" && (strings.HasPrefix(l[i], "EGRESS dns "+host+" ") || strings.HasPrefix(l[i], "EGRESS dns "+host+".")) {
			ok, looked = true, true
		}
		for _, p := range ports {
			if looked && l[i] == fmt.Sprintf("EGRESS tcp 198.18.0.1:%d", p) {
				ok = true
			}
		}
		for _, a := range addrs {
			if l[i] == "EGRESS tcp "+a {
				ok = true
			}
		}
		if ok {
			b.accepted[i] = true
			got = append(got, l[i])
		}
	}
	return got
}

func (b *podBlock) unexpected(t *testing.T) []string {
	t.Helper()
	var out []string
	for i, l := range b.lines(t) {
		if !b.accepted[i] {
			out = append(out, l)
		}
	}
	return out
}
