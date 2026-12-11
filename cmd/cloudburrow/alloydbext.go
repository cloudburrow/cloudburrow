package main

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// AlloyDB's extensions on the PostgreSQL engine (#2302): every
// PostgreSQL-engine server runs its version's extensions image
// (components.AlloyDBExtBuild), with pg_hint_plan, pg_cron, pglogical,
// vector, pg_textsearch (17 and 18) and pgcrypto at Google's versions, and
// PostGIS and pgRouting built over that (components.AlloyDBPostGISBuild,
// #2310), and plv8 and rdkit over that (components.AlloyDBPLV8RDKitBuild,
// #2315), as every AlloyDB instance has them; pgAudit's and
// google_ml_integration's images are built over it.

// extImage is the extensions image built for version, "" before one is
// or when its build failed.
func (e *alloyDBEngine) extImage(version string) string {
	e.extMu.Lock()
	defer e.extMu.Unlock()
	return e.ext[version]
}

// baseImage is the image version's pgAudit and google_ml_integration
// images are built over: its extensions image, or the version's own
// before that is built.
func (e *alloyDBEngine) baseImage(version string) string {
	if img := e.extImage(version); img != "" {
		return img
	}
	return components.CloudSQLVersionImages[version]
}

// ensureExt builds spec's extensions image when it runs PostgreSQL, its
// PostGIS image over that and its plv8 and rdkit image over that (#2315),
// and loads the last of them built into the cluster: once per version. A
// build that fails leaves the server on the image before it, which is
// loaded instead, as is that image when the last one's load fails; an
// extensions build that fails leaves it on its version's image. Each says
// why: the instance works, and CREATE EXTENSION of the missing extensions
// answers that they are not available. It is not retried until the next
// `up`.
func (e *alloyDBEngine) ensureExt(ctx context.Context, spec alloydb.ServerSpec) {
	if spec.Omni.Accepted() && components.AlloyDBOmniImage(spec.Version) != "" {
		// AlloyDB Omni's image has Google's own extensions.
		return
	}
	if _, _, ok := components.AlloyDBExtBuild(spec.Version); !ok {
		return
	}
	e.extMu.Lock()
	defer e.extMu.Unlock()
	if e.ext[spec.Version] != "" || e.extFailed[spec.Version] {
		return
	}
	build := e.buildExt
	if build == nil {
		build = func(ctx context.Context, version string) (string, error) {
			return alloyDBExtImage(ctx, e.cfg, version)
		}
	}
	failed := func() {
		if e.extFailed == nil {
			e.extFailed = map[string]bool{}
		}
		e.extFailed[spec.Version] = true
	}
	img, err := build(ctx, spec.Version)
	if err != nil {
		e.logf("AlloyDB: %s servers run without pg_hint_plan, pg_cron, pglogical, vector, pg_textsearch, PostGIS, pgRouting, plv8 and rdkit: their image: %v", spec.Version, err)
		failed()
		return
	}
	// The images to load, the last built first: plv8 and rdkit's (#2315)
	// over PostGIS's (#2310) over the extensions image.
	images := []string{img}
	buildGIS := e.buildPostGIS
	if buildGIS == nil {
		buildGIS = func(ctx context.Context, version, base string) (string, error) {
			return alloyDBPostGISImage(ctx, e.cfg, version, base)
		}
	}
	if gis, err := buildGIS(ctx, spec.Version, img); err == nil {
		images = append([]string{gis}, images...)
		buildChem := e.buildPLV8RDKit
		if buildChem == nil {
			buildChem = func(ctx context.Context, version, base string) (string, error) {
				return alloyDBPLV8RDKitImage(ctx, e.cfg, version, base)
			}
		}
		if chem, err := buildChem(ctx, spec.Version, gis); err == nil {
			images = append([]string{chem}, images...)
		} else {
			e.logf("AlloyDB: %s servers run without plv8 and rdkit: their image: %v", spec.Version, err)
		}
	} else {
		e.logf("AlloyDB: %s servers run without PostGIS, pgRouting, plv8 and rdkit: their image: %v", spec.Version, err)
	}
	load := e.loadImage
	if load == nil {
		load = func(ctx context.Context, tag string) error { return alloyDBLoad(ctx, e.cfg, tag) }
	}
	img = ""
	for _, tag := range images {
		if err := load(ctx, tag); err != nil {
			e.logf("AlloyDB: %s servers cannot run %s: loading it into the cluster: %v", spec.Version, tag, err)
			continue
		}
		img = tag
		break
	}
	if img == "" {
		failed()
		return
	}
	if e.ext == nil {
		e.ext = map[string]string{}
	}
	e.ext[spec.Version] = img
}

// alloyDBExtImage builds version's extensions image for the cluster's
// nodes' architecture, labelled for the instance (whose stop or delete
// removes it, #2152), unless it is built. ensureExt loads the image the
// servers run: its PostGIS image's, or this.
func alloyDBExtImage(ctx context.Context, cfg config.Config, version string) (string, error) {
	tag, args, ok := components.AlloyDBExtBuild(version)
	if !ok {
		return "", fmt.Errorf("no extensions image for %s", version)
	}
	return tag, alloyDBBuild(ctx, cfg, tag, args, components.AlloyDBExtDockerfile)
}

// alloyDBBuild builds tag from dockerfile with args for the cluster's
// nodes' architecture, labelled for the instance, unless it is built.
func alloyDBBuild(ctx context.Context, cfg config.Config, tag string, args []string, dockerfile string) error {
	if alloyDBBuilt(ctx, cfg, tag) {
		return nil
	}
	return alloyDBBuildAlways(ctx, cfg, tag, args, dockerfile)
}

// alloyDBBuilt reports whether tag is an image in this machine's Docker,
// which the instance then references: another instance's stop keeps it
// while this one uses it (#2597).
func alloyDBBuilt(ctx context.Context, cfg config.Config, tag string) bool {
	return dockergc.Reference(ctx, vmDocker, cfg.Name, tag) == nil
}

// alloyDBBuildAlways builds tag as alloyDBBuild does, whether or not it is
// built.
func alloyDBBuildAlways(ctx context.Context, cfg config.Config, tag string, args []string, dockerfile string) error {
	loader := &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}}
	arch, err := loader.NodeArchitecture(ctx, cfg.KubeconfigPath())
	if err != nil {
		return fmt.Errorf("the cluster's node architecture: %w", err)
	}
	build := append(append([]string{"build", "--platform", "linux/" + arch}, dockergc.LabelArgs(cfg.Name)...), "-t", tag)
	for _, a := range args {
		build = append(build, "--build-arg", a)
	}
	cmd := exec.CommandContext(ctx, "docker", append(build, "-")...)
	cmd.Stdin = strings.NewReader(dockerfile)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker build: %v\n%s", err, tailLines(string(out), 25))
	}
	return dockergc.Reference(ctx, vmDocker, cfg.Name, tag)
}

// alloyDBLoad loads tag into the cluster.
func alloyDBLoad(ctx context.Context, cfg config.Config, tag string) error {
	loader := &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}}
	return loader.Load(ctx, tag, cfg.KubeconfigPath())
}

// alloyDBPostGISImage builds version's PostGIS image over base, its
// extensions image, labelled for the instance as that is, unless it is
// built. ensureExt loads it, or the image built over it.
func alloyDBPostGISImage(ctx context.Context, cfg config.Config, version, base string) (string, error) {
	tag, args, ok := components.AlloyDBPostGISBuild(version, base)
	if !ok {
		return "", fmt.Errorf("no PostGIS image for %s", version)
	}
	return tag, alloyDBBuild(ctx, cfg, tag, args, components.AlloyDBPostGISDockerfile)
}

// alloyDBPLV8RDKitImage builds version's plv8 and rdkit image over base,
// its PostGIS image, labelled for the instance as that is, unless it is
// built (#2315), after RDKit's libraries' image it is built with. An image
// built ahead (tools/alloydbimages, which CI's AlloyDB parts load without
// the libraries' image) is used as it is. ensureExt loads it.
func alloyDBPLV8RDKitImage(ctx context.Context, cfg config.Config, version, base string) (string, error) {
	rdkit, _ := components.AlloyDBRDKitBuild("")
	tag, args, ok := components.AlloyDBPLV8RDKitBuild(version, base, rdkit)
	if !ok {
		return "", fmt.Errorf("no plv8 and rdkit image for %s", version)
	}
	if alloyDBBuilt(ctx, cfg, tag) {
		return tag, nil
	}
	if _, err := alloyDBRDKitImage(ctx, cfg); err != nil {
		return "", fmt.Errorf("RDKit's libraries: %w", err)
	}
	return tag, alloyDBBuild(ctx, cfg, tag, args, components.AlloyDBPLV8RDKitDockerfile)
}

// alloyDBRDKitImage builds RDKit's libraries' image, the same for every
// version, unless it is built (components.AlloyDBRDKitBuild): its build
// step to the end, continuing a step image already here (one CI's steps
// left), and the libraries' image from it. The first build takes about
// 5.5 minutes on an M-series Mac.
func alloyDBRDKitImage(ctx context.Context, cfg config.Config) (string, error) {
	lib, _ := components.AlloyDBRDKitBuild("")
	if alloyDBBuilt(ctx, cfg, lib) {
		return lib, nil
	}
	step, _ := components.AlloyDBRDKitStepBuild("", 0)
	from := ""
	if alloyDBBuilt(ctx, cfg, step) {
		from = step
	}
	_, args := components.AlloyDBRDKitStepBuild(from, 0)
	if err := alloyDBBuildAlways(ctx, cfg, step, args, components.AlloyDBRDKitStepDockerfile); err != nil {
		return "", err
	}
	_, args = components.AlloyDBRDKitBuild(step)
	return lib, alloyDBBuild(ctx, cfg, lib, args, components.AlloyDBRDKitDockerfile)
}

// withExt runs b, spec's PostgreSQL-engine server, from its extensions
// image with the libraries its flags load, when the image is built. A
// server on Omni's image is left as it is.
func (e *alloyDBEngine) withExt(b components.Backend, spec alloydb.ServerSpec, flags []components.SQLInstanceFlag) components.Backend {
	if b.Image != components.CloudSQLVersionImages[spec.Version] {
		return b
	}
	img := e.extImage(spec.Version)
	if img == "" {
		return b
	}
	return components.WithAlloyDBExtensions(b, img, spec.Version, flags)
}
