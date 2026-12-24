package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/buildpacks"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/internal/service/storage"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// storageSourceFetcher reads SubmitBuild's source archive from this
// instance's Cloud Storage through its JSON API, as any client would.
type storageSourceFetcher struct {
	cfg    config.Config
	client *http.Client
	// addr is the storage tunnel's bound host address, read at each fetch:
	// with an OS-assigned port (--port-storage 0) the configured port is 0
	// and only the tunnel knows the real one.
	addr func() string
}

func (f storageSourceFetcher) base() string {
	if f.addr != nil {
		if a := f.addr(); a != "" {
			return hostURL(a)
		}
	}
	host := f.cfg.BindAddress
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(f.cfg.Endpoints.Storage))
}

func (f storageSourceFetcher) Fetch(ctx context.Context, bucket, object string, generation int64) (io.ReadCloser, error) {
	rc, _, err := f.fetch(ctx, bucket, object, generation)
	return rc, err
}

// fetchTyped reads an object's current generation with its content type.
func (f storageSourceFetcher) fetchTyped(ctx context.Context, bucket, object string) (io.ReadCloser, string, error) {
	return f.fetch(ctx, bucket, object, 0)
}

func (f storageSourceFetcher) fetch(ctx context.Context, bucket, object string, generation int64) (io.ReadCloser, string, error) {
	u := f.base() + "/storage/v1/b/" + url.PathEscape(bucket) + "/o/" + url.PathEscape(object) + "?alt=media"
	if generation != 0 {
		u += "&generation=" + strconv.FormatInt(generation, 10)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", apierror.InvalidArgument("storage_source: %v", err)
	}
	resp, err := f.client.Do(withOwner(req))
	if err != nil {
		return nil, "", apierror.FailedPrecondition("read gs://%s/%s from this instance's Cloud Storage: %v", bucket, object, err)
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		return resp.Body, resp.Header.Get("Content-Type"), nil
	case resp.StatusCode == http.StatusNotFound:
		resp.Body.Close()
		return nil, "", apierror.NotFound("storage_source gs://%s/%s not found", bucket, object)
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, "", apierror.FailedPrecondition("read gs://%s/%s: HTTP %d %s", bucket, object, resp.StatusCode, strings.TrimSpace(string(b)))
	}
}

// Put writes a Cloud Build log to this instance's Cloud Storage (#1347).
// With create, a missing bucket is made first in project. The build's
// default logs bucket, {number}.cloudbuild-logs.googleusercontent.com,
// which Google owns, is written through the server's Cloud Build path
// (#1430): no user may create that name or write to it.
func (f storageSourceFetcher) Put(ctx context.Context, project, bucket, object string, data []byte, create bool) error {
	put := func() (int, string, error) {
		u := f.base() + "/upload/storage/v1/b/" + url.PathEscape(bucket) + "/o?uploadType=media&name=" + url.QueryEscape(object)
		if storage.IsCloudBuildLogsBucket(bucket) {
			u = f.base() + storage.CloudBuildLogsPath + "?" +
				url.Values{"project": {project}, "bucket": {bucket}, "name": {object}}.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
		resp, err := f.client.Do(withOwner(req))
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return resp.StatusCode, strings.TrimSpace(string(b)), nil
	}
	code, msg, err := put()
	if err == nil && code == http.StatusNotFound && create {
		body := fmt.Sprintf(`{"name":%q}`, bucket)
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, f.base()+"/storage/v1/b?project="+url.QueryEscape(project), strings.NewReader(body))
		if rerr != nil {
			return rerr
		}
		req.Header.Set("Content-Type", "application/json")
		if resp, rerr := f.client.Do(withOwner(req)); rerr == nil {
			resp.Body.Close()
		}
		code, msg, err = put()
	}
	if err != nil {
		return fmt.Errorf("write gs://%s/%s: %v", bucket, object, err)
	}
	if code != http.StatusOK {
		return fmt.Errorf("write gs://%s/%s: HTTP %d %s", bucket, object, code, msg)
	}
	return nil
}

// localImageBuilder builds SubmitBuild's source with the host's Docker, or
// pack for buildpacks, and loads the image into the instance's kind cluster.
type localImageBuilder struct {
	cfg    config.Config
	loader *images.Loader
	// metadataHost is the address (IP:port) a step container reaches the
	// metadata server at, or "" (#1854): cloudburrow-host's published
	// address for it.
	metadataHost func() string
}

// nodeImageLoader loads a Cloud Run workload's local container image from
// the host's Docker into the instance's kind nodes (#3297), with
// images.Loader's checks: an explicit tag, present, the nodes' architecture.
type nodeImageLoader struct {
	loader     *images.Loader
	kubeconfig string
}

func newNodeImageLoader(cfg config.Config) nodeImageLoader {
	return nodeImageLoader{loader: &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}},
		kubeconfig: cfg.KubeconfigPath()}
}

func (l nodeImageLoader) LoadImage(ctx context.Context, source, local string) error {
	return l.loader.LoadAs(ctx, source, local, l.kubeconfig)
}

func newLocalImageBuilder(cfg config.Config) *localImageBuilder {
	return &localImageBuilder{cfg: cfg, loader: &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}}}
}

func (b *localImageBuilder) Build(ctx context.Context, spec runadapter.BuildSpec) error {
	dir, err := os.MkdirTemp("", "cloudburrow-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := unpackSource(spec.Archive, dir); err != nil {
		return fmt.Errorf("unpack the source archive: %w", err)
	}
	switch spec.Kind {
	case runadapter.BuildDocker:
		if err := b.docker(ctx, spec, dir); err != nil {
			return err
		}
	case runadapter.BuildBuildpacks:
		if err := b.pack(ctx, spec, dir); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown build kind %v", spec.Kind)
	}
	return b.loader.Load(ctx, spec.LocalImage, b.cfg.KubeconfigPath())
}

// docker builds the Dockerfile for the cluster nodes' architecture, so the
// image runs there whatever the host is.
func (b *localImageBuilder) docker(ctx context.Context, spec runadapter.BuildSpec, dir string) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return fmt.Errorf("docker is not installed")
	}
	dockerfile, context := filepath.Join(dir, spec.Dockerfile), filepath.Join(dir, spec.Context)
	if _, err := os.Stat(dockerfile); err != nil {
		if spec.Dockerfile == "Dockerfile" {
			return fmt.Errorf("the source has no Dockerfile at its root")
		}
		return fmt.Errorf("the source has no %s", spec.Dockerfile)
	}
	arch, err := b.loader.NodeArchitecture(ctx, b.cfg.KubeconfigPath())
	if err != nil {
		return fmt.Errorf("read the cluster's node architecture: %w", err)
	}
	// The label is the instance's, whose stop or delete removes the image
	// (#2152).
	args := append(append([]string{"build", "--platform", "linux/" + arch}, dockergc.LabelArgs(b.cfg.Name)...),
		"-t", spec.LocalImage, "-f", dockerfile)
	for _, a := range spec.BuildArgs {
		args = append(args, "--build-arg", a)
	}
	var out bytes.Buffer
	cmd := hostdocker.CommandContext(ctx, "docker", append(args, context)...)
	if len(spec.Secrets) > 0 {
		// --build-arg NAME takes its value from docker's environment.
		env := os.Environ()
		for k, v := range spec.Secrets {
			env = append(env, k+"="+v)
		}
		cmd.Env = hostdocker.Env(env)
	}
	cmd.Stdout, cmd.Stderr = &out, &out
	if spec.Log != nil {
		cmd.Stdout = io.MultiWriter(&out, spec.Log)
		cmd.Stderr = cmd.Stdout
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker build: %v\n%s", err, tailLines(out.String(), 25))
	}
	return nil
}

// buildRegistryImage is the registry pack publishes to (registry 2.8.3,
// pinned by digest, as the Functions tests use): pack cannot export this
// builder's amd64 image to the Docker daemon on every host
// (buildpacks.Request.Registry).
const buildRegistryImage = "registry@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373"

// pack builds with Google's buildpacks into a throwaway registry on a
// network of its own, then pulls the image back and tags it local.
func (b *localImageBuilder) pack(ctx context.Context, spec runadapter.BuildSpec, dir string) error {
	if ok, note := buildpacks.SupportedHere(); !ok {
		return fmt.Errorf("%s", note)
	}
	offline := upOffline.Load()
	suffix := strconv.FormatInt(time.Now().UnixNano()%1e9, 10)
	network, name := "cb-build-"+b.cfg.Name+"-"+suffix, "cb-build-registry-"+b.cfg.Name+"-"+suffix
	if out, err := hostdocker.CommandContext(ctx, "docker", "network", "create", network).CombinedOutput(); err != nil {
		return fmt.Errorf("create the build network: %v\n%s", err, out)
	}
	defer hostdocker.Command("docker", "network", "rm", network).Run()
	// Every image the build runs on, from the offline cache when it holds
	// it (#2696): the registry, the builder, its run image, the lifecycle.
	runImage := buildpacks.RunImageFor(buildpacks.Request{Source: filepath.Join(dir, spec.Context), FunctionTarget: spec.FunctionTarget, Env: spec.Env})
	if err := prefetch.EnsureHostImages(ctx, append([]string{buildRegistryImage}, buildpacks.Images()...)...); err != nil {
		return err
	}
	// The registry image declares a volume; it is mounted here as one
	// labelled for the instance, so a registry this process never removed
	// (killed mid-build) goes with the instance's stop (#2152). Its host
	// port is chosen here, from the instance's range when it has one
	// (#2376): the pack below is told it.
	runArgs := append([]string{"run", "-d", "--name", name, "--network", network}, dockergc.LabelArgs(b.cfg.Name)...)
	if offline {
		// The build's containers share the registry's network namespace,
		// and with it its resolver: offline, one that answers no outside
		// name (Docker's embedded DNS, forwarding to nothing), so the
		// build cannot fetch anything past the machine (#2696).
		runArgs = append(runArgs, "--dns", "127.0.0.1")
	}
	// Offline, a Ruby or PHP build's downloads past its runtime come from
	// the build's mirror (#2775, #2776): its hosts are the registry's
	// loopback, where the mirror listens.
	useMirror := false
	if offline {
		d, _ := buildpacks.Detect(filepath.Join(dir, spec.Context), spec.Env)
		if useMirror = buildpacks.UsesMirror(d.Runtime); useMirror {
			runArgs = append(runArgs, mirrorAddHosts()...)
		}
	}
	runArgs = append(runArgs, "--mount", "type=volume,dst=/var/lib/registry,volume-label="+dockergc.Label(b.cfg.Name))
	// Picked rather than left to Docker: the build is told the port.
	var port int
	for attempt := 0; ; attempt++ {
		p, err := portrange.Pick("127.0.0.1")
		if err != nil {
			return fmt.Errorf("a port for the build registry: %w", err)
		}
		// The registry listens on the host's port inside its container
		// too, and the build's containers share its network namespace
		// (--network container:): 127.0.0.1:port is the registry to pack
		// on the host, which reads the run image from it, and to the
		// lifecycle in its container alike (#2696).
		out, err := hostdocker.CommandContext(ctx, "docker", append(append([]string(nil), runArgs...),
			"-e", fmt.Sprintf("REGISTRY_HTTP_ADDR=0.0.0.0:%d", p),
			"-p", fmt.Sprintf("127.0.0.1:%d:%d", p, p), buildRegistryImage)...).CombinedOutput()
		if err == nil {
			port = p
			break
		}
		portrange.Free(p)
		if attempt == 3 || !portrange.PublishTaken(string(out)) {
			return fmt.Errorf("start the build registry: %v\n%s", err, out)
		}
		_ = hostdocker.Command("docker", "rm", "-f", "-v", name).Run()
	}
	defer portrange.Free(port)
	defer hostdocker.Command("docker", "rm", "-f", "-v", name).Run()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/v2/", port))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the build registry never answered")
		}
	}
	registry := fmt.Sprintf("127.0.0.1:%d", port)
	run, err := pushRunImage(ctx, runImage, registry+"/run-"+suffix+":pinned")
	if err != nil {
		return err
	}
	env := spec.Env
	if offline {
		if env, err = offlineRuntimes(ctx, filepath.Join(dir, spec.Context), registry, spec.Env); err != nil {
			return err
		}
	}
	var volumes []string
	var mirror *buildMirror
	if useMirror {
		if mirror, err = startBuildMirror(ctx, b.cfg.Name, name, "cb-build-mirror-"+b.cfg.Name+"-"+suffix); err != nil {
			return err
		}
		defer mirror.stop()
		volumes = []string{mirror.caDir + ":" + buildpacks.MirrorCADir + ":ro"}
		env["SSL_CERT_FILE"] = buildpacks.MirrorCAFile
	}
	repo := "build-" + suffix + ":latest"
	err = (&buildpacks.Builder{}).Build(ctx, buildpacks.Request{
		Source: filepath.Join(dir, spec.Context), Image: registry + "/" + repo, Registry: registry, Network: "container:" + name,
		Insecure: true, FunctionTarget: spec.FunctionTarget, Env: env, RunImage: run,
		SecretEnv: spec.Secrets, Volumes: volumes,
	})
	if mirror != nil {
		// What the build asked the mirror for, in the build's log (the
		// instance's output when the build has none); a file it does not
		// hold is a 404 there (#2775, #2776).
		logs := mirror.logs()
		if w := spec.Log; logs != "" {
			if w == nil {
				w = os.Stdout
			}
			fmt.Fprintf(w, "offline download mirror (%s):\n%s\n", spec.LocalImage, logs)
		}
		if err != nil {
			return fmt.Errorf("%w\nthe offline download mirror's requests:\n%s", err, logs)
		}
	}
	if err != nil {
		return err
	}
	pulled := registry + "/" + repo
	if out, err := hostdocker.CommandContext(ctx, "docker", "pull", "--platform", buildpacks.BuilderPlatform, pulled).CombinedOutput(); err != nil {
		return fmt.Errorf("pull the built image: %v\n%s", err, out)
	}
	defer hostdocker.Command("docker", "image", "rm", pulled).Run()
	// The local image is the pulled one labelled for the instance: a
	// Dockerfile of FROM and LABEL adds no layer (#2152).
	label := hostdocker.CommandContext(ctx, "docker", "build", "--platform", buildpacks.BuilderPlatform, "-t", spec.LocalImage, "-")
	label.Stdin = strings.NewReader(dockergc.LabelDockerfile(pulled, b.cfg.Name))
	if out, err := label.CombinedOutput(); err != nil {
		return fmt.Errorf("tag the built image: %v\n%s", err, tailLines(string(out), 10))
	}
	return nil
}

// dockerHasImage reports whether Docker has ref; a var, for tests.
var dockerHasImage = func(ctx context.Context, ref string) bool {
	return hostdocker.CommandContext(ctx, "docker", "image", "inspect", ref).Run() == nil
}

// offlineRuntimes readies an offline build's language runtimes (#2696):
// the runtime images of the source's language (all of them when Detect
// cannot tell), loaded from the offline cache and pushed into the build's
// registry where the builder looks for them, and the build's environment
// with buildpacks.OfflineEnv's settings that send the builder there.
// Google's builder would otherwise download the runtime from
// dl.google.com during the build.
func offlineRuntimes(ctx context.Context, src, registry string, env map[string]string) (map[string]string, error) {
	d, _ := buildpacks.Detect(src, env)
	for _, r := range buildpacks.RuntimesFor(d.Runtime) {
		if err := prefetch.EnsureHostImage(ctx, r.Image); err != nil {
			return nil, err
		}
		if !dockerHasImage(ctx, r.Image) {
			return nil, fmt.Errorf("up --offline: the %s %s runtime image (%s) is not in the offline cache: "+
				"run `cloudburrow prefetch --on-demand=buildpacks` online first", r.Runtime, r.Version, r.Image)
		}
		if _, err := pushRunImage(ctx, r.Image, buildpacks.RuntimeRef(registry, r)); err != nil {
			return nil, fmt.Errorf("the %s runtime: %w", r.Runtime, err)
		}
	}
	out := map[string]string{}
	for k, v := range env {
		out[k] = v
	}
	for k, v := range buildpacks.OfflineEnv(registry, env) {
		out[k] = v
	}
	return out, nil
}

// pushRunImage copies the pinned run image (or a runtime image) into the
// build's registry as target, which pack and the lifecycle read it from:
// Docker's copy, the offline cache's when it holds it, or pulled for the
// builder's platform.
func pushRunImage(ctx context.Context, image, target string) (string, error) {
	if hostdocker.CommandContext(ctx, "docker", "image", "inspect", image).Run() != nil {
		if out, err := hostdocker.CommandContext(ctx, "docker", "pull", "--quiet", "--platform", buildpacks.BuilderPlatform, image).CombinedOutput(); err != nil {
			return "", fmt.Errorf("pull the run image %s: %v\n%s", image, err, tailLines(string(out), 5))
		}
	}
	if out, err := hostdocker.CommandContext(ctx, "docker", "tag", image, target).CombinedOutput(); err != nil {
		return "", fmt.Errorf("tag the run image: %v\n%s", err, out)
	}
	defer hostdocker.Command("docker", "image", "rm", target).Run()
	if out, err := hostdocker.CommandContext(ctx, "docker", "push", "--quiet", target).CombinedOutput(); err != nil {
		return "", fmt.Errorf("push the run image into the build's registry: %v\n%s", err, tailLines(string(out), 5))
	}
	return target, nil
}

// maxSourceBytes bounds what a source archive may unpack to.
const maxSourceBytes = 2 << 30

// unpackSource unpacks a source archive into dir: a zip, which gcloud 586's
// `run deploy --source` uploads (#1347), or a gzipped tarball, which
// SubmitBuild's other callers and Cloud Build's own builds use.
func unpackSource(r io.Reader, dir string) error {
	br := bufio.NewReader(r)
	if magic, _ := br.Peek(4); !bytes.Equal(magic, []byte("PK\x03\x04")) {
		return untarGz(br, dir)
	}
	// A zip's directory is at its end, so it is read whole, bounded.
	data, err := io.ReadAll(io.LimitReader(br, maxSourceBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxSourceBytes {
		return fmt.Errorf("the source archive is more than %d bytes", int64(maxSourceBytes))
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("the source is not a zip archive: %w", err)
	}
	var total int64
	for _, f := range zr.File {
		clean := filepath.Clean(f.Name)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("entry %q escapes the source directory", f.Name)
		}
		target := filepath.Join(dir, clean)
		switch {
		case f.FileInfo().IsDir():
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case f.Mode().IsRegular():
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if f.Mode()&0o111 != 0 {
				mode = 0o755
			}
			src, err := f.Open()
			if err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				src.Close()
				return err
			}
			n, err := io.Copy(out, io.LimitReader(src, maxSourceBytes-total+1))
			out.Close()
			src.Close()
			if err != nil {
				return err
			}
			if total += n; total > maxSourceBytes {
				return fmt.Errorf("the source unpacks to more than %d bytes", int64(maxSourceBytes))
			}
		}
		// Links and devices are skipped, as in a tarball.
	}
	return nil
}

// untarGz unpacks a gzipped tarball into dir, refusing any entry that would
// land outside it.
func untarGz(r io.Reader, dir string) error {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("the source is not a gzipped tarball: %w", err)
	}
	tr := tar.NewReader(zr)
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		clean := filepath.Clean(h.Name)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("entry %q escapes the source directory", h.Name)
		}
		target := filepath.Join(dir, clean)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if h.Mode&0o111 != 0 {
				mode = 0o755
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			n, err := io.Copy(f, io.LimitReader(tr, maxSourceBytes-total+1))
			f.Close()
			if err != nil {
				return err
			}
			if total += n; total > maxSourceBytes {
				return fmt.Errorf("the source unpacks to more than %d bytes", int64(maxSourceBytes))
			}
		default:
			// Links and devices are skipped: a link could point outside dir.
		}
	}
}

func tailLines(s string, n int) string {
	parts := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(parts) > n {
		parts = parts[len(parts)-n:]
	}
	return strings.Join(parts, "\n")
}

// hostURL is http:// and a tunnel's host address, with a wildcard bind
// address dialled on loopback.
func hostURL(hostPort string) string {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return "http://" + hostPort
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// Save reads a locally built image back from Docker, for the push of it
// into this instance's Artifact Registry (#1383): `docker save` to a file
// in the instance's directory, read as an image. cleanup removes the file.
func (b *localImageBuilder) Save(ctx context.Context, local string) (v1.Image, func(), error) {
	f, err := os.CreateTemp(b.cfg.InstanceDir(), "push-*.tar")
	if err != nil {
		return nil, nil, err
	}
	f.Close()
	cleanup := func() { _ = os.Remove(f.Name()) }
	if out, err := hostdocker.CommandContext(ctx, "docker", "save", "-o", f.Name(), local).CombinedOutput(); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("docker save %s: %v\n%s", local, err, tailLines(string(out), 10))
	}
	tag, err := name.NewTag(local)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	img, err := tarball.ImageFromPath(f.Name(), &tag)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("read the saved image %s: %w", local, err)
	}
	return img, cleanup, nil
}
