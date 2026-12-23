package sparkproc

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// ensureBuilt loads an image this package builds (a node, kernel,
// Jupyter or Ranger image) from the offline cache, where prefetch's
// dataproc group stores it built (#2696), before it is looked for and
// otherwise built. Without a running instance's cache, or with no such
// image in it, it does nothing: the build runs as before. Under `up
// --offline` an image of the group the cache lacks (a version left out
// by --dataproc-versions) and Docker does not hold is refused, and the
// error returned, rather than built from a base pulled from a registry
// (#2759).
func ensureBuilt(ctx context.Context, tag string) error {
	return prefetch.EnsureHostImage(ctx, tag)
}

// ensureBase loads the image a build starts from (a runtime's Spark
// image) from the offline cache before `docker build` would pull it, or,
// under `up --offline`, refuses it when neither the cache nor Docker
// holds it (#2759).
func ensureBase(ctx context.Context, ref string) error {
	return prefetch.EnsureHostImage(ctx, ref)
}

// BuiltImages are the tags of the images d builds for arch (Docker's
// server architecture, amd64 or arm64), as Prefetch builds them: each
// image version's node image and the Jupyter image on it, each runtime's
// kernel image, and the Ranger Admin image. pythonFile is the pinned
// Python build's file name for an image version and arch ("" for none).
func (d *Docker) BuiltImages(pythonFile func(version, arch string) string, arch string) []string {
	set := map[string]bool{RangerTag(): true}
	for _, rt := range d.Runtimes {
		if rt.Kernel != nil && rt.Image != "" {
			set[KernelTag(rt.Image, *rt.Kernel)] = true
		}
	}
	for v := range d.Clusters {
		rt, ok := d.clusterRuntime(v)
		if !ok {
			continue
		}
		image := rt.Image
		if rt.Python != nil {
			if f := pythonFile(v, arch); f != "" {
				image = NodeTag(rt.Image, f)
				set[image] = true
			}
		}
		set[JupyterTag(image)] = true
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// Prefetch downloads everything d's runtimes, clusters and ecosystem
// fetch on their first use (the BigQuery connectors, Spark Connect
// servers, the image versions' Python builds, the Cloud Storage
// connector, Apache Pig, IPython) into their caches, and builds the
// images they build (BuiltImages), so `up --offline` finds them all
// (#2696). Lake, the table formats' jars, is the caller's: its pins are
// keyed by component and version there.
func (d *Docker) Prefetch(ctx context.Context) error {
	step := func(what string, err error) error {
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		return nil
	}
	versions := func(m map[string]Runtime) []string {
		var vs []string
		for v := range m {
			vs = append(vs, v)
		}
		sort.Strings(vs)
		return vs
	}
	for _, v := range versions(d.Runtimes) {
		rt := d.Runtimes[v]
		if rt.Connector != nil {
			if _, err := rt.Connector(ctx); err != nil {
				return step("runtime "+v+"'s BigQuery connector", err)
			}
		}
		if rt.ConnectServer != nil {
			if _, err := rt.ConnectServer(ctx); err != nil {
				return step("runtime "+v+"'s Spark Connect server", err)
			}
		}
		if rt.Kernel != nil && rt.Image != "" {
			if _, err := KernelImage(ctx, rt.Image, *rt.Kernel, ""); err != nil {
				return step("runtime "+v+"'s kernel image", err)
			}
		}
	}
	for _, v := range versions(d.Clusters) {
		rt, ok := d.clusterRuntime(v)
		if !ok {
			continue
		}
		if _, err := rt.Connector(ctx); err != nil {
			return step("image version "+v+"'s BigQuery connector", err)
		}
		image := rt.Image
		if rt.Python != nil {
			tag, err := d.nodeImage(ctx, rt.Image, rt.Python)
			if err != nil {
				return step("image version "+v+"'s node image", err)
			}
			image = tag
		}
		if _, err := JupyterImage(ctx, image, ""); err != nil {
			return step("image version "+v+"'s Jupyter image", err)
		}
	}
	if e := d.Ecosystem; e != nil {
		if e.GCS != nil {
			if _, err := e.GCS(ctx); err != nil {
				return step("the Cloud Storage connector", err)
			}
		}
		if e.Pig != nil {
			if _, err := e.Pig(ctx); err != nil {
				return step("Apache Pig", err)
			}
		}
		if _, err := RangerImage(ctx, ""); err != nil {
			return step("the Ranger Admin image", err)
		}
	}
	if d.IPython != nil {
		if _, err := d.IPython(ctx); err != nil {
			return step("IPython", err)
		}
	}
	return nil
}

// DockerArch is Docker's server architecture, as the node image's
// Python build is chosen by.
func DockerArch(ctx context.Context) (string, error) {
	b, err := hostdocker.CommandContext(ctx, "docker", "version", "-f", "{{.Server.Arch}}").Output()
	return strings.TrimSpace(string(b)), err
}

// BuildBases are the images Prefetch's builds start from (#2913): each
// runtime's and image version's Spark image and the Ranger Admin image's
// base; with the tags the builds make (BuiltImages), which one build
// starts another from, they name the build cache those builds make.
func (d *Docker) BuildBases() []string {
	set := map[string]bool{}
	for _, rt := range d.Runtimes {
		if rt.Kernel != nil && rt.Image != "" {
			set[rt.Image] = true
		}
	}
	for v := range d.Clusters {
		if rt, ok := d.clusterRuntime(v); ok {
			set[rt.Image] = true
		}
	}
	for _, b := range dockerfileBases(rangerDockerfile()) {
		set[b] = true
	}
	out := make([]string, 0, len(set))
	for b := range set {
		out = append(out, b)
	}
	sort.Strings(out)
	return out
}

// BuildCacheMounts are the ids of the BuildKit cache mounts Prefetch's
// builds use (the Ranger Admin image's apt and Maven caches), which they
// alone mount (#2913).
func BuildCacheMounts() []string {
	var ids []string
	for _, m := range cacheMountID.FindAllStringSubmatch(rangerDockerfile(), -1) {
		if !slices.Contains(ids, m[1]) {
			ids = append(ids, m[1])
		}
	}
	sort.Strings(ids)
	return ids
}

var cacheMountID = regexp.MustCompile(`--mount=type=cache,id=([A-Za-z0-9._-]+)`)

func rangerDockerfile() string {
	b, _ := rangerFS.ReadFile("ranger/Dockerfile")
	return string(b)
}

// dockerfileBases are the images a Dockerfile's FROM lines name, less
// its own stages.
func dockerfileBases(dockerfile string) []string {
	stages := map[string]bool{}
	var out []string
	for _, l := range strings.Split(dockerfile, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || !strings.EqualFold(f[0], "FROM") {
			continue
		}
		img := f[1]
		for _, x := range f[1:] {
			if !strings.HasPrefix(x, "--") {
				img = x
				break
			}
		}
		if !stages[img] && !strings.Contains(img, "$") {
			out = append(out, img)
		}
		if len(f) >= 4 && strings.EqualFold(f[len(f)-2], "AS") {
			stages[f[len(f)-1]] = true
		}
	}
	return out
}

// BuildSteps are the COPY, ADD and RUN instructions of the Dockerfiles
// Prefetch builds (the node, kernel, Jupyter and Ranger Admin images),
// each on one line, as written (#2913): BuildKit names their build cache
// records after them. The Spark images those builds start from are in
// Docker's image store when they run, so BuildKit records their layers
// without a "pulled from" name; these steps' records, and the layers
// below them, are how the cache those builds made is told apart.
func BuildSteps() []string {
	kernel, _ := kernelFS.ReadFile("kernel/Dockerfile")
	jupyter, _ := jupyterFS.ReadFile("jupyter/Dockerfile")
	var out []string
	for _, df := range []string{string(nodeDockerfile), string(kernel), string(jupyter), rangerDockerfile()} {
		for _, in := range dockerfileInstructions(df) {
			f := strings.Fields(in)
			switch strings.ToUpper(f[0]) {
			case "COPY", "ADD", "RUN":
				if !slices.Contains(out, in) {
					out = append(out, in)
				}
			}
		}
	}
	return out
}

// dockerfileInstructions are a Dockerfile's instructions, one per entry,
// with their line continuations joined and comment lines left out.
func dockerfileInstructions(dockerfile string) []string {
	var out []string
	var cur strings.Builder
	for _, l := range strings.Split(dockerfile, "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "#") || (t == "" && cur.Len() == 0) {
			continue
		}
		if s, ok := strings.CutSuffix(strings.TrimRight(l, " \t\r"), "\\"); ok {
			cur.WriteString(s)
			continue
		}
		cur.WriteString(l)
		if in := strings.TrimSpace(cur.String()); in != "" {
			out = append(out, in)
		}
		cur.Reset()
	}
	if in := strings.TrimSpace(cur.String()); in != "" {
		out = append(out, in)
	}
	return out
}
