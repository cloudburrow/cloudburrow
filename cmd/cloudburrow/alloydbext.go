package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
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
//
// With e.prebuilt (alloyDBPrebuiltEnv, #2621) nothing is built and nothing
// falls back: each of the three images must be in this machine's Docker
// already, and one that is not, or a load that fails, is an error, which
// fails the server's start (and the operation that started it) rather
// than leave the server on an image without the extensions.
func (e *alloyDBEngine) ensureExt(ctx context.Context, spec alloydb.ServerSpec) error {
	if spec.Omni.Accepted() && components.AlloyDBOmniImage(spec.Version) != "" {
		// AlloyDB Omni's image has Google's own extensions.
		return nil
	}
	if _, _, ok := components.AlloyDBExtBuild(spec.Version); !ok {
		return nil
	}
	e.extMu.Lock()
	defer e.extMu.Unlock()
	if e.ext[spec.Version] != "" || e.extFailed[spec.Version] {
		return nil
	}
	build := e.buildExt
	if build == nil {
		build = func(ctx context.Context, version string) (string, error) {
			if e.prebuilt {
				tag, _, _ := components.AlloyDBExtBuild(version)
				return tag, alloyDBPrebuilt(ctx, e.cfg, tag)
			}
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
		if e.prebuilt {
			return fmt.Errorf("AlloyDB: %s servers: their extensions image: %w", spec.Version, err)
		}
		e.logf("AlloyDB: %s servers run without pg_hint_plan, pg_cron, pglogical, vector, pg_textsearch, PostGIS, pgRouting, plv8 and rdkit: their image: %v", spec.Version, err)
		failed()
		return nil
	}
	// The images to load, the last built first: plv8 and rdkit's (#2315)
	// over PostGIS's (#2310) over the extensions image.
	images := []string{img}
	buildGIS := e.buildPostGIS
	if buildGIS == nil {
		buildGIS = func(ctx context.Context, version, base string) (string, error) {
			if e.prebuilt {
				tag, _, _ := components.AlloyDBPostGISBuild(version, base)
				return tag, alloyDBPrebuilt(ctx, e.cfg, tag)
			}
			return alloyDBPostGISImage(ctx, e.cfg, version, base)
		}
	}
	if gis, err := buildGIS(ctx, spec.Version, img); err == nil {
		images = append([]string{gis}, images...)
		buildChem := e.buildPLV8RDKit
		if buildChem == nil {
			buildChem = func(ctx context.Context, version, base string) (string, error) {
				if e.prebuilt {
					rdkit, _ := components.AlloyDBRDKitBuild("")
					tag, _, _ := components.AlloyDBPLV8RDKitBuild(version, base, rdkit)
					return tag, alloyDBPrebuilt(ctx, e.cfg, tag)
				}
				return alloyDBPLV8RDKitImage(ctx, e.cfg, version, base)
			}
		}
		if chem, err := buildChem(ctx, spec.Version, gis); err == nil {
			images = append([]string{chem}, images...)
		} else if e.prebuilt {
			return fmt.Errorf("AlloyDB: %s servers: their plv8 and rdkit image: %w", spec.Version, err)
		} else {
			e.logf("AlloyDB: %s servers run without plv8 and rdkit: their image: %v", spec.Version, err)
		}
	} else if e.prebuilt {
		return fmt.Errorf("AlloyDB: %s servers: their PostGIS image: %w", spec.Version, err)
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
			if e.prebuilt {
				return fmt.Errorf("AlloyDB: %s servers cannot run %s: loading it into the cluster: %w", spec.Version, tag, err)
			}
			e.logf("AlloyDB: %s servers cannot run %s: loading it into the cluster: %v", spec.Version, tag, err)
			continue
		}
		img = tag
		break
	}
	if img == "" {
		failed()
		return nil
	}
	if e.ext == nil {
		e.ext = map[string]string{}
	}
	e.ext[spec.Version] = img
	return nil
}

// alloyDBPrebuiltEnv, set to anything but "" or "0", makes an instance
// use AlloyDB's server images (the extensions, PostGIS, and plv8 and rdkit
// images of each version) only as they are in this machine's Docker:
// never build one, and fail a server's start when its version's are not
// there rather than start it on the version's plain PostgreSQL image
// (#2621). CI's AlloyDB parts set it after loading the versions their
// tests start servers of (.github/actions/load-alloydb-images,
// test/alloydb-versions.tsv): a build would take a part past its 15
// minutes, and a fallback would pass a test on the wrong image.
const alloyDBPrebuiltEnv = "CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES"

// alloyDBPrebuiltFromEnv reports whether alloyDBPrebuiltEnv is set.
func alloyDBPrebuiltFromEnv() bool {
	v := strings.TrimSpace(os.Getenv(alloyDBPrebuiltEnv))
	return v != "" && v != "0"
}

// alloyDBPrebuilt is nil when tag is an image in this machine's Docker,
// and otherwise the error an instance with alloyDBPrebuiltEnv set fails a
// server's start with.
func alloyDBPrebuilt(ctx context.Context, cfg config.Config, tag string) error {
	if tag == "" {
		return fmt.Errorf("no image for this version")
	}
	if alloyDBBuilt(ctx, cfg, tag) {
		return nil
	}
	return alloyDBNotPrebuilt(tag)
}

// alloyDBNotPrebuilt is alloyDBPrebuilt's error for tag, an image not in
// this machine's Docker.
func alloyDBNotPrebuilt(tag string) error {
	return fmt.Errorf("%s is not in this machine's Docker, and %s is set, so it is not built: load it first "+
		"(CI's AlloyDB parts load the versions test/alloydb-versions.tsv lists for their tests)", tag, alloyDBPrebuiltEnv)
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
	cmd := hostdocker.CommandContext(ctx, "docker", append(build, "-")...)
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
