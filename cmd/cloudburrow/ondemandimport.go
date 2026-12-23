package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// onDemandImports puts the offline cache's on-demand images (#2696) where
// a resource needs them, when it first does, rather than all at every
// `up`: the Cloud SQL versions alone are several GB.
//
//   - A node image (a Cloud SQL version's server, the connection pooler,
//     XtraBackup, a Kubernetes Engine node's kube-proxy of the other
//     version, a Model Garden engine) is imported into the node whose
//     containerd is asked to pull it, as it is asked: follow reads each
//     node's containerd log, the instance's and every Kubernetes Engine
//     cluster's, including nodes added later. The pod waits in
//     ImagePullBackOff until the import is done, and the kubelet's next
//     try finds the image, so nothing leaves the machine.
//   - A host image (Kubernetes Engine's previous version's kind node
//     image) is loaded into Docker by ensure, which what creates a node
//     from it calls first.
//
// Without a cache (nothing prefetched) it does nothing, and the images are
// pulled as before.
type onDemandImports struct {
	cache prefetch.Cache
	// nodes are the cached node images by the names a pull asks for:
	// the canonical digest reference and, for one pinned by tag as well,
	// the tag (kubeadm names kube-proxy so).
	nodes map[string]prefetch.Artifact
	// host are the cached host images by reference.
	host map[string]prefetch.Artifact
	// uncached are the plan's on-demand host images the cache lacks, by
	// reference: under `up --offline` ensure refuses one Docker does not
	// hold rather than leave it to be pulled (#2759; a cache prefetched
	// with --dataproc-versions holds only those versions' Spark images).
	uncached map[string]prefetch.Artifact
	cluster  string
	// kubeconfig is the instance's cluster's, whose manifests beforeApply
	// reads.
	kubeconfig string
	runner     prefetch.Runner
	out        io.Writer
	// loads records each host image ensure loads into Docker (#2913).
	loads *dockergc.Loads

	mu       sync.Mutex
	followed map[string]bool
	hostDone map[string]*sync.Mutex
	applied  map[string]*onDemandApply
}

// onDemandNow is the running instance's (set by `up`), or one that does
// nothing.
func onDemandNow() *onDemandImports {
	if o := onDemandCurrent.Load(); o != nil {
		return o
	}
	return &onDemandImports{}
}

var onDemandCurrent atomic.Pointer[onDemandImports]

// upOffline is whether the running up was started with --offline: what
// would download instead refuses, saying why (#2696).
var upOffline atomic.Bool

// newOnDemandImports indexes the plan's cached on-demand images.
func newOnDemandImports(cache prefetch.Cache, plan prefetch.Plan, cluster, kubeconfig string, r prefetch.Runner, out io.Writer) *onDemandImports {
	o := &onDemandImports{cache: cache, nodes: map[string]prefetch.Artifact{}, host: map[string]prefetch.Artifact{},
		uncached: map[string]prefetch.Artifact{}, cluster: cluster, kubeconfig: kubeconfig, runner: r, out: out,
		followed: map[string]bool{}, hostDone: map[string]*sync.Mutex{}, applied: map[string]*onDemandApply{}}
	for _, a := range prefetch.OnDemandArtifacts(plan) {
		if !cache.Has(a) {
			if a.Kind == prefetch.HostImage {
				o.uncached[a.Ref] = a
			}
			continue
		}
		if a.Kind == prefetch.HostImage {
			o.host[a.Ref] = a
			o.hostDone[a.Ref] = &sync.Mutex{}
			continue
		}
		o.nodes[prefetch.CanonicalName(a.Ref)] = a
		if t := tagName(a.Ref); t != "" {
			o.nodes[t] = a
		}
	}
	return o
}

// beforeApply imports into the instance's cluster's nodes each cached
// on-demand image a manifest about to be applied to it names, once, so
// the pods it makes find their images and ask no registry (a Cloud SQL
// instance of another databaseVersion, its pooler, a Model Garden
// deployment). A manifest for another cluster (a Kubernetes Engine
// cluster's) is left to follow.
func (o *onDemandImports) beforeApply(ctx context.Context, kubeconfig, manifest string) error {
	if kubeconfig != o.kubeconfig || len(o.nodes) == 0 {
		return nil
	}
	for _, ref := range prefetch.ImagesIn([]byte(manifest)) {
		a, ok := o.nodes[prefetch.CanonicalName(ref)]
		if !ok {
			continue
		}
		o.mu.Lock()
		one := o.applied[a.Ref]
		if one == nil {
			one = &onDemandApply{}
			o.applied[a.Ref] = one
		}
		o.mu.Unlock()
		one.mu.Lock()
		if !one.done {
			l := &images.Loader{ClusterName: o.cluster, Runner: o.runner, Platform: a.Platform}
			if err := l.ImportArchive(ctx, o.cache.Path(a), a.Ref); err != nil {
				one.mu.Unlock()
				return fmt.Errorf("import %s from the offline cache: %w", a.Ref, err)
			}
			fmt.Fprintf(o.out, "offline cache: imported %s into the nodes before it runs\n", a.Ref)
			one.done = true
		}
		one.mu.Unlock()
	}
	return nil
}

// onDemandApply is one image's import before an apply: mu is held while
// it runs, and done is set once it succeeded.
type onDemandApply struct {
	mu   sync.Mutex
	done bool
}

// empty reports whether the cache holds no on-demand image, and the plan
// names no host image ensure would refuse under `up --offline`.
func (o *onDemandImports) empty() bool {
	return len(o.nodes) == 0 && len(o.host) == 0 && (len(o.uncached) == 0 || !upOffline.Load())
}

// ensure loads ref into Docker from the cache unless Docker has it. A
// reference the cache lacks is left to be pulled, unless the instance runs
// with --offline and it is one of the plan's on-demand host images: then,
// when Docker does not hold it already, ensure refuses, naming it, rather
// than let Docker reach a registry (#2759).
func (o *onDemandImports) ensure(ctx context.Context, ref string) error {
	o.mu.Lock()
	a, ok := o.host[ref]
	one := o.hostDone[ref]
	missing, known := o.uncached[ref]
	o.mu.Unlock()
	if !ok {
		if !known || !upOffline.Load() {
			return nil
		}
		if _, err := o.runner.Run(ctx, "docker", "image", "inspect", ref); err == nil {
			return nil
		}
		return fmt.Errorf("up --offline: %w", o.cache.MissingError(missing))
	}
	one.Lock()
	defer one.Unlock()
	_, err := (&prefetch.Loader{Cache: o.cache, Runner: o.runner, Out: o.out, Record: o.loads}).LoadHostOptional(ctx, a)
	return err
}

// run follows each of the instance's kind nodes, the ones running now and
// each one started later, until ctx ends.
func (o *onDemandImports) run(ctx context.Context) {
	if len(o.nodes) == 0 {
		return
	}
	for {
		for _, node := range o.kindNodes(ctx) {
			o.mu.Lock()
			seen := o.followed[node]
			o.followed[node] = true
			o.mu.Unlock()
			if !seen {
				go func() {
					if strings.Contains(node, o.cluster+"-gke-") {
						o.importGKE(ctx, node)
					}
					o.follow(ctx, node)
				}()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

// kindNodes are the running node containers of the instance's cluster and
// of its Kubernetes Engine clusters (cluster-gke-*).
func (o *onDemandImports) kindNodes(ctx context.Context) []string {
	out, err := o.runner.Run(ctx, "docker", "ps", "--filter", "label=io.x-k8s.kind.cluster",
		"--format", `{{.Names}}	{{.Label "io.x-k8s.kind.cluster"}}`)
	if err != nil {
		return nil
	}
	var nodes []string
	for _, line := range strings.Split(out, "\n") {
		name, cluster, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && ownCluster(o.cluster, cluster) {
			nodes = append(nodes, name)
		}
	}
	return nodes
}

// ownCluster reports whether a kind cluster is the instance's own or one of
// its Kubernetes Engine clusters.
func ownCluster(instance, cluster string) bool {
	return cluster == instance || strings.HasPrefix(cluster, instance+"-gke-")
}

// follow reads the node's containerd log and imports each cached image it
// is asked to pull, once. When the node restarts, docker exec ends, and
// run follows it again.
func (o *onDemandImports) follow(ctx context.Context, node string) {
	defer func() {
		o.mu.Lock()
		delete(o.followed, node)
		o.mu.Unlock()
	}()
	cmd := hostdocker.CommandContext(ctx, "docker", "exec", node, "journalctl", "-u", "containerd", "-f", "-n", "all", "-o", "cat", "--no-pager")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	if err := cmd.Start(); err != nil {
		return
	}
	l := &images.Loader{Runner: o.runner}
	seen := map[string]bool{}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		ref := pulledRef(sc.Text())
		if ref == "" {
			continue
		}
		a, ok := o.nodes[prefetch.CanonicalName(ref)]
		if !ok || seen[a.Ref] {
			continue
		}
		seen[a.Ref] = true
		if l.NodeHas(ctx, node, a.Ref) {
			continue // a line from before the import, read again
		}
		// In turn: the kubelet retries the pull meanwhile, and a line
		// read while this runs waits in the pipe.
		if err := o.importInto(ctx, l, node, a); err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(o.out, "offline cache: node %s asked for %s: %v\n", node, a.Ref, err)
			}
			delete(seen, a.Ref) // the kubelet's next pull tries again
			continue
		}
		fmt.Fprintf(o.out, "offline cache: imported %s into node %s on its pull\n", a.Ref, node)
	}
	_ = cmd.Wait()
}

// importGKE imports the cached gke group (kubeadm's kube-proxy, CoreDNS
// and pause of each served version) into a Kubernetes Engine node as soon
// as its runtime answers, before its kubelet asks a registry for them:
// a pool node's kube-proxy, or the upgrade's health check Job, would
// otherwise try registry.k8s.io first (#2696). An image the node holds
// is left as it is.
func (o *onDemandImports) importGKE(ctx context.Context, node string) {
	l := &images.Loader{Runner: o.runner}
	done := map[string]bool{}
	deadline := time.Now().Add(2 * time.Minute)
	for _, a := range o.nodes {
		if a.Group != onDemandGKE || done[a.Ref] {
			continue
		}
		done[a.Ref] = true
		for {
			// Its own version's, which the node image holds by tag.
			if t := tagName(a.Ref); t != "" && l.NodeHas(ctx, node, t) {
				break
			}
			err := o.importInto(ctx, l, node, a)
			if err == nil {
				break
			}
			if ctx.Err() != nil || time.Now().After(deadline) {
				fmt.Fprintf(o.out, "offline cache: node %s: %s: %v\n", node, a.Ref, err)
				break
			}
			time.Sleep(3 * time.Second) // its containerd is not up yet
		}
	}
}

// importInto imports a cached image into a node, and names it by its tag
// too when it pins one: a node asks for kubeadm's images by tag.
func (o *onDemandImports) importInto(ctx context.Context, l *images.Loader, node string, a prefetch.Artifact) error {
	// For the one platform an image is published for (#2768).
	pl := *l
	pl.Platform = a.Platform
	if err := pl.ImportArchiveInto(ctx, node, o.cache.Path(a), a.Ref); err != nil {
		return err
	}
	if t := tagName(a.Ref); t != "" {
		if _, err := o.runner.Run(ctx, "docker", "exec", node, "ctr", "--namespace=k8s.io", "images", "tag", "--force",
			prefetch.CanonicalName(a.Ref), t); err != nil {
			return fmt.Errorf("tag %s as %s: %w", a.Ref, t, err)
		}
	}
	return nil
}

// tagName is ref's fully qualified name with its tag and without its
// digest, or "" when ref pins no tag.
func tagName(ref string) string {
	name, _, hasDigest := strings.Cut(ref, "@")
	if i := strings.LastIndex(name, ":"); !hasDigest || i < 0 || i < strings.LastIndex(name, "/") {
		return ""
	}
	return prefetch.CanonicalName(name)
}

var pullRequest = regexp.MustCompile(`PullImage \\?"([^"\\]+)\\?"`)

// pulledRef is the reference a containerd log line asks to pull, or "": a
// line of the pull's result names it too, and is not a request.
func pulledRef(line string) string {
	m := pullRequest.FindStringSubmatch(line)
	if m == nil || strings.Contains(line, " returns image reference") || strings.Contains(line, `" failed`) || strings.Contains(line, `\" failed`) {
		return ""
	}
	return m[1]
}
