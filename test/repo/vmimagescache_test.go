package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmimages"
)

// vmImageInputs are the files a Compute Engine VM image is built from:
// compute.PublicImages (the bases' digests) and ImageRef/BuildContext,
// the embedded guest/ directory (the Dockerfiles with APT_SNAPSHOT and
// the package pins, apt-install, the guest scripts), and the build itself
// (internal/vmimages' docker build arguments, tools/vmimages' save).
var vmImageInputs = []string{
	"'internal/service/compute/images.go'",
	"'internal/service/compute/guest/**'",
	"'internal/vmimages/**'",
	"'tools/vmimages/**'",
}

// The vm-images job keeps each family's saved tar in the Actions cache,
// keyed by everything the image is built from, so a run whose inputs are
// unchanged reaches no distribution mirror (main run 47303490173:
// snapshot.ubuntu.com's 503s failed ubuntu-2404-lts's build and about 100
// compat jobs with it). A hit builds nothing and still uploads the tar as
// the run's artifact; only main saves, by the key it restored with.
func TestVMImagesAreCachedByTheirInputs(t *testing.T) {
	_, jobs := workflowJobs(t, "ci.yml")
	job, ok := jobs["vm-images"]
	if !ok {
		t.Fatal("ci.yml has no vm-images job")
	}
	steps := map[string]string{}
	for _, st := range strings.Split(job, "\n      - ")[1:] {
		switch {
		case strings.Contains(st, "actions/cache/restore@") && strings.Contains(st, "vm-image-"):
			steps["restore"] = st
		case strings.Contains(st, "actions/setup-go@"):
			steps["setup-go"] = st
		case strings.Contains(st, "name: Restore Go's module downloads"):
			steps["go-mod"] = st
		case strings.Contains(st, "go run ./tools/vmimages"):
			steps["build"] = st
		case strings.Contains(st, "actions/cache/save@"):
			steps["save"] = st
		case strings.Contains(st, "actions/upload-artifact@"):
			steps["upload"] = st
		}
	}
	for _, name := range []string{"restore", "setup-go", "go-mod", "build", "save", "upload"} {
		if steps[name] == "" {
			t.Fatalf("ci.yml's vm-images job has no %s step:\n%s", name, job)
		}
	}
	if i, j := strings.Index(job, steps["restore"]), strings.Index(job, steps["build"]); i > j {
		t.Error("vm-images restores its cache after the build")
	}

	restore := steps["restore"]
	if !strings.Contains(restore, "id: vm-cache") {
		t.Error("vm-images' cache restore has no id: vm-cache, which the other steps read")
	}
	const path = "path: ${{ runner.temp }}/vm-images/${{ matrix.family }}.tar"
	if !strings.Contains(restore, path) || !strings.Contains(steps["save"], path) {
		t.Errorf("vm-images' cache restore and save do not both keep %q", path)
	}
	key := regexp.MustCompile(`key: (vm-image-\$\{\{ matrix\.family \}\}-\$\{\{ runner\.os \}\}-\$\{\{ runner\.arch \}\}-\$\{\{ hashFiles\((.*)\) \}\})\n`).FindStringSubmatch(restore + "\n")
	if key == nil {
		t.Fatalf("vm-images' cache key is not vm-image-<family>-<os>-<arch>-<hashFiles>:\n%s", restore)
	}
	hashed := map[string]bool{}
	for _, f := range strings.Split(key[2], ",") {
		hashed[strings.TrimSpace(f)] = true
	}
	for _, f := range vmImageInputs {
		if !hashed[f] {
			t.Errorf("vm-images' cache key does not hash %s, an input of the image", f)
		}
	}
	// Another key's tar is another image (another ImageRef): the parts
	// would load it and find no image of their tag.
	if strings.Contains(restore, "restore-keys") {
		t.Error("vm-images' cache restore has restore-keys: only the exact key's tar is this image")
	}

	// A hit sets up no Go and builds nothing.
	const miss = "if: steps.vm-cache.outputs.cache-hit != 'true'"
	for _, name := range []string{"setup-go", "go-mod", "build"} {
		if !strings.Contains(steps[name], miss) {
			t.Errorf("vm-images' %s step runs on a cache hit; want %q", name, miss)
		}
	}
	// Saved from main only (docs/ci.md, "The Actions cache budget"), after
	// a build that succeeded, under the key the restore missed.
	save := steps["save"]
	for _, want := range []string{
		"steps.vm-cache.outputs.cache-hit != 'true'",
		"steps.build.outcome == 'success'",
		"github.ref == 'refs/heads/main'",
		"key: ${{ steps.vm-cache.outputs.cache-primary-key }}",
	} {
		if !strings.Contains(save, want) {
			t.Errorf("vm-images' cache save lacks %q:\n%s", want, save)
		}
	}
	if !strings.Contains(steps["build"], "id: build") {
		t.Error("vm-images' build step has no id: build, which the save reads")
	}
	// Hit or miss, the parts get the tar as the run's artifact.
	up := steps["upload"]
	if strings.Contains(up, "if:") || !strings.Contains(up, "name: vm-image-${{ matrix.family }}") ||
		!strings.Contains(up, "path: ${{ runner.temp }}/vm-images") || !strings.Contains(up, "if-no-files-found: error") {
		t.Errorf("vm-images does not upload the tar, built or restored, as vm-image-<family>:\n%s", up)
	}

	// The hashed files are every file the image's tag and build context
	// read: guest/ is embedded, and read, by images.go alone.
	dir := filepath.Join("..", "..", "internal", "service", "compute")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		reads := strings.Contains(string(src), "guestFS") || strings.Contains(string(src), "//go:embed") ||
			regexp.MustCompile(`(?m)^var PublicImages\b`).Match(src)
		if reads && e.Name() != "images.go" {
			t.Errorf("internal/service/compute/%s embeds or reads the VM images' build inputs; add it to vm-images' cache key (vmImageInputs)", e.Name())
		}
	}

	// A build that does run fits the job: two whole attempts and part of
	// a third inside -timeout, and -timeout leaves the job's setup, cache
	// save and upload room in its 15 minutes.
	m := regexp.MustCompile(`go run \./tools/vmimages -timeout (\S+) `).FindStringSubmatch(steps["build"])
	if m == nil {
		t.Fatal("vm-images' build has no -timeout")
	}
	d, err := time.ParseDuration(m[1])
	if err != nil {
		t.Fatal(err)
	}
	if d > 13*time.Minute {
		t.Errorf("vm-images' build -timeout %s leaves the 15-minute job under 2 minutes for its other steps", d)
	}
	if spent := time.Duration(vmimages.Attempts-1)*vmimages.AttemptTimeout + time.Minute; spent > d {
		t.Errorf("vm-images' build -timeout %s leaves the last of %d attempts of %s under a minute", d, vmimages.Attempts, vmimages.AttemptTimeout)
	}
}

// The Cloud SQL ephemeral nightly's parts load Compute Engine's VM images
// from its own vm-images job, as ci.yml's compat parts do, rather than
// build the debian-12 image in each part from the package repositories
// (#2254: when Google's repository replaced the guest agent's pinned
// version, every part's build failed and 17 sql, sqlreplicas and alloydb
// parts failed or timed out on VMs that never started, runs 48138406548
// to 49036253171). The job restores ci.yml's cache by ci.yml's exact key
// and never saves; a part whose instance serves Compute Engine needs the
// job, requires its success and points CLOUDBURROW_VM_IMAGES at the tars.
func TestNightlySQLPartsLoadTheVMImages(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	_, nightly := workflowJobs(t, nightlySQLWorkflow)
	job, ok := nightly["vm-images"]
	if !ok {
		t.Fatal("the nightly has no vm-images job")
	}
	keyRE := regexp.MustCompile(`key: (vm-image-[^\n]*)`)
	ciKey, nKey := keyRE.FindStringSubmatch(ci["vm-images"]), keyRE.FindStringSubmatch(job)
	if ciKey == nil || nKey == nil || ciKey[1] != nKey[1] {
		t.Errorf("the nightly's vm-images cache key %v is not ci.yml's %v", nKey, ciKey)
	}
	if strings.Contains(job, "actions/cache/save@") {
		t.Error("the nightly's vm-images job saves the cache; only ci.yml on main saves it")
	}
	for _, want := range []string{"go run ./tools/vmimages", "name: vm-image-${{ matrix.family }}", "family: [debian-12, ubuntu-2404-lts, rocky-linux-9]"} {
		if !strings.Contains(job, want) {
			t.Errorf("the nightly's vm-images job has no %q", want)
		}
	}
	sql := nightly["sql-ephemeral"]
	for _, want := range []string{
		"needs: [matrix, build, test-binaries, alloydb-images, node-images, vm-images, instance-images, test-images, cloudsql-ml-images]",
		"needs.vm-images.result == 'success' || needs.vm-images.result == 'failure'",
		`echo "vm=$vm" | tee -a "$GITHUB_OUTPUT"`,
		"if: steps.part.outputs.vm == 'true' && needs.vm-images.result != 'success'",
		`fetch-artifact.sh "$RUNNER_TEMP/vm-images" vm-image-debian-12 vm-image-ubuntu-2404-lts vm-image-rocky-linux-9`,
		`echo "CLOUDBURROW_VM_IMAGES=$RUNNER_TEMP/vm-images" >> "$GITHUB_ENV"`,
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("the nightly's sql-ephemeral job has no %q", want)
		}
	}
	if !strings.Contains(nightly["job-durations"], "vm-images") {
		t.Error("the nightly's job-durations does not wait for vm-images")
	}
}

// ci.yml's instance-images job loads the vm-images job's tars rather than
// build Compute Engine's VM images itself (main run 49075073682: alloydb's
// and sqlreplicas' prefetch built rocky-linux-9 from a mirror at 3 to
// 10 kB/s, ran out both 6-minute tries and failed the run): it needs
// vm-images, still runs when vm-images failed (prefetch then builds), and
// points CLOUDBURROW_VM_IMAGES at the tars before the prefetch, which
// loads them (cmd/cloudburrow's buildOnDemand, vmimages.Load), wherever a
// prefetch stores the compute group: remotehosts' walk-through (the
// default groups), or a Compute Engine shard if CI_PREFETCH_ON_DEMAND
// names compute.
func TestInstanceImagesLoadTheVMImages(t *testing.T) {
	_, jobs := workflowJobs(t, "ci.yml")
	job, ok := jobs["instance-images"]
	if !ok {
		t.Fatal("ci.yml has no instance-images job")
	}
	for _, want := range []string{
		"needs: [changes, build, build-onnx, vm-images, test-binaries, kind-node-image]",
		"(needs.vm-images.result == 'success' || needs.vm-images.result == 'failure')",
	} {
		if !strings.Contains(job, want) {
			t.Errorf("ci.yml's instance-images job lacks %q", want)
		}
	}
	steps := strings.Split(job, "\n      - ")
	dl, pf := -1, -1
	for i, st := range steps {
		switch {
		case strings.Contains(st, "name: Download Compute Engine's VM images"):
			dl = i
			for _, want := range []string{
				"if: needs.vm-images.result == 'success'",
				"continue-on-error: true",
				"*,compute,*)",
				`if [ "$SHARD" = remotehosts ]; then want=1; fi`,
				`*,compute,*|*,default,*|*,all,*) want=1 ;;`,
				`.github/scripts/fetch-artifact.sh "$RUNNER_TEMP/vm-images" vm-image-debian-12 vm-image-ubuntu-2404-lts vm-image-rocky-linux-9`,
				`echo "CLOUDBURROW_VM_IMAGES=$RUNNER_TEMP/vm-images" >> "$GITHUB_ENV"`,
			} {
				if !strings.Contains(st, want) {
					t.Errorf("instance-images' VM image download lacks %q:\n%s", want, st)
				}
			}
		case strings.Contains(st, "name: Prefetch the shard's instance images"):
			pf = i
		}
	}
	if dl < 0 || pf < 0 || dl > pf {
		t.Errorf("instance-images does not download the VM images (step %d) before its prefetch (step %d)", dl, pf)
	}
}

// The rocky-linux-9 image reads Rocky Linux's packages from one fixed
// minor release on dl.rockylinux.org (pub, then vault once superseded),
// not through the mirror list, whose mirror served CI at 3 to 10 kB/s in
// main run 49075073682; the build fails when the base is another release.
func TestRockyImageReadsAPinnedRelease(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "internal", "service", "compute", "guest", "Dockerfile.rocky"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	m := regexp.MustCompile(`(?m)^ARG ROCKY_RELEASE=(9\.\d+)$`).FindStringSubmatch(s)
	if m == nil {
		t.Fatal("Dockerfile.rocky has no ARG ROCKY_RELEASE=9.<minor>")
	}
	for _, want := range []string{
		`grep -q "release ${ROCKY_RELEASE} " /etc/rocky-release`,
		`'s|^mirrorlist=|#mirrorlist=|'`,
		"https://dl.rockylinux.org/pub/rocky/${ROCKY_RELEASE}/",
		"https://dl.rockylinux.org/vault/rocky/${ROCKY_RELEASE}/",
		"/etc/yum.repos.d/rocky*.repo",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("Dockerfile.rocky lacks %q", want)
		}
	}
	// A VM's own dnf reads the base's repository files, mirror list and
	// all, as a Compute Engine Rocky Linux VM's does.
	save, restore := "cp -p /etc/yum.repos.d/rocky*.repo /etc/cloudburrow-rocky-repos/", "cp -p /etc/cloudburrow-rocky-repos/*.repo /etc/yum.repos.d/"
	if i, j, k := strings.Index(s, save), strings.LastIndex(s, "dnf -y install"), strings.Index(s, restore); i < 0 || k < j || i > j {
		t.Error("Dockerfile.rocky does not save the base's repository files before pinning them and put them back after its last dnf install")
	}
	if i, j := strings.Index(s, "ARG ROCKY_RELEASE="), strings.Index(s, "dnf -y install"); i < 0 || j < i {
		t.Error("Dockerfile.rocky installs packages before it pins ROCKY_RELEASE's repositories")
	}
}
