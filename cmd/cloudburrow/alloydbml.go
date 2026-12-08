package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// AlloyDB AI's google_ml_integration on the PostgreSQL engine (#2285):
// every PostgreSQL-engine server runs its version's google_ml_integration
// image (components.AlloyDBMLBuild), as every AlloyDB instance can
// CREATE EXTENSION google_ml_integration, and its model calls go to the
// model gateway (alloydb.Server.MLHandler) this process serves to the
// cluster as cloudburrow-host's alloydb-ml.

// alloyDBMLService is the published name of the model gateway.
const alloyDBMLService = "alloydb-ml"

// alloyDBMLToken is the gateway's path prefix: the servers are given it,
// and the gateway answers nothing else. Stable across restarts, so a
// server's arguments do not change from one `up` to the next.
func alloyDBMLToken(cfg config.Config) string {
	h := sha256.Sum256([]byte("alloydb-ml\x00" + postgresAdminPassword(cfg)))
	return hex.EncodeToString(h[:12])
}

// alloyDBMLPortFile keeps the gateway's port, which the servers'
// arguments name, from one `up` to the next.
func alloyDBMLPortFile(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), "alloydb-ml-port")
}

// serveML starts the model gateway on the bind address, at the port it
// had before when it is free, and gives the engine its in-cluster URL.
func (s *alloyDBService) serveML(api *alloydb.Server) error {
	var lis net.Listener
	var err error
	if b, rerr := os.ReadFile(alloyDBMLPortFile(s.cfg)); rerr == nil {
		if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
			lis, err = portrange.Listen("tcp", net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(p)))
		}
	}
	if lis == nil {
		if lis, err = portrange.Listen("tcp", net.JoinHostPort(s.cfg.BindAddress, "0")); err != nil {
			return err
		}
	}
	port := lis.Addr().(*net.TCPAddr).Port
	_ = os.MkdirAll(s.cfg.InstanceDir(), 0o755)
	_ = os.WriteFile(alloyDBMLPortFile(s.cfg), []byte(strconv.Itoa(port)+"\n"), 0o644)
	token := alloyDBMLToken(s.cfg)
	// Bound like every listener, so a rebound or cross-site page reaches
	// it too (#676). The servers' libcurl sends the Host of the URL they
	// are given, cloudburrow-host.<namespace>.svc.cluster.local, which
	// Wrap accepts, and no Origin.
	srv := &http.Server{Handler: hostguard.Wrap(api.MLHandler("/" + token)), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(lis) }()
	s.mlServer, s.mlAddr = srv, lis.Addr().String()
	s.engine.mlGateway = fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/%s", ClusterHostService, s.cfg.Cluster.Namespace,
		servicePort(alloyDBMLService, port), token)
	b := alloydb.MLBackends{LocalAI: s.localAI, BigQuery: s.bigquery}
	if s.secrets != nil {
		b.Secret = func(ctx context.Context, name string) ([]byte, error) {
			return buildSecretAccessor{svc: s.secrets}.AccessSecretVersion(ctx, name)
		}
	}
	api.SetMLBackends(b)
	return nil
}

// MLAddr is the model gateway's bound address, "" when it is not serving.
func (s *alloyDBService) MLAddr() string {
	if s == nil {
		return ""
	}
	return s.mlAddr
}

// mlImage is the google_ml_integration image built for version over
// pgAudit's image or not, "" before one is.
func (e *alloyDBEngine) mlImage(version string, pgaudit bool) string {
	e.pgauditMu.Lock()
	defer e.pgauditMu.Unlock()
	return e.ml[alloyDBMLKey(version, pgaudit)]
}

func alloyDBMLKey(version string, pgaudit bool) string {
	if pgaudit {
		return version + "+pgaudit"
	}
	return version
}

// ensureML builds and loads spec's google_ml_integration image when it
// runs PostgreSQL: once per version (and pgAudit's image of it, which it
// is built over when the server runs that). A build that fails leaves the
// server on its image without the extension, and says why: the instance
// works, and CREATE EXTENSION google_ml_integration answers that it is
// not available.
func (e *alloyDBEngine) ensureML(ctx context.Context, spec alloydb.ServerSpec) {
	if spec.Omni.Accepted() && components.AlloyDBOmniImage(spec.Version) != "" {
		// AlloyDB Omni's image has Google's own extension.
		return
	}
	_, pgaudit := spec.Flags["alloydb.enable_pgaudit"]
	base := e.baseImage(spec.Version)
	if pgaudit {
		base = e.pgauditImage(spec.Version)
	}
	if base == "" {
		return
	}
	key := alloyDBMLKey(spec.Version, pgaudit)
	e.pgauditMu.Lock()
	defer e.pgauditMu.Unlock()
	if e.ml[key] != "" || e.mlFailed[key] {
		return
	}
	build := e.buildML
	if build == nil {
		build = func(ctx context.Context, version, base string) (string, error) {
			return alloyDBMLImage(ctx, e.cfg, version, base)
		}
	}
	img, err := build(ctx, spec.Version, base)
	if err != nil {
		e.logf("AlloyDB: google_ml_integration is not available on %s servers: its image: %v", spec.Version, err)
		if e.mlFailed == nil {
			e.mlFailed = map[string]bool{}
		}
		e.mlFailed[key] = true
		return
	}
	if e.ml == nil {
		e.ml = map[string]string{}
	}
	e.ml[key] = img
}

// alloyDBMLImage builds version's google_ml_integration image over base
// for the cluster's nodes' architecture, labelled for the instance (whose
// stop or delete removes it, #2152), unless it is built, and loads it.
func alloyDBMLImage(ctx context.Context, cfg config.Config, version, base string) (string, error) {
	tag, args, ok := components.AlloyDBMLBuild(version, base)
	if !ok {
		return "", fmt.Errorf("no google_ml_integration image for %s", version)
	}
	loader := &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}}
	// The instance references the image, built or not, so another
	// instance's stop keeps it while this one uses it (#2597).
	if err := dockergc.Reference(ctx, vmDocker, cfg.Name, tag); err != nil {
		arch, err := loader.NodeArchitecture(ctx, cfg.KubeconfigPath())
		if err != nil {
			return "", fmt.Errorf("the cluster's node architecture: %w", err)
		}
		tarball, err := components.AlloyDBMLContext()
		if err != nil {
			return "", err
		}
		build := append(append([]string{"build", "--platform", "linux/" + arch}, dockergc.LabelArgs(cfg.Name)...), "-t", tag)
		for _, a := range args {
			build = append(build, "--build-arg", a)
		}
		cmd := exec.CommandContext(ctx, "docker", append(build, "-")...)
		cmd.Stdin = bytes.NewReader(tarball)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("docker build: %v\n%s", err, tailLines(string(out), 25))
		}
		if err := dockergc.Reference(ctx, vmDocker, cfg.Name, tag); err != nil {
			return "", err
		}
	}
	if err := loader.Load(ctx, tag, cfg.KubeconfigPath()); err != nil {
		return "", err
	}
	return tag, nil
}

// withML runs b, spec's server, from its google_ml_integration image
// with the gateway's settings, when the image is built.
func (e *alloyDBEngine) withML(b components.Backend, spec alloydb.ServerSpec) components.Backend {
	if spec.Omni.Accepted() && b.Image != components.CloudSQLVersionImages[spec.Version] && !strings.HasPrefix(b.Image, images.LocalPrefix) {
		return b
	}
	_, pgaudit := spec.Flags["alloydb.enable_pgaudit"]
	img := e.mlImage(spec.Version, pgaudit)
	if img == "" {
		return b
	}
	return components.WithAlloyDBML(b, img, e.mlGateway, spec.Server, spec.Project, spec.Location, spec.CPUs)
}
