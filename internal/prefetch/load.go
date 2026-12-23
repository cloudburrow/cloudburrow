package prefetch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/images"
)

// Loader puts cached images where `up` needs them: the Docker daemon for
// the node and storage images, the cluster's nodes for the rest. An image
// already there is left alone, and one not cached is left to be pulled as
// before, unless the caller refused that up front with --offline.
type Loader struct {
	Cache  Cache
	Runner Runner
	// Nodes imports into the cluster; needed only by LoadNodes.
	Nodes *images.Loader
	Out   io.Writer
	// Record, when set, records each image loaded into Docker by its ID,
	// and whether Docker held that ID before (#2913): the instance's
	// stop and delete remove exactly those it did not.
	Record *dockergc.Loads
}

// LoadHost loads each cached host image the daemon lacks, less the
// optional ones, which LoadHostOptional loads when something asks.
// They load loadWidth at a time (#2620).
func (l *Loader) LoadHost(ctx context.Context, arts []Artifact) error {
	var todo []Artifact
	for _, a := range arts {
		if a.Kind != HostImage || a.Optional || !l.Cache.Has(a) {
			continue
		}
		todo = append(todo, a)
	}
	return inParallel(ctx, todo, func(ctx context.Context, a Artifact) error { return l.loadHost(ctx, a) })
}

// loadWidth is how many cached images LoadHost and LoadNodes load at once.
// One at a time, the run shard's `up` on a slow CI runner spent 1m11s
// loading three host images and 1m45s importing 15 node images (main run
// 49123174743's run 4/22: ready in 4m40s, of which those two were 2m56s),
// time its part's tests then lacked. Each docker load or ctr import is
// mostly one stream's decompression and writes, so a few at once use the
// runner's other cores; images.Loader's imports are safe side by side
// (importPath). More than this only contend for the disk.
const loadWidth = 3

// inParallel runs do for each artifact, loadWidth at a time, in arts'
// order. It returns the error of the first artifact, in that order, that
// failed; the ones already started finish, and none starts after a failure.
func inParallel(ctx context.Context, arts []Artifact, do func(context.Context, Artifact) error) error {
	errs := make([]error, len(arts))
	sem := make(chan struct{}, loadWidth)
	var wg sync.WaitGroup
	var failed atomic.Bool
	for i, a := range arts {
		sem <- struct{}{}
		if failed.Load() || ctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := do(ctx, a); err != nil {
				errs[i] = err
				failed.Store(true)
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

// LoadHostOptional loads one cached optional host image into Docker
// unless Docker has it (#2696). It reports false, doing nothing, when the
// image is not cached.
func (l *Loader) LoadHostOptional(ctx context.Context, a Artifact) (bool, error) {
	if a.Kind != HostImage || !l.Cache.Has(a) {
		return false, nil
	}
	return true, l.loadHost(ctx, a)
}

func (l *Loader) loadHost(ctx context.Context, a Artifact) error {
	if _, err := l.Runner.Run(ctx, "docker", "image", "inspect", a.Ref); err == nil {
		return nil
	}
	if l.Record != nil {
		// Written before the load, so a stop or delete after an up that
		// died mid-load still tells what the load added (#2913).
		before, err := dockergc.ImageIDs(ctx, l.Runner)
		if err != nil {
			return fmt.Errorf("load %s: %w", a.What, err)
		}
		if err := l.Record.Begin(a.Ref, before); err != nil {
			return fmt.Errorf("load %s: recording it: %w", a.What, err)
		}
	}
	l.logf("  offline cache: loading %s into docker\n", a.Ref)
	if _, err := l.Runner.Run(ctx, "docker", "load", "--quiet", "--input", l.Cache.Path(a)); err != nil {
		return fmt.Errorf("load %s from %s: %w", a.What, l.Cache.Path(a), err)
	}
	out, err := l.Runner.Run(ctx, "docker", "image", "inspect", "--format", "{{.Id}}\t{{json .RepoTags}}", a.Ref)
	if err != nil {
		return fmt.Errorf("loaded %s, but docker does not find %s: %w. The cache was written for Docker's "+
			"containerd image store; the classic store does not keep a digest reference across save and load",
			l.Cache.Path(a), a.Ref, err)
	}
	if l.Record != nil {
		id, tags, err := idAndTags(out)
		if err != nil {
			return fmt.Errorf("loaded %s: %w", a.Ref, err)
		}
		if err := l.Record.Done(a.Ref, id, tags); err != nil {
			return fmt.Errorf("loaded %s: recording it: %w", a.Ref, err)
		}
		l.logf("  offline cache: loaded %s into docker as %s\n", a.Ref, id)
	}
	return nil
}

// idAndTags reads docker image inspect's "{{.Id}}\t{{json .RepoTags}}".
func idAndTags(out string) (string, []string, error) {
	id, tagsJSON, _ := strings.Cut(strings.TrimSpace(out), "\t")
	if !strings.HasPrefix(id, "sha256:") {
		return "", nil, fmt.Errorf("docker image inspect answered %q, not an image ID", out)
	}
	var tags []string
	if tagsJSON != "" {
		if err := json.Unmarshal([]byte(tagsJSON), &tags); err != nil {
			return "", nil, fmt.Errorf("docker image inspect's tags %q: %w", tagsJSON, err)
		}
	}
	if tags == nil {
		tags = []string{}
	}
	return id, tags, nil
}

// LoadNodes imports each cached node image into the cluster's nodes, less
// the optional ones, which LoadOptional imports; loadWidth at a time
// (#2620).
func (l *Loader) LoadNodes(ctx context.Context, arts []Artifact) error {
	var todo []Artifact
	for _, a := range arts {
		if a.Kind != NodeImage || a.Optional || !l.Cache.Has(a) {
			continue
		}
		todo = append(todo, a)
	}
	return inParallel(ctx, todo, func(ctx context.Context, a Artifact) error {
		l.logf("  offline cache: %s\n", a.Ref)
		if err := l.Nodes.ImportArchive(ctx, l.Cache.Path(a), a.Ref); err != nil {
			return fmt.Errorf("%s: %w", a.What, err)
		}
		return nil
	})
}

// LoadOptional imports one cached optional node image into the cluster's
// nodes. It reports false, doing nothing, when the image is not cached.
// `up` runs it in the background, since nothing it starts needs the image.
func (l *Loader) LoadOptional(ctx context.Context, a Artifact) (bool, error) {
	if a.Kind != NodeImage || !l.Cache.Has(a) {
		return false, nil
	}
	if err := l.Nodes.ImportArchive(ctx, l.Cache.Path(a), a.Ref); err != nil {
		return true, fmt.Errorf("%s: %w", a.What, err)
	}
	return true, nil
}

// logMu keeps the lines of loads running side by side (inParallel) whole.
var logMu sync.Mutex

func (l *Loader) logf(format string, a ...any) {
	if l.Out != nil {
		logMu.Lock()
		defer logMu.Unlock()
		fmt.Fprintf(l.Out, format, a...)
	}
}

// Fetcher returns the Knative YAML fetch `up` uses: the cached copy when
// there is one, else fallback, whose result it caches when it matches the
// pin, or, offline, a refusal. The installer checks what it returns
// against the pin before applying it either way.
func (c Cache) Fetcher(plan Plan, fallback Fetcher, offline bool) Fetcher {
	return func(ctx context.Context, url string) ([]byte, error) {
		for _, m := range plan.Knative {
			if m.URL != url {
				continue
			}
			a := Artifact{Kind: Manifest, What: "Knative " + m.Name, Ref: m.URL, SHA256: m.SHA256, Name: m.Name}
			if b, err := c.ReadManifest(a); err == nil {
				return b, nil
			}
			if offline {
				return nil, c.MissingError(a)
			}
			b, err := fallback(ctx, url)
			if err != nil {
				return nil, err
			}
			// A copy that matches its pin is kept, so the next up reads it
			// here rather than downloading it again. One that does not is
			// returned uncached: the installer refuses it with the pin in
			// its error. A failed write only costs the next up a download.
			if sha256Hex(b) == a.SHA256 {
				_ = writeAtomic(c.Path(a), func(w io.Writer) error { _, err := w.Write(b); return err })
			}
			return b, nil
		}
		if offline {
			return nil, fmt.Errorf("%w: %s is not a cached manifest", ErrMissing, url)
		}
		return fallback(ctx, url)
	}
}

// ExecRunner runs real commands.
type ExecRunner struct{}

// Run runs a command and returns its standard output.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	var out strings.Builder
	err := ExecRunner{}.RunStdout(ctx, &out, name, args...)
	return out.String(), err
}

// RunStdout runs a command with its standard output streamed to w.
func (ExecRunner) RunStdout(ctx context.Context, w io.Writer, name string, args ...string) error {
	cmd := hostdocker.CommandContext(ctx, name, args...)
	var errOut strings.Builder
	cmd.Stdout = w
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errOut.String()); msg != "" {
			return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, msg)
		}
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}
