package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/byoc"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/internal/remotecompute"
	"github.com/cloudburrow/cloudburrow/internal/terminal"
)

// fakeTools puts docker, kind and kubectl stand-ins first on PATH. Each
// logs its arguments; docker answers `image inspect` and `crictl inspecti`
// from files of present images (an image's ID the SHA-256 of its
// reference), docker cp into node-1 keeps the file, and
// a load, or an import of a copied file, adds the image the archive names (a test archive's content is "archive:<ref>").
func fakeTools(t *testing.T) (log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	host, node := filepath.Join(dir, "host"), filepath.Join(dir, "node")
	for _, f := range []string{log, host, node} {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	docker := `#!/bin/sh
echo "docker $*" >> "` + log + `"
case "$*" in
  "version --format"*) echo arm64 ;;
  "image inspect --format "*) grep -qxF "$5" "` + host + `" || exit 1; printf 'sha256:%s\t["%s"]\n' "$(printf %s "$5" | shasum -a 256 | cut -c1-64)" "$5" ;;
  "image inspect "*) grep -qxF "$3" "` + host + `" || exit 1 ;;
  "image ls -a -q --no-trunc") while read -r r; do printf 'sha256:%s\n' "$(printf %s "$r" | shasum -a 256 | cut -c1-64)"; done < "` + host + `" ;;
  "load --quiet --input "*) sed 's/^archive://' "$4" >> "` + host + `" ;;
  *" crictl inspecti -q "*) for last; do :; done; grep -qxF "$last" "` + node + `" || exit 1 ;;
  "cp "*" node-1:"*) cp "$2" "` + dir + `/copied-${3##*/}" ;;
  "exec node-1 stat -c %s "*) wc -c < "` + dir + `/copied-${6##*/}" | tr -d ' ' ;;
  *" images import "*) for last; do :; done; sed 's/^archive://' "` + dir + `/copied-${last##*/}" >> "` + node + `" ;;
  *" images ls name=="*) for last; do :; done; echo "${last#name==} application/vnd.oci.image.index.v1+json sha256:dddd 1.0 MiB linux/arm64 -" ;;
  *" images tag --force "*) ;;
  "exec node-1 rm -f "*) rm -f "` + dir + `/copied-${5##*/}" ;;
  *) echo "unexpected: docker $*" >&2; exit 97 ;;
esac
`
	kind := `#!/bin/sh
echo "kind $*" >> "` + log + `"
case "$*" in
  "get nodes --name "*) echo node-1 ;;
  *) echo "unexpected: kind $*" >&2; exit 97 ;;
esac
`
	other := `#!/bin/sh
echo "$(basename "$0") $*" >> "` + log + `"
exit 97
`
	for name, body := range map[string]string{"docker": docker, "kind": kind, "kubectl": other, "curl": other, "wget": other} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func calls(t *testing.T, log string) string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// `up --offline` with nothing cached refuses before it creates anything,
// naming the first artifact it would have downloaded (#604): no cluster, no
// pull, and only `docker version` asked of Docker, for the architecture.
func TestUpOfflineRefusesBeforeCreatingAnything(t *testing.T) {
	log := fakeTools(t)
	stateDir := t.TempDir()
	args := append([]string{"--offline", "--state-dir", stateDir, "--name", "offline-refusal"}, osAssignedPortsBut("")...)
	var out bytes.Buffer
	err := runUp(context.Background(), args, &out, io.Discard)
	if !errors.Is(err, prefetch.ErrMissing) {
		t.Fatalf("runUp() = %v, want ErrMissing", err)
	}
	for _, want := range []string{"up --offline", "kind node image", config.DefaultNodeImage, "cloudburrow prefetch",
		filepath.Join(stateDir, "cache")} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not name %q: %v", want, err)
		}
	}
	if got := strings.TrimSpace(calls(t, log)); got != "docker version --format {{.Server.Arch}}" {
		t.Errorf("before refusing, up ran:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "offline-refusal")); err == nil {
		t.Error("the refusal created the instance directory")
	}
}

// fillCache writes a stand-in archive for every artifact of cfg.
func fillCache(t *testing.T, cfg config.Config) []prefetch.Artifact {
	t.Helper()
	plan := offlinePlan(context.Background(), cfg, prefetch.ExecRunner{})
	// Under the Docker's platform (fakeTools's arm64), where up reads
	// them (#2641).
	cache := prefetch.Cache{Dir: prefetch.CacheDir(cfg.StateDir), Arch: plan.Arch}
	arts := cache.Artifacts(plan)
	for _, a := range arts {
		p := cache.Path(a)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("archive:"+a.Ref+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return arts
}

// With a complete cache, `up --offline` passes its check, loads the node
// image into Docker, imports the backend image into the node, and never
// pulls: no `docker pull`, no pull inside the node, no curl or wget.
// (Memorystore alone, without Cloud Run or an emulator with a front, so the
// stand-in cache needs no real Knative YAML and no embedded storage server,
// which the Pub/Sub (#873), Bigtable (#1206) and Spanner, Firestore and
// Datastore (#1288) fronts run from too; the YAML path is
// TestUpReadsKnativeFromTheCache.)
func TestUpOfflineNeverPullsOrDownloads(t *testing.T) {
	log := fakeTools(t)
	cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--name", "offline-cached",
		"--services", "memorystore"}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	arts := fillCache(t, cfg)
	// The other versions' and previous maintenance releases' images
	// (#2446, #2695) are optional, as the terminal's is, between them.
	// Model Garden's and the GPU node's on-demand images (#2696), served
	// with every configuration, are optional too, after the releases.
	rels := len(components.OnDemandNodeImages()["memorystore"])
	ondemand := 0
	for _, a := range arts {
		if a.Group != "" {
			ondemand++
			if !a.Optional {
				t.Fatalf("on-demand artifact %+v is not optional", a)
			}
		}
	}
	if len(arts) != 3+rels+ondemand || arts[len(arts)-1].Ref != terminal.Image || !arts[len(arts)-1].Optional || arts[1].Optional {
		t.Fatalf("artifacts = %+v, want the node image, the Memorystore image, the optional release images and the optional terminal image", arts)
	}
	for _, a := range arts[2 : 2+rels] {
		if !a.Optional || a.What != prefetch.ReleaseWhat {
			t.Fatalf("artifact %+v, want an optional version or previous release image", a)
		}
	}

	ctx := context.Background()
	oc, err := newOfflineCache(ctx, cfg, true, prefetch.ExecRunner{}, io.Discard)
	if err != nil {
		t.Fatalf("a complete cache was refused: %v", err)
	}
	oc.use(components0(cfg), cfg)
	if err := (offlineHostComponent{oc}).Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := (offlineNodesComponent{oc}).Start(ctx); err != nil {
		t.Fatal(err)
	}
	got := calls(t, log)
	// The terminal's image is imported in the background once up is
	// ready (#824), and an on-demand one when a node asks for it (#2696),
	// not before anything starts.
	if n := strings.Count(got, "images import"); n != 1 {
		t.Errorf("%d imports before anything started, want the backend image's only:\n%s", n, got)
	}
	for _, bad := range []string{"docker pull", "images pull", "curl", "wget", "kind create", "kind load"} {
		if strings.Contains(got, bad) {
			t.Errorf("up --offline ran %q:\n%s", bad, got)
		}
	}
	for _, want := range []string{
		"docker load --quiet --input " + prefetch.Cache{Dir: prefetch.CacheDir(cfg.StateDir), Arch: "arm64"}.Path(arts[0]),
		"docker exec --privileged node-1 ctr --namespace=k8s.io images import --snapshotter=overlayfs /var/cloudburrow-import-",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	// What it loaded into Docker is recorded by ID, for stop and delete
	// (#2913).
	loaded, err := dockergc.LoadsIn(cfg.InstanceDir()).Read()
	if err != nil || len(loaded) != 1 || loaded[0].Ref != arts[0].Ref || !strings.HasPrefix(loaded[0].ID, "sha256:") || loaded[0].Existed {
		t.Errorf("recorded loads = %+v, %v; want the node image's, by its new ID", loaded, err)
	}
}

// The installer `up` builds reads Knative's YAMLs from the cache, checked
// against the pin, and offline downloads nothing.
func TestUpReadsKnativeFromTheCache(t *testing.T) {
	cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--services", "run"}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("kind: ConfigMap\n")
	sum := sha256.Sum256(body)
	m := prefetch.KnativeManifest{Name: "serving-core.yaml", URL: "https://127.0.0.1:1/serving-core.yaml", SHA256: hex.EncodeToString(sum[:])}
	cache := prefetch.Cache{Dir: prefetch.CacheDir(cfg.StateDir)}
	a := prefetch.Artifact{Kind: prefetch.Manifest, Name: m.Name, SHA256: m.SHA256}
	if err := os.MkdirAll(filepath.Dir(cache.Path(a)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache.Path(a), body, 0o644); err != nil {
		t.Fatal(err)
	}
	oc := &offlineCache{cache: cache, plan: prefetch.Plan{Knative: []prefetch.KnativeManifest{m}}, offline: true}
	comps := components0(cfg)
	oc.use(comps, cfg)
	got, err := comps.Installer().Fetch(context.Background(), m.URL)
	if err != nil || !bytes.Equal(got, body) {
		t.Errorf("installer fetch = %q, %v; want the cached YAML", got, err)
	}
	if _, err := comps.Installer().Fetch(context.Background(), "https://127.0.0.1:1/kourier.yaml"); !errors.Is(err, prefetch.ErrMissing) {
		t.Errorf("offline fetch of an uncached YAML = %v, want ErrMissing", err)
	}
}

// prefetch stores the console terminal's image when the console is enabled
// (#824), and not when it is off, which buildConsole reads as a negative
// port.
func TestOfflinePlanIncludesTheTerminalImage(t *testing.T) {
	cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--services", "pubsub"}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if got := offlinePlan(context.Background(), cfg, fixedArchRunner("arm64")).Terminal; got != terminal.Image {
		t.Errorf("plan.Terminal = %q, want %q", got, terminal.Image)
	}
	cfg.Endpoints.Console = -1
	if got := offlinePlan(context.Background(), cfg, fixedArchRunner("arm64")).Terminal; got != "" {
		t.Errorf("with no console, plan.Terminal = %q", got)
	}
}

func TestOfflineFlag(t *testing.T) {
	for _, tt := range []struct {
		args    []string
		offline bool
		rest    string
	}{
		{[]string{"--name", "a"}, false, "--name a"},
		{[]string{"--offline", "--name", "a"}, true, "--name a"},
		{[]string{"-offline=false"}, false, ""},
		{[]string{"--name", "a", "--offline=true"}, true, "--name a"},
	} {
		offline, rest, err := offlineFlag(tt.args)
		if err != nil || offline != tt.offline || strings.Join(rest, " ") != tt.rest {
			t.Errorf("offlineFlag(%q) = %v %q %v, want %v %q", tt.args, offline, rest, err, tt.offline, tt.rest)
		}
	}
	if _, _, err := offlineFlag([]string{"--offline=maybe"}); err == nil {
		t.Error("offlineFlag accepted --offline=maybe")
	}
}

func components0(cfg config.Config) *components.LifecycleComponent {
	return components.NewLifecycleComponent(cfg.KubeconfigPath(), cfg, io.Discard)
}

// The scanner and its database come from CloudBurrow's release mirror
// first (#1917); CLOUDBURROW_OSV_MIRROR replaces it, and "none" leaves
// upstream only.
func TestOSVMirrors(t *testing.T) {
	if m := osvMirrors(""); len(m) == 0 || m[len(m)-1] != "https://github.com/cloudburrow/cloudburrow/releases/latest/download" {
		t.Errorf("default: %v", m)
	}
	if m := osvMirrors(" https://a.test/x , https://b.test/y"); len(m) != 2 || m[0] != "https://a.test/x" || m[1] != "https://b.test/y" {
		t.Errorf("CLOUDBURROW_OSV_MIRROR: %v", m)
	}
	if m := osvMirrors("none"); len(m) != 0 {
		t.Errorf("none: %v", m)
	}
}

// `cloudburrow prefetch` for an instance whose compute is on a host (#2209,
// #2641) runs against that host's Docker, as up does: it connects first, so
// the plan is for the host's architecture and the host's images end up in
// its Docker. A host it cannot reach fails the command before anything
// asks this machine's Docker a question.
func TestPrefetchConnectsToTheComputeHostFirst2641(t *testing.T) {
	log := fakeTools(t)
	dir := t.TempDir()
	if err := remotecompute.SaveRecord(filepath.Join(dir, "pf"), remotecompute.Record{
		Target: remotecompute.Target{User: "ubuntu", Host: "198.51.100.7", Port: 22}, Provisioned: true}); err != nil {
		t.Fatal(err)
	}
	stubProvisioned(t, func(config.Config) (byoc.RemoteTarget, error) {
		return byoc.RemoteTarget{}, errors.New("pf-key: not in the keychain")
	})
	var out bytes.Buffer
	err := runPrefetch(context.Background(), []string{"--name", "pf", "--state-dir", dir, "--services", "secretmanager"}, &out, &out)
	if err == nil || !strings.Contains(err.Error(), "the VM at ssh://ubuntu@198.51.100.7:22") {
		t.Fatalf("prefetch = %v, want the compute host's error\n%s", err, out.String())
	}
	if c := calls(t, log); c != "" {
		t.Errorf("prefetch asked this machine's tools before connecting to the compute host:\n%s", c)
	}
}
