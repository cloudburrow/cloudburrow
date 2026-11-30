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
// vector, pg_textsearch (17 and 18) and pgcrypto at Google's versions, as
// every AlloyDB instance has them; pgAudit's and google_ml_integration's
// images are built over it.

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

// ensureExt builds and loads spec's extensions image when it runs
// PostgreSQL: once per version. A build that fails leaves the server on
// its version's image, and says why: the instance works, and CREATE
// EXTENSION of the image's extensions answers that they are not
// available. It is not retried until the next `up`.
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
	img, err := build(ctx, spec.Version)
	if err != nil {
		e.logf("AlloyDB: %s servers run without pg_hint_plan, pg_cron, pglogical, vector and pg_textsearch: their image: %v", spec.Version, err)
		if e.extFailed == nil {
			e.extFailed = map[string]bool{}
		}
		e.extFailed[spec.Version] = true
		return
	}
	if e.ext == nil {
		e.ext = map[string]string{}
	}
	e.ext[spec.Version] = img
}

// alloyDBExtImage builds version's extensions image for the cluster's
// nodes' architecture, labelled for the instance (whose stop or delete
// removes it, #2152), unless it is built, and loads it into the cluster.
func alloyDBExtImage(ctx context.Context, cfg config.Config, version string) (string, error) {
	tag, args, ok := components.AlloyDBExtBuild(version)
	if !ok {
		return "", fmt.Errorf("no extensions image for %s", version)
	}
	loader := &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}}
	if err := exec.CommandContext(ctx, "docker", "image", "inspect", tag).Run(); err != nil {
		arch, err := loader.NodeArchitecture(ctx, cfg.KubeconfigPath())
		if err != nil {
			return "", fmt.Errorf("the cluster's node architecture: %w", err)
		}
		build := append(append([]string{"build", "--platform", "linux/" + arch}, dockergc.LabelArgs(cfg.Name)...), "-t", tag)
		for _, a := range args {
			build = append(build, "--build-arg", a)
		}
		cmd := exec.CommandContext(ctx, "docker", append(build, "-")...)
		cmd.Stdin = strings.NewReader(components.AlloyDBExtDockerfile)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("docker build: %v\n%s", err, tailLines(string(out), 25))
		}
	}
	if err := loader.Load(ctx, tag, cfg.KubeconfigPath()); err != nil {
		return "", err
	}
	return tag, nil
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
