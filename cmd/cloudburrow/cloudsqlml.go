package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// Cloud SQL for PostgreSQL's Vertex AI integration (#2420): an instance
// with settings.enableGoogleMlIntegration runs its version's
// google_ml_integration image (components.CloudSQLMLBuild), and its model
// calls go to a model gateway of AlloyDB's kind (alloydb.NewModelGateway)
// this process serves to the cluster as cloudburrow-host's cloudsql-ml.
// The gateway answers from the local Agent Platform endpoint and never
// calls Google.

// cloudSQLMLService is the published name of Cloud SQL's model gateway.
const cloudSQLMLService = "cloudsql-ml"

// cloudSQLML is Cloud SQL's model gateway and its servers' images.
type cloudSQLML struct {
	cfg  config.Config
	logw io.Writer

	// buildMu serialises image builds; mu guards the rest, never held
	// across a build.
	buildMu sync.Mutex
	mu      sync.Mutex
	// servers are the servers that run the extension, true while
	// cloudsql.enable_google_ml_integration is on: the gateway answers
	// those alone.
	servers map[string]bool
	// accounts are those servers' instances' service accounts, which Cloud
	// SQL calls the Agent Platform as (#3413).
	accounts map[string]string
	// localAI is the local Agent Platform endpoint's address; secrets the
	// instance's Secret Manager (secret_manager authentication). Set by up
	// after the gateway starts; nil serves neither.
	localAI func() string
	secrets *secretsService
	// images is keyed by mlKey: a version's, or one of its older
	// releases' (#2432). An image that could not be had is not
	// remembered: the next start tries again (#3342).
	images map[string]string
	// build makes the image of a version's maintenance version mv ("" for
	// its newest) (cloudSQLMLImage); tests replace it.
	build func(ctx context.Context, version, mv string) (string, error)
	// prebuilt (cloudSQLMLPrebuiltEnv, #3342) makes the instance use each
	// version's newest release's image as tools/cloudsqlmlimages built it,
	// never building it; there reports whether such an image is in this
	// machine's Docker and load loads it into the cluster (nil: Docker
	// and the cluster's; tests replace them).
	prebuilt bool
	there    func(ctx context.Context, tag string) error
	load     func(ctx context.Context, tag string) error

	srv  *http.Server
	addr string
	url  string
}

// sqlML is the instance's Cloud SQL model gateway, nil before
// newSQLAdminServer starts it or when it could not.
var sqlML *cloudSQLML

func cloudSQLMLToken(cfg config.Config) string {
	h := sha256.Sum256([]byte("cloudsql-ml\x00" + postgresAdminPassword(cfg)))
	return hex.EncodeToString(h[:12])
}

// startCloudSQLML serves the gateway on the bind address, at the port it
// had before when it is free, so a server's arguments do not change from
// one `up` to the next.
func startCloudSQLML(cfg config.Config, logw io.Writer) (*cloudSQLML, error) {
	g := &cloudSQLML{cfg: cfg, logw: logw, servers: map[string]bool{}, accounts: map[string]string{}, images: map[string]string{}, prebuilt: cloudSQLMLPrebuiltFromEnv()}
	portFile := filepath.Join(cfg.InstanceDir(), "cloudsql-ml-port")
	var lis net.Listener
	if b, err := os.ReadFile(portFile); err == nil {
		if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
			lis, _ = portrange.Listen("tcp", net.JoinHostPort(cfg.BindAddress, strconv.Itoa(p)))
		}
	}
	if lis == nil {
		var err error
		if lis, err = portrange.Listen("tcp", net.JoinHostPort(cfg.BindAddress, "0")); err != nil {
			return nil, err
		}
	}
	port := lis.Addr().(*net.TCPAddr).Port
	_ = os.MkdirAll(cfg.InstanceDir(), 0o755)
	_ = os.WriteFile(portFile, []byte(strconv.Itoa(port)+"\n"), 0o644)
	token := cloudSQLMLToken(cfg)
	b := alloydb.MLBackends{
		LocalAI: func() string {
			g.mu.Lock()
			f := g.localAI
			g.mu.Unlock()
			if f == nil {
				return ""
			}
			return f()
		},
		Secret: func(ctx context.Context, name string) ([]byte, error) {
			g.mu.Lock()
			svc := g.secrets
			g.mu.Unlock()
			if svc == nil {
				return nil, errors.New("Secret Manager is not served by this instance")
			}
			return buildSecretAccessor{svc: svc}.AccessSecretVersion(ctx, name)
		},
		AgentToken: func(server string) string { return serviceAgents.token(g.account(server)) },
	}
	gw := alloydb.NewModelGateway("/"+token, b, g.known)
	// MySQL's functions' route (#2428), over the gateway's own calls.
	h := http.NewServeMux()
	h.Handle("POST /"+token+"/mysql", mysqlMLHandler("/"+token, gw, g.known))
	h.Handle("/", gw)
	g.srv = &http.Server{Handler: hostguard.Wrap(h), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = g.srv.Serve(lis) }()
	g.addr = lis.Addr().String()
	g.url = fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/%s", ClusterHostService, cfg.Cluster.Namespace,
		servicePort(cloudSQLMLService, port), token)
	return g, nil
}

// SetBackends gives the gateway the local Agent Platform endpoint and
// Secret Manager.
func (g *cloudSQLML) SetBackends(localAI func() string, secrets *secretsService) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.localAI, g.secrets = localAI, secrets
	g.mu.Unlock()
}

// Addr is the gateway's bound address, "" when it is not serving.
func (g *cloudSQLML) Addr() string {
	if g == nil {
		return ""
	}
	return g.addr
}

// Close stops the gateway.
func (g *cloudSQLML) Close() {
	if g != nil && g.srv != nil {
		_ = g.srv.Close()
	}
}

// account is the service account of server's instance, "" for a server the
// gateway does not answer.
func (g *cloudSQLML) account(server string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.servers[server] {
		return ""
	}
	return g.accounts[server]
}

func (g *cloudSQLML) known(server string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.servers[server]
}

// ensure builds and loads spec's image when spec runs it (wants), once
// per version: every PostgreSQL 12+ server (#2556) and every MySQL
// 8.0.36+ server (#2732), with the setting or without, whose image is
// used already built when the instance finds it in Docker.
//
// Google's extensions page lists google_ml_integration on every PostgreSQL
// 12+ instance, and mysql.ml_embedding and mysql.ml_predict_row are on
// every MySQL 8.0.36+ one (#2429, #2454),
// so a server never starts without them: an image that cannot be had
// fails the server's start, and the operation that started it, with a
// status that says why (#3342). Until #3342 a failed build was only
// logged and the server started on its image without the extension,
// whose CREATE EXTENSION then answered "not available", naming no cause.
// With g.prebuilt (cloudSQLMLPrebuiltEnv) a version's newest release's
// image is never built: it must be in this machine's Docker already, as
// CI's Cloud SQL parts load it from the cloudsql-ml-images job's
// artifacts (tools/cloudsqlmlimages), and one not there is
// FAILED_PRECONDITION naming the variable. Otherwise (and for an older
// release's image, #2432, which CI does not build ahead) a build that
// fails is UNAVAILABLE with the build's output, and the next start
// builds again.
func (g *cloudSQLML) ensure(ctx context.Context, spec sqladmin.Spec) error {
	if g == nil || !g.wants(spec) {
		return nil
	}
	g.buildMu.Lock()
	defer g.buildMu.Unlock()
	v, mv := spec.DatabaseVersion, mlRelease(spec)
	key := mlKey(spec)
	g.mu.Lock()
	done := g.images[key] != ""
	g.mu.Unlock()
	if done {
		return nil
	}
	what := "google_ml_integration"
	if spec.MySQL() {
		what = "the Agent Platform integration (mysql.ml_embedding, mysql.ml_predict_row)"
	}
	var img string
	var err error
	prebuilt := g.prebuilt && mv == ""
	if prebuilt {
		img, err = g.prebuiltImage(ctx, v)
	} else {
		build := g.build
		if build == nil {
			build = func(ctx context.Context, version, mv string) (string, error) {
				return cloudSQLMLImage(ctx, g.cfg, version, mv)
			}
		}
		img, err = build(ctx, v, mv)
	}
	if err != nil {
		if g.logw != nil {
			fmt.Fprintf(g.logw, "cloudsql: %s: the image of %s: %v\n", what, v, err)
		}
		if prebuilt {
			return sqladmin.Errorf(http.StatusPreconditionFailed, "%s: the image of %s: %v", what, v, err)
		}
		// Not remembered: the next start builds it again, as one cut off
		// with the call that started it (an operation's deadline, #2545)
		// always was.
		return sqladmin.Errorf(http.StatusServiceUnavailable,
			"%s: the image of %s could not be built (the next start builds it again): %v", what, v, err)
	}
	g.mu.Lock()
	g.images[key] = img
	g.mu.Unlock()
	return nil
}

// prebuiltImage is version's newest release's image, as
// tools/cloudsqlmlimages builds it, when it is in this machine's Docker,
// loaded into the cluster; an image not there is an error naming
// cloudSQLMLPrebuiltEnv, never a build (#3342).
func (g *cloudSQLML) prebuiltImage(ctx context.Context, version string) (string, error) {
	tag, _, _, ok := cloudSQLMLBuildOf(version, "")
	if !ok {
		return "", fmt.Errorf("no Agent Platform integration image for %s", version)
	}
	there := g.there
	if there == nil {
		there = func(ctx context.Context, tag string) error {
			err := dockergc.Reference(ctx, vmDocker, g.cfg.Name, tag)
			if errors.Is(err, dockergc.ErrNoImage) {
				return cloudSQLMLNotPrebuilt(tag)
			}
			return err
		}
	}
	if err := there(ctx, tag); err != nil {
		return "", err
	}
	load := g.load
	if load == nil {
		load = func(ctx context.Context, tag string) error {
			loader := &images.Loader{ClusterName: g.cfg.ClusterName(), Runner: images.ExecRunner{}}
			return loader.Load(ctx, tag, g.cfg.KubeconfigPath())
		}
	}
	if err := load(ctx, tag); err != nil {
		return "", fmt.Errorf("loading %s into the cluster: %w", tag, err)
	}
	return tag, nil
}

// cloudSQLMLPrebuiltEnv, set to anything but "" or "0", makes an instance
// use the Cloud SQL ML images (each version's newest release's) already
// in this machine's Docker and never build one: a server whose image is
// not there fails its start with FAILED_PRECONDITION naming the variable
// (#3342). CI's Cloud SQL parts set it when they load the cloudsql-ml-images
// job's images (.github/actions/load-cloudsql-ml-images), so no part
// fetches the images' packages and compiles them at test time.
const cloudSQLMLPrebuiltEnv = "CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES"

// cloudSQLMLPrebuiltFromEnv reports whether cloudSQLMLPrebuiltEnv is set.
func cloudSQLMLPrebuiltFromEnv() bool {
	v := strings.TrimSpace(os.Getenv(cloudSQLMLPrebuiltEnv))
	return v != "" && v != "0"
}

// cloudSQLMLNotPrebuilt is the error for tag, a prebuilt image not in
// this machine's Docker.
func cloudSQLMLNotPrebuilt(tag string) error {
	return fmt.Errorf("%s is not in this machine's Docker, and %s is set, so it is not built: load it first "+
		"(CI's Cloud SQL parts load the versions scripts/compat-shards.sh's compat_part_cloudsql_majors names for their tests)",
		tag, cloudSQLMLPrebuiltEnv)
}

// with runs b, spec's server, from its google_ml_integration image with
// the gateway's settings, when spec has the integration and the image is
// built; the gateway then answers the server.
func (g *cloudSQLML) with(b components.Backend, spec sqladmin.Spec) components.Backend {
	if g == nil || !g.wants(spec) {
		return b
	}
	if g.pgOff(spec) {
		// PostgreSQL without the setting (#2429): the extension stays,
		// its calls refused for want of the gateway.
		g.mu.Lock()
		img := g.images[mlKey(spec)]
		g.servers[spec.ServerName()] = false
		g.mu.Unlock()
		if img == "" {
			return b
		}
		return components.WithCloudSQLMLOff(b, img)
	}
	if !spec.GoogleMLIntegration() {
		// Vector search alone (#2453), or neither (#2454): the image,
		// with its vector functions as cloudsql_vector says and the ML
		// functions, and no model gateway.
		g.mu.Lock()
		img := g.images[mlKey(spec)]
		g.servers[spec.ServerName()] = false
		g.mu.Unlock()
		if img == "" {
			return b
		}
		return withVectorIterative(components.WithCloudSQLMySQLVector(b, img, spec.VectorOn(), spec.VectorMaxMemSize()), spec)
	}
	g.mu.Lock()
	img := g.images[mlKey(spec)]
	// The gateway answers a server only while its flag is on, so a
	// session that sets the placeholder itself is still refused.
	g.servers[spec.ServerName()] = img != "" && spec.MLIntegrationOn()
	if g.accounts == nil {
		g.accounts = map[string]string{}
	}
	g.accounts[spec.ServerName()] = sqladmin.InstanceServiceAccount(spec.Project, spec.Name)
	g.mu.Unlock()
	if img == "" {
		return b
	}
	if spec.MySQL() {
		// MySQL's functions (#2428), and its vector functions (#2453).
		b = components.WithCloudSQLMySQLML(b, img, g.url, spec.ServerName(), spec.Project, spec.MLRegion())
		return withVectorIterative(components.WithCloudSQLMySQLVector(b, img, spec.VectorOn(), spec.VectorMaxMemSize()), spec)
	}
	return components.WithCloudSQLML(b, img, g.url, spec.ServerName(), spec.Project, spec.MLRegion())
}

// mlRelease is the maintenance version whose image spec's server runs
// with the integration: "" for the version's newest release (the image
// CloudSQLMLBuild builds, and CI prebuilds), else spec's older release
// (#2432), whose server keeps its own minor version.
func mlRelease(spec sqladmin.Spec) string {
	mv := spec.MaintenanceVersion
	if mv == "" || components.CloudSQLMaintenanceImage(spec.DatabaseVersion, mv) == "" ||
		mv == components.CloudSQLLatestMaintenance(spec.DatabaseVersion) {
		return ""
	}
	return mv
}

// mlKey is spec's image's key in images: its version, with
// its release when that is an older one (mlRelease).
func mlKey(spec sqladmin.Spec) string {
	if mv := mlRelease(spec); mv != "" {
		return spec.DatabaseVersion + "@" + mv
	}
	return spec.DatabaseVersion
}

// cloudSQLMLImage builds the image of version's maintenance version mv
// ("" for its newest) for the cluster's nodes' architecture, labelled for
// the instance (whose stop or delete removes it, #2152), unless it is
// built, and loads it.
func cloudSQLMLImage(ctx context.Context, cfg config.Config, version, mv string) (string, error) {
	tag, args, buildContext, ok := cloudSQLMLBuildOf(version, mv)
	if !ok {
		return "", fmt.Errorf("no Agent Platform integration image for %s", version)
	}
	loader := &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}}
	// The instance references the image, built or not, so another
	// instance's stop keeps it while this one uses it (#2597).
	if err := dockergc.Reference(ctx, vmDocker, cfg.Name, tag); err != nil {
		arch, err := loader.NodeArchitecture(ctx, cfg.KubeconfigPath())
		if err != nil {
			return "", fmt.Errorf("the cluster's node architecture: %w", err)
		}
		tarball, err := buildContext()
		if err != nil {
			return "", err
		}
		build := append(append([]string{"build", "--platform", "linux/" + arch}, dockergc.LabelArgs(cfg.Name)...), "-t", tag)
		for _, a := range args {
			build = append(build, "--build-arg", a)
		}
		cmd := hostdocker.CommandContext(ctx, "docker", append(build, "-")...)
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

// cloudSQLMLBuildOf is the tag, build arguments and build context of the
// image of version's maintenance version mv ("" for its newest):
// PostgreSQL's google_ml_integration image, or MySQL's (#2428).
func cloudSQLMLBuildOf(version, mv string) (tag string, args []string, buildContext func() ([]byte, error), ok bool) {
	if tag, args, ok = components.CloudSQLMLBuildRelease(version, mv); ok {
		return tag, args, components.CloudSQLMLContext, true
	}
	if tag, args, ok = components.CloudSQLMySQLMLBuildRelease(version, mv); ok {
		return tag, args, components.CloudSQLMySQLMLContext, true
	}
	return "", nil, nil, false
}

// wants reports whether spec's server runs the integration's image: with
// settings.enableGoogleMlIntegration, or, on MySQL, with cloudsql_vector
// on (#2453), whose functions the same image has.
func (g *cloudSQLML) wants(spec sqladmin.Spec) bool {
	return spec.GoogleMLIntegration() || spec.VectorOn() || g.pgOff(spec) || g.mysqlOff(spec)
}

// mysqlOff reports whether spec is a MySQL 8.0.36+ server without
// settings.enableGoogleMlIntegration (#2454): Google's troubleshooting
// table answers its calls "Failed to connect to remote host: Connection
// refused." (re-read 2026-12-12), so mysql.ml_embedding and
// mysql.ml_predict_row are there without the setting, and stay once it
// is turned off. Such a server runs the image, without the gateway,
// built for it when this instance has not built its version's yet
// (#2732), as pgOff's does.
func (g *cloudSQLML) mysqlOff(spec sqladmin.Spec) bool {
	return spec.MySQLMLVersion() && !spec.GoogleMLIntegration() && !spec.VectorOn()
}

// pgOff reports whether spec is a PostgreSQL server of a version with
// google_ml_integration (12 and later) without
// settings.enableGoogleMlIntegration (#2429): Google's extensions page
// lists the extension there with no condition (re-read 2026-12-05), so
// such a server runs the image too (#2556), built for it when this
// instance has not built its version's yet.
func (g *cloudSQLML) pgOff(spec sqladmin.Spec) bool {
	if spec.GoogleMLIntegration() || spec.MySQL() {
		return false
	}
	_, _, ok := components.CloudSQLMLBuild(spec.DatabaseVersion)
	return ok
}

// withVectorIterative passes spec's iterative-filtering flags (#2464) to
// b's vector plugin.
func withVectorIterative(b components.Backend, spec sqladmin.Spec) components.Backend {
	on, n := spec.VectorIterative()
	return components.WithCloudSQLMySQLVectorIterative(b, on, n)
}
