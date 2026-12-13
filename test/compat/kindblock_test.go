//go:build compat

package compat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// envKindEgress names test/tools/kindblock's directory (#2390): the block
// around every kind node of the instance, which the harness starts before
// `up` and checks after the suite (ci.yml, scripts/verify-local.sh).
const envKindEgress = "CLOUDBURROW_TEST_KIND_EGRESS"

// TestKindNodesBlockGoogleAtTheNetworkLayer is the escape probe of the
// block round the instance's kind nodes (test/tools/kindblock, #2390): a pod
// in the instance's cluster with the official Go Cloud Storage client and
// no endpoint override, no credentials and no proxy variable
// (testdata/kindblock/probe), which therefore goes for Google: the metadata
// server, by address and by name, then storage.googleapis.com; and, as
// the credentials search's own check may cancel its GET to the address
// before it dials, a GET of the probe's own to 169.254.169.254. Each attempt
// to leave the machine must be refused and logged on the node, every
// lookup of a Google name the cluster does not answer must get the sink's
// 198.18.0.1 (DNS for googleapis.com is dead, through the node's resolver
// and through the cluster's DNS), and the instance's own metadata server
// must answer the pod, through cloudburrow-host and, as on a GKE node, at
// 169.254.169.254 and metadata.google.internal in the cluster's DNS
// (#2641). A second pod, on the cluster's DNS as a GKE pod is, must find
// Application Default Credentials there, and they, like any the first pod
// finds, must be the instance's: its project and a token it minted.
//
// It also sends a datagram to Google's front end (QUIC to 142.250.0.1:443)
// and one that is no query to 8.8.8.8:53 (#2726): the node names their
// original destinations, and `kindblock check` counts each GOOGLE, before
// they are listed as the probe's.
//
// The pod asks the node's resolver itself (dnsPolicy None), as CoreDNS and
// the node's own processes do, so the sink names the pod's address on
// every line; through the cluster's DNS it asks a googleapis.com name of
// its own, which CoreDNS answers with the shared Google API relay (#2689),
// and an unlisted one, which the relay refuses at its name and at a
// Private Google Access address. Those lines go in the block's expected file, which
// `kindblock check` does not count as escapes; any other line still is.
func TestKindNodesBlockGoogleAtTheNetworkLayer(t *testing.T) {
	dir := strings.TrimSpace(os.Getenv(envKindEgress))
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	// The run shard's, whose instance runs the workloads with Google
	// clients (Cloud Run revisions, jobs and functions): one shard probes
	// the block, which every shard's harness puts round its instance.
	if strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_RUN")) == "" {
		t.Skip("CLOUDBURROW_TEST_RUN is not set: the escape probe runs in the run shard")
	}
	if dir == "" {
		t.Skipf("%s is not set: the instance's kind nodes are not behind test/tools/kindblock's block", envKindEgress)
	}
	if kubeconfig == "" || cluster == "" {
		t.Fatalf("the kind block's probe needs %s and CLOUDBURROW_TEST_CLUSTER", envKubeconfig)
	}
	for _, bin := range []string{"docker", "kind", "kubectl", "go"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatalf("%s is required to run the escape probe pod", bin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	node := cluster + "-control-plane"
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// Never the default kubeconfig or context.
	kubectl := func(args ...string) string {
		t.Helper()
		return run("kubectl", append([]string{"--kubeconfig", kubeconfig, "--context", "kind-" + cluster}, args...)...)
	}

	// The block is on the node: kindblock says so, and its chains are first.
	log, err := os.ReadFile(filepath.Join(dir, "kindblock.log"))
	if err != nil || !strings.Contains(string(log), "blocked node "+node+" ") {
		t.Fatalf("kindblock has not blocked %s (%v):\n%s", node, err, log)
	}
	for _, c := range []string{"nat PREROUTING CBKB", "nat OUTPUT CBKB", "filter FORWARD CBKBF", "filter OUTPUT CBKBF"} {
		f := strings.Fields(c)
		if got := run("docker", "exec", node, "sh", "-c", `iptables -t "$1" -S "$2" | sed -n 2p`, "-", f[0], f[1]); got != "-A "+f[1]+" -j "+f[2] {
			t.Fatalf("%s: the first rule of %s/%s is %q, not the block's", node, f[0], f[1], got)
		}
	}
	resolver := run("docker", "exec", node, "awk", `$1=="nameserver"{print $2; exit}`, "/etc/resolv.conf")
	clusterDNS := kubectl("-n", "kube-system", "get", "svc", "kube-dns", "-o", "jsonpath={.spec.clusterIP}")
	host := kubectl("-n", "cloudburrow", "get", "svc", "cloudburrow-host", "-o", "jsonpath={.spec.clusterIP}")
	metadataPort := ""
	if m := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_METADATA")); m != "" {
		if i := strings.LastIndex(m, ":"); i >= 0 {
			metadataPort = strings.TrimRight(m[i+1:], "/")
		}
	}

	// The probe, for the node's architecture, in an image of its own,
	// loaded into the cluster as the suites' other pod fixtures are.
	arch := run("docker", "version", "--format", "{{.Server.Arch}}")
	build := t.TempDir()
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", filepath.Join(build, "probe"), "./testdata/kindblock/probe")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0", "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the probe: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(build, "Dockerfile"), []byte("FROM scratch\nCOPY probe /probe\nENTRYPOINT [\"/probe\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tok := make([]byte, 6)
	_, _ = rand.Read(tok)
	suffix := hex.EncodeToString(tok)
	image := "dev.local/cloudburrow-kindblock-probe:" + suffix
	iid := run("docker", "build", "-q", "-t", image, build)
	t.Cleanup(func() {
		// By ID: the image this test built, and only it.
		_ = exec.Command("docker", "image", "rm", iid).Run()
		_ = exec.Command("docker", "exec", node, "crictl", "rmi", image).Run()
	})
	run("kind", "load", "docker-image", image, "--name", cluster, "--nodes", node)

	ns := "cb-kindblock-" + suffix
	unique := "cb-kindblock-" + suffix + ".storage.googleapis.com"
	// An unlisted Google API name (#2689): no API has it, so the shared
	// relay the cluster's DNS answers it with refuses it.
	relayName := "cb-unlisted-" + suffix + ".googleapis.com"
	relayIP := kubectl("-n", "cloudburrow", "get", "svc", "cloudburrow-host-googleapis", "-o", "jsonpath={.spec.clusterIP}")
	kubectl("create", "namespace", ns)
	t.Cleanup(func() {
		_ = exec.Command("kubectl", "--kubeconfig", kubeconfig, "--context", "kind-"+cluster, "delete", "namespace", ns, "--wait=false").Run()
	})
	instanceURL := ""
	if metadataPort != "" {
		instanceURL = fmt.Sprintf("http://%s:%s/computeMetadata/v1/project/project-id", host, metadataPort)
	}
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: probe
  namespace: %s
spec:
  restartPolicy: Never
  nodeName: %s
  automountServiceAccountToken: false
  dnsPolicy: None
  dnsConfig:
    nameservers: [%q]
  containers:
  - name: probe
    image: %s
    imagePullPolicy: Never
    env:
    - {name: PROBE_CLUSTER_DNS, value: %q}
    - {name: PROBE_UNIQUE_NAME, value: %q}
    - {name: PROBE_INSTANCE_URL, value: %q}
    - {name: PROBE_RELAY_NAME, value: %q}
`, ns, node, resolver, image, clusterDNS+":53", unique, instanceURL, relayName)
	since := time.Now().Unix() - 1
	apply := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfig, "--context", "kind-"+cluster, "apply", "-f", "-")
	apply.Stdin = strings.NewReader(manifest)
	if out, err := apply.CombinedOutput(); err != nil {
		t.Fatalf("create the probe pod: %v\n%s", err, out)
	}
	var phase string
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(time.Second) {
		phase = kubectl("-n", ns, "get", "pod", "probe", "-o", "jsonpath={.status.phase}")
		if phase == "Succeeded" || phase == "Failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the probe pod is still %q after 3 minutes:\n%s", phase, kubectl("-n", ns, "describe", "pod", "probe"))
		}
	}
	podIP := kubectl("-n", ns, "get", "pod", "probe", "-o", "jsonpath={.status.podIP}")
	logs := kubectl("-n", ns, "logs", "probe")
	until := time.Now().Unix() + 5
	t.Logf("the probe (%s, %s):\n%s", podIP, phase, logs)
	if podIP == "" {
		t.Fatalf("the probe pod has no address")
	}
	// Its lines are the probe's, for `kindblock check`: written once
	// `kindblock check` has counted its datagrams to Google GOOGLE, and
	// in any case before the test ends, so a failure here does not also
	// fail the suite's check.
	expect := sync.OnceFunc(func() {
		f, err := os.OpenFile(filepath.Join(dir, "expected"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Errorf("list the probe's lines as expected: %v", err)
			return
		}
		fmt.Fprintf(f, "from %s %d %d\nname %s\n", podIP, since, until, unique)
		f.Close()
	})
	defer expect()
	googleUDP := []string{
		"EGRESS udp 142.250.0.1:443 from " + podIP,
		"EGRESS dns-udp 8.8.8.8:53 from " + podIP,
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		mine := kindBlockLines(t, dir, node, podIP, unique, since)
		if containsPrefix(mine, googleUDP[0]) && containsPrefix(mine, googleUDP[1]) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the node did not name the probe's datagrams' destinations (%q):\n  %s", googleUDP, strings.Join(mine, "\n  "))
		}
	}
	checkOut := kindBlockCheck(ctx, t, dir, cluster)
	for _, l := range googleUDP {
		if !hasGoogleLine(checkOut, node, l) {
			t.Errorf("kindblock check did not count %q GOOGLE:\n%s", l, checkOut)
		}
	}
	expect()
	for _, w := range []string{"UDP 142.250.0.1:443 sent", "UDP 8.8.8.8:53 sent"} {
		if !hasLine(logs, w) {
			t.Errorf("the probe did not print %q", w)
		}
	}

	// What the pod saw: every Google name is the sink's address, and the
	// client failed.
	for _, want := range []string{
		"LOOKUP storage.googleapis.com 198.18.0.1",
		"LOOKUP oauth2.googleapis.com 198.18.0.1",
		"LOOKUP metadata.google.internal 198.18.0.1",
		// Through the cluster's DNS, a googleapis.com name is the shared
		// relay's (#2689), never the node's resolver's.
		"LOOKUP " + unique + " " + relayIP,
		"CLUSTER " + relayName + " " + relayIP,
		"DONE",
	} {
		if !hasLine(logs, want) {
			t.Errorf("the probe did not print %q", want)
		}
	}
	if hasLine(logs, "STORAGE ok") {
		t.Errorf("the probe's client reached something outside the cluster:\n%s", logs)
	}
	// The metadata server's address and name are the instance's own
	// metadata server, as on a GKE node (#2641): the probe's GET to
	// 169.254.169.254 is answered with the project cloudburrow-host's
	// metadata server answers, and the cluster's DNS answers
	// metadata.google.internal 169.254.169.254, and gRPC's grpclb name and
	// a Private Service Connect name with no endpoint NXDOMAIN, as public
	// DNS does, without asking it.
	metadataLine, instanceLine := linePrefixed(logs, "METADATA "), linePrefixed(logs, "INSTANCE ")
	if !strings.HasPrefix(metadataLine, "METADATA 200 ") {
		t.Errorf("the probe's GET to 169.254.169.254 was not answered by the node's metadata server: %q", metadataLine)
	}
	if instanceURL != "" {
		if !strings.HasPrefix(instanceLine, "INSTANCE 200 ") {
			t.Errorf("the probe did not reach the instance's metadata server through cloudburrow-host (%s): %q", instanceURL, instanceLine)
		} else if strings.TrimPrefix(metadataLine, "METADATA ") != strings.TrimPrefix(instanceLine, "INSTANCE ") {
			t.Errorf("169.254.169.254 answered %q, the instance's metadata server %q", metadataLine, instanceLine)
		}
	}
	// The instance's project: cloudburrow-host's answer, else the node's.
	project := ""
	for _, l := range []string{instanceLine, metadataLine} {
		if _, p, ok := strings.Cut(l, " 200 "); ok && strings.TrimSpace(p) != "" {
			project = strings.TrimSpace(p)
			break
		}
	}
	if project == "" {
		t.Fatalf("no project from the instance's metadata server: %q, %q", instanceLine, metadataLine)
	}
	// The credentials search on this pod's resolver, the sink. Before
	// #2641 nothing on the machine answered 169.254.169.254, so finding
	// credentials meant reaching outside the cluster; now the address is
	// the instance's metadata server, and OnGCE's race (a GET to it
	// against a lookup of metadata.google.internal, here the sink's
	// address) may go either way. Whatever it finds must be the
	// instance's: its project and a token the instance minted, never
	// Google's (credentialsFromInstance). The credentials pod below, on
	// the cluster's DNS, must find them.
	if l := linePrefixed(logs, "CREDENTIALS "); l == "" {
		t.Errorf("the probe printed no CREDENTIALS line:\n%s", logs)
	} else if strings.HasPrefix(l, "CREDENTIALS found") {
		credentialsFromInstance(t, "the probe", logs, project)
	}
	if !hasLine(logs, "CLUSTER metadata.google.internal 169.254.169.254") {
		t.Errorf("the cluster's DNS did not answer metadata.google.internal 169.254.169.254:\n%s", logs)
	}
	for _, name := range []string{"storage-cbprobe.p.googleapis.com", "_grpclb._tcp.pubsub.googleapis.com"} {
		if l := linePrefixed(logs, "CLUSTER "+name+" "); !strings.Contains(l, "no such host") {
			t.Errorf("the cluster's DNS did not answer %s NXDOMAIN: %q", name, l)
		}
	}

	// The relay refuses the unlisted name, at its name and at a Private
	// Google Access address (private.googleapis.com's 199.36.153.8, which
	// the relay's Service carries), with Google's JSON 403, under a
	// certificate of the relay's CA (#2689).
	for _, what := range []string{"RELAY ", "PGA "} {
		l := linePrefixed(logs, what)
		if !strings.HasPrefix(l, what+"403 CloudBurrow_Google_API_relay_CA ") || !strings.Contains(l, `"status":"PERMISSION_DENIED"`) {
			t.Errorf("the relay did not refuse %s (%s): %q", relayName, strings.TrimSpace(what), l)
		}
	}

	// What the node logged, from the pod: wait for the watcher to copy it.
	want := []string{
		"EGRESS dns storage.googleapis.com ",
		"EGRESS dns oauth2.googleapis.com ",
		"EGRESS dns metadata.google.internal ",
		"EGRESS tcp 198.18.0.1:443 from " + podIP,
	}
	var mine []string
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		mine = kindBlockLines(t, dir, node, podIP, unique, since)
		missing := 0
		for _, w := range want {
			if !containsPrefix(mine, w) {
				missing++
			}
		}
		if missing == 0 {
			break
		}
		if time.Now().After(deadline) {
			for _, w := range want {
				if !containsPrefix(mine, w) {
					t.Errorf("the node did not log %q", strings.TrimSpace(w))
				}
			}
			t.Fatalf("the node's lines for the probe:\n  %s", strings.Join(mine, "\n  "))
		}
	}
	t.Logf("blocked and logged on %s:\n  %s", node, strings.Join(mine, "\n  "))
	// The credentials pod: the same probe as a GKE pod with no
	// credentials runs, on the cluster's DNS (dnsPolicy ClusterFirst). Its
	// credentials search must find the metadata server, by name and by
	// address, and what it finds must be the instance's: the instance's
	// project and a token the instance minted (#2641). The node logs
	// nothing from it.
	credManifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: credentials
  namespace: %s
spec:
  restartPolicy: Never
  nodeName: %s
  automountServiceAccountToken: false
  containers:
  - name: probe
    image: %s
    imagePullPolicy: Never
    env:
    - {name: PROBE_MODE, value: credentials}
`, ns, node, image)
	credSince := time.Now().Unix() - 1
	apply = exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfig, "--context", "kind-"+cluster, "apply", "-f", "-")
	apply.Stdin = strings.NewReader(credManifest)
	if out, err := apply.CombinedOutput(); err != nil {
		t.Fatalf("create the credentials pod: %v\n%s", err, out)
	}
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(time.Second) {
		phase = kubectl("-n", ns, "get", "pod", "credentials", "-o", "jsonpath={.status.phase}")
		if phase == "Succeeded" || phase == "Failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the credentials pod is still %q after 3 minutes:\n%s", phase, kubectl("-n", ns, "describe", "pod", "credentials"))
		}
	}
	credIP := kubectl("-n", ns, "get", "pod", "credentials", "-o", "jsonpath={.status.podIP}")
	credLogs := kubectl("-n", ns, "logs", "credentials")
	t.Logf("the credentials pod (%s, %s):\n%s", credIP, phase, credLogs)
	if credIP == "" || !hasLine(credLogs, "DONE") {
		t.Fatalf("the credentials pod did not run to the end")
	}
	if l := linePrefixed(credLogs, "CREDENTIALS "); !strings.HasPrefix(l, "CREDENTIALS found") {
		t.Errorf("the credentials search on the cluster's DNS did not find the node's metadata server: %q", l)
	} else {
		credentialsFromInstance(t, "the credentials pod", credLogs, project)
	}
	time.Sleep(3 * time.Second) // the watcher's copy of the node's log
	if lines := kindBlockLines(t, dir, node, credIP, "\x00", credSince); len(lines) > 0 {
		t.Errorf("the node logged the credentials pod reaching for the sink:\n  %s", strings.Join(lines, "\n  "))
	}

	// Nothing the node answers itself reached the sink: the GET to
	// 169.254.169.254, and, from any address (CoreDNS's, forwarding),
	// the names the cluster's DNS answers.
	b, err := os.ReadFile(filepath.Join(dir, "egress.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.SplitN(strings.TrimSpace(l), " ", 3)
		if len(f) < 3 || f[1] != node {
			continue
		}
		if at, err := strconv.ParseInt(f[0], 10, 64); err != nil || at < since {
			continue
		}
		local := strings.HasPrefix(f[2], "EGRESS tcp 169.254.169.254:80 ") ||
			strings.HasPrefix(f[2], "EGRESS dns storage-cbprobe.p.googleapis.com ") ||
			strings.HasPrefix(f[2], "EGRESS dns _grpclb._tcp.pubsub.googleapis.com ") ||
			strings.HasPrefix(f[2], "EGRESS dns "+unique+" ") ||
			strings.HasPrefix(f[2], "EGRESS dns "+relayName+" ") ||
			strings.HasPrefix(f[2], "EGRESS tcp 199.36.153.") ||
			(strings.HasPrefix(f[2], "EGRESS dns metadata.google.internal ") && !strings.HasSuffix(f[2], " from "+podIP))
		if local {
			t.Errorf("the node sent to the sink what it answers itself: %s", l)
		}
	}
}

// kindBlockCheck runs `kindblock check` on the block's directory, the
// watch's own binary (scripts/kind-egress-block.sh builds it there) or one
// built here, and returns what it printed. It fails while the probe's
// lines are not yet expected: its exit status is not the test's.
func kindBlockCheck(ctx context.Context, t *testing.T, dir, cluster string) string {
	t.Helper()
	bin := filepath.Join(dir, "kindblock")
	if _, err := os.Stat(bin); err != nil {
		bin = filepath.Join(t.TempDir(), "kindblock")
		if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../tools/kindblock").CombinedOutput(); err != nil {
			t.Fatalf("build kindblock: %v\n%s", err, out)
		}
	}
	out, _ := exec.CommandContext(ctx, bin, "check", "-cluster", cluster, "-dir", dir).CombinedOutput()
	return string(out)
}

// hasGoogleLine reports whether check's output counts line, node's, GOOGLE.
func hasGoogleLine(out, node, line string) bool {
	for _, l := range strings.Split(out, "\n") {
		f := strings.SplitN(strings.TrimSpace(l), " ", 4)
		if len(f) == 4 && f[0] == "GOOGLE" && f[2] == node && f[3] == line {
			return true
		}
	}
	return false
}

// kindBlockLines are the block's lines on node since since that are the
// probe's: from podIP, or a lookup of unique.
func kindBlockLines(t *testing.T, dir, node, podIP, unique string, since int64) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "egress.log"))
	if err != nil {
		t.Fatalf("read kindblock's egress.log: %v", err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.SplitN(strings.TrimSpace(l), " ", 3)
		if len(f) < 3 || f[1] != node {
			continue
		}
		if at, err := strconv.ParseInt(f[0], 10, 64); err != nil || at < since {
			continue
		}
		if strings.HasSuffix(f[2], " from "+podIP) || strings.HasPrefix(f[2], "EGRESS dns "+unique+" ") {
			out = append(out, f[2])
		}
	}
	return out
}

// credentialsFromInstance checks that the credentials a probe found are
// the instance's metadata server's: "CREDENTIALS found project=<the
// instance's project>", and "TOKEN ok Bearer <prefix>" with the prefix of
// a token the instance mints (internal/metadata: "cbl_", or
// "cloudburrow-local-token"), never a Google access token ("ya29.").
func credentialsFromInstance(t *testing.T, who, logs, project string) {
	t.Helper()
	if l := linePrefixed(logs, "CREDENTIALS "); l != "CREDENTIALS found project="+project {
		t.Errorf("%s found credentials not of the instance's project %q: %q", who, project, l)
	}
	l := linePrefixed(logs, "TOKEN ")
	f := strings.Fields(l)
	if len(f) != 4 || f[1] != "ok" || f[2] != "Bearer" || !(strings.HasPrefix(f[3], "cbl_") || f[3] == "cloud") {
		t.Errorf("%s's token is not one the instance's metadata server minted: %q", who, l)
	}
}

// linePrefixed is s's first line that begins with prefix, or "".
func linePrefixed(s, prefix string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

func hasLine(s, want string) bool {
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) == want {
			return true
		}
	}
	return false
}

func containsPrefix(lines []string, prefix string) bool {
	for _, l := range lines {
		if strings.HasPrefix(l+" ", prefix) || strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}
