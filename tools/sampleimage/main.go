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
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *cluster == "" {
		return errors.New("-cache and -cluster (or CLOUDBURROW_TEST_CLUSTER) are required")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	p := preloader{Cache: prefetch.Cache{Dir: *dir}, Cluster: *cluster, Runner: r, Offline: *offline, Out: out}
	if *throwaway {
		p.PullNode = throwawayNode(r)
	}
	return preload(ctx, p, sampleimage.All())
}

// throwawayNode starts a kind cluster of its own, of the instance's node
// image, for a miss to be pulled in, as `cloudburrow prefetch` does; its
// stop deletes it.
func throwawayNode(r prefetch.Runner) func(ctx context.Context, instanceNode string) (string, func(), error) {
	return func(ctx context.Context, instanceNode string) (string, func(), error) {
		image, err := r.Run(ctx, "docker", "inspect", "--format", "{{.Config.Image}}", instanceNode)
		if err != nil {
			return "", nil, fmt.Errorf("the instance's node image: %w", err)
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
