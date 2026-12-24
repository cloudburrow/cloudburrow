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
//     (the pod and service ranges) or an address of the node itself (a
//     Cloud DNS cluster's node DNS server) to the sink: CoreDNS's upstream queries,
//     the node's own and any pod's that asks a server by address. The sink
//     relays a single-label name (a container on the kind network) and a
//     name under docker.internal (the host's gateway) to Docker's resolver,
//     on a marked socket the rules let by, and logs and answers every other
//     name with 198.18.0.1, routed nowhere;
//   - the nat table sends every other TCP connection and UDP datagram that
//     is not for the loopback, the cluster's ranges, the kind network or the
//     host's gateway (where the instance listens) to the sink, which logs
//     its original destination and refuses it;
//   - RFC 5737's documentation ranges are the exception (docRanges): the
//     node's own filter (a Kubernetes Engine node's VPC egress firewall)
//     judges them first, and a chain after it (docRangesScript) rejects
//     what it lets by;
//   - a Kubernetes Engine node's routes into its emulated VPC (vpc0), a
//     VPN or Interconnect site's LAN that may be public-looking, are let
//     by out of vpc0 alone (followVPCRoutes): vpc0's datagrams go to the
//     kind network's addresses, which these rules judge;
//   - likewise a pod's prefix that the node's policy routing hands to a
//     gateway pod on the node (Cloud Run's Direct VPC egress and
//     connectors), from that pod and out of the gateway's veth alone
//     (followPodRoutes, #2787): the gateway carries it into the VPC, and
//     what it sends is judged as any pod's;
//   - the filter table (chain CBKBF, first in FORWARD and OUTPUT) then
//     refuses anything that is not for those addresses, or a reply: what
//     the nat table let by and kube-proxy then sent elsewhere (a Service
//     with an outside endpoint), ICMP and every other protocol. An NFLOG
//     rule before each REJECT has the sink log each refusal's protocol,
//     destination and source, to which tail adds the pod (refused.go,
//     #2756); the rules' counters report what no such line named
//     ("EGRESS refused");
//   - Docker's resolver (127.0.0.11) answers only the sink's marked
//     queries, and IPv6 is refused but for the loopback and the link
//     (link-local and multicast, and neighbour and router discovery,
//     which RFC 4861 sends with a hop limit of 255 and no router
//     forwards). A neighbour advertisement answers a solicitation from
//     a global address unicast to it, and conntrack does not take it
//     for a reply: refused, a dual-stack pod of a Kubernetes Engine
//     node never resolved its gateway, and its IPv6 connections failed
//     with "no route to host" (main run 47593152474,
//     TestGKEDualStackCrossClusterIPv6_2483). What a Kubernetes Engine
//     node sends out of vpc0 goes by too, and what comes in from vpc0
//     for the node's pods (any interface but eth0): vpc0 is the
//     emulated VPC's VXLAN device, whose datagrams to the machine's
//     other kind nodes the IPv4 rules judge, so a dual-stack node, its
//     pods and the VPC's VMs reach each other's IPv6 addresses (a VPC
//     subnet's, of Google's 2600:1900::/28) and nothing past the
//     machine.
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
// directory's expected file and is printed as EXPECTED, as is a test's
// own attempt at a public-looking host of its own (expectation's "to",
// #2787: an on-premises site's host), never a Google one, and CoreDNS's own
// loop check (an HINFO query for a random name) as LOOPCHECK. A lookup of a
// name that never leaves a VPC on Google (under .internal or .local, or a
// top-level domain of digits only) is printed as LOCALNAME and fails the
// run (#2839): the instance's or the cluster's DNS answers those.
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
// runs (images.Loader). The images a node pulls only when a test creates
// an instance of a version (components.OnDemandNodeImages: Cloud SQL's,
// Memorystore's and Managed Kafka's other versions) are cached by CI
// before the block is up (tools/sampleimage -store-only -on-demand, the
// node-images job), and -images names that cache too (a comma-separated
// list of directories): the watch follows each node's containerd log, and
// when it asks for an image a cache has, imports it into that node, where
// the kubelet's next try finds it. In CI the cache is a run's artifacts
// (node-images-<group>, one a group of OnDemandNodeImages), which the
// watch, with -fetch-artifacts, downloads with gh the first time a node
// asks for an image of that group: a part that creates no instance of
// another version downloads nothing. A pull from outside is a BLOCKED DNS
// line for the registry, and the pod's ImagePullBackOff; one of an image no
// cache has is printed by check as UNPREFETCHED, naming the node and the
// image, which the cache's list (OnDemandNodeImages, test/sampleimage)
// then needs.
//
// The one way out is the Model Garden relay (relay.go, -relay-listen): an
// HTTPS CONNECT proxy on the host, for an exact list of PyPI's, PyTorch's,
// Hugging Face's and GitHub's download hosts, which only the pods of Model
// Garden deployments are given (`up --model-garden-proxy`). check prints
// what it carried (RELAYED) and fails on anything it refused (REFUSED).
//
// The sink answers the cluster's own Service names, <service>.<namespace>
// asked as themselves, NXDOMAIN (-dns-nxdomain-names-file, which keep
// refreshes from the cluster): an AAAA lookup of an IPv4-only Service
// walks its search list to the bare name, which CoreDNS sends upstream
// (PR #2456's run 47148810910: Knative's net-kourier-controller.knative-serving,
// about 110 a part). And it asks the cluster's DNS (the kubelet's
// clusterDNS, -dns-cluster-from) whether it knows a name it was asked
// under svc.cluster.local or cluster.local, so a Service created a moment
// before a pod looks it up is the cluster's too, whatever keep's last
// refresh of the list held (#2726: one such line in every check).
// It answers a name under a top-level domain the
// root never delegates (undelegatedTLDs: .example) NXDOMAIN, as public DNS
// does, so a name no zone of the instance serves gets no answer.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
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
	fetch := fs.Bool("fetch-artifacts", false, "watch: download the run's node-images-<group> artifact (gh run download, $GITHUB_RUN_ID) the first time a node asks for an on-demand image of that group")
	relayListen := fs.String("relay-listen", "", "watch: HOST:PORT for the Model Garden relay (relay.go), on an address the block lets pods reach; its URL is written to the directory's relay-url")
	imgs := fs.String("images", "", "watch: tools/sampleimage's cache directories, comma-separated: the workload images are imported into each node blocked, and any cached image into a node whose containerd asks for it")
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
		err = watch(ctx, *cluster, abs, *sink, *imgs, *fetch, *ready, *relayListen)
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
	images              []string          // tools/sampleimage's cache directories
	cached              map[string]cached // the images they hold, by CanonicalName
	fetcher             *fetcher          // -fetch-artifacts, or nil

	mu  sync.Mutex
	log *os.File // kindblock.log: what was blocked, and errors
	out *os.File // egress.log: the sinks' lines, stamped
	// relay.log: the Model Garden relay's lines (relay.go), or nil.
	relayLog *os.File
	nodes    map[string]context.CancelFunc
	wg       sync.WaitGroup

	// Tests' replacements in awaitRestart, when set: for start, for
	// nodeState, and for restartPoll.
	reblock     func(ctx context.Context, node, kind string)
	state       func(ctx context.Context, node string) (string, error)
	restartPoll time.Duration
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

func watch(ctx context.Context, instance, dir, sink, imgs string, fetch bool, readyTimeout time.Duration, relayListen string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var err error
	w := &watcher{instance: instance, dir: dir, images: splitList(imgs), nodes: map[string]context.CancelFunc{}}
	if fetch {
		if w.fetcher, err = newFetcher(filepath.Join(dir, "node-images")); err != nil {
			return err
		}
		w.images = append(w.images, w.fetcher.dirs()...)
	}
	w.cached = cachedImages(w.images)
	if w.log, err = os.OpenFile(filepath.Join(dir, "kindblock.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
		return err
	}
	if w.out, err = os.OpenFile(filepath.Join(dir, "egress.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
		return err
	}
	if w.sink, err = buildSink(ctx, dir, sink); err != nil {
		return err
	}
	// The Model Garden relay (relay.go), its URL in relay-url for `up
	// --model-garden-proxy`, before ready.
	_ = os.Remove(filepath.Join(dir, "relay-url"))
	if relayListen != "" {
		if w.relayLog, err = os.OpenFile(filepath.Join(dir, "relay.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
			return err
		}
		u, err := w.startRelay(ctx, relayListen)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "relay-url"), []byte(u+"\n"), 0o644); err != nil {
			return err
		}
		w.logf("the Model Garden relay is at %s: CONNECT to port 443 of %d hosts, nothing else", u, len(relayHosts))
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

// applyRetries is how many more times start applies the block to a node
// that is still running, from the same start, after applying it failed.
const applyRetries = 2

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
		started := n.startedAt(ctx)
		err := n.apply(nctx)
		// A node that is still running, from the same start, is blocked
		// again rather than left open: a step of the block ended by
		// something in the node that is not its stop (#2641: a node a move
		// had just recreated on this Docker, its docker exec ended by
		// SIGTERM, "exit status 143", while the instance's up ran) would
		// otherwise leave it unblocked until check. Applying again is
		// harmless.
		for retry := 1; err != nil && retry <= applyRetries && nctx.Err() == nil &&
			n.alive(ctx) && n.startedAt(ctx) == started; retry++ {
			w.logf("node %s (%s): blocking it failed (%v); trying again (%d of %d)", node, kind, err, retry, applyRetries)
			select {
			case <-nctx.Done():
			case <-time.After(2 * time.Second):
			}
			n = &node_{w: w, name: node, kind: kind}
			err = n.apply(nctx)
		}
		if done != nil {
			done.Done()
		}
		if err != nil {
			switch {
			case nctx.Err() != nil:
				return
			case !n.alive(ctx):
			case n.startedAt(ctx) != started:
				// Stopped and started again while being blocked (an
				// instance's stop and up: the stop's SIGTERM ended the
				// docker exec, "exit status 143", main run 47715140373,
				// run 1): the new start's event blocks it again, and
				// awaitRestart does if that event does not come.
				w.logf("node %s (%s) restarted while being blocked (%v); its start blocks it again", node, kind, err)
			default:
				w.logf("ERROR node %s (%s): %v", node, kind, err)
				return
			}
			w.awaitRestart(ctx, nctx, node, kind, started)
			return
		}
		if len(w.images) > 0 {
			w.wg.Add(1)
			go func() {
				defer w.wg.Done()
				n.importWorkloads(nctx)
			}()
		}
		// Without caches too: a pull the instance's image mirror cannot
		// answer is named UNPREFETCHED (#2754).
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			n.followPulls(nctx)
		}()
		n.keep(nctx)
		// keep lets a node go once Docker says it stopped: followed
		// until Docker starts it again or forgets it (#2940).
		w.awaitRestart(ctx, nctx, node, kind, started)
	}()
}

// restartPoll is how often awaitRestart asks Docker about a stopped node.
const restartPoll = 3 * time.Second

// nodeState is Docker's "{{.State.Running}} {{.State.StartedAt}}" of a
// node.
func nodeState(ctx context.Context, name string) (string, error) {
	return docker(ctx, "inspect", "-f", "{{.State.Running}} {{.State.StartedAt}}", name)
}

// awaitRestart follows a node whose block keep (or start) let go because
// Docker said it stopped, or it was stopping, until Docker runs it again
// from a start other than started, and then blocks it again: start's
// apply, and keep's check of the jumps every few seconds after it. Docker's
// start event does the same, and replacing this run ends awaitRestart
// (nctx); but a node Docker restarted without that event reaching the
// watch was left unblocked until check (#2940). A block that cannot be
// applied again is an ERROR, as at any start. awaitRestart ends when
// Docker no longer knows the node, or the watch or a newer run of the
// node's block ends nctx.
func (w *watcher) awaitRestart(ctx, nctx context.Context, node, kind, started string) {
	poll, state := restartPoll, nodeState
	if w.restartPoll > 0 {
		poll = w.restartPoll
	}
	if w.state != nil {
		state = w.state
	}
	asked, seen := false, ""
	for {
		select {
		case <-nctx.Done():
			return
		case <-time.After(poll):
		}
		s, err := state(nctx, node)
		if err != nil {
			if nctx.Err() != nil {
				return
			}
			if noSuchContainer(err) {
				return // removed; a node of that name again is a new start
			}
			if !asked {
				w.logf("node %s (%s): asking Docker whether it started again: %v", node, kind, err)
				asked = true
			}
			continue
		}
		running, at, _ := strings.Cut(s, " ")
		if started == "" {
			// start could not read when the node started: this is the
			// start keep let go of.
			started = at
			continue
		}
		if running != "true" || at == started {
			seen = ""
			continue
		}
		if seen != at {
			// Its start event, which replaces this run, comes in well
			// under a poll: one more is left to it, so the node is not
			// blocked twice at once.
			seen = at
			continue
		}
		if nctx.Err() != nil {
			return // its start event got there first
		}
		w.logf("node %s (%s) started again (at %s, after %s) and no start event blocked it within %s: blocking it again", node, kind, at, started, poll)
		if w.reblock != nil {
			w.reblock(ctx, node, kind)
		} else {
			w.start(ctx, node, kind, nil)
		}
		return
	}
}

// importWorkloads imports each of test/sampleimage.Workloads that
// tools/sampleimage has cached into the node, once its containerd answers:
// a Kubernetes Engine node, started mid-test, would otherwise pull them
// from Docker Hub, which the block refuses. A pod that asked first is in
// ImagePullBackOff until then, and the kubelet's next try finds the image.
func (n *node_) importWorkloads(ctx context.Context) {
	l := &images.Loader{Runner: prefetch.ExecRunner{}}
	if strings.Contains(n.kind, "-gke-") {
		n.importGroup(ctx, l, "gke")
	}
	for _, ref := range sampleimage.Workloads {
		archive := n.w.cached[prefetch.CanonicalName(ref)].archive()
		if archive == "" {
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
				if n.importable(ctx) {
					n.w.logf("ERROR node %s: import %s: %v", n.name, ref, err)
				}
				break
			}
			time.Sleep(3 * time.Second)
		}
	}
}

// importCached imports a cached image into the node, and names it by its
// tag too when it pins one.
//
// One import of ref at a time in the node; `up`'s offline cache (#2696)
// may import the same image into it meanwhile, from a file of its own
// (images.importPath). A failed import whose image the node then has
// anyway, the other importer's, is no failure: the node has what the
// import was for.
func (n *node_) importCached(ctx context.Context, l *images.Loader, c cached, archive string) error {
	m := n.importLock(c.ref)
	m.Lock()
	defer m.Unlock()
	// For the one platform an image is published for: MySQL 5.7's and
	// 5.6's on an arm64 node (#2768).
	pl := *l
	pl.Platform = components.NodeImagePlatforms[c.ref]
	if err := pl.ImportArchiveInto(ctx, n.name, archive, c.ref); err != nil {
		if ctx.Err() != nil || !pl.NodeHas(ctx, n.name, c.ref) {
			return err
		}
		n.w.logf("node %s: import %s failed, but the node has it (another importer's): %v", n.name, c.ref, err)
	}
	if c.tag == "" {
		return nil
	}
	if _, err := docker(ctx, "exec", n.name, "ctr", "--namespace=k8s.io", "images", "tag", "--force", prefetch.CanonicalName(c.ref), c.tag); err != nil {
		return fmt.Errorf("tag %s as %s: %w", c.ref, c.tag, err)
	}
	return nil
}

// importGroup imports an on-demand group's images into the node, once a
// node, fetching the run's artifact first. A Kubernetes Engine cluster's
// node gets the gke group (components.GKENodeImages: kubeadm's kube-proxy,
// CoreDNS and pause of each served Kubernetes version, and the tests'
// agnhost) as it is blocked: the upgrade gives its health check Job a
// minute, which an import on the pull's first refusal would spend part of,
// and a new pool node's kube-proxy would back off. Any other group is
// imported whole on the first pull of one of its images (followPulls): a
// test that runs one Cloud SQL version runs the others, and each image
// imported only on its own refused pull costs the kubelet's 10 s back-off
// (PR #2456's run 47207823942, sqlreplicas 5: 22 s a version against
// main's 12 s). An image the node holds by its tag (a GKE node's own
// kube-proxy and CoreDNS) is left as it is.
func (n *node_) importGroup(ctx context.Context, l *images.Loader, group string) {
	n.groupsMu.Lock()
	if n.groups == nil {
		n.groups = map[string]bool{}
	}
	done := n.groups[group]
	n.groups[group] = true
	n.groupsMu.Unlock()
	if done {
		return
	}
	// The listing below, and the imports, need the node's containerd: a
	// listing that failed would have the node's own images by tag
	// re-imported and retagged.
	if err := n.waitContainerd(ctx); err != nil {
		if ctx.Err() == nil && n.alive(ctx) {
			n.w.logf("ERROR node %s: the %s group's images: %v", n.name, group, err)
		}
		n.groupsMu.Lock()
		n.groups[group] = false
		n.groupsMu.Unlock()
		return
	}
	have := map[string]bool{}
	if out, err := docker(ctx, "exec", n.name, "ctr", "--namespace=k8s.io", "images", "ls", "-q"); err == nil {
		for _, ref := range strings.Fields(out) {
			have[ref] = true
		}
	}
	for _, ref := range sampleimage.OnDemandGroups()[group] {
		c := n.w.cached[prefetch.CanonicalName(ref)]
		if have[prefetch.CanonicalName(ref)] || (c.tag != "" && have[c.tag]) {
			continue
		}
		archive := c.archive()
		if archive == "" && n.w.fetcher != nil {
			if err := n.w.fetcher.fetch(ctx, group); err != nil {
				n.w.logf("ERROR node %s: the run's node-images-%s artifact: %v", n.name, group, err)
				return
			}
			archive = c.archive()
		}
		if archive == "" {
			continue // not cached: a pull of it is UNPREFETCHED
		}
		if err := n.importCached(ctx, l, c, archive); err != nil {
			if ctx.Err() == nil && n.importable(ctx) {
				n.w.logf("ERROR node %s: import %s: %v", n.name, ref, err)
			}
			continue
		}
		n.w.logf("imported %s into node %s", ref, n.name)
	}
}

// cached is one image the cache directories may hold: its archive's path
// in each.
type cached struct {
	ref      string
	archives []string
	// tag is the reference's tag name (registry.k8s.io/pause:3.10.2) when
	// it pins a tag as well as a digest: a node asked for it by tag
	// (kubeadm names its images so) finds it once the import is tagged so.
	tag string
}

// tagName is ref's fully qualified name with its tag and without its
// digest, or "" when ref pins no tag.
func tagName(ref string) string {
	name, _, hasDigest := strings.Cut(ref, "@")
	if i := strings.LastIndex(name, ":"); !hasDigest || i < strings.LastIndex(name, "/") || i < 0 {
		return ""
	}
	return prefetch.CanonicalName(name)
}

// archive is the first of c's archives that is there, or "".
func (c cached) archive() string {
	for _, a := range c.archives {
		if _, err := os.Stat(a); err == nil {
			return a
		}
	}
	return ""
}

// splitList is a comma-separated list, less its empty items.
func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// cachedImages are the images of test/sampleimage (All and every
// on-demand group) that dirs may hold, by CanonicalName, which is how a
// node's containerd names a reference whatever form a pod gave it in. Each
// archive is looked for when it is needed: tools/sampleimage may store a
// sample image after the watch started.
func cachedImages(dirs []string) map[string]cached {
	refs := sampleimage.All()
	for _, g := range sampleimage.OnDemandGroups() {
		refs = append(refs, g...)
	}
	out := map[string]cached{}
	for _, ref := range refs {
		c := cached{ref: ref, tag: tagName(ref)}
		for _, d := range dirs {
			c.archives = append(c.archives, prefetch.Cache{Dir: d}.Path(prefetch.Artifact{Kind: prefetch.NodeImage, Ref: ref}))
		}
		out[prefetch.CanonicalName(ref)] = c
		if c.tag != "" {
			out[c.tag] = c
		}
	}
	return out
}

// onDemandGroup is each on-demand image's group, by CanonicalName.
var onDemandGroup = func() map[string]string {
	out := map[string]string{}
	for g, refs := range sampleimage.OnDemandGroups() {
		for _, r := range refs {
			out[prefetch.CanonicalName(r)] = g
			if t := tagName(r); t != "" {
				out[t] = g
			}
		}
	}
	return out
}()

// fetcher downloads a group's artifact of this CI run once, for every
// node that asks.
type fetcher struct {
	root  string // <dir>/node-images: a directory a group
	runID string
	repo  string
	// script is .github/scripts/fetch-artifact.sh ($KINDBLOCK_FETCH_SCRIPT),
	// which downloads an artifact in parallel ranges; "" runs gh run
	// download, one stream, which ran at 3 to 16 MB/s with 60 jobs at once
	// (PR #2456's run 47197909045).
	script string
	// token is the job's Actions runtime token for fetch-artifact.sh's
	// results service calls, read from $FETCH_RESULTS_TOKEN_FILE when the
	// watch starts, during setup: the job deletes that file before its
	// tests ("Drop the artifact service token"), since the token can write
	// the run's artifacts and the Actions cache. It is kept in this
	// process's memory alone and handed to each fetch on a pipe
	// (FETCH_RESULTS_TOKEN_FILE=/dev/fd/3), never in an environment, a
	// file or a command line another process can read.
	token []byte

	mu   sync.Mutex
	done map[string]chan struct{}
	errs map[string]error
}

func newFetcher(root string) (*fetcher, error) {
	f := &fetcher{root: root, runID: os.Getenv("GITHUB_RUN_ID"), repo: os.Getenv("GITHUB_REPOSITORY"),
		script: os.Getenv("KINDBLOCK_FETCH_SCRIPT"), done: map[string]chan struct{}{}, errs: map[string]error{}}
	if f.runID == "" || f.repo == "" {
		return nil, errors.New("-fetch-artifacts needs GITHUB_RUN_ID and GITHUB_REPOSITORY (a GitHub Actions job), and gh with GH_TOKEN")
	}
	if p := os.Getenv("FETCH_RESULTS_TOKEN_FILE"); p != "" && f.script != "" {
		b, err := os.ReadFile(p)
		if err != nil || len(bytes.TrimSpace(b)) == 0 {
			return nil, fmt.Errorf("-fetch-artifacts: the results service token file %s (.github/actions/results-token): %v", p, err)
		}
		f.token = bytes.TrimSpace(b)
	}
	return f, nil
}

// dirs are the cache directories the groups are downloaded into.
func (f *fetcher) dirs() []string {
	var out []string
	for g := range sampleimage.OnDemandGroups() {
		out = append(out, filepath.Join(f.root, g))
	}
	sort.Strings(out)
	return out
}

// fetch downloads group's artifact, once; a second caller waits for the
// first's download and gets its result.
func (f *fetcher) fetch(ctx context.Context, group string) error {
	f.mu.Lock()
	ch, started := f.done[group]
	if !started {
		ch = make(chan struct{})
		f.done[group] = ch
	}
	f.mu.Unlock()
	if started {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.errs[group]
	}
	dir := filepath.Join(f.root, group)
	cmd := exec.CommandContext(ctx, "gh", "run", "download", f.runID, "-R", f.repo, "-n", "node-images-"+group, "-D", dir)
	if f.script != "" {
		cmd = exec.CommandContext(ctx, f.script, dir, "node-images-"+group)
		if f.token != nil {
			r, w, err := os.Pipe()
			if err != nil {
				return f.finish(group, ch, err)
			}
			go func() {
				w.Write(f.token)
				w.Close()
			}()
			defer r.Close()
			cmd.ExtraFiles = []*os.File{r}
			cmd.Env = append(os.Environ(), "FETCH_RESULTS_TOKEN_FILE=/dev/fd/3")
		}
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		err = fmt.Errorf("%s (run %s, node-images-%s): %v: %s", cmd.Args[0], f.runID, group, err, strings.TrimSpace(string(out)))
	}
	return f.finish(group, ch, err)
}

// finish records a group's fetch result for the callers waiting on ch.
func (f *fetcher) finish(group string, ch chan struct{}, err error) error {
	f.mu.Lock()
	f.errs[group] = err
	f.mu.Unlock()
	close(ch)
	return err
}

// pullRequest matches containerd's CRI log of a pull a kubelet asked for,
// as journald keeps it: msg="PullImage \"REF\"" (and, after it, its
// result: "returns image reference", or "failed").
var pullRequest = regexp.MustCompile(`PullImage \\?"([^"\\]+)\\?"(.?)`)

// pulledRef is the reference a containerd log line asks to pull, or "": a
// line of the pull's result names it too, and is not a request.
func pulledRef(line string) string {
	m := pullRequest.FindStringSubmatch(line)
	if m == nil || strings.Contains(line, " returns image reference") || strings.Contains(line, `" failed`) || strings.Contains(line, `\" failed`) {
		return ""
	}
	return m[1]
}

// failedRef is the reference a containerd log line reports a failed pull
// of, or "".
func failedRef(line string) string {
	m := pullRequest.FindStringSubmatch(line)
	if m == nil || !(strings.Contains(line, `" failed`) || strings.Contains(line, `\" failed`)) {
		return ""
	}
	return m[1]
}

// pullHost is the registry a reference is pulled from, as containerd
// names its hosts.toml directory: docker.io for Docker Hub's.
func pullHost(ref string) string {
	if h := registryHost(ref); h != "" {
		return h
	}
	return "docker.io"
}

// unpullableRegistry is the registry of the images the console's
// Kubernetes Engine workload tests deploy to see their pulls fail
// (test/browser's gke1857 and gke2070): the sink answers it NXDOMAIN,
// unlogged, as public DNS answers every name under RFC 6761's .invalid
// (#2754: storage's and served's parts named its lookups BLOCKED). Not
// all of .invalid: the harness's controls ask egress-check.invalid to
// count the sink's answer (undelegatedTLDs).
const unpullableRegistry = "example.invalid"

// unpullable reports whether a registry host is under RFC 6761's .invalid,
// which never resolves: a test deploys such an image to see its pull fail
// (unpullableRegistry), which no cache is to hold.
func unpullable(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	return strings.HasSuffix(strings.ToLower(h), ".invalid")
}

// localRegistry reports whether a reference is one a node pulls from the
// machine itself: the instance's Artifact Registry on the host's gateway,
// a registry on the kind network, or a locally loaded image's prefix.
func localRegistry(ref string) bool {
	if images.IsLocal(ref) {
		return true
	}
	first := registryHost(ref)
	if first == "" {
		return false // Docker Hub's
	}
	host := first
	if h, _, err := net.SplitHostPort(first); err == nil {
		host = h
	}
	if host == "localhost" || host == "host.docker.internal" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".svc.cluster.local") {
		return true
	}
	if a, err := netip.ParseAddr(host); err == nil {
		return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast()
	}
	return false
}

// registryHost is the registry host a reference names ("" for Docker
// Hub's): its first path element when that has a dot or a port, or is
// localhost.
func registryHost(ref string) string {
	first, _, ok := strings.Cut(ref, "/")
	if !ok || !strings.ContainsAny(first, ".:") && first != "localhost" {
		return ""
	}
	return first
}

// mirrorServerRE finds a containerd hosts.toml's top-level server = "...".
var mirrorServerRE = regexp.MustCompile(`(?m)^\s*server\s*=\s*"([^"]+)"`)

// mirrorServer is the server a containerd hosts.toml sends its registry's
// pulls to, or "".
func mirrorServer(hostsTOML string) string {
	m := mirrorServerRE.FindStringSubmatch(hostsTOML)
	if m == nil {
		return ""
	}
	return m[1]
}

// mirroredLocally reports whether the node's containerd sends pulls from
// a registry host to one on the machine: the instance writes a hosts.toml
// into /etc/containerd/certs.d for every Artifact Registry location
// ({location}-docker.pkg.dev), whose server is its own registry on the
// host's gateway (cmd/cloudburrow's registryMirror), so a pull of a
// repository a test pushed to CloudBurrow's Artifact Registry is answered
// there and never leaves the machine. PR #2456's run 47207823942 (run
// 5/20) named such a pull UNPREFETCHED.
func (n *node_) mirroredLocally(ctx context.Context, host string) bool {
	if host == "" || strings.ContainsAny(host, "/'\"") || strings.HasPrefix(host, ".") {
		return false
	}
	out, err := n.exec(ctx, `cat "/etc/containerd/certs.d/$1/hosts.toml" 2>/dev/null || true`, host)
	if err != nil {
		return false
	}
	server := mirrorServer(out)
	u, err := url.Parse(server)
	if err != nil || u.Host == "" {
		return false
	}
	return localRegistry(u.Host + "/x")
}

// followPulls follows the node's containerd log and imports each image it
// is asked to pull that a cache holds, once; one no cache holds, from a
// registry off the machine, is logged for check (UNPREFETCHED).
func (n *node_) followPulls(ctx context.Context) {
	cmd := exec.CommandContext(ctx, "docker", "exec", n.name, "journalctl", "-u", "containerd", "-f", "-n", "all", "-o", "cat", "--no-pager")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	if err := cmd.Start(); err != nil {
		n.w.logf("ERROR node %s: follow its containerd log: %v", n.name, err)
		return
	}
	l := &images.Loader{Runner: prefetch.ExecRunner{}}
	seen := map[string]bool{}
	// pending are the pulls no cache here holds from a registry the
	// instance's image mirror answers (#2754), which may hold them: named
	// UNPREFETCHED only once their pull fails.
	pending := map[string]bool{}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		if ref := failedRef(sc.Text()); ref != "" && pending[ref] {
			delete(pending, ref)
			n.w.logf("UNPREFETCHED node %s asked for %s, which no cache (-images) holds and the instance's image mirror did not serve: a node behind the block cannot pull it", n.name, ref)
			continue
		}
		ref := pulledRef(sc.Text())
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		c := n.w.cached[prefetch.CanonicalName(ref)]
		group := onDemandGroup[prefetch.CanonicalName(ref)]
		if c.archive() == "" && (n.w.fetcher == nil || group == "") {
			host := pullHost(ref)
			switch {
			case localRegistry(ref) || unpullable(host):
			case n.mirroredLocally(ctx, host):
				// Artifact Registry's repositories are the tests' own;
				// any other registry's pull is the mirror's to serve.
				if !strings.HasSuffix(host, "-docker.pkg.dev") {
					pending[ref] = true
				}
			default:
				n.w.logf("UNPREFETCHED node %s asked for %s, which no cache (-images) holds: a node behind the block cannot pull it", n.name, ref)
			}
			continue
		}
		go func() {
			archive := c.archive()
			if archive == "" {
				if err := n.w.fetcher.fetch(ctx, group); err != nil {
					n.w.logf("ERROR node %s asked for %s: the run's node-images-%s artifact: %v", n.name, ref, group, err)
					return
				}
				if archive = c.archive(); archive == "" {
					n.w.logf("ERROR node %s asked for %s, which the run's node-images-%s artifact does not hold", n.name, ref, group)
					return
				}
			}
			if err := n.importCached(ctx, l, c, archive); err != nil {
				if ctx.Err() == nil && n.importable(ctx) {
					n.w.logf("ERROR node %s: import %s on its pull: %v", n.name, c.ref, err)
				}
				return
			}
			n.w.logf("imported %s into node %s on its pull (from %s)", c.ref, n.name, archive)
			if group != "" {
				n.importGroup(ctx, l, group)
			}
		}()
	}
	_ = cmd.Wait()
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

	addr      netip.Prefix      // the node's address on the kind network
	net6      []netip.Prefix    // the node's global IPv6 addresses on the kind network, if it has any
	resolver  string            // the node's resolver, Docker's, as its resolv.conf names it
	hosts     []string          // the host's gateway: the resolver's address, which kind's entrypoint chose (hostGateways)
	search    []string          // the node's search domains (the runner's cloud's), which the sink answers NXDOMAIN under
	cluster   []string          // the cluster's pod and service ranges
	attached  map[string]string // the other bridge networks' subnets the node may reach, and their interfaces (followAttached)
	vpc       map[string]bool   // the IPv4 prefixes the node routes into the emulated VPC, vpc0 (followVPCRoutes)
	podRoutes map[podRoute]bool // pods' prefixes the node routes to a gateway pod (followPodRoutes)
	gen       string            // this application's log file suffix
	refused   int               // the filter table's refusals reported so far, attributed or not
	pods      pods              // the node's pod sandboxes by address (source)
	// attributed is the packets the sink's refused-* lines have named
	// (tail), and seen the counters' totals of keep's last reads, oldest
	// first: a refusal is named a second or two after its counter moves.
	attributed atomic.Int64
	seen       []int

	groupsMu sync.Mutex
	groups   map[string]bool // the on-demand groups importGroup has imported

	// importing holds one lock per image reference: importGroup and
	// followPulls both import a Kubernetes Engine node's kube-proxy and
	// CoreDNS as it starts, and the second waits for the first, then
	// finds the image there.
	importingMu sync.Mutex
	importing   map[string]*sync.Mutex

	// run, when set, replaces `docker exec` for exec (tests).
	run func(ctx context.Context, script string, args ...string) (string, error)
}

// importLock is ref's import lock in the node.
func (n *node_) importLock(ref string) *sync.Mutex {
	n.importingMu.Lock()
	defer n.importingMu.Unlock()
	if n.importing == nil {
		n.importing = map[string]*sync.Mutex{}
	}
	m := n.importing[ref]
	if m == nil {
		m = &sync.Mutex{}
		n.importing[ref] = m
	}
	return m
}

// exec runs a shell script on the node. Its error names the node and the
// script's output, not the script.
func (n *node_) exec(ctx context.Context, script string, args ...string) (string, error) {
	if n.run != nil {
		return n.run(ctx, script, args...)
	}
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

// startedAt is when Docker last started the node, "" when it cannot say.
func (n *node_) startedAt(ctx context.Context) string {
	s, _ := docker(ctx, "inspect", "-f", "{{.State.StartedAt}}", n.name)
	return s
}

// waitContainerd waits up to two minutes for the node's containerd to
// answer, which it does only some seconds after the node starts: an
// import before then failed ("ctr: cannot access socket
// /run/containerd/containerd.sock", main run 47715140373, gke 17 and 21),
// and the node then pulled what the import would have given it.
func (n *node_) waitContainerd(ctx context.Context) error {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		_, err := docker(ctx, "exec", n.name, "ctr", "--namespace=k8s.io", "version")
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("its containerd did not answer within 2 minutes: %v", err)
		}
		time.Sleep(time.Second)
	}
}

func (n *node_) alive(ctx context.Context) bool {
	s, err := docker(ctx, "inspect", "-f", "{{.State.Running}}", n.name)
	return err == nil && s == "true"
}

// importable reports whether an import into the node that failed is the
// watch's failure: the node runs and its containerd still listens. A node
// that `cloudburrow stop` is shutting down runs for a moment after its
// containerd has stopped, and an import then fails with "cannot access
// socket /run/containerd/containerd.sock" (main run 47749768980,
// alloydbmetrics 1/8 and 4/8, once the check's pipefail stopped tee from
// hiding it): nothing in the node can pull, or needs the image, any more.
//
// Only a node that is gone or stopping is excused: Docker no longer knows
// the container, or says it is not running, or its containerd's socket is
// gone. A node Docker cannot be asked about (an inspect that failed for
// another reason) is not known to be gone, and its failed import is
// reported.
func (n *node_) importable(ctx context.Context) bool {
	s, err := docker(ctx, "inspect", "-f", "{{.State.Running}}", n.name)
	switch {
	case err != nil:
		return !noSuchContainer(err)
	case s != "true":
		return false
	}
	_, err = n.exec(ctx, "test -S /run/containerd/containerd.sock")
	return err == nil
}

// noSuchContainer reports whether docker's error says the container does
// not exist (any more). Docker 29's docker inspect writes it in lower case,
// "error: no such object: NAME".
func noSuchContainer(err error) bool {
	e := strings.ToLower(err.Error())
	return strings.Contains(e, "no such object") || strings.Contains(e, "no such container")
}

// learn waits for the node's entrypoint and reads, from the node alone,
// its resolver, addresses, the host's gateway and its search domains. It
// asks no name of any resolver (#2871).
func (n *node_) learn(ctx context.Context) error {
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
	n.net6 = nil
	if out, err := n.exec(ctx, `ip -6 -o addr show dev eth0 scope global 2>/dev/null | awk '{print $4}'`); err == nil {
		n.net6 = globalPrefixes6(out)
	}
	n.hosts = hostGateways(n.resolver)
	// The node's search domains, which kubelet gives every pod after the
	// cluster's own: a lookup walking them must get NXDOMAIN from the
	// sink, not its 198.18.0.1, or the walk ends there (searchDomains).
	if out, err := n.exec(ctx, `awk '$1=="search"{for(i=2;i<=NF;i++)print $i}' /etc/resolv.conf`); err == nil {
		n.search = searchDomains(out)
	}
	return nil
}

// hostGateways is the host's gateway as the node reaches it: the resolver
// kind's entrypoint wrote into resolv.conf. The entrypoint chose that
// address itself, as host.docker.internal's (Docker Desktop and the other
// VM engines) or, where the name has no answer or a loopback one, the
// default route's gateway (Docker Engine), and moved Docker's resolver
// there. So the address host.docker.internal resolves to in the node is
// the resolver already, and kindblock never looks the name up: on Docker
// Engine on Linux the name is not defined, and the lookup went through
// Docker's embedded resolver to the runner's upstream DNS server, before
// the block was installed and so never logged (#2871, as #2870 found for
// `up`).
func hostGateways(resolver string) []string {
	return []string{resolver}
}

// apply waits for the node's entrypoint, learns its addresses and the
// cluster's ranges, starts the sink and installs the rules.
func (n *node_) apply(ctx context.Context) error {
	if err := n.learn(ctx); err != nil {
		return err
	}
	if err := n.ranges(ctx); err != nil {
		return err
	}
	if err := n.waitSystemd(ctx); err != nil {
		return err
	}
	if err := n.startSink(ctx); err != nil {
		return err
	}
	if err := n.rules(ctx); err != nil {
		return err
	}
	n.w.logf("blocked node %s (%s): only the private ranges (%s, cluster %s), the host's gateway %s but no other address of %q; DNS but the cluster's through the sink, NXDOMAIN under the search domains %q",
		n.name, n.kind, n.addr.Masked(), strings.Join(n.cluster, ", "), strings.Join(n.hosts, ", "), n.dockerNet(), strings.Join(n.search, ","))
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

// undelegatedTLDs are the top-level domains the sink answers NXDOMAIN
// under (its -dns-nxdomain-tlds), as public DNS does: RFC 2606's example,
// which the root zone never delegates. A name no zone of the instance
// serves goes on from Cloud DNS to the node's resolver, here the sink, as
// Google's resolver goes on to public DNS; the compat tests ask such names
// under .example and expect public DNS's answer, none (#2487, #2507,
// #2514: main run 47593152474 got the sink's 198.18.0.1). .invalid is not
// among them: the harness's controls ask a name under it to count the
// lookup and then the connection to the sink's answer (the console
// terminal's egress-check.invalid, consoleterminal_test.go).
const undelegatedTLDs = "example"

// systemdUp is true (prints "up") once the node's systemd runs and, on a
// cgroup v2 host, has enabled the controllers of the node's top cgroup.
const systemdUp = `[ "$(cat /proc/1/comm)" = systemd ] || exit 0
[ ! -f /sys/fs/cgroup/cgroup.controllers ] || [ -n "$(cat /sys/fs/cgroup/cgroup.subtree_control)" ] || exit 0
echo up`

// waitSystemd waits for systemdUp before the sink and its log's tail,
// which run as long as the node, are started in it. Until systemd has
// enabled the top cgroup's controllers, Docker puts what docker exec runs
// in that cgroup itself (from then on, in systemd's init.scope), and one
// process left there keeps the kubelet from starting: kind's
// create-kubelet-cgroup-v2.sh, its ExecStartPre, needs the top cgroup
// empty to write its cgroup.subtree_control. Main run 47593152474: a
// node pool's node, its block applied while its systemd started, failed
// its kubeadm join with the kubelet restarting 190 times on "this script
// needs /sys/fs/cgroup/cgroup.procs to be empty". The node runs nothing
// that reaches out before its systemd does.
func (n *node_) waitSystemd(ctx context.Context) error {
	deadline := time.Now().Add(90 * time.Second)
	for {
		out, err := n.exec(ctx, systemdUp)
		if err == nil && out == "up" {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("its systemd did not start within 90s: %v %s", err, out)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// startSink copies the sink to the node and runs it in the node's network
// namespace, its lines in a log of this application's own.
func (n *node_) startSink(ctx context.Context) error {
	// unpullableRegistry is in the names file from the sink's start, not
	// only from the first refresh (clusterNames).
	if _, err := n.exec(ctx, `mkdir -p "$1" && if [ -s "$1/pid" ]; then kill "$(cat "$1/pid")" 2>/dev/null; rm -f "$1/pid"; fi; rm -f "$1/ready"
grep -qx "$2" "$1/cluster-names" 2>/dev/null || echo "$2" >> "$1/cluster-names"`, nodeDir, unpullableRegistry); err != nil {
		return err
	}
	if _, err := docker(ctx, "cp", n.w.sink, n.name+":"+nodeDir+"/sink"); err != nil {
		return err
	}
	n.gen = strconv.FormatInt(time.Now().UnixNano(), 36)
	ip := n.addr.Addr().String()
	if _, err := docker(ctx, "exec", "-d", n.name, "sh", "-c",
		`echo $$ > "$0/pid"; exec "$0/sink" -log "$0/egress-$1.log" -ready "$0/ready" -log-from -dns-listen "$2:$3" -dns-tcp `+
			`-tcp-listen "$2:$4" -udp-listen "$2:$5" -dns-upstream "$6:53" -dns-upstream-suffixes docker.internal -mark "$7" `+
			`-dns-nxdomain-under "$8" -dns-nxdomain-names-file "$0/cluster-names" -dns-cluster-from /var/lib/kubelet/config.yaml -dns-nxdomain-tlds "$9" -nflog-group "${10}" > "$0/sink.out" 2>&1`,
		nodeDir, n.gen, ip, strconv.Itoa(dnsPort), strconv.Itoa(tcpPort), strconv.Itoa(udpPort), n.resolver, strconv.Itoa(mark),
		strings.Join(n.search, ","), undelegatedTLDs, strconv.Itoa(nflogGroup)); err != nil {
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

// tail copies the sink's lines to the host as they come, a refusal's
// with the pod that sent it (attribute).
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
			l, packets := attribute(l, func(ip string) string { return n.source(ctx, ip) })
			n.attributed.Add(int64(packets))
			n.w.egress(n.name, l)
		}
	}
	_ = cmd.Wait()
}

// searchDomains are the node's resolv.conf search domains, one a line,
// that the sink answers NXDOMAIN under: the runner's cloud's (Azure's
// <id>.cx.internal.cloudapp.net on a GitHub runner). kubelet appends them
// to every pod's search list after the cluster's (ns.svc.cluster.local,
// svc.cluster.local, cluster.local), and under ndots:5 a pod looks up
// storage.cloudburrow.svc.cluster.local as
// storage.cloudburrow.svc.cluster.local.<domain> before as itself.
// CoreDNS sends that name upstream, to the sink; answered 198.18.0.1, it
// ended the walk, and the pod dialled the sink at the instance's ports
// (8080, 9007, 9031) rather than its Service (main run 47127606197).
// The cluster's own domains and the root are never among them: CoreDNS
// answers those itself, and a root would cover every name.
func searchDomains(out string) []string {
	var d []string
	seen := map[string]bool{}
	for _, l := range strings.Fields(out) {
		l = strings.ToLower(strings.Trim(l, "."))
		if l == "" || seen[l] || l == "cluster.local" || strings.HasSuffix(l, ".cluster.local") || !strings.Contains(l, ".") {
			continue
		}
		seen[l] = true
		d = append(d, l)
	}
	return d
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
	script := "set -e\n" + docRangesScript + strings.Join(n.ruleLines(), "\n") + "\n" + hooks + `
if [ -e /proc/net/if_inet6 ]; then
` + strings.Join(n.ruleLines6(), "\n") + `
  for c in FORWARD OUTPUT; do ip6tables -C $c -j CBKBF6 2>/dev/null || ip6tables -I $c 1 -j CBKBF6; done
fi`
	if out, err := n.exec(ctx, script); err != nil {
		return fmt.Errorf("install the rules: %v %s", err, out)
	}
	// The product hooks its own chains first too, as it starts (Filestore's
	// CLOUDBURROW-FILESTORE from nat PREROUTING and OUTPUT in every node of
	// the instance's Kubernetes Engine clusters): one inserted between the
	// install and the check is moved behind the block again, as keep does
	// every few seconds, rather than leaving the node without its block's
	// image imports (main run 47593152474: a node whose check lost that
	// race pulled busybox from Docker Hub, which the block refused).
	var out string
	var err error
	for try := 0; try < 10; try++ {
		if try > 0 {
			time.Sleep(500 * time.Millisecond)
			if o, err := n.exec(ctx, hooks); err != nil {
				return fmt.Errorf("hook the rules first: %v %s", err, o)
			}
		}
		if out, err = n.exec(ctx, firstCheck); err == nil && out == "" {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return fmt.Errorf("the block is not first in the node's chains: %v %s", err, out)
}

// ruleLines6 are the IPv6 filter chain's (CBKBF6) commands, in order. The
// node's own subnets of the kind network (net6) are let by, as ruleLines
// lets its IPv4 subnet by: Docker's bridge, on this machine, which Docker's
// resolver answers a node's name on with both of its addresses. A
// Kubernetes Engine node's kubelet and kube-proxy dialled their control
// plane by name at its IPv6 address, which the chain refused: 138 BLOCKED
// lines a part in gke and gkeupgrade (#2756: main run 49123174743,
// refused-tcp [fc00:f853:ccd:e793::3]:6443).
func (n *node_) ruleLines6() []string {
	r := []string{
		"  ip6tables -N CBKBF6 2>/dev/null || ip6tables -F CBKBF6",
		"  ip6tables -A CBKBF6 -o lo -j RETURN",
		"  ip6tables -A CBKBF6 -o vpc0 -j RETURN",
		"  ip6tables -A CBKBF6 -i vpc0 ! -o eth0 -j RETURN",
		"  ip6tables -A CBKBF6 -m conntrack --ctdir REPLY -j RETURN",
		"  ip6tables -A CBKBF6 -d fe80::/10 -j RETURN",
		"  ip6tables -A CBKBF6 -d ff00::/8 -j RETURN",
	}
	for _, p := range n.net6 {
		r = append(r, fmt.Sprintf("  ip6tables -A CBKBF6 -d %s -o eth0 -j RETURN", p.Masked()))
	}
	return append(r,
		"  for t in router-solicitation router-advertisement neighbour-solicitation neighbour-advertisement; do",
		"    ip6tables -A CBKBF6 -p ipv6-icmp --icmpv6-type $t -m hl --hl-eq 255 -j RETURN",
		"  done",
		"  "+nflogRule("ip6tables", "CBKBF6", ""),
		"  ip6tables -A CBKBF6 -p tcp -j REJECT --reject-with tcp-reset",
		"  ip6tables -A CBKBF6 -j REJECT",
	)
}

// ruleLines are the IPv4 chains' commands, in order: CBKB (nat), CBKBF
// (filter) and CBKBI (filter, INPUT). A pure function of the node's
// addresses, which the unit tests evaluate.
func (n *node_) ruleLines() []string {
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
	// An address of the node itself is not egress: a Kubernetes Engine
	// node of a Cloud DNS cluster has the metadata server's address
	// (169.254.169.254, or NodeLocal DNSCache's 169.254.20.10) on its
	// loopback interface, where CloudBurrow's node DNS server listens
	// (internal/cluster's SetNodeDNS, #2350). Sent to the sink, every
	// lookup there was answered 198.18.0.1: the first of a name's search
	// path (NODE.ZONE.c.PROJECT.internal) "resolved", and kube-proxy on a
	// pool node dialled 198.18.0.1:6443 for its control plane (PR #2456's
	// run 47181621262, gke 10, 15, 17, 18 and served 20). The metadata
	// address elsewhere (no node holds it) still goes to the sink.
	add("iptables -t nat -A CBKB -m addrtype --dst-type LOCAL -j RETURN")
	// The Private Google Access addresses at HTTPS's and HTTP's ports
	// are the shared Google API relay's Service's external IPs (#2689):
	// kube-proxy's KUBE-SERVICES, after this chain, sends them to the
	// relay on this machine, which the filter chain passes. Where no
	// Service has them, the filter chain refuses and logs them, as
	// Google's addresses.
	for _, r := range []string{"199.36.153.4/30", "199.36.153.8/30"} {
		for _, port := range []string{"443", "80"} {
			add("iptables -t nat -A CBKB -d %s -p tcp --dport %s -j RETURN", r, port)
		}
	}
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
	// RFC 5737's documentation ranges pass the nat table (but for DNS,
	// above): a node's own filter, CloudBurrow's VPC egress firewall on a
	// Kubernetes Engine node, judges them first, and docRanges rejects
	// what it lets by (docRangesScript).
	for _, d := range docRanges {
		add("iptables -t nat -A CBKB -d %s -j RETURN", d)
	}
	toSink("")

	add("iptables -N CBKBF 2>/dev/null || iptables -F CBKBF")
	add("%s", nflogRule("iptables", "CBKBF", "-d 127.0.0.11/32 -m mark ! --mark "+m+" "))
	add("iptables -A CBKBF -d 127.0.0.11/32 -m mark ! --mark %s -j REJECT", m)
	// What the block lets by goes on (RETURN) to the rest of FORWARD and
	// OUTPUT, as without it: ACCEPT here ended those chains before
	// kube-proxy's, whose REJECT refuses a connection to a Service with no
	// ready endpoint. Let by, the SYN left unrouted and the client timed out
	// instead of being refused and retrying (PR #2456's run 47207823942,
	// sql 15: Database Migration Service's first query through a new SSH
	// tunnel's Service, "timeout expired").
	add("iptables -A CBKBF -o lo -j RETURN")
	add("iptables -A CBKBF -m conntrack --ctdir REPLY -j RETURN")
	reject := func(dst string) {
		d := ""
		if dst != "" {
			d = "-d " + dst + " "
		}
		add("%s", nflogRule("iptables", "CBKBF", d))
		add("iptables -A CBKBF %s-p tcp -j REJECT --reject-with tcp-reset", d)
		add("iptables -A CBKBF %s-j REJECT", d)
	}
	reject(metadataIP + "/32")
	if dn := n.dockerNet(); dn != "" {
		for _, h := range n.hosts {
			add("iptables -A CBKBF -d %s/32 -j RETURN", h)
		}
		reject(dn)
	}
	for _, a := range n.allowed() {
		add("iptables -A CBKBF -d %s -j RETURN", a)
	}
	// Not refused here, at the filter hook's priority, where the VPC
	// firewall's chain may come after: docRangesScript refuses them after
	// it.
	for _, d := range docRanges {
		add("iptables -A CBKBF -d %s -j RETURN", d)
	}
	reject("")
	// Docker's resolver, reached from a pod through kube-proxy's
	// route_localnet, arrives by INPUT.
	add("iptables -N CBKBI 2>/dev/null || iptables -F CBKBI")
	add("iptables -A CBKBI -d 127.0.0.11/32 -m mark ! --mark %s -j REJECT", m)
	return r
}

// docRanges are RFC 5737's documentation ranges (TEST-NET-1 to 3), which
// no internet route carries and which the compat tests use as "an address
// outside": TestGKEAutomaticFirewallRulesAndLogging2365's pod dials
// 203.0.113.10:443 through an egress deny and expects it DENIED and
// logged. Sent to the sink at nat's PREROUTING, the connection was the
// sink's before the forward hook, where CloudBurrow's VPC firewall (table
// inet cloudburrow) judges a pod's traffic: the deny never saw it, and the
// sink took the connection (PR #2456's run 47197909045, gke 8/18).
var docRanges = []string{"192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24"}

// docRangesScript is the order for docRanges: the nat and filter chains
// let them by, so the forward and output hooks' filter-priority chains
// (the VPC firewall's) judge them; then this table's chains, at filter + 10,
// after every one of those, refuse what they let by, a TCP connection with
// a reset, and count it (docrefused), which keep reports as refused. Nothing
// to those ranges leaves the node: a deny drops it, and this rejects the
// rest. Re-made only when missing (or made before its reply rule), so its
// count runs on.
//
// A reply is not egress, as in CBKBF (--ctdir REPLY): Cloud NAT's NAT IPs
// and external addresses are in 203.0.113.0/24 and 192.0.2.0/24
// (internal/service/compute's regionalPool and ephemeralPool), so a reply
// to a VM's connection through Cloud NAT is forwarded to 203.0.113.x once
// the node's masquerade is undone. Rejected here, every reply from
// TestCloudNATTranslatesVMTraffic2140's echo target, on a bridge network
// the node is attached to, was refused (PR #2456's run 47228442488, vpcvms
// 6 and 8: "refused 1 to 3 packets" every 3 seconds, rc=1). A reply exists
// only for a connection whose first packet the node let out, so nothing
// new reaches these ranges by it.
const docRangesScript = `nft list chain ip cbkbdoc forward 2>/dev/null | grep -q 'log prefix "cbkbdoc" group 2390' || { nft delete table ip cbkbdoc 2>/dev/null || true; nft -f - <<'NFT'
table ip cbkbdoc {
	set doc {
		type ipv4_addr
		flags interval
		elements = { 192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24 }
	}
	counter docrefused {
	}
	chain forward {
		type filter hook forward priority filter + 10; policy accept;
		ct direction reply return
		ip daddr @doc log prefix "cbkbdoc" group 2390 snaplen 128
		ip daddr @doc meta l4proto tcp counter name "docrefused" reject with tcp reset
		ip daddr @doc counter name "docrefused" reject
	}
	chain output {
		type filter hook output priority filter + 10; policy accept;
		ct direction reply return
		ip daddr @doc log prefix "cbkbdoc" group 2390 snaplen 128
		ip daddr @doc meta l4proto tcp counter name "docrefused" reject with tcp reset
		ip daddr @doc counter name "docrefused" reject
	}
}
NFT
}
`

// hooks puts each chain's jump first in its built-in chain, moving it there
// when something (kube-proxy, kindnet, CloudBurrow's metadata chains on a
// new Kubernetes Engine node) has put its own before it.
//
// The move is one iptables-restore transaction (--noflush: the rest of
// the table is left as it is), which deletes the old jumps and inserts the
// new one together, so the chain is never without the jump (#2876). It
// was two commands: between the delete and the insert, nat OUTPUT had no
// CBKB, and a lookup the node made then (to the address its resolv.conf
// names, where Docker's DOCKER_OUTPUT rule sends it to its resolver's real
// port, 127.0.0.11:PORT) met CBKBF's refusal of an unmarked packet to
// Docker's resolver instead of the sink: one refused-udp line to
// 127.0.0.11, from the node's own address, whose socket was closed by the
// time the sink looked (main run 49154379545: gke 15, while a new
// cluster's node came up; gke 9). In filter FORWARD and OUTPUT the same
// window let a packet by unjudged.
const hooks = `hook() { # table chain target
  rules=$(iptables -t "$1" -S "$2")
  [ "$(printf '%s\n' "$rules" | sed -n 2p)" = "-A $2 -j $3" ] && return 0
  {
    echo "*$1"
    { printf '%s\n' "$rules" | grep -Fx -- "-A $2 -j $3" | sed 's/^-A /-D /'; } || true
    echo "-I $2 1 -j $3"
    echo COMMIT
  } | iptables-restore --noflush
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
	var sinkDown sinkWatch
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		out, err := n.exec(ctx, hooks+clusterNames+sinkCheck+`
`+docRangesScript+`
d=$(nft list counter ip cbkbdoc docrefused | awk '$1=="packets"{print $2}')
iptables -nvxL CBKBF | awk -v d="${d:-0}" '$3=="REJECT"{s+=$1} END{print "REFUSED", s+d}'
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
			// Docker may list a node whose processes are all gone as
			// running until it has the exit event: excused only on proof
			// that nothing in it is left (gone.go).
			if gone, why := n.processesGone(ctx); gone {
				n.w.logf("node %s is gone (%s): its block is no longer needed", n.name, why)
				return
			}
			n.w.logf("ERROR node %s: keeping its block: %v", n.name, err)
			failures = 0
			continue
		}
		failures = 0
		n.followAttached(ctx)
		n.followVPCRoutes(ctx)
		n.followPodRoutes(ctx)
		refused, stopping, down := 0, false, false
		for _, l := range strings.Split(out, "\n") {
			f := strings.Fields(l)
			switch {
			case len(f) == 1 && f[0] == "NODESTOPPING":
				stopping = true
			case len(f) == 1 && f[0] == "SINKDOWN":
				down = true
			case len(f) == 2 && (f[0] == "REFUSED" || f[0] == "REFUSED6"):
				v, _ := strconv.Atoi(f[1])
				refused += v
			}
		}
		if l := n.unnamed(refused); l != "" {
			n.w.egress(n.name, l)
		}
		if stopping {
			return // the node is being stopped; a start is a new event
		}
		if sinkDown.report(down, time.Now()) {
			n.w.logf("ERROR node %s: its sink is not running (for %s)", n.name, sinkGrace)
		}
	}
}

// namedLag is how many of keep's reads (3 s apart) a refusal's counter may
// run ahead of the sink's line naming it.
const namedLag = 2

// unnamed is keep's line for the refusals the counters saw (refused, their
// total now) that no line of the sink named within namedLag reads, or "".
// The counters stay the whole count: a refusal whose NFLOG message was
// lost, or a sink that could not bind its group, is still reported.
func (n *node_) unnamed(refused int) string {
	n.seen = append(n.seen, refused)
	if len(n.seen) <= namedLag {
		return ""
	}
	due := n.seen[0]
	n.seen = n.seen[1:]
	named := int(n.attributed.Load())
	if named > due {
		due = named
	}
	if due <= n.refused {
		return ""
	}
	l := ""
	if u := due - max(n.refused, named); u > 0 {
		l = fmt.Sprintf("EGRESS refused %d packets (the filter table: no refused line named them)", u)
	}
	n.refused = due
	return l
}

// sinkGrace is how long a node's sink may be down before keep reports it:
// longer than a `docker stop` takes (the move's waits 30 s, #2641), which
// has the node's systemd kill every process in it, the sink among them,
// while Docker still reports the node running, and systemctl does not
// always say so ("stopping", "offline"; NODESTOPPING). A node that stops
// within it is let go; one whose sink stays down while it runs on is
// reported, and check fails a running node without its sink at once.
const sinkGrace = 45 * time.Second

// sinkWatch reports a sink that has been down for sinkGrace: once, and
// again each sinkGrace while it stays down.
type sinkWatch struct{ since time.Time }

func (s *sinkWatch) report(down bool, now time.Time) bool {
	if !down {
		s.since = time.Time{}
		return false
	}
	if s.since.IsZero() {
		s.since = now
		return false
	}
	if now.Sub(s.since) < sinkGrace {
		return false
	}
	s.since = now
	return true
}

// sinkCheck prints SINKDOWN when the node's sink is not running, unless the
// node is shutting down: `docker stop` (`cloudburrow stop`, and a move off
// a compute host, #2641) has systemd, the node's init, stop every process
// in it, the sink among them, for up to its timeout while Docker still
// reports the node running. systemd says "stopping" while it stops its
// units, and "offline" once it has handed PID 1 to systemd-shutdown, which
// kills what is left ("an incompatible program is running as system
// manager", systemctl(1)); a kind node runs systemd as PID 1 otherwise.
// Either prints NODESTOPPING instead, and keep lets the node go as it does
// a stopped one. The block's rules stay until the node stops, so what it
// sends meanwhile is still refused and counted.
const sinkCheck = `kill -0 "$(cat "$1/pid")" 2>/dev/null || {
  case $(systemctl is-system-running 2>/dev/null) in
    stopping | offline) echo NODESTOPPING ;;
    *) echo SINKDOWN ;;
  esac
}`

// networksFormat lists the Docker networks a container is connected to,
// "<name> <address>/<bits>" a line.
const networksFormat = `{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{$v.IPAddress}}/{{$v.IPPrefixLen}}{{"\n"}}{{end}}`

// attachedSubnets are the subnets of the bridge networks other than the
// kind network that a node is connected to (networksFormat's lines, and
// each network's driver), which are neither private nor documentation
// ranges already: a Docker bridge network is the host's own, so a packet
// to an address on it never leaves the machine. TestCloudNATTranslatesVMTraffic2140's
// echo target is such a network, in 198.18.0.0/15 (an --internal network
// it connects every node to, "an address outside the VPC's private
// ranges"); the block sent its connection to the sink (PR #2456's run
// 47207823942, vpcvms 6 and 8). Any other driver (macvlan, ipvlan) can
// reach a physical network and is left blocked.
func attachedSubnets(networks, kindNet string, driver func(name string) string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range strings.Split(networks, "\n") {
		f := strings.Fields(l)
		if len(f) != 2 || f[0] == kindNet {
			continue
		}
		p, err := netip.ParsePrefix(f[1])
		if err != nil || !p.Addr().Is4() || p.Bits() < 8 {
			continue
		}
		c := p.Masked().String()
		if seen[c] || inAny(p, private) || inAny(p, docRanges) || p.Contains(netip.MustParseAddr(metadataIP)) || driver(f[0]) != "bridge" {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// inAny reports whether prefix p lies inside one of cidrs.
func inAny(p netip.Prefix, cidrs []string) bool {
	for _, q := range cidrs {
		if qq := netip.MustParsePrefix(q); qq.Bits() <= p.Bits() && qq.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

// followAttached lets the node reach each bridge network a test connects
// it to after its block went up (attachedSubnets), through that network's
// interface alone: the filter chain lets the subnet by (RETURN, as the
// other allowed ranges, so the node's own filters still judge it) out of the
// interface that holds it, so once the network is disconnected the
// address routes out of eth0 again and is refused, and the rules are then
// removed. They are inserted first in the nat and filter chains, never by
// a re-application, which flushes the chains for a moment; a re-applied
// node starts with none, and gets them again here.
func (n *node_) followAttached(ctx context.Context) {
	out, err := docker(ctx, "inspect", "-f", networksFormat, n.name)
	if err != nil {
		return
	}
	drivers := map[string]string{}
	subnets := attachedSubnets(out, kindNetwork(), func(name string) string {
		if d, ok := drivers[name]; ok {
			return d
		}
		d, _ := docker(ctx, "network", "inspect", "-f", "{{.Driver}}", name)
		drivers[name] = d
		return d
	})
	want := map[string]string{}
	if len(subnets) > 0 {
		addrs, err := n.exec(ctx, "ip -4 -o addr show")
		if err != nil {
			return
		}
		for _, c := range subnets {
			if dev := interfaceIn(addrs, c); dev != "" {
				want[c] = dev
			}
		}
	}
	if n.attached == nil {
		n.attached = map[string]string{}
	}
	for c, dev := range n.attached {
		if want[c] == dev {
			continue
		}
		_, _ = n.exec(ctx, `iptables -t nat -D CBKB -d "$1" -j RETURN; iptables -D CBKBF -d "$1" -o "$2" -j RETURN; true`, c, dev)
		delete(n.attached, c)
		n.w.logf("node %s: bridge network %s (%s) detached", n.name, c, dev)
	}
	for c, dev := range want {
		if _, ok := n.attached[c]; ok {
			continue
		}
		if o, err := n.exec(ctx, `iptables -I CBKBF 1 -d "$1" -o "$2" -j RETURN && iptables -t nat -I CBKB 1 -d "$1" -j RETURN`, c, dev); err != nil {
			n.w.logf("ERROR node %s: let it reach its attached bridge network %s: %v %s", n.name, c, err, o)
			continue
		}
		n.attached[c] = dev
		n.w.logf("node %s: bridge network %s on %s, on this machine, is reachable", n.name, c, dev)
	}
}

// vpcDevice is a Kubernetes Engine node's emulated VPC: the VXLAN device
// internal/service/compute joins the node to (gkenodes.go), whose
// datagrams to the machine's other kind nodes and routers the IPv4 rules
// judge as any other packet.
const vpcDevice = "vpc0"

// vpcRoutes are the IPv4 prefixes `ip -4 -o route show dev vpc0` lists
// that the block would otherwise refuse: a VPC's routes to a VPN tunnel's,
// an Interconnect attachment's or a peer's ranges (routevia), which may be
// public-looking (#2443: an on-premises site's LAN, 11.0.73.0/24, that
// GKE's default non-masquerade ranges leave out). What a node sends out of
// vpc0 goes, encapsulated, to an address of the kind network, which the
// block judges; like IPv6's (-o vpc0, rules), its inner destination is
// not egress. Not the default route, a prefix wider than a /8, one in the
// private ranges or the documentation ranges (already let by, or judged
// by docRangesScript), the metadata server's, or one that overlaps a
// Google range (googleAddrs): those stay refused, wherever they route.
func vpcRoutes(routes string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range strings.Split(routes, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || f[0] == "default" {
			continue
		}
		dst := f[0]
		if !strings.Contains(dst, "/") {
			dst += "/32"
		}
		p, err := netip.ParsePrefix(dst)
		if err != nil || !p.Addr().Is4() || p.Bits() < 8 {
			continue
		}
		p = p.Masked()
		c := p.String()
		if seen[c] || !siteRoutable(p) {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// siteRoutable reports whether p, an IPv4 prefix routed to a part of the
// emulated VPC on this machine, may be let by for that route: not the
// default route or a prefix wider than a /8, not one in the private ranges
// or the documentation ranges (already let by, or judged by
// docRangesScript), not the metadata server's, and nothing that overlaps a
// Google range (googleAddrs).
func siteRoutable(p netip.Prefix) bool {
	return p.Addr().Is4() && p.Bits() >= 8 && !inAny(p, private) && !inAny(p, docRanges) &&
		!p.Contains(netip.MustParseAddr(metadataIP)) && !overlapsGoogle(p)
}

// podRoutesScript prints the node's IPv4 policy rules, then each table a
// rule looks up ("table T" and its routes).
const podRoutesScript = `ip -4 rule show
for t in $(ip -4 rule show | sed -n 's/.* lookup \([0-9][0-9]*\).*/\1/p' | sort -u); do
  echo "table $t"
  ip -4 -o route show table "$t"
done`

// podRoute is a pod's traffic to a prefix that the node's policy routing
// hands to another pod on the node, out of that pod's interface.
type podRoute struct{ src, dst, dev string }

// podRoutes are the routes podRoutesScript's output gives a pod (a rule
// "from POD lookup T", POD in one of the cluster's ranges) to a prefix
// that table T sends "via GW dev DEV", GW another pod of the cluster on
// this node (DEV its veth, not eth0 or another node's way): Cloud Run's
// Direct VPC egress and connectors (cmd/cloudburrow/computerunegress.go)
// route a revision's pods' traffic to the VPC to their gateway pod, which
// carries it into the network over its VXLAN device (#2787: an
// on-premises site's public-looking LAN, 11.0.74.0/24, learned over a VPN
// tunnel). The gateway pod's own packets are judged as any pod's. Only the
// prefixes siteRoutable allows; never the default route, which
// ALL_TRAFFIC also sends to the gateway.
func podRoutes(out string, cluster []string) []podRoute {
	inCluster := func(a netip.Addr) bool {
		for _, c := range cluster {
			if p, err := netip.ParsePrefix(c); err == nil && p.Contains(a) {
				return true
			}
		}
		return false
	}
	srcs := map[string][]string{} // table -> pods
	tables := map[string][]string{}
	table := ""
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) == 2 && f[0] == "table" {
			table = f[1]
			continue
		}
		if table != "" {
			tables[table] = append(tables[table], l)
			continue
		}
		// A rule: "1789:	from 10.244.0.35 lookup 17950".
		if len(f) < 5 || f[1] != "from" || f[3] != "lookup" {
			continue
		}
		src := strings.TrimSuffix(f[2], "/32")
		a, err := netip.ParseAddr(src)
		if err != nil || !a.Is4() || !inCluster(a) {
			continue
		}
		srcs[f[4]] = append(srcs[f[4]], a.String())
	}
	seen := map[podRoute]bool{}
	var res []podRoute
	for t, pods := range srcs {
		for _, l := range tables[t] {
			f := strings.Fields(l)
			if len(f) == 0 || f[0] == "default" || f[0] == "throw" {
				continue
			}
			via, dev := "", ""
			for i := 1; i+1 < len(f); i++ {
				switch f[i] {
				case "via":
					via = f[i+1]
				case "dev":
					dev = f[i+1]
				}
			}
			gw, err := netip.ParseAddr(via)
			if err != nil || !inCluster(gw) || dev == "" || dev == "eth0" || dev == vpcDevice {
				continue
			}
			dst := f[0]
			if !strings.Contains(dst, "/") {
				dst += "/32"
			}
			p, err := netip.ParsePrefix(dst)
			if err != nil || !siteRoutable(p.Masked()) {
				continue
			}
			for _, src := range pods {
				r := podRoute{src: src, dst: p.Masked().String(), dev: dev}
				if !seen[r] {
					seen[r] = true
					res = append(res, r)
				}
			}
		}
	}
	sort.Slice(res, func(i, j int) bool {
		if res[i].src != res[j].src {
			return res[i].src < res[j].src
		}
		if res[i].dst != res[j].dst {
			return res[i].dst < res[j].dst
		}
		return res[i].dev < res[j].dev
	})
	return res
}

// followPodRoutes lets a pod reach the prefixes the node's policy routing
// hands to a gateway pod on the node (podRoutes), from that pod alone and
// out of the gateway's interface alone, as followVPCRoutes does vpc0's: a
// route that goes away has its rules removed, and the prefix is refused
// again.
func (n *node_) followPodRoutes(ctx context.Context) {
	out, err := n.exec(ctx, podRoutesScript)
	if err != nil {
		return
	}
	want := map[podRoute]bool{}
	for _, r := range podRoutes(out, n.cluster) {
		want[r] = true
	}
	if n.podRoutes == nil {
		n.podRoutes = map[podRoute]bool{}
	}
	for r := range n.podRoutes {
		if want[r] {
			continue
		}
		_, _ = n.exec(ctx, `iptables -t nat -D CBKB -s "$1" -d "$2" -j RETURN; iptables -D CBKBF -s "$1" -d "$2" -o "$3" -j RETURN; true`, r.src+"/32", r.dst, r.dev)
		delete(n.podRoutes, r)
		n.w.logf("node %s: %s no longer routes %s to a gateway pod (%s)", n.name, r.src, r.dst, r.dev)
	}
	for r := range want {
		if n.podRoutes[r] {
			continue
		}
		if o, err := n.exec(ctx, `iptables -I CBKBF 1 -s "$1" -d "$2" -o "$3" -j RETURN && iptables -t nat -I CBKB 1 -s "$1" -d "$2" -j RETURN`, r.src+"/32", r.dst, r.dev); err != nil {
			n.w.logf("ERROR node %s: let %s reach %s through its gateway pod (%s): %v %s", n.name, r.src, r.dst, r.dev, err, o)
			continue
		}
		n.podRoutes[r] = true
		n.w.logf("node %s: %s routes %s to a gateway pod (%s), on this machine, and is let by", n.name, r.src, r.dst, r.dev)
	}
}

// overlapsGoogle reports whether p and any of googleAddrs share an address.
func overlapsGoogle(p netip.Prefix) bool {
	for _, g := range googleAddrs {
		if netip.MustParsePrefix(g).Overlaps(p) {
			return true
		}
	}
	return false
}

// followVPCRoutes lets a Kubernetes Engine node reach the prefixes it
// routes into its VPC (vpcRoutes), out of vpc0 alone, as followAttached
// does a bridge network: the nat chain lets the prefix by, and the filter
// chain lets it by out of vpc0 only, so a prefix that no longer routes
// there is refused, and its rules are then removed. A node without vpc0
// (the instance's own) has none.
func (n *node_) followVPCRoutes(ctx context.Context) {
	out, err := n.exec(ctx, "[ -e /sys/class/net/"+vpcDevice+" ] || exit 0; ip -4 -o route show dev "+vpcDevice)
	if err != nil {
		return
	}
	want := map[string]bool{}
	for _, c := range vpcRoutes(out) {
		want[c] = true
	}
	if n.vpc == nil {
		n.vpc = map[string]bool{}
	}
	for c := range n.vpc {
		if want[c] {
			continue
		}
		_, _ = n.exec(ctx, `iptables -t nat -D CBKB -d "$1" -j RETURN; iptables -D CBKBF -d "$1" -o "$2" -j RETURN; true`, c, vpcDevice)
		delete(n.vpc, c)
		n.w.logf("node %s: %s no longer routes into the VPC (%s)", n.name, c, vpcDevice)
	}
	for c := range want {
		if n.vpc[c] {
			continue
		}
		if o, err := n.exec(ctx, `iptables -I CBKBF 1 -d "$1" -o "$2" -j RETURN && iptables -t nat -I CBKB 1 -d "$1" -j RETURN`, c, vpcDevice); err != nil {
			n.w.logf("ERROR node %s: let it reach %s through its VPC (%s): %v %s", n.name, c, vpcDevice, err, o)
			continue
		}
		n.vpc[c] = true
		n.w.logf("node %s: %s routes into the VPC (%s), on this machine, and is reachable", n.name, c, vpcDevice)
	}
}

// interfaceIn is the interface `ip -4 -o addr show` lists with an address
// in cidr, or "".
func interfaceIn(addrs, cidr string) string {
	p := netip.MustParsePrefix(cidr)
	for _, l := range strings.Split(addrs, "\n") {
		f := strings.Fields(l)
		for i := 0; i+1 < len(f); i++ {
			if f[i] != "inet" {
				continue
			}
			if a, err := netip.ParsePrefix(f[i+1]); err == nil && p.Contains(a.Addr()) {
				dev, _, _ := strings.Cut(strings.TrimSuffix(f[1], ":"), "@")
				return dev
			}
		}
	}
	return ""
}

// kindNetwork is the Docker network kind puts its nodes on.
func kindNetwork() string {
	if v := os.Getenv("KIND_EXPERIMENTAL_DOCKER_NETWORK"); v != "" {
		return v
	}
	return "kind"
}

// clusterNames writes the cluster's Services, <service>.<namespace> a line,
// to the sink's -dns-nxdomain-names-file, when they changed: a search walk
// that ends at such a name (an AAAA for an IPv4-only Service) gets
// NXDOMAIN rather than reaching the sink as an outside name (the sink's
// package comment). The kubelet's own credentials, which every node has
// and which may list Services. And unpullableRegistry, as public DNS
// answers it.
const clusterNames = `if timeout 5 kubectl --kubeconfig /etc/kubernetes/kubelet.conf get services -A \
  -o jsonpath='{range .items[*]}{.metadata.name}.{.metadata.namespace}{"\n"}{end}' > "$1/cluster-names.new" 2>/dev/null; then
  echo ` + unpullableRegistry + ` >> "$1/cluster-names.new"
  [ "$(cat "$1/cluster-names.new")" = "$(cat "$1/cluster-names" 2>/dev/null)" ] || mv "$1/cluster-names.new" "$1/cluster-names"
fi
rm -f "$1/cluster-names.new"
`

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
nft delete table ip cbkbdoc 2>/dev/null
[ -s "$1/pid" ] && kill "$(cat "$1/pid")"
rm -rf -- /cb-kindblock
true`, nodeDir)
	}
	return nil
}

// googleSuffixes are the DNS names of Google's hosts: a name that is one
// of them, ends with one, or has one before a search domain is Google's.
// goog is Google's own top-level domain, all of it (#2755): Cloud SQL's
// sql.goog and sql-psc.goog names, cloud.goog, dev.goog.
var googleSuffixes = []string{
	"google.com", "googleapis.com", "google.internal", "gstatic.com", "googleusercontent.com",
	"gcr.io", "pkg.dev", "appspot.com", "run.app", "cloudfunctions.net", "googlesource.com",
	"withgoogle.com", "firebaseio.com", "firebaseapp.com", "web.app", "googleadapis.com",
	"googletagmanager.com", "google-analytics.com", "doubleclick.net", "ggpht.com", "youtube.com",
	"goog",
}

// googleAddrs are Google's addresses a client dials without a lookup: the
// metadata server's, the public resolvers', the private and restricted
// Google API ranges, DirectPath's (34.126.0.0/18 and 2001:4860:8040::/42,
// which Google's DirectPath docs have a VPC allow), and the ranges Google's
// own front ends (*.googleapis.com among them) answer from, IPv4 and IPv6,
// so that a client that dials an address it cached or was built with, past
// the sink's DNS, is a Google attempt too, not only a BLOCKED one (#2390:
// a pod's HTTPS to 142.250.0.1 was counted as BLOCKED, and check passed).
// None is a range the instance or the tests use as a destination.
var googleAddrs = []string{
	"169.254.169.254/32", "8.8.8.8/32", "8.8.4.4/32", "199.36.153.4/30", "199.36.153.8/30",
	"34.126.0.0/18", "2001:4860:8040::/42",
	"8.8.4.0/24", "8.8.8.0/24", "64.233.160.0/19", "66.102.0.0/20", "66.249.64.0/19",
	"72.14.192.0/18", "74.125.0.0/16", "108.177.0.0/17", "142.250.0.0/15", "172.217.0.0/16",
	"172.253.0.0/16", "173.194.0.0/16", "192.178.0.0/15", "209.85.128.0/17", "216.58.192.0/19",
	"216.239.32.0/19",
	"2001:4860::/32", "2404:6800::/32", "2607:f8b0::/32", "2800:3f0::/32", "2a00:1450::/32",
	"2c0f:fb50::/32",
}

// isGoogle reports whether a sink line names a Google host.
func isGoogle(line string) bool {
	f := strings.Fields(line)
	if len(f) < 3 || f[0] != "EGRESS" {
		return false
	}
	kind := f[1]
	if strings.HasPrefix(kind, "refused-") {
		// The filter table's refusal of a packet to an address, which
		// names its destination as a tcp line does (#2756), and the name
		// the sink's relay answered with it, if any ("dns NAME").
		kind = "tcp"
		for i := 3; i+1 < len(f); i++ {
			if f[i] == "dns" && googleName(f[i+1]) {
				return true
			}
		}
	}
	switch kind {
	case "dns":
		// "dns NAME type T to ADDR:PORT": a query Docker's resolver
		// forwarded to the host's upstream server (#2756), which is
		// Google's when that is 8.8.8.8.
		for i := 3; i+1 < len(f); i++ {
			if f[i] == "to" && googleAddr(f[i+1]) {
				return true
			}
		}
		return googleName(f[2])
	case "tcp", "dns-tcp", "udp", "dns-udp":
		// A datagram's line names its original destination as a
		// connection's does (#2726): QUIC to 142.250.0.1:443, or any
		// datagram to 8.8.8.8:53 that is not a query (dns-udp).
		var a netip.Addr
		if ap, err := netip.ParseAddrPort(f[2]); err == nil {
			a = ap.Addr()
		} else if a, err = netip.ParseAddr(f[2]); err != nil {
			return false
		}
		a = a.Unmap()
		for _, p := range googleAddrs {
			if netip.MustParsePrefix(p).Contains(a) {
				return true
			}
		}
	}
	return false
}

// googleAddr reports whether ADDR:PORT (or ADDR) is a Google address.
func googleAddr(s string) bool {
	var a netip.Addr
	if ap, err := netip.ParseAddrPort(s); err == nil {
		a = ap.Addr()
	} else if a, err = netip.ParseAddr(s); err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range googleAddrs {
		if netip.MustParsePrefix(p).Contains(a) {
			return true
		}
	}
	return false
}

// googleName reports whether a DNS name is a Google host's.
func googleName(n string) bool {
	name := "." + strings.ToLower(strings.TrimSuffix(n, ".")) + "."
	for _, s := range googleSuffixes {
		if strings.Contains(name, "."+s+".") {
			return true
		}
	}
	return false
}

// localName reports whether a sink line is a DNS lookup of a name that
// never leaves a VPC on Google (#2839), which fails the run: one under
// .internal (Compute Engine's internal DNS, the metadata server's
// google.internal, a private zone's), which the metadata server answers
// (compute/docs/internal-dns), or under .local (Kubernetes' cluster.local
// and multicast DNS's) or a top-level domain of digits only, which the
// root never delegates. Here the instance's CoreDNS, a cluster's CoreDNS
// and Cloud DNS answer them (internal/service/dns, LocalNXDomain and
// Undelegated); one that reached the sink is a regression: a Compute
// Engine guest's search walk sent to public DNS, whose answer it dialled
// (main run 49123174743, computevms 1/12), or a search walk through the
// node's resolver (gke 19). CoreDNS's loop check (loopCheck) is matched
// first.
func localName(line string) bool {
	f := strings.Fields(line)
	if len(f) < 3 || f[0] != "EGRESS" || f[1] != "dns" {
		return false
	}
	n := strings.ToLower(strings.TrimSuffix(f[2], "."))
	tld := n[strings.LastIndex(n, ".")+1:]
	if tld == "internal" || tld == "local" {
		return true
	}
	if tld == "" {
		return false
	}
	for _, c := range tld {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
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
// while it runs, which no other pod holds then; "to ADDR FROM UNTIL" every
// connection line to the address ADDR (any port and source) between FROM
// and UNTIL: a test's own host at a public-looking address that exists
// only on this machine, such as an on-premises site's host behind a VPN
// tunnel (#2787), whose test dials it before the tunnel's routes reach the
// pod, or where Google sends it to the internet (PRIVATE_RANGES_ONLY). A
// "to" line for a Google address (googleAddrs, the metadata server's) is
// ignored, and one never makes a Google line EXPECTED.
type expectation struct {
	name, from string
	dst        netip.Addr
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
		case len(f) == 4 && f[0] == "to":
			a, err := netip.ParseAddr(f[1])
			since, err1 := strconv.ParseInt(f[2], 10, 64)
			to, err2 := strconv.ParseInt(f[3], 10, 64)
			if err == nil && err1 == nil && err2 == nil && !a.Is4In6() && !overlapsGoogle(netip.PrefixFrom(a, a.BitLen())) {
				out = append(out, expectation{dst: a, since: since, to: to})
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
	dst := lineDestination(f)
	for _, e := range ex {
		if e.name != "" && f[3] == "dns" && len(f) > 4 && strings.ToLower(strings.TrimSuffix(f[4], ".")) == e.name {
			return true
		}
		if e.from != "" && from == e.from && at >= e.since && at <= e.to {
			return true
		}
		if e.dst.IsValid() && dst == e.dst && at >= e.since && at <= e.to && !isGoogle(strings.Join(f[2:], " ")) {
			return true
		}
	}
	return false
}

// lineDestination is the address a stamped connection line ("UNIX NODE
// EGRESS tcp|udp|refused-* ADDR:PORT ...", or a bare ADDR) names; invalid
// for a DNS line or anything else.
func lineDestination(f []string) netip.Addr {
	if len(f) < 5 || f[3] == "dns" || (f[3] != "tcp" && f[3] != "udp" && !strings.HasPrefix(f[3], "refused-")) {
		return netip.Addr{}
	}
	if ap, err := netip.ParseAddrPort(f[4]); err == nil {
		return ap.Addr().Unmap()
	}
	if a, err := netip.ParseAddr(f[4]); err == nil {
		return a.Unmap()
	}
	return netip.Addr{}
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
	unprefetched, seenUnprefetched := 0, map[string]bool{}
	for _, l := range strings.Split(string(logb), "\n") {
		switch {
		case strings.Contains(l, " ERROR "):
			problems = append(problems, strings.TrimSpace(l))
		case strings.Contains(l, " UNPREFETCHED "):
			// Named, not failed: the test whose pod needed it fails on
			// its own, as a blocked attempt does. Once each: a restarted
			// watch reads a node's containerd log from its start again.
			_, rest, _ := strings.Cut(l, " UNPREFETCHED ")
			if rest = strings.TrimSpace(rest); !seenUnprefetched[rest] {
				seenUnprefetched[rest] = true
				unprefetched++
				fmt.Fprintln(w, "UNPREFETCHED", rest)
			}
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
			// A node Docker still lists as running whose processes are
			// proved gone (gone.go) has nothing left to send.
			if gone, why := n.processesGone(ctx); err != nil && gone {
				fmt.Fprintf(w, "GONE node %s: %s\n", name, why)
				continue
			}
			problems = append(problems, fmt.Sprintf("node %s is not blocked: %s %v", name, strings.ReplaceAll(out, "\n", ", "), err))
		}
	}
	// Give the tails a moment to copy the last lines.
	time.Sleep(time.Second)
	out, _ := os.ReadFile(filepath.Join(dir, "egress.log"))
	ex := expectations(dir)
	counts := map[string]int{}
	var google, localNames []string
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
		case localName(f[2]):
			counts["LOCALNAME"]++
			localNames = append(localNames, l)
			fmt.Fprintln(w, "LOCALNAME", l)
		default:
			counts["BLOCKED"]++
			fmt.Fprintln(w, "BLOCKED", l)
		}
	}
	if unprefetched > 0 {
		counts["UNPREFETCHED"] = unprefetched
	}
	// The Model Garden relay's lines: what it carried, printed; what it
	// refused (a host not on its list, a Google host, a method or port it
	// does not take) fails the run.
	rb, _ := os.ReadFile(filepath.Join(dir, "relay.log"))
	relayed, refused, other := relayLines(rb)
	for _, l := range relayed {
		fmt.Fprintln(w, "RELAYED", l)
	}
	for _, l := range other {
		fmt.Fprintln(w, "RELAY", l)
	}
	for _, l := range refused {
		fmt.Fprintln(w, "REFUSED", l)
	}
	if len(relayed) > 0 {
		counts["RELAYED"] = len(relayed)
	}
	if len(refused) > 0 {
		counts["REFUSED"] = len(refused)
		problems = append(problems, fmt.Sprintf("%d requests the Model Garden relay refused (only CONNECT to port 443 of its hosts is carried):\n  %s",
			len(refused), strings.Join(refused, "\n  ")))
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
	if len(localNames) > 0 {
		problems = append(problems, fmt.Sprintf("%d lookups of names that never leave a VPC on Google left the kind nodes (#2839: the instance's or the cluster's DNS must answer them):\n  %s",
			len(localNames), strings.Join(localNames, "\n  ")))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "\n"))
	}
	return nil
}
