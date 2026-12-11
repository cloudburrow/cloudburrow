// Command standinimages puts the images the remotehosts shard's stand-in
// hosts run into their Docker without either pulling anything (#2641).
// The stand-ins are on --internal networks (scripts/remote-compute-standin.sh,
// REMOTEHOST_INTERNAL), with no route off the machine, as the egress block
// keeps every other shard's nodes: what they run must be there before a
// test asks for it. It is test infrastructure: never built into
// cloudburrow, never shipped.
//
//	go run ./test/tools/standinimages -cache "$dir/standin-images" -into cb-remotehost-23022,cb-remotehost-23023 "$busybox"
//
// It uses the offline cache's own mechanism (internal/prefetch), as
// `cloudburrow prefetch --compute` puts an instance's images on its compute
// host: each image is stored in the cache from this machine's Docker
// (pulled there first when it lacks it: this machine's Docker is outside
// the block, as it is for every shard's kind node image), named and checked
// for this Docker's platform, and loaded from the cache into each stand-in's
// Docker with `docker exec -i <stand-in> docker load` when it lacks it,
// then found there by its pinned reference. The stand-ins run Docker's
// containerd image store (REMOTEHOST_CONTAINERD_STORE), as a VM
// `cloudburrow cloud create` makes does, which keeps the cache's digest
// references.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], prefetch.ExecRunner{}, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "standinimages:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, r prefetch.Runner, out io.Writer) error {
	fs := flag.NewFlagSet("standinimages", flag.ContinueOnError)
	fs.SetOutput(out)
	dir := fs.String("cache", "", "the cache directory (required)")
	into := fs.String("into", "", "the stand-ins' containers on this machine's Docker, comma-separated, to load the images into")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long the whole may take")
	if err := fs.Parse(args); err != nil {
		return err
	}
	refs := fs.Args()
	if *dir == "" || len(refs) == 0 {
		return errors.New("usage: standinimages -cache DIR [-into CONTAINER,...] REF...")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	arch := runtime.GOARCH
	if a, err := r.Run(ctx, "docker", "version", "--format", "{{.Server.Arch}}"); err == nil && strings.TrimSpace(a) != "" {
		arch = strings.TrimSpace(a)
	}
	cache := prefetch.Cache{Dir: *dir, Arch: arch}
	var arts []prefetch.Artifact
	for _, ref := range refs {
		arts = append(arts, prefetch.Artifact{Kind: prefetch.HostImage, What: "stand-in image", Ref: ref})
	}
	p := &prefetch.Prefetcher{Cache: cache, Runner: r, Platform: "linux/" + arch, Out: out}
	if err := p.StoreHostImages(ctx, arts); err != nil {
		return err
	}
	for _, a := range arts {
		fmt.Fprintf(out, "cached: %s (%s)\n", a.Ref, cache.Path(a))
	}
	for _, c := range strings.Split(*into, ",") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		l := &prefetch.Loader{Cache: cache, Runner: Inside{Container: c, Runner: r}, Out: out}
		if err := l.LoadHost(ctx, arts); err != nil {
			return fmt.Errorf("stand-in %s: %w", c, err)
		}
		fmt.Fprintf(out, "in %s's Docker: %s\n", c, strings.Join(refs, ", "))
	}
	return nil
}

// Inside runs the docker commands prefetch.Loader runs against a
// stand-in's own Docker, through `docker exec` on this machine's: `docker
// load --input FILE` reads the file here and feeds it to the stand-in's
// docker load.
type Inside struct {
	Container string
	Runner    prefetch.Runner
}

// Run runs one docker command in the stand-in.
func (in Inside) Run(ctx context.Context, name string, args ...string) (string, error) {
	if name != "docker" {
		return "", fmt.Errorf("%s: only docker runs in a stand-in", name)
	}
	if len(args) >= 1 && args[0] == "load" {
		file := ""
		for i, a := range args {
			if a == "--input" && i+1 < len(args) {
				file = args[i+1]
			}
		}
		if file == "" {
			return "", errors.New("docker load without --input")
		}
		f, err := os.Open(file)
		if err != nil {
			return "", err
		}
		defer f.Close()
		cmd := exec.CommandContext(ctx, "docker", "exec", "-i", in.Container, "docker", "load", "--quiet")
		cmd.Stdin = f
		b, err := cmd.CombinedOutput()
		if err != nil {
			return string(b), fmt.Errorf("docker exec -i %s docker load < %s: %w: %s", in.Container, file, err, strings.TrimSpace(string(b)))
		}
		return string(b), nil
	}
	return in.Runner.Run(ctx, "docker", append([]string{"exec", in.Container, "docker"}, args...)...)
}

// RunStdout streams one docker command's output from the stand-in.
func (in Inside) RunStdout(ctx context.Context, w io.Writer, name string, args ...string) error {
	if name != "docker" {
		return fmt.Errorf("%s: only docker runs in a stand-in", name)
	}
	return in.Runner.RunStdout(ctx, w, "docker", append([]string{"exec", in.Container, "docker"}, args...)...)
}
