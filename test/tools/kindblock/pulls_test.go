package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

func TestPulledRefIsContainerdsRequestOnly(t *testing.T) {
	for line, want := range map[string]string{
		`time="2026-12-03T15:05:01Z" level=info msg="PullImage \"valkey/valkey:9.1-alpine@sha256:56729e68bdda139cbd3f6a2538683dc3523325fc5711ea1a379938f1b37893f0\""`: "valkey/valkey:9.1-alpine@sha256:56729e68bdda139cbd3f6a2538683dc3523325fc5711ea1a379938f1b37893f0",
		`time="x" level=info msg="PullImage \"docker.io/library/busybox:1.36\""`:                                                                                      "docker.io/library/busybox:1.36",
		`level=info msg="PullImage \"docker.io/library/busybox:1.36\" returns image reference \"sha256:abc\""`:                                                        "",
		`level=error msg="PullImage \"docker.io/library/busybox:1.36\" failed" error="failed to pull and unpack image"`:                                               "",
		`PullImage "postgres:14-alpine"`:                                             "postgres:14-alpine",
		`level=info msg="ImageCreate event name:\"docker.io/library/busybox:1.36\""`: "",
	} {
		if got := pulledRef(line); got != want {
			t.Errorf("pulledRef(%s) = %q, want %q", line, got, want)
		}
	}
}

func TestLocalRegistryIsTheMachinesOwn(t *testing.T) {
	for ref, want := range map[string]bool{
		"dev.local/cloudburrow-storage:abc":                      true,
		"172.18.0.1:5000/p/r/img@sha256:00":                      true,
		"host.docker.internal:9031/p/repo/img:v1":                true,
		"localhost:5001/img:v1":                                  true,
		"us-docker.localhost:9031/img:v1":                        true,
		"valkey/valkey:9.1-alpine":                               false,
		"busybox:1.36":                                           false,
		"docker.io/library/busybox:1.36":                         false,
		"gcr.io/google.com/cloudsdktool/google-cloud-cli:latest": false,
		"us-central1-docker.pkg.dev/p/r/img:v1":                  false,
		"8.8.8.8:5000/img:v1":                                    false,
	} {
		if got := localRegistry(ref); got != want {
			t.Errorf("localRegistry(%s) = %v, want %v", ref, got, want)
		}
	}
}

// A pull from {location}-docker.pkg.dev is the instance's own Artifact
// Registry when the node's hosts.toml (cmd/cloudburrow's registryMirror)
// sends it to the host's gateway: mirroredLocally reads that server.
func TestMirrorServerIsTheHostsTOMLServer(t *testing.T) {
	// The file cmd/cloudburrow's registryMirrorHosts writes.
	toml := "server = \"http://172.18.0.1:9031\"\n\n[host.\"http://172.18.0.1:9031\"]\n  capabilities = [\"pull\", \"resolve\"]\n"
	if got := mirrorServer(toml); got != "http://172.18.0.1:9031" {
		t.Errorf("mirrorServer = %q", got)
	}
	if got := mirrorServer("[host.\"https://mirror.example\"]\n"); got != "" {
		t.Errorf("mirrorServer of a file with no server = %q", got)
	}
	for ref, want := range map[string]string{
		"us-central1-docker.pkg.dev/p/r/img@sha256:00": "us-central1-docker.pkg.dev",
		"localhost/img:v1":    "localhost",
		"172.18.0.1:5000/img": "172.18.0.1:5000",
		"busybox:1.36":        "",
		"valkey/valkey:9.1":   "",
	} {
		if got := registryHost(ref); got != want {
			t.Errorf("registryHost(%s) = %q, want %q", ref, got, want)
		}
	}
}

// Every on-demand image is found in a cache by the name a node's
// containerd logs, whatever form the pod gave.
func TestCachedImagesFindsAnOnDemandImageByItsCanonicalName(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	ref := components.MemorystoreValkey91Image
	archive := prefetch.Cache{Dir: b}.Path(prefetch.Artifact{Kind: prefetch.NodeImage, Ref: ref})
	if err := os.MkdirAll(filepath.Dir(archive), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := cachedImages([]string{a, b})
	for _, asked := range []string{ref, "docker.io/" + ref} {
		got := c[prefetch.CanonicalName(asked)]
		if got.ref != ref || got.archive() != archive {
			t.Errorf("%s: found %q at %q, want %q at %q", asked, got.ref, got.archive(), ref, archive)
		}
	}
	if got := c[prefetch.CanonicalName(components.MemorystoreValkey72Image)].archive(); got != "" {
		t.Errorf("an image no cache holds was found at %q", got)
	}
}

// check names each image a node asked for that no cache held, once, and
// does not fail on it.
func TestCheckNamesUnprefetchedImages(t *testing.T) {
	dir := t.TempDir()
	line := "2026-12-03T15:05:01Z UNPREFETCHED node cloudburrow-x-control-plane asked for redis:9.9, which no cache (-images) holds: a node behind the block cannot pull it\n"
	if err := os.WriteFile(filepath.Join(dir, "kindblock.log"), []byte(line+line), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "egress.log"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	t.Setenv("PATH", "")
	err := check(context.Background(), "cloudburrow-x", dir, &out)
	if err != nil && strings.Contains(err.Error(), "redis:9.9") {
		t.Errorf("check failed on the unprefetched image: %v", err)
	}
	if n := strings.Count(out.String(), "UNPREFETCHED node cloudburrow-x-control-plane asked for redis:9.9"); n != 1 {
		t.Errorf("check named the image %d times, want once:\n%s", n, out.String())
	}
	if !strings.Contains(out.String(), "1 UNPREFETCHED") {
		t.Errorf("check's summary does not count it:\n%s", out.String())
	}
}

// The run's artifact of a group is downloaded once however many nodes ask,
// into the directory the cache lookups read, and a failed download is
// every asker's error.
func TestFetcherDownloadsAGroupOnce(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	gh := "#!/bin/sh\necho \"$@\" >> " + calls + "\ncase \"$*\" in *node-images-memorystore*) exit 0 ;; esac\necho 'no artifact' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GITHUB_RUN_ID", "47127606197")
	t.Setenv("GITHUB_REPOSITORY", "cloudburrow/cloudburrow")
	root := t.TempDir()
	f, err := newFetcher(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.dirs(), ","); !strings.Contains(got, filepath.Join(root, "memorystore")) || !strings.Contains(got, filepath.Join(root, "postgres")) {
		t.Errorf("dirs = %s", got)
	}
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() { errs <- f.fetch(context.Background(), "memorystore") }()
	}
	for i := 0; i < 4; i++ {
		if err := <-errs; err != nil {
			t.Errorf("fetch: %v", err)
		}
	}
	if err := f.fetch(context.Background(), "mysql"); err == nil || !strings.Contains(err.Error(), "no artifact") {
		t.Errorf("a failed download: %v", err)
	}
	if err := f.fetch(context.Background(), "mysql"); err == nil {
		t.Error("the second asker of a failed download got no error")
	}
	b, _ := os.ReadFile(calls)
	want := "run download 47127606197 -R cloudburrow/cloudburrow -n node-images-memorystore -D " + filepath.Join(root, "memorystore") + "\n" +
		"run download 47127606197 -R cloudburrow/cloudburrow -n node-images-mysql -D " + filepath.Join(root, "mysql") + "\n"
	if string(b) != want {
		t.Errorf("gh ran:\n%s\nwant:\n%s", b, want)
	}
	// With KINDBLOCK_FETCH_SCRIPT, the parallel-range script downloads it
	// (.github/scripts/fetch-artifact.sh <dir> <artifact>).
	script := filepath.Join(bin, "fetch-artifact.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KINDBLOCK_FETCH_SCRIPT", script)
	fs, err := newFetcher(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.fetch(context.Background(), "gke"); err != nil {
		t.Errorf("the script's fetch: %v", err)
	}
	if b, _ := os.ReadFile(calls); !strings.HasSuffix(string(b), filepath.Join(root, "gke")+" node-images-gke\n") {
		t.Errorf("the script ran:\n%s", b)
	}
	t.Setenv("GITHUB_RUN_ID", "")
	if _, err := newFetcher(root); err == nil {
		t.Error("newFetcher outside a GitHub Actions job did not refuse")
	}
}

// An image pinned by tag and digest is found by a node's request for
// either (kubeadm asks for registry.k8s.io/pause:3.10.2 by tag, PR #2456's
// run 47181621262), and imported with its tag name too; one pinned by
// digest alone has no tag name.
func TestCachedImagesAnswerARequestByTag(t *testing.T) {
	for ref, want := range map[string]string{
		"registry.k8s.io/pause:3.10.2@sha256:f548e0e8e3dc1896ca956272154dde3314e8cc4fde0a57577ee9fa1c63f5baf4": "registry.k8s.io/pause:3.10.2",
		"redis:4.0.14-alpine@sha256:aaf7c123077a5e45ab2328b5ef7e201b5720616efac498d55e65a7afbb96ae20":          "docker.io/library/redis:4.0.14-alpine",
		"localhost:5000/x@sha256:aaf7c123077a5e45ab2328b5ef7e201b5720616efac498d55e65a7afbb96ae20":             "",
		"registry.k8s.io/pause:3.10.2": "",
	} {
		if got := tagName(ref); got != want {
			t.Errorf("tagName(%s) = %q, want %q", ref, got, want)
		}
	}
	c := cachedImages([]string{t.TempDir()})
	pause := components.GKEUpgradeHealthCheckImage
	byTag, byDigest := c["registry.k8s.io/pause:3.10.2"], c[prefetch.CanonicalName(pause)]
	if byTag.ref != pause || byDigest.ref != pause || byTag.tag != "registry.k8s.io/pause:3.10.2" {
		t.Errorf("the health check image by tag %+v, by digest %+v", byTag, byDigest)
	}
	// What run 47181621262's GKE parts asked for by tag: the tests'
	// agnhost (gke 5, 8, 12, 18), a new pool node's kube-proxy (gkeupgrade
	// 4) and the upgrade's health check pause.
	for _, tag := range []string{"registry.k8s.io/pause:3.10.2", "registry.k8s.io/e2e-test-images/agnhost:2.53",
		"registry.k8s.io/kube-proxy:v1.36.4", "registry.k8s.io/kube-proxy:v1.35.8"} {
		if g := onDemandGroup[tag]; g != "gke" {
			t.Errorf("a request for %s is in group %q, want gke", tag, g)
		}
		if c[tag].tag != tag {
			t.Errorf("no cached image answers a request for %s", tag)
		}
	}
}

// A bridge network a test connects the node to (TestCloudNATTranslatesVMTraffic2140's
// echo target in 198.18.0.0/15) is the host's own; the kind network, a
// private or documentation range, and any other driver are not added.
func TestAttachedBridgeNetworksAreLocal(t *testing.T) {
	networks := "kind 172.18.0.3/16\ncb-nat2140-1 198.18.216.2/24\nlan 192.168.88.2/24\ndoc 198.51.100.3/24\nphys 198.19.4.2/24\nbad x/y\n"
	drivers := map[string]string{"cb-nat2140-1": "bridge", "lan": "bridge", "doc": "bridge", "phys": "macvlan"}
	got := attachedSubnets(networks, "kind", func(n string) string { return drivers[n] })
	if len(got) != 1 || got[0] != "198.18.216.0/24" {
		t.Errorf("attachedSubnets = %v, want [198.18.216.0/24]", got)
	}
	addrs := "1: lo    inet 127.0.0.1/8 scope host lo\\       valid_lft forever\n" +
		"2: eth0    inet 172.18.0.3/16 brd 172.18.255.255 scope global eth0\\       valid_lft forever\n" +
		"40: eth1    inet 198.18.216.2/24 brd 198.18.216.255 scope global eth1\\       valid_lft forever\n"
	if dev := interfaceIn(addrs, "198.18.216.0/24"); dev != "eth1" {
		t.Errorf("interfaceIn = %q, want eth1", dev)
	}
	if dev := interfaceIn(addrs, "198.18.217.0/24"); dev != "" {
		t.Errorf("interfaceIn of an absent subnet = %q", dev)
	}
}

// TestFailedPullsOfMirroredRegistries2754: a pull from a registry the
// instance's image mirror answers is named UNPREFETCHED only once it
// fails (the mirror may hold the image), from its failure line; a pull
// from a .invalid registry is a test's deliberate failure.
func TestFailedPullsOfMirroredRegistries2754(t *testing.T) {
	for line, want := range map[string]string{
		`level=error msg="PullImage \"docker.io/library/busybox:1.36\" failed" error="failed to pull and unpack image"`: "docker.io/library/busybox:1.36",
		`time="x" level=error msg="PullImage \"redis:7\" failed" error="not found"`:                                     "redis:7",
		`time="x" level=info msg="PullImage \"redis:7\""`:                                                               "",
		`level=info msg="PullImage \"redis:7\" returns image reference \"sha256:abc\""`:                                 "",
	} {
		if got := failedRef(line); got != want {
			t.Errorf("failedRef(%s) = %q, want %q", line, got, want)
		}
	}
	for ref, want := range map[string]string{
		"busybox:1.36": "docker.io", "valkey/valkey:9.1": "docker.io",
		"registry.k8s.io/kube-proxy:v1.36.4": "registry.k8s.io", "ghcr.io/ggml-org/llama.cpp:server": "ghcr.io",
	} {
		if got := pullHost(ref); got != want {
			t.Errorf("pullHost(%s) = %q, want %q", ref, got, want)
		}
	}
	if !unpullable("example.invalid") || !unpullable("Example.INVALID:5000") || unpullable("docker.io") || unpullable("invalid.example") {
		t.Error("unpullable: .invalid hosts alone")
	}
}
