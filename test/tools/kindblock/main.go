// Command kindblock blocks internet egress and outside DNS, at the network
// layer, for everything that runs in a CloudBurrow instance's kind clusters
// during a test or CI run (#2390): the workloads the compat tests deploy
// (Cloud Run revisions and jobs, Cloud Functions, App Engine workers, GKE
// pods), the instance's own pods, and each node's containerd and kubelet.
// It is test infrastructure: never built into cloudburrow, never shipped.
// The product leaves user workloads' egress as it is; this is the harness's
// opt-in.
//
// The block lives in each kind node's network namespace, where every pod's
// traffic and the node's own pass (the pods are routed through it; kindnet
// and kube-proxy do their work there). It is the tools container's design
// (test/compat/toolscontainer_test.go), node-wide, and no proxy variable is
// part of it:
//
//   - the sink (test/compat/testdata/egress/sink) runs in the node's network
//     namespace, on the node's address;
//   - the nat table (chain CBKB, first in PREROUTING and OUTPUT) sends every
//     DNS query (port 53, UDP or TCP) that is not for the cluster's own DNS
//     (the pod and service ranges) to the sink: CoreDNS's upstream queries,
//     the node's own and any pod's that asks a server by address. The sink
//     relays a single-label name (a container on the kind network) and a
//     name under docker.internal (the host's gateway) to Docker's resolver,
//     on a marked socket the rules let by, and logs and answers every other
//     name with 198.18.0.1, routed nowhere;
//   - the nat table sends every other TCP connection and UDP datagram that
//     is not for the loopback, the cluster's ranges, the kind network or the
//     host's gateway (where the instance listens) to the sink, which logs
//     its original destination and refuses it;
//   - the filter table (chain CBKBF, first in FORWARD and OUTPUT) then
//     refuses anything that is not for those addresses, or a reply: what
//     the nat table let by and kube-proxy then sent elsewhere (a Service
//     with an outside endpoint), ICMP and every other protocol. Its
//     refusals are counted from the rules' counters ("EGRESS refused");
//   - Docker's resolver (127.0.0.11) answers only the sink's marked
//     queries, and IPv6 is refused but for the loopback and the link
//     (link-local and multicast: the node's neighbour discovery).
//
// Every kind node of the instance is covered: the instance's cluster
// (cloudburrow-NAME) and every Kubernetes Engine cluster's
// (cloudburrow-NAME-gke-*), including node pool nodes added later and
// nodes restarted by a stop and start. watch applies the block to each
// running node and then to each node Docker starts, as it starts: its
// entrypoint's iptables work done, before the kubelet runs a pod there.
// It keeps each node's block in place (the chains first, the sink alive)
// and copies the sink's lines to the host as they come, so a node's lines
// outlive the node.
//
//	kindblock watch -cluster cloudburrow-ci -dir "$RUNNER_TEMP/kindblock" &
//	kindblock check -cluster cloudburrow-ci -dir "$RUNNER_TEMP/kindblock"
//	kindblock stop -dir "$RUNNER_TEMP/kindblock"
//
// check fails the run on any attempt to reach a Google host (a Google name,
// Google's metadata address or a Google resolver's), on a node whose block
// failed or is gone, and when watch is not running. Every other blocked
// attempt is printed as BLOCKED, and does not fail the run by itself: a
// test whose workload needed it fails on its own. A line the escape probe
// (TestKindNodesBlockGoogleAtTheNetworkLayer) expects is listed in the
// directory's expected file and is printed as EXPECTED, and CoreDNS's own
// loop check (an HINFO query for a random name) as LOOPCHECK.
//
// Image pulls: the block covers containerd too, so a node pulls nothing from
// a registry outside the machine. What the instance runs is loaded into its
// nodes by `up` (from the host's Docker or the offline cache, which CI
// fills with `cloudburrow prefetch` outside the block), the sample and
// workload images (test/sampleimage) by tools/sampleimage, and the compat
// tests' own images by the tests (kind load); the instance's Artifact
// Registry is on the host's gateway, which the block lets through. A
// Kubernetes Engine cluster's nodes start mid-test, after
// tools/sampleimage: with -images (its cache directory), the watch imports
// the workload images into each node it blocks, by the same import `up`
// runs (images.Loader). A pull from outside is a BLOCKED
// DNS line for the registry, and the pod's ImagePullBackOff.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/test/sampleimage"
)

const (
	// mark is the SO_MARK of the sink's relayed queries to Docker's
	// resolver, the one DNS packet the rules let leave the node.
	mark = 0x2390
	// The sink's ports on the node's address. Not in the NodePort range,
	// and in the node's own network namespace, not the host's.
	dnsPort = 25353
	tcpPort = 25999
	udpPort = 25998
	// nodeDir is the block's directory on the node, on its root file
	// system, so the sink is still there after a restart.
	nodeDir = "/cb-kindblock"
	// kindLabel names a kind node's cluster.
	kindLabel = "io.x-k8s.kind.cluster"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	cluster := fs.String("cluster", os.Getenv("CLOUDBURROW_TEST_CLUSTER"), "the instance's kind cluster (cloudburrow-NAME)")
	dir := fs.String("dir", os.Getenv("CLOUDBURROW_TEST_KIND_EGRESS"), "the block's directory on the host: its logs, pid and expected file")
	sink := fs.String("sink", "", "a prebuilt linux sink for the nodes' architecture (default: go build it)")
	ready := fs.Duration("ready-timeout", 2*time.Minute, "watch: how long the first nodes may take")
	imgs := fs.String("images", "", "watch: tools/sampleimage's cache directory, whose workload images are imported into each node blocked")
	_ = fs.Parse(os.Args[2:])
	if *dir == "" {
		fatalf("-dir (or CLOUDBURROW_TEST_KIND_EGRESS) is required")
	}
	abs, err := filepath.Abs(*dir)
	if err != nil {
		fatalf("%v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch os.Args[1] {
	case "watch":
		if *cluster == "" {
			fatalf("-cluster (or CLOUDBURROW_TEST_CLUSTER) is required")
		}
		err = watch(ctx, *cluster, abs, *sink, *imgs, *ready)
	case "check":
		if *cluster == "" {
			fatalf("-cluster (or CLOUDBURROW_TEST_CLUSTER) is required")
		}
		err = check(ctx, *cluster, abs, os.Stdout)
	case "stop":
		err = stopWatch(ctx, *cluster, abs)
	default:
		usage()
	}
	if err != nil {
		fatalf("%v", err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: kindblock watch|check|stop -cluster cloudburrow-NAME -dir DIR")
	os.Exit(2)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "kindblock: "+format+"\n", args...)
	os.Exit(1)
}

// ours reports whether a kind cluster is the instance's or one of its
// Kubernetes Engine clusters'.
func ours(instance, kind string) bool {
	return kind == instance || strings.HasPrefix(kind, instance+"-gke-")
}

// docker runs docker and returns its trimmed output.
func docker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	out, err := cmd.Output()
	if err != nil {
		var stderr []byte
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			stderr = ee.Stderr
		}
		return strings.TrimSpace(string(out)), fmt.Errorf("docker %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(stderr)))
	}
	return strings.TrimSpace(string(out)), nil
}

// watcher is a running watch.
type watcher struct {
	instance, dir, sink string
	images              string // tools/sampleimage's cache, or ""

	mu    sync.Mutex
	log   *os.File // kindblock.log: what was blocked, and errors
	out   *os.File // egress.log: the sinks' lines, stamped
	nodes map[string]context.CancelFunc
	wg    sync.WaitGroup
}

func (w *watcher) logf(format string, args ...any) {
	line := time.Now().UTC().Format(time.RFC3339) + " " + fmt.Sprintf(format, args...) + "\n"
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.log.WriteString(line)
	fmt.Fprint(os.Stderr, "kindblock: "+line)
}

// egress records one of a node's sink lines on the host.
func (w *watcher) egress(node, line string) {
	l := fmt.Sprintf("%d %s %s\n", time.Now().Unix(), node, line)
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.out.WriteString(l)
	fmt.Fprint(os.Stderr, "kindblock: "+l)
}

func watch(ctx context.Context, instance, dir, sink, imgs string, readyTimeout time.Duration) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	w := &watcher{instance: instance, dir: dir, images: imgs, nodes: map[string]context.CancelFunc{}}
	var err error
	if w.log, err = os.OpenFile(filepath.Join(dir, "kindblock.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
		return err
	}
	if w.out, err = os.OpenFile(filepath.Join(dir, "egress.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
		return err
	}
	if w.sink, err = buildSink(ctx, dir, sink); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644); err != nil {
		return err
	}
	defer os.Remove(filepath.Join(dir, "pid"))

	// Docker's start events first, then the nodes already running, so a
	// node started in between is not missed (applying twice is harmless).
	ev := exec.CommandContext(ctx, "docker", "events", "--filter", "type=container", "--filter", "event=start",
		"--filter", "label="+kindLabel, "--format", `{{.Actor.Attributes.name}} {{index .Actor.Attributes "`+kindLabel+`"}}`)
	evOut, err := ev.StdoutPipe()
	if err != nil {
		return err
	}
	if err := ev.Start(); err != nil {
		return fmt.Errorf("docker events: %v", err)
	}
	running, err := docker(ctx, "ps", "--filter", "label="+kindLabel, "--format", `{{.Names}} {{.Label "`+kindLabel+`"}}`)
	if err != nil {
		return err
	}
	var first sync.WaitGroup
	for _, l := range strings.Split(running, "\n") {
		if name, kind, ok := strings.Cut(strings.TrimSpace(l), " "); ok && ours(instance, kind) {
			first.Add(1)
			w.start(ctx, name, kind, &first)
		}
	}
	waited := make(chan struct{})
	go func() { first.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(readyTimeout):
		w.logf("ERROR the running nodes were not all blocked within %s", readyTimeout)
	}
	if err := os.WriteFile(filepath.Join(dir, "ready"), []byte("ready\n"), 0o644); err != nil {
		return err
	}
	w.logf("watching the kind nodes of %s and %s-gke-*", instance, instance)

	sc := bufio.NewScanner(evOut)
	for sc.Scan() {
		name, kind, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		if ok && ours(instance, kind) {
			w.start(ctx, name, kind, nil)
		}
	}
	_ = ev.Wait()
	w.mu.Lock()
	for _, cancel := range w.nodes {
		cancel()
	}
	w.mu.Unlock()
	w.wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	w.logf("ERROR docker events ended: nodes started from now on would not be blocked")
	return errors.New("docker events ended")
}

// start (re)applies the block to a node, in the background, replacing any
// earlier run of it for that node.
func (w *watcher) start(ctx context.Context, node, kind string, done *sync.WaitGroup) {
	nctx, cancel := context.WithCancel(ctx)
	w.mu.Lock()
	if prev := w.nodes[node]; prev != nil {
		prev()
	}
	w.nodes[node] = cancel
	w.mu.Unlock()
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		n := &node_{w: w, name: node, kind: kind}
		err := n.apply(nctx)
		if done != nil {
			done.Done()
		}
		if err != nil {
			if nctx.Err() == nil && n.alive(ctx) {
				w.logf("ERROR node %s (%s): %v", node, kind, err)
			}
			return
		}
		if w.images != "" {
			w.wg.Add(1)
			go func() {
				defer w.wg.Done()
				n.importWorkloads(nctx)
			}()
		}
		n.keep(nctx)
	}()
}

// importWorkloads imports each of test/sampleimage.Workloads that
// tools/sampleimage has cached into the node, once its containerd answers:
// a Kubernetes Engine node, started mid-test, would otherwise pull them
// from Docker Hub, which the block refuses. A pod that asked first is in
// ImagePullBackOff until then, and the kubelet's next try finds the image.
func (n *node_) importWorkloads(ctx context.Context) {
	l := &images.Loader{Runner: prefetch.ExecRunner{}}
	for _, ref := range sampleimage.Workloads {
		archive := prefetch.Cache{Dir: n.w.images}.Path(prefetch.Artifact{Kind: prefetch.NodeImage, Ref: ref})
		if _, err := os.Stat(archive); err != nil {
			continue // not cached yet: tools/sampleimage has not run
		}
		deadline := time.Now().Add(2 * time.Minute)
		for {
			err := l.ImportArchiveInto(ctx, n.name, archive, ref)
			if err == nil {
				n.w.logf("imported %s into node %s", ref, n.name)
				break
			}
			if ctx.Err() != nil {
				return
			}
			if time.Now().After(deadline) {
				if n.alive(ctx) {
					n.w.logf("ERROR node %s: import %s: %v", n.name, ref, err)
				}
				break
			}
			time.Sleep(3 * time.Second)
		}
	}
}

// buildSink is the sink for the nodes' architecture: -sink's, or go build's.
func buildSink(ctx context.Context, dir, prebuilt string) (string, error) {
	if prebuilt != "" {
		return prebuilt, nil
	}
	arch, err := docker(ctx, "version", "--format", "{{.Server.Arch}}")
	if err != nil {
		return "", err
	}
	if p := os.Getenv("CLOUDBURROW_TEST_TOOLS_PREBUILT"); p != "" && arch == "amd64" {
		if _, err := os.Stat(filepath.Join(p, "sink")); err == nil {
			return filepath.Join(p, "sink"), nil
		}
	}
	out := filepath.Join(dir, "sink-linux-"+arch)
	build := exec.CommandContext(ctx, "go", "build", "-o", out, "./test/compat/testdata/egress/sink")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0", "GOFLAGS=")
	if data, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build the sink (run kindblock from the repository's root): %v\n%s", err, data)
	}
	return out, nil
}

// node_ is one node's block.
type node_ struct {
	w          *watcher
	name, kind string

	addr     netip.Prefix // the node's address on the kind network
	resolver string       // the node's resolver, Docker's, as its resolv.conf names it
	hosts    []string     // the host's gateway: the resolver's address and host.docker.internal's
	cluster  []string     // the cluster's pod and service ranges
	gen      string       // this application's log file suffix
	refused  int          // the filter table's refusals counted so far
}

// exec runs a shell script on the node. Its error names the node and the
// script's output, not the script.
func (n *node_) exec(ctx context.Context, script string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"exec", n.name, "sh", "-c", script, "kindblock"}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		var stderr []byte
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			stderr = ee.Stderr
		}
		return strings.TrimSpace(string(out)), fmt.Errorf("docker exec %s: %v: %s %s", n.name, err, strings.TrimSpace(string(out)), strings.TrimSpace(string(stderr)))
	}
	return strings.TrimSpace(string(out)), nil
}

func (n *node_) alive(ctx context.Context) bool {
	s, err := docker(ctx, "inspect", "-f", "{{.State.Running}}", n.name)
	return err == nil && s == "true"
}

// apply waits for the node's entrypoint, learns its addresses and the
// cluster's ranges, starts the sink and installs the rules.
func (n *node_) apply(ctx context.Context) error {
	// kind's entrypoint rewrites the nat table whole (iptables-restore) to
	// move Docker's resolver to an address pods reach, and writes
	// resolv.conf: rules added before then would be lost. It is done once
	// DOCKER_OUTPUT names resolv.conf's nameserver.
	deadline := time.Now().Add(90 * time.Second)
	for {
		out, err := n.exec(ctx, `ns=$(awk '$1=="nameserver"{print $2; exit}' /etc/resolv.conf)
[ -n "$ns" ] && [ "$ns" != 127.0.0.11 ] && iptables -t nat -S DOCKER_OUTPUT 2>/dev/null | grep -q -- "-d $ns/32" && echo "$ns"`)
		if err == nil && out != "" {
			n.resolver = out
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("its entrypoint did not set up Docker's resolver within 90s: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	out, err := n.exec(ctx, `ip -4 -o addr show dev eth0 | awk '{print $4; exit}'`)
	if err != nil {
		return err
	}
	if n.addr, err = netip.ParsePrefix(out); err != nil {
		return fmt.Errorf("its address %q: %v", out, err)
	}
	n.hosts = []string{n.resolver}
	if out, err := n.exec(ctx, `getent ahostsv4 host.docker.internal | awk '{print $1; exit}'`); err == nil && out != "" && out != n.resolver {
		n.hosts = append(n.hosts, out)
	}
	if err := n.ranges(ctx); err != nil {
		return err
	}
	if err := n.startSink(ctx); err != nil {
		return err
	}
	if err := n.rules(ctx); err != nil {
		return err
	}
	n.w.logf("blocked node %s (%s): only the private ranges (%s, cluster %s), the host's gateway %s but no other address of %q; DNS but the cluster's through the sink",
		n.name, n.kind, n.addr.Masked(), strings.Join(n.cluster, ", "), strings.Join(n.hosts, ", "), n.dockerNet())
	return nil
}

// ranges reads the cluster's pod and service ranges from the kubeadm
// configuration kind writes on the control plane's node before kubeadm
// runs. A node pool node CloudBurrow adds later has none of its own.
func (n *node_) ranges(ctx context.Context) error {
	cp, err := docker(ctx, "ps", "-a", "--filter", "label="+kindLabel+"="+n.kind, "--filter", "label=io.x-k8s.kind.role=control-plane", "--format", "{{.Names}}")
	if err != nil {
		return err
	}
	if cp == "" || strings.Contains(cp, "\n") {
		return fmt.Errorf("cluster %s: want one control-plane node, found %q", n.kind, cp)
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		out, err := docker(ctx, "exec", cp, "sh", "-c", `sed -n 's/^ *\(podSubnet\|serviceSubnet\): *//p' /kind/kubeadm.conf 2>/dev/null`)
		n.cluster = nil
		for _, l := range strings.Split(out, "\n") {
			for _, c := range strings.Split(strings.Trim(strings.TrimSpace(l), `"'`), ",") {
				if p, err := netip.ParsePrefix(strings.TrimSpace(c)); err == nil && p.Addr().Is4() {
					n.cluster = append(n.cluster, p.Masked().String())
				}
			}
		}
		if err == nil && len(n.cluster) >= 2 {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("cluster %s: no pod and service ranges in %s's /kind/kubeadm.conf within 90s (%q, %v)", n.kind, cp, out, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// startSink copies the sink to the node and runs it in the node's network
// namespace, its lines in a log of this application's own.
func (n *node_) startSink(ctx context.Context) error {
	if _, err := n.exec(ctx, `mkdir -p "$1" && if [ -s "$1/pid" ]; then kill "$(cat "$1/pid")" 2>/dev/null; rm -f "$1/pid"; fi; rm -f "$1/ready"`, nodeDir); err != nil {
		return err
	}
	if _, err := docker(ctx, "cp", n.w.sink, n.name+":"+nodeDir+"/sink"); err != nil {
		return err
	}
	n.gen = strconv.FormatInt(time.Now().UnixNano(), 36)
	ip := n.addr.Addr().String()
	if _, err := docker(ctx, "exec", "-d", n.name, "sh", "-c",
		`echo $$ > "$0/pid"; exec "$0/sink" -log "$0/egress-$1.log" -ready "$0/ready" -log-from -dns-listen "$2:$3" -dns-tcp `+
			`-tcp-listen "$2:$4" -udp-listen "$2:$5" -dns-upstream "$6:53" -dns-upstream-suffixes docker.internal -mark "$7" > "$0/sink.out" 2>&1`,
		nodeDir, n.gen, ip, strconv.Itoa(dnsPort), strconv.Itoa(tcpPort), strconv.Itoa(udpPort), n.resolver, strconv.Itoa(mark)); err != nil {
		return err
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, err := n.exec(ctx, `test -f "$1/ready"`, nodeDir); err == nil {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			out, _ := n.exec(ctx, `cat "$1/sink.out"`, nodeDir)
			return fmt.Errorf("the sink did not come up: %s", out)
		}
	}
	go n.tail(ctx)
	return nil
}

// tail copies the sink's lines to the host as they come.
func (n *node_) tail(ctx context.Context) {
	cmd := exec.CommandContext(ctx, "docker", "exec", n.name, "tail", "-n", "+1", "-F", nodeDir+"/egress-"+n.gen+".log")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	if cmd.Start() != nil {
		return
	}
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); strings.HasPrefix(l, "EGRESS ") {
			n.w.egress(n.name, l)
		}
	}
	_ = cmd.Wait()
}

// private are the ranges no packet leaves the machine for: the loopback,
// RFC 1918's (the kind network, the pod and service ranges of every
// cluster, the instance's emulated VPC networks and their Filestore and
// Compute Engine addresses, the host's gateway), RFC 6598's and the link's
// (but Google's metadata server's, which goes to the sink first).
var private = []string{"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16"}

// metadataIP is Google's metadata server's address, which a client dials
// without a lookup.
const metadataIP = "169.254.169.254"

// allowed are the destinations the node and its pods may reach.
func (n *node_) allowed() []string {
	a := append([]string{}, private...)
	for _, c := range append(append([]string{}, n.cluster...), n.addr.Masked().String()) {
		if !n.inPrivate(c) {
			a = append(a, c)
		}
	}
	return a
}

func (n *node_) inPrivate(cidr string) bool {
	p, err := netip.ParsePrefix(cidr)
	if err != nil {
		return false
	}
	for _, q := range private {
		if qq := netip.MustParsePrefix(q); qq.Bits() <= p.Bits() && qq.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

// dockerNet is the network of Docker's own services the node's resolver
// is on, when it is not the kind network (Docker Desktop's 192.168.65.0/24:
// its resolver, its HTTP proxy and the host's gateway), of which only the
// host's gateway may be reached; "" when the resolver is on the kind
// network (Docker Engine's gateway, which is the host).
func (n *node_) dockerNet() string {
	a, err := netip.ParseAddr(n.resolver)
	if err != nil || n.addr.Masked().Contains(a) {
		return ""
	}
	p, _ := a.Prefix(24)
	return p.String()
}

// rules installs the chains, as the package comment describes, and hooks
// them first. Re-applying replaces them.
func (n *node_) rules(ctx context.Context) error {
	m := fmt.Sprintf("0x%x", mark)
	ip := n.addr.Addr().String()
	var r []string
	add := func(format string, args ...any) { r = append(r, fmt.Sprintf(format, args...)) }
	toSink := func(dst string) {
		d := ""
		if dst != "" {
			d = "-d " + dst + " "
		}
		add("iptables -t nat -A CBKB %s-p tcp -j DNAT --to-destination %s:%d", d, ip, tcpPort)
		add("iptables -t nat -A CBKB %s-p udp -j DNAT --to-destination %s:%d", d, ip, udpPort)
	}
	dnsToSink := func(dst string) {
		d := ""
		if dst != "" {
			d = "-d " + dst + " "
		}
		add("iptables -t nat -A CBKB %s-p udp --dport 53 -j DNAT --to-destination %s:%d", d, ip, dnsPort)
		add("iptables -t nat -A CBKB %s-p tcp --dport 53 -j DNAT --to-destination %s:%d", d, ip, dnsPort)
	}
	add("iptables -t nat -N CBKB 2>/dev/null || iptables -t nat -F CBKB")
	add("iptables -t nat -A CBKB -m mark --mark %s -j RETURN", m)
	add("iptables -t nat -A CBKB -d 127.0.0.0/8 -j RETURN")
	for _, c := range n.cluster {
		add("iptables -t nat -A CBKB -d %s -j RETURN", c)
	}
	// DNS to Docker's resolver, the host and the metadata server: the sink.
	for _, h := range append(append([]string{}, n.hosts...), metadataIP) {
		dnsToSink(h + "/32")
	}
	toSink(metadataIP + "/32")
	if dn := n.dockerNet(); dn != "" {
		for _, h := range n.hosts {
			add("iptables -t nat -A CBKB -d %s/32 -j RETURN", h)
		}
		toSink(dn)
	}
	for _, a := range n.allowed() {
		add("iptables -t nat -A CBKB -d %s -j RETURN", a)
	}
	dnsToSink("")
	toSink("")

	add("iptables -N CBKBF 2>/dev/null || iptables -F CBKBF")
	add("iptables -A CBKBF -d 127.0.0.11/32 -m mark ! --mark %s -j REJECT", m)
	add("iptables -A CBKBF -o lo -j ACCEPT")
	add("iptables -A CBKBF -m conntrack --ctdir REPLY -j ACCEPT")
	reject := func(dst string) {
		d := ""
		if dst != "" {
			d = "-d " + dst + " "
		}
		add("iptables -A CBKBF %s-p tcp -j REJECT --reject-with tcp-reset", d)
		add("iptables -A CBKBF %s-j REJECT", d)
	}
	reject(metadataIP + "/32")
	if dn := n.dockerNet(); dn != "" {
		for _, h := range n.hosts {
			add("iptables -A CBKBF -d %s/32 -j ACCEPT", h)
		}
		reject(dn)
	}
	for _, a := range n.allowed() {
		add("iptables -A CBKBF -d %s -j ACCEPT", a)
	}
	reject("")
	// Docker's resolver, reached from a pod through kube-proxy's
	// route_localnet, arrives by INPUT.
	add("iptables -N CBKBI 2>/dev/null || iptables -F CBKBI")
	add("iptables -A CBKBI -d 127.0.0.11/32 -m mark ! --mark %s -j REJECT", m)
	script := "set -e\n" + strings.Join(r, "\n") + "\n" + hooks + `
if [ -e /proc/net/if_inet6 ]; then
  ip6tables -N CBKBF6 2>/dev/null || ip6tables -F CBKBF6
  ip6tables -A CBKBF6 -o lo -j ACCEPT
  ip6tables -A CBKBF6 -m conntrack --ctdir REPLY -j ACCEPT
  ip6tables -A CBKBF6 -d fe80::/10 -j ACCEPT
  ip6tables -A CBKBF6 -d ff00::/8 -j ACCEPT
  ip6tables -A CBKBF6 -p tcp -j REJECT --reject-with tcp-reset
  ip6tables -A CBKBF6 -j REJECT
  for c in FORWARD OUTPUT; do ip6tables -C $c -j CBKBF6 2>/dev/null || ip6tables -I $c 1 -j CBKBF6; done
fi`
	if out, err := n.exec(ctx, script); err != nil {
		return fmt.Errorf("install the rules: %v %s", err, out)
	}
	if out, err := n.exec(ctx, firstCheck); err != nil || out != "" {
		return fmt.Errorf("the block is not first in the node's chains: %v %s", err, out)
	}
	return nil
}

// hooks puts each chain's jump first in its built-in chain, moving it there
// when something (kube-proxy, kindnet) has put its own before it.
const hooks = `hook() { # table chain target
  first=$(iptables -t "$1" -S "$2" | sed -n 2p)
  [ "$first" = "-A $2 -j $3" ] && return 0
  while iptables -t "$1" -D "$2" -j "$3" 2>/dev/null; do :; done
  iptables -t "$1" -I "$2" 1 -j "$3"
}
hook nat PREROUTING CBKB
hook nat OUTPUT CBKB
hook filter FORWARD CBKBF
hook filter OUTPUT CBKBF
hook filter INPUT CBKBI
`

// firstCheck prints each built-in chain whose first rule is not the
// block's jump.
const firstCheck = `for t in nat:PREROUTING:CBKB nat:OUTPUT:CBKB filter:FORWARD:CBKBF filter:OUTPUT:CBKBF filter:INPUT:CBKBI; do
  IFS=: read -r table chain target <<EOF
$t
EOF
  [ "$(iptables -t "$table" -S "$chain" | sed -n 2p)" = "-A $chain -j $target" ] || echo "$table/$chain"
done`

// keep holds the node's block in place until the node stops: every few
// seconds it puts the jumps back first, checks the sink, and counts the
// filter table's refusals.
func (n *node_) keep(ctx context.Context) {
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		out, err := n.exec(ctx, hooks+`
kill -0 "$(cat "$1/pid")" 2>/dev/null || echo SINKDOWN
iptables -nvxL CBKBF | awk '$3=="REJECT"{s+=$1} END{print "REFUSED", s+0}'
[ -e /proc/net/if_inet6 ] && ip6tables -nvxL CBKBF6 | awk '$3=="REJECT"{s+=$1} END{print "REFUSED6", s+0}'
true`, nodeDir)
		if err != nil {
			if ctx.Err() != nil || !n.alive(ctx) {
				return // the node stopped; a start is a new event
			}
			// A node being stopped or deleted refuses an exec for a
			// moment while Docker still reports it running.
			if failures++; failures < 3 {
				continue
			}
			n.w.logf("ERROR node %s: keeping its block: %v", n.name, err)
			failures = 0
			continue
		}
		failures = 0
		refused := 0
		for _, l := range strings.Split(out, "\n") {
			f := strings.Fields(l)
			switch {
			case len(f) == 1 && f[0] == "SINKDOWN":
				n.w.logf("ERROR node %s: its sink is not running", n.name)
			case len(f) == 2 && (f[0] == "REFUSED" || f[0] == "REFUSED6"):
				v, _ := strconv.Atoi(f[1])
				refused += v
			}
		}
		if refused > n.refused {
			n.w.egress(n.name, fmt.Sprintf("EGRESS refused %d packets (the filter table: no sink saw them)", refused-n.refused))
			n.refused = refused
		}
	}
}

// stopWatch stops watch, and removes the block from the instance's running
// nodes, as they were before.
func stopWatch(ctx context.Context, instance, dir string) error {
	if b, err := os.ReadFile(filepath.Join(dir, "pid")); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Signal(syscall.SIGTERM)
			}
		}
	}
	if instance == "" {
		return nil
	}
	running, err := docker(ctx, "ps", "--filter", "label="+kindLabel, "--format", `{{.Names}} {{.Label "`+kindLabel+`"}}`)
	if err != nil {
		return err
	}
	for _, l := range strings.Split(running, "\n") {
		name, kind, ok := strings.Cut(strings.TrimSpace(l), " ")
		if !ok || !ours(instance, kind) {
			continue
		}
		n := &node_{name: name, kind: kind}
		_, _ = n.exec(ctx, `
for t in nat:PREROUTING:CBKB nat:OUTPUT:CBKB filter:FORWARD:CBKBF filter:OUTPUT:CBKBF filter:INPUT:CBKBI; do
  IFS=: read -r table chain target <<EOF
$t
EOF
  while iptables -t "$table" -D "$chain" -j "$target" 2>/dev/null; do :; done
done
iptables -t nat -F CBKB; iptables -t nat -X CBKB; iptables -F CBKBF; iptables -X CBKBF; iptables -F CBKBI; iptables -X CBKBI
while ip6tables -D FORWARD -j CBKBF6 2>/dev/null; do :; done
while ip6tables -D OUTPUT -j CBKBF6 2>/dev/null; do :; done
ip6tables -F CBKBF6; ip6tables -X CBKBF6
[ -s "$1/pid" ] && kill "$(cat "$1/pid")"
rm -rf -- /cb-kindblock
true`, nodeDir)
	}
	return nil
}

// googleSuffixes are the DNS names of Google's hosts: a name that is one
// of them, ends with one, or has one before a search domain is Google's.
var googleSuffixes = []string{
	"google.com", "googleapis.com", "google.internal", "gstatic.com", "googleusercontent.com",
	"gcr.io", "pkg.dev", "appspot.com", "run.app", "cloudfunctions.net", "googlesource.com",
	"withgoogle.com", "firebaseio.com", "firebaseapp.com", "web.app", "googleadapis.com",
	"googletagmanager.com", "google-analytics.com", "doubleclick.net", "ggpht.com", "youtube.com",
	"cloud.goog", "dev.goog",
}

// googleAddrs are Google's addresses a client dials without a lookup: the
// metadata server's, the public resolvers', and the private and restricted
// Google API ranges.
var googleAddrs = []string{"169.254.169.254/32", "8.8.8.8/32", "8.8.4.4/32", "199.36.153.4/30", "199.36.153.8/30"}

// isGoogle reports whether a sink line names a Google host.
func isGoogle(line string) bool {
	f := strings.Fields(line)
	if len(f) < 3 || f[0] != "EGRESS" {
		return false
	}
	switch f[1] {
	case "dns":
		name := "." + strings.ToLower(strings.TrimSuffix(f[2], ".")) + "."
		for _, s := range googleSuffixes {
			if strings.Contains(name, "."+s+".") {
				return true
			}
		}
	case "tcp", "dns-tcp":
		host, _, _ := strings.Cut(f[2], ":")
		a, err := netip.ParseAddr(host)
		if err != nil {
			return false
		}
		for _, p := range googleAddrs {
			if netip.MustParsePrefix(p).Contains(a) {
				return true
			}
		}
	}
	return false
}

// loopCheck reports whether a sink line is CoreDNS's loop plugin checking
// its upstream: an HINFO query for "<random>.<random>.", which CoreDNS
// makes when it starts and which names nothing a client asked for.
func loopCheck(line string) bool {
	f := strings.Fields(line)
	if len(f) < 5 || f[1] != "dns" || f[3] != "type" || f[4] != "13" {
		return false
	}
	a, b, ok := strings.Cut(strings.TrimSuffix(f[2], "."), ".")
	_, err1 := strconv.ParseUint(a, 10, 64)
	_, err2 := strconv.ParseUint(b, 10, 64)
	return ok && err1 == nil && err2 == nil
}

// expectation is a line of the expected file: the escape probe's own lines,
// which check does not count. "name NAME" expects every DNS line for NAME
// (a name of the probe's own, looked up through the cluster's DNS, whose
// query reaches the sink from CoreDNS); "from IP FROM UNTIL" every line
// from IP between FROM and UNTIL (Unix seconds): the probe pod's address
// while it runs, which no other pod holds then.
type expectation struct {
	name, from string
	since, to  int64
}

func expectations(dir string) []expectation {
	b, _ := os.ReadFile(filepath.Join(dir, "expected"))
	var out []expectation
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) == 2 && f[0] == "name":
			out = append(out, expectation{name: strings.ToLower(strings.TrimSuffix(f[1], "."))})
		case len(f) == 4 && f[0] == "from":
			since, err1 := strconv.ParseInt(f[2], 10, 64)
			to, err2 := strconv.ParseInt(f[3], 10, 64)
			if err1 == nil && err2 == nil {
				out = append(out, expectation{from: f[1], since: since, to: to})
			}
		}
	}
	return out
}

// expected reports whether a stamped egress.log line ("UNIX NODE EGRESS
// ... [from IP]") is one the probe expects.
func expected(line string, ex []expectation) bool {
	f := strings.Fields(line)
	if len(f) < 4 || f[2] != "EGRESS" {
		return false
	}
	at, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return false
	}
	from := ""
	if len(f) >= 2 && f[len(f)-2] == "from" {
		from = f[len(f)-1]
	}
	for _, e := range ex {
		if e.name != "" && f[3] == "dns" && len(f) > 4 && strings.ToLower(strings.TrimSuffix(f[4], ".")) == e.name {
			return true
		}
		if e.from != "" && from == e.from && at >= e.since && at <= e.to {
			return true
		}
	}
	return false
}

// check fails on a Google host in any node's lines, on a node whose block
// failed, on a running node of the instance without its block, and when
// watch is not running.
func check(ctx context.Context, instance, dir string, w io.Writer) error {
	var problems []string
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	alive := false
	if err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			if p, err := os.FindProcess(pid); err == nil && p.Signal(syscall.Signal(0)) == nil {
				alive = true
			}
		}
	}
	if !alive {
		problems = append(problems, "kindblock watch is not running: nodes started meanwhile were not blocked")
	}
	logb, _ := os.ReadFile(filepath.Join(dir, "kindblock.log"))
	for _, l := range strings.Split(string(logb), "\n") {
		if strings.Contains(l, " ERROR ") {
			problems = append(problems, strings.TrimSpace(l))
		}
	}
	// Every running node of the instance has its block, first.
	running, err := docker(ctx, "ps", "--filter", "label="+kindLabel, "--format", `{{.Names}} {{.Label "`+kindLabel+`"}}`)
	if err != nil {
		problems = append(problems, fmt.Sprintf("the instance's running nodes: %v", err))
		running = ""
	}
	for _, l := range strings.Split(running, "\n") {
		name, kind, ok := strings.Cut(strings.TrimSpace(l), " ")
		if !ok || !ours(instance, kind) {
			continue
		}
		n := &node_{name: name, kind: kind}
		out, err := n.exec(ctx, firstCheck+`
kill -0 "$(cat "$1/pid" 2>/dev/null)" 2>/dev/null || echo "the sink"`, nodeDir)
		if err != nil || out != "" {
			problems = append(problems, fmt.Sprintf("node %s is not blocked: %s %v", name, strings.ReplaceAll(out, "\n", ", "), err))
		}
	}
	// Give the tails a moment to copy the last lines.
	time.Sleep(time.Second)
	out, _ := os.ReadFile(filepath.Join(dir, "egress.log"))
	ex := expectations(dir)
	counts := map[string]int{}
	var google []string
	for _, l := range strings.Split(string(out), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		f := strings.SplitN(l, " ", 3)
		if len(f) < 3 {
			continue
		}
		switch {
		case loopCheck(f[2]):
			counts["LOOPCHECK"]++
			fmt.Fprintln(w, "LOOPCHECK", l)
		case expected(l, ex):
			counts["EXPECTED"]++
			fmt.Fprintln(w, "EXPECTED", l)
		case isGoogle(f[2]):
			counts["GOOGLE"]++
			google = append(google, l)
			fmt.Fprintln(w, "GOOGLE", l)
		default:
			counts["BLOCKED"]++
			fmt.Fprintln(w, "BLOCKED", l)
		}
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var summary []string
	for _, k := range keys {
		summary = append(summary, fmt.Sprintf("%d %s", counts[k], k))
	}
	if len(summary) == 0 {
		summary = []string{"no attempt"}
	}
	fmt.Fprintf(w, "kindblock: the kind nodes of %s: %s\n", instance, strings.Join(summary, ", "))
	if len(google) > 0 {
		problems = append(problems, fmt.Sprintf("%d attempts to reach a Google host from the kind nodes (blocked at the network layer):\n  %s",
			len(google), strings.Join(google, "\n  ")))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "\n"))
	}
	return nil
}
