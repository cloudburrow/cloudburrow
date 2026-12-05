// Command sampleimage puts the test suites' helloworld-go images
// (test/sampleimage.Refs) and the other images they deploy into a kind node
// (test/sampleimage.Workloads) into a running instance's kind nodes before
// the suites deploy them, so no test pulls them from ghcr.io (#2339) or
// Docker Hub (#2390).
//
//	go run ./tools/sampleimage -cache "$RUNNER_TEMP/sample-image" -cluster "$CLOUDBURROW_TEST_CLUSTER"
//
// It uses the offline cache's own mechanism (internal/prefetch): each image
// is an archive in the cache directory, named as `cloudburrow prefetch`
// names it, and is imported into every node that lacks it with
// images.Loader.ImportArchive, the import `up` runs for a cached node image
// (the archive copied in with docker cp, ctr's import without --digests or
// --all-platforms, then the CRI checked for the reference). An image the
// cache lacks is pulled once in the instance's first node and exported
// from there, as prefetch does in its throwaway node; CI keeps the cache
// directory under a key of the digests (ci.yml), so ghcr.io is asked only
// when a digest changes, not on every run.
//
// It is a CI step rather than part of `up`: the images are the test
// suites', not anything an instance runs, and Cloud Run has no such
// preload; a developer's instance pulls them on first use as a user's
// would. With -offline it refuses a cache miss instead of pulling.
//
// With -on-demand GROUPS it works on test/sampleimage.OnDemand's images
// instead (components.OnDemandNodeImages: the database and cache versions a
// node pulls only when a test creates an instance of one), and with
// -store-only it fills the cache and imports nothing, pulling each miss in
// a throwaway kind cluster of the pinned node image: ci.yml's node-images
// job, before any part's egress block is up, whose cache test/tools/kindblock
// then imports from when a node asks for one of them (#2390).
//
//	go run ./tools/sampleimage -store-only -on-demand postgres -cache "$RUNNER_TEMP/node-images"
//
// With -list it prints the images it would work on, one a line, and does
// nothing else; with -registry it works only on the images of those
// registries (docker.io for Docker Hub's, whose anonymous pulls are rate
// limited: main run 47412096122's postgres group got toomanyrequests).
// The node-images action keys its Actions cache by the -list of a group's
// Docker Hub images, so the cache holds those alone, and with -prune a
// -store-only run removes the archives of images it was not given (a
// cache restored from an older key's pins), so the directory holds exactly
// the images listed.
//
//	go run ./tools/sampleimage -on-demand postgres -registry docker.io -list
//
// With -pull-in-throwaway a miss is pulled in a throwaway kind cluster of
// its own (cloudburrow-sampleimage-*, the instance's node image), deleted
// afterwards, instead of the instance's node: in CI the instance's nodes
// are behind test/tools/kindblock's block (#2390), which refuses their
// containerd a pull from outside the machine.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/test/sampleimage"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], prefetch.ExecRunner{}, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "sampleimage:", err)
		os.Exit(1)
	}
}

// run parses the flags and preloads sampleimage.Refs.
func run(ctx context.Context, args []string, r prefetch.Runner, out io.Writer) error {
	fs := flag.NewFlagSet("sampleimage", flag.ContinueOnError)
	fs.SetOutput(out)
	dir := fs.String("cache", "", "the cache directory the archives are kept in (required)")
	cluster := fs.String("cluster", os.Getenv("CLOUDBURROW_TEST_CLUSTER"), "the instance's kind cluster (default $CLOUDBURROW_TEST_CLUSTER)")
	offline := fs.Bool("offline", false, "refuse an image the cache lacks rather than pull it")
	throwaway := fs.Bool("pull-in-throwaway", false, "pull a miss in a throwaway kind cluster rather than the instance's node (whose egress the harness blocks)")
	timeout := fs.Duration("timeout", 5*time.Minute, "how long the whole preload may take")
	onDemand := fs.String("on-demand", "", "comma-separated groups of components.OnDemandNodeImages to work on instead of the sample images")
	storeOnly := fs.Bool("store-only", false, "fill the cache, pulling each miss in a throwaway kind cluster, and import nothing")
	list := fs.Bool("list", false, "print the images, one a line, and do nothing else")
	registries := fs.String("registry", "", "comma-separated registries (docker.io for Docker Hub) whose images alone to work on")
	prune := fs.Bool("prune", false, "with -store-only, remove the cached image archives of images not worked on")
	if err := fs.Parse(args); err != nil {
		return err
	}
	refs := sampleimage.All()
	if *onDemand != "" {
		var err error
		if refs, err = sampleimage.OnDemand(strings.Split(*onDemand, ",")...); err != nil {
			return err
		}
	}
	if *registries != "" {
		refs = FromRegistries(refs, strings.Split(*registries, ","))
	}
	if *list {
		for _, r := range refs {
			fmt.Fprintln(out, r)
		}
		return nil
	}
	if *prune && !*storeOnly {
		return errors.New("-prune works with -store-only only")
	}
	if *dir == "" || (*cluster == "" && !*storeOnly) {
		return errors.New("-cache and -cluster (or CLOUDBURROW_TEST_CLUSTER) are required")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	if *prune {
		if err := Prune(prefetch.Cache{Dir: *dir}, refs, out); err != nil {
			return err
		}
	}
	if *storeOnly {
		return store(ctx, prefetch.Cache{Dir: *dir}, r, refs, throwawayNodeOf(r, func(context.Context) (string, error) { return config.DefaultNodeImage, nil }), out)
	}
	p := preloader{Cache: prefetch.Cache{Dir: *dir}, Cluster: *cluster, Runner: r, Offline: *offline, Out: out}
	if *throwaway {
		p.PullNode = throwawayNode(r)
	}
	return preload(ctx, p, refs)
}

// Registry is the registry a reference names, as Docker reads it: the
// first path element when it has a dot or a colon or is localhost, else
// Docker Hub's (docker.io, which index.docker.io and
// registry-1.docker.io also are).
func Registry(ref string) string {
	first, _, ok := strings.Cut(ref, "/")
	if !ok || (!strings.ContainsAny(first, ".:") && first != "localhost") {
		return "docker.io"
	}
	switch first {
	case "index.docker.io", "registry-1.docker.io":
		return "docker.io"
	}
	return first
}

// FromRegistries are the refs whose Registry is one of registries, in
// order.
func FromRegistries(refs, registries []string) []string {
	want := map[string]bool{}
	for _, r := range registries {
		want[strings.TrimSpace(r)] = true
	}
	var out []string
	for _, ref := range refs {
		if want[Registry(ref)] {
			out = append(out, ref)
		}
	}
	return out
}

// Prune removes every image archive in the cache's images directory that
// is not one of refs', so a cache restored from an older set of pins holds
// only the current ones. Nothing else in the directory is touched.
func Prune(cache prefetch.Cache, refs []string, out io.Writer) error {
	keep := map[string]bool{}
	for _, ref := range refs {
		keep[cache.Path(Artifact(ref))] = true
	}
	dir := filepath.Join(cache.Dir, "images")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".tar") && !keep[p] {
			if err := os.Remove(p); err != nil {
				return err
			}
			fmt.Fprintf(out, "pruned: %s, no image worked on is kept there\n", p)
		}
	}
	return nil
}

// store caches each of refs the cache lacks, pulled in the node pull
// returns, and imports nothing.
func store(ctx context.Context, cache prefetch.Cache, r prefetch.Runner, refs []string,
	pull func(ctx context.Context, instanceNode string) (string, func(), error), out io.Writer) error {
	var missing []prefetch.Artifact
	for _, ref := range refs {
		a := Artifact(ref)
		if cache.Has(a) {
			fmt.Fprintf(out, "cached: %s (%s)\n", ref, cache.Path(a))
			continue
		}
		missing = append(missing, a)
		fmt.Fprintf(out, "not cached: %s; pulling it once in a throwaway kind cluster\n", ref)
	}
	if len(missing) == 0 {
		return nil
	}
	arch, err := r.Run(ctx, "docker", "version", "--format", "{{.Server.Arch}}")
	if err != nil {
		return fmt.Errorf("the Docker daemon's architecture: %w", err)
	}
	pf := &prefetch.Prefetcher{
		Cache: cache, Runner: r, Out: out, Platform: "linux/" + strings.TrimSpace(arch),
		Node: func(ctx context.Context) (string, func(), error) { return pull(ctx, "") },
	}
	if err := pf.StoreNodeImages(ctx, missing); err != nil {
		return err
	}
	for _, a := range missing {
		if !cache.Has(a) {
			return fmt.Errorf("%s is not in %s after the pull", a.Ref, cache.Dir)
		}
	}
	fmt.Fprintf(out, "stored %d image(s) in %s\n", len(missing), cache.Dir)
	return nil
}

// throwawayNode starts a kind cluster of its own, of the instance's node
// image, for a miss to be pulled in, as `cloudburrow prefetch` does; its
// stop deletes it.
func throwawayNode(r prefetch.Runner) func(ctx context.Context, instanceNode string) (string, func(), error) {
	return func(ctx context.Context, instanceNode string) (string, func(), error) {
		return throwawayNodeOf(r, func(ctx context.Context) (string, error) {
			image, err := r.Run(ctx, "docker", "inspect", "--format", "{{.Config.Image}}", instanceNode)
			if err != nil {
				return "", fmt.Errorf("the instance's node image: %w", err)
			}
			return image, nil
		})(ctx, instanceNode)
	}
}

// throwawayNodeOf is throwawayNode with the node image from nodeImage.
func throwawayNodeOf(r prefetch.Runner, nodeImage func(context.Context) (string, error)) func(ctx context.Context, instanceNode string) (string, func(), error) {
	return func(ctx context.Context, _ string) (string, func(), error) {
		image, err := nodeImage(ctx)
		if err != nil {
			return "", nil, err
		}
		suffix := make([]byte, 4)
		if _, err := rand.Read(suffix); err != nil {
			return "", nil, err
		}
		dir, err := os.MkdirTemp("", "cloudburrow-sampleimage-")
		if err != nil {
			return "", nil, err
		}
		name := "cloudburrow-sampleimage-" + hex.EncodeToString(suffix)
		c, err := cluster.New(cluster.Options{Name: name, NodeImage: strings.TrimSpace(image), Kubeconfig: filepath.Join(dir, "kubeconfig")})
		if err != nil {
			_ = os.RemoveAll(dir)
			return "", nil, err
		}
		stop := func() {
			dctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			_ = c.Delete(dctx)
			_ = os.RemoveAll(dir)
		}
		if _, err := c.Ensure(ctx, ""); err != nil {
			stop()
			return "", nil, err
		}
		nodes, err := (&images.Loader{ClusterName: name, Runner: r}).Nodes(ctx)
		if err != nil || len(nodes) == 0 {
			stop()
			return "", nil, fmt.Errorf("the throwaway cluster's node: %v", err)
		}
		return nodes[0], stop, nil
	}
}

type preloader struct {
	Cache   prefetch.Cache
	Cluster string
	Runner  prefetch.Runner
	Offline bool
	Out     io.Writer
	// PullNode, when set, is where a miss is pulled instead of the
	// instance's first node (-pull-in-throwaway).
	PullNode func(ctx context.Context, instanceNode string) (string, func(), error)
}

// Artifact is how a sample image is kept in the cache: a node image, as
// the offline cache keeps a backend's.
func Artifact(ref string) prefetch.Artifact {
	return prefetch.Artifact{Kind: prefetch.NodeImage, What: "test sample image", Ref: ref}
}

// preload caches each of refs the cache lacks, imports each into every
// node of the cluster that lacks it, and then checks every node has every
// one through the CRI, by the reference a pod names.
func preload(ctx context.Context, p preloader, refs []string) error {
	loader := &images.Loader{ClusterName: p.Cluster, Runner: p.Runner}
	nodes, err := loader.Nodes(ctx)
	if err != nil {
		return err
	}
	var arts, missing []prefetch.Artifact
	for _, ref := range refs {
		a := Artifact(ref)
		arts = append(arts, a)
		if p.Cache.Has(a) {
			fmt.Fprintf(p.Out, "cached: %s (%s)\n", ref, p.Cache.Path(a))
		} else {
			missing = append(missing, a)
		}
	}
	if len(missing) > 0 {
		if p.Offline {
			return fmt.Errorf("%s is not cached in %s, and -offline refuses to pull it", missing[0].Ref, p.Cache.Dir)
		}
		arch, err := p.Runner.Run(ctx, "docker", "version", "--format", "{{.Server.Arch}}")
		if err != nil {
			return fmt.Errorf("the Docker daemon's architecture: %w", err)
		}
		pf := &prefetch.Prefetcher{
			Cache:  p.Cache,
			Runner: p.Runner,
			// The instance's own node, left running: the pull is the one
			// its kubelet would otherwise make at test time.
			Node:     func(context.Context) (string, func(), error) { return nodes[0], func() {}, nil },
			Platform: "linux/" + strings.TrimSpace(arch),
			Out:      p.Out,
		}
		where := nodes[0]
		if p.PullNode != nil {
			pf.Node = func(ctx context.Context) (string, func(), error) { return p.PullNode(ctx, nodes[0]) }
			where = "a throwaway kind cluster"
		}
		for _, a := range missing {
			fmt.Fprintf(p.Out, "not cached: %s; pulling it once in %s\n", a.Ref, where)
		}
		if err := pf.StoreNodeImages(ctx, missing); err != nil {
			return err
		}
	}
	for _, a := range arts {
		if err := loader.ImportArchive(ctx, p.Cache.Path(a), a.Ref); err != nil {
			return fmt.Errorf("%s: %w", a.Ref, err)
		}
	}
	for _, node := range nodes {
		for _, a := range arts {
			if !loader.NodeHas(ctx, node, a.Ref) {
				return fmt.Errorf("node %s does not have %s after the import", node, a.Ref)
			}
		}
	}
	fmt.Fprintf(p.Out, "preloaded %d sample image(s) into %d node(s) of %s\n", len(arts), len(nodes), p.Cluster)
	return nil
}
