//go:build upgrade

package upgrade

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/statefmt"
)

// OlderRelease is the release whose state this one must load, the one a
// run of the test by hand upgrades from. It is the latest published
// release; move it forward with each release (docs/install.md,
// "Upgrading"), adding it to olderReleases and CIReleases.
// CLOUDBURROW_UPGRADE_OLDER picks another of olderReleases.
const OlderRelease = "v1.0.4"

// CIReleases are the releases the upgrade promise covers (#2624): the
// latest published release, and the two before it. The Upgrade test
// workflow upgrades from each, one job a part each, as well as from the
// newest published release. The workflow reads this line through
// .github/scripts/upgrade-releases.sh, which upgrades only from published
// releases: an entry newer than the newest published release is left out
// until its release is published, and any other unpublished one fails the
// run. A release reads it too (scripts/upgrade-policy.sh, in release.yml's
// release-notes job): it refuses while either of the two published
// releases before its tag, the ones its notes promise, is missing here
// (#3368), so move this forward after every release.
const CIReleases = "v1.0.4 v1.0.3 v1.0.2"

// CIParts are the parts of the test the workflow runs, one job each per
// release, so that no job runs over 12 minutes (docs/ci.md). The workflow
// reads this line.
const CIParts = "core infra alloydb"

// parts are the services each part of the test brings up, all of which
// every release of olderReleases serves, and, for a part that leaves some
// of the others out, the services it seeds (projects are always served).
// core is the data services; infra is the default services with
// Kubernetes Engine and Compute Engine, whose clusters and VMs are kind
// clusters and containers of their own; alloydb is the default services
// with AlloyDB, and a Cloud Run service with a Cloud Storage volume and an
// Eventarc trigger (volumetrigger_test.go); AlloyDB's servers run the images the workflow's alloydb-images
// job built and the part loads (#3368: in core, AlloyDB's first server
// built them, about 7.5 minutes on a runner, and no core job finished
// within 12). Every service is in one part. CLOUDBURROW_UPGRADE_PART picks
// one (default core).
var parts = map[string]struct {
	services string
	seeds    map[string]bool
}{
	"core": {services: "storage,pubsub,tasks,run,secretmanager,firestore,datastore,bigtable,spanner,cloudsql,bigquery,memorystore,cloudsql-mysql,scheduler,logging,kms"},
	"infra": {services: "storage,pubsub,tasks,run,secretmanager,gke,compute", seeds: map[string]bool{
		"storage": true, "pubsub": true, "tasks": true, "secretmanager": true, "projects": true, "gke": true, "compute": true}},
	"alloydb": {services: "storage,pubsub,tasks,run,secretmanager,alloydb", seeds: map[string]bool{
		"storage": true, "pubsub": true, "tasks": true, "secretmanager": true, "projects": true, "alloydb": true}},
}

// servedBy is the set of services a part's instance serves, projects
// included: what its seeds may write.
func servedBy(pt string) map[string]bool {
	out := map[string]bool{"projects": true}
	for _, s := range strings.Split(parts[pt].services, ",") {
		out[s] = true
	}
	return out
}

// seedFailures are the seeds that failed but must not: those of every
// service the part serves, written by a release the upgrade promise covers
// (CIReleases). A failed seed only leaves its service out of what is
// verified after the upgrade, so without this a run could pass having
// upgraded nothing of AlloyDB, a GKE cluster or a VM (#2624). Releases
// before the promise (olderReleases' others) are still only logged.
func seedFailures(tag, pt string, seeded map[string]error) []string {
	if !slices.Contains(strings.Fields(CIReleases), tag) {
		return nil
	}
	served := servedBy(pt)
	var out []string
	for _, s := range sortedKeys(seeded) {
		if err := seeded[s]; err != nil && served[s] {
			out = append(out, fmt.Sprintf("%s: %v", s, err))
		}
	}
	return out
}

// part is the part under test.
func part(t *testing.T) string {
	t.Helper()
	p := os.Getenv("CLOUDBURROW_UPGRADE_PART")
	if p == "" {
		p = "core"
	}
	if _, ok := parts[p]; !ok {
		t.Fatalf("CLOUDBURROW_UPGRADE_PART=%s: no such part", p)
	}
	return p
}

// olderRelease is what one earlier release keeps, for the test to expect.
type olderRelease struct {
	// kept are the services whose state the release keeps across a stop
	// in persistent mode; the others ran in memory in it, so there is
	// nothing of theirs to upgrade.
	kept map[string]bool
	// inArchive are the services its `state save` captures.
	inArchive map[string]bool
	// storageBytesOnly: its state directory holds Cloud Storage's buckets
	// and bytes alone (see bytesOnly).
	storageBytesOnly bool
	// portBase: it takes --port-base, which moves every port the fixed
	// ones do not name off the defaults.
	portBase bool
	// format is the state format it writes: statefmt.Legacy for a release
	// from before state-format.json, which writes none.
	format int
}

// sinceV02 is what v0.2.0 and every release since keep and capture: the
// restart probes of docs/install.md's "What survives a restart" still say
// the same of v0.14.0, v0.15.0, v0.16.0 and v1.0.0 to v1.0.4, whose `state
// save` registers the same services as v0.2.0's (cmd/cloudburrow/adminapi.go). Pub/Sub,
// Spanner, BigQuery, Bigtable and Logging's entries are held in memory, so
// a stop loses them in the older release itself; Pub/Sub's resources come
// back from the archive. AlloyDB's clusters and their data, Kubernetes
// Engine's clusters and their workloads, and Compute Engine's VMs and
// their disks are kept (#2624); the releases before v0.14.0 are never
// asked about them, since the infra part and AlloyDB run only in CI.
func sinceV02() olderRelease {
	return olderRelease{
		kept: map[string]bool{
			"storage": true, "tasks": true, "secretmanager": true, "kms": true, "scheduler": true, "projects": true,
			"datastore": true, "firestore": true, "cloudsql": true, "cloudsql-mysql": true, "memorystore": true,
			"alloydb": true, "gke": true, "compute": true,
		},
		inArchive: map[string]bool{
			"storage": true, "tasks": true, "secretmanager": true, "projects": true, "cloudsql": true,
			"scheduler": true, "pubsub": true,
		},
		portBase: true,
	}
}

// recordsFormat is a release since v1.0.0: it keeps and captures what
// sinceV02 does, and records its directory's state format f in
// state-format.json.
func recordsFormat(f int) olderRelease {
	r := sinceV02()
	r.format = f
	return r
}

var olderReleases = map[string]olderRelease{
	// The 1.0 releases write the state format this release writes (1),
	// recorded in state-format.json, and serve every service of both parts.
	"v1.0.4": recordsFormat(1),
	"v1.0.3": recordsFormat(1),
	"v1.0.2": recordsFormat(1),
	"v1.0.1": recordsFormat(1),
	"v1.0.0": recordsFormat(1),
	// The last releases before the state directory recorded its format
	// (#2624): this release migrates their directories from it. v0.16.0
	// was tagged but never published (#3062), so only a run by hand,
	// which builds it from its tag, upgrades from it.
	"v0.16.0": sinceV02(),
	"v0.15.0": sinceV02(),
	"v0.14.0": sinceV02(),
	// The restart probes of docs/install.md's "What survives a restart":
	// Firestore is kept now; Pub/Sub, Spanner, BigQuery, Bigtable and
	// Logging's entries are not. The archive adds Scheduler and Pub/Sub's
	// resources (#880).
	"v0.2.0": sinceV02(),
	// Pub/Sub, Firestore, Bigtable, Spanner, BigQuery and Logging ran in
	// memory, and Cloud Storage on the volume of the server before the
	// builtin one (#519, migrated by #1606).
	"v0.1.0": {
		kept: map[string]bool{
			"storage": true, "tasks": true, "secretmanager": true, "kms": true, "scheduler": true, "projects": true,
			"datastore": true, "cloudsql": true, "cloudsql-mysql": true, "memorystore": true,
		},
		inArchive: map[string]bool{
			"storage": true, "tasks": true, "secretmanager": true, "projects": true, "cloudsql": true,
		},
		storageBytesOnly: true,
	},
}

// older is the release under test: OlderRelease, or the one
// CLOUDBURROW_UPGRADE_OLDER names.
func older(t *testing.T) (string, olderRelease) {
	t.Helper()
	tag := OlderRelease
	if v := os.Getenv("CLOUDBURROW_UPGRADE_OLDER"); v != "" {
		tag = v
	}
	r, ok := olderReleases[tag]
	if !ok {
		t.Fatalf("no expectations for %s: add it to olderReleases", tag)
	}
	return tag, r
}

// dirExpected is what the state directory brings back from r.
func (r olderRelease) dirExpected(seeded map[string]error) map[string]bool {
	want := expected(seeded, r.kept)
	if r.storageBytesOnly {
		want = bytesOnly(want)
	}
	return want
}

// ports gives both releases the same fixed ports, so one env reaches both.
func ports(base int) []string {
	var out []string
	for i, p := range []string{"control", "console", "ingress", "metadata", "storage", "pubsub", "tasks", "run",
		"secrets", "resourcemanager", "scheduler", "logging", "firestore", "datastore", "bigtable", "spanner",
		"bigquery", "bigquery-storage", "memorystore", "cloudsql-mysql", "kms"} {
		out = append(out, "--port-"+p, fmt.Sprint(base+i))
	}
	// The connectors' listeners too: their defaults (3307, 5433) are any
	// other instance's on this machine, such as one a developer keeps.
	return append(out, "--cloudsql-connector", fmt.Sprintf("127.0.0.1:%d", base+50),
		"--alloydb-connector", fmt.Sprintf("127.0.0.1:%d", base+51))
}

// TestUpgradeFromOlderRelease builds OlderRelease, seeds a persistent
// instance with it and stops it, then brings the same state directory up
// with this release and reads everything back, and checks the directory is
// recorded in this release's state format; then it loads the older
// release's `state save` archive into this release and reads that back;
// last, it stops the instance and wants `up` to refuse its directory once
// it is marked as a newer release's (#2624).
//
// It needs Docker and kind, and takes 4 to 6 minutes (11 for the whole CI job):
//
//	CLOUDBURROW_UPGRADE_BIN=$PWD/bin/cloudburrow go test -tags upgrade -timeout 90m ./test/upgrade/
//
// CLOUDBURROW_UPGRADE_OLD_BIN is OlderRelease's published binary, from the
// repository's GitHub release (`gh release download`), as the Upgrade test
// workflow passes it (#1714); without it the test builds OlderRelease from
// its tag, in a worktree of this repository.
// CLOUDBURROW_UPGRADE_OLDER tests the upgrade from another release of
// olderReleases (v0.1.0) instead of OlderRelease.
// CLOUDBURROW_UPGRADE_PORT_BASE picks the ports (default 29300; this release,
// and an older one that takes --port-base, also take the hundred after them),
// and CLOUDBURROW_UPGRADE_NAME the instance's name (default
// upgrade-<release>).
func TestUpgradeFromOlderRelease(t *testing.T) {
	newBin := os.Getenv("CLOUDBURROW_UPGRADE_BIN")
	if newBin == "" {
		t.Skip("set CLOUDBURROW_UPGRADE_BIN to this release's binary")
	}
	base := 29300
	if v := os.Getenv("CLOUDBURROW_UPGRADE_PORT_BASE"); v != "" {
		fmt.Sscan(v, &base)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testBudget(t, 80*time.Minute))
	defer cancel()
	tmp := t.TempDir()
	tag, rel := older(t)
	oldBin := olderBinary(t, tag, tmp)
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	name := "upgrade-" + strings.ReplaceAll(strings.TrimPrefix(tag, "v"), ".", "-")
	if v := os.Getenv("CLOUDBURROW_UPGRADE_NAME"); v != "" {
		name = v
	}
	pt := part(t)
	common := append([]string{"--name", name, "--state-dir", stateDir, "--services", parts[pt].services}, ports(base)...)
	bundled := false
	bundle := func() {
		dir := os.Getenv("CLOUDBURROW_UPGRADE_LOGS")
		if dir == "" || bundled {
			return
		}
		bundled = true
		dctx, cancel := context.WithTimeout(context.Background(), diagnoseTime)
		defer cancel()
		if out, err := exec.CommandContext(dctx, newBin, "diagnose", "-o", filepath.Join(dir, name+"-bundle.tar.gz"),
			"--name", name, "--state-dir", stateDir).CombinedOutput(); err != nil {
			t.Logf("no diagnostics bundle: %v\n%s", err, redact(out))
		}
	}
	t.Cleanup(func() {
		// CLOUDBURROW_UPGRADE_LOGS keeps the instance's up.log, which names
		// the images up built, for removing them afterwards, and on a failure
		// the instance's bug-report bundle, which CI uploads (#1714).
		if dir := os.Getenv("CLOUDBURROW_UPGRADE_LOGS"); dir != "" {
			if b, err := os.ReadFile(filepath.Join(stateDir, name, "up.log")); err == nil {
				_ = os.WriteFile(filepath.Join(dir, name+"-up.log"), b, 0o600)
			}
			if t.Failed() {
				bundle()
			}
		}
		_ = exec.Command(newBin, "stop", "--name", name, "--state-dir", stateDir).Run()
		_ = exec.Command(newBin, "delete", "--name", name, "--state-dir", stateDir).Run()
	})

	// This release's other surfaces (it serves more) are moved clear of
	// the defaults with --port-base, and so are an older release's when it
	// takes the flag; the two never run at once.
	moved := append([]string{"--port-base", fmt.Sprint(base + 100)}, common...)
	olderFlags := common
	if rel.portBase {
		olderFlags = moved
	}
	up(t, oldBin, append([]string{"--mode", "persistent"}, olderFlags...))
	old := connect(t, oldBin, name, stateDir, olderFlags)
	old.env[checksNoCredential] = tag
	old.served = parts[pt].seeds
	if old.served == nil {
		old.served = servedBy(pt)
	}
	seeded := seed(ctx, t, old)
	for _, f := range seedFailures(tag, pt, seeded) {
		t.Errorf("seed with %s: %s", tag, f)
	}
	// A Cloud Run revision with a service account of its own, deployed by
	// the older release under its account host of then (#3388): after
	// the upgrade the same revision must be told its account and minted
	// its token, with no redeploy. The core part serves Cloud Run.
	var runRevision string
	if pt == "core" {
		rev, err := newRunIdentityInstance(old, stateDir, name).seedRunIdentity(ctx, t)
		if err != nil {
			t.Errorf("seed a Cloud Run revision with %s: %v", tag, err)
		}
		runRevision = rev
	}
	// A service with a Cloud Storage volume and an Eventarc trigger, which
	// must work after the upgrade with no step of the user's (#3443).
	var volumeRevision, triggerSub string
	if pt == "alloydb" {
		var err error
		if volumeRevision, triggerSub, err = newRunIdentityInstance(old, stateDir, name).seedVolumeTrigger(ctx, t); err != nil {
			t.Errorf("seed a Cloud Storage volume and a trigger with %s: %v", tag, err)
		}
	}
	archive := filepath.Join(tmp, "older.tar.gz")
	cli(t, oldBin, append([]string{"state", "save", archive}, olderFlags...)...)
	cli(t, oldBin, "stop", "--name", name, "--state-dir", stateDir)

	// The same state directory under this release. From v0.1.0, Cloud
	// Storage is migrated from the volume the older server kept it on into
	// the builtin server (#1606), with what that server still had.
	before := olderStateFormat(t, filepath.Join(stateDir, name), tag, rel)
	up(t, newBin, append([]string{"--mode", "persistent"}, moved...))
	cur := connect(t, newBin, name, stateDir, moved)
	report(t, "state directory", verify(ctx, t, cur, rel.dirExpected(seeded)))
	if t.Failed() {
		// While the instance still runs: the test stops it below (#3430).
		bundle()
	}
	if ctx.Err() != nil {
		t.Fatal("the time for the upgrade ran out; the rest of the test is not run")
	}
	if runRevision != "" {
		if err := newRunIdentityInstance(cur, stateDir, name).verifyRunIdentity(ctx, t, runRevision); err != nil {
			t.Errorf("the older release's Cloud Run revision: %v", err)
		}
	}
	if volumeRevision != "" {
		in := newRunIdentityInstance(cur, stateDir, name)
		if err := in.verifyVolume(ctx, t, volumeRevision); err != nil {
			t.Errorf("the older release's Cloud Storage volume: %v", err)
		}
		// Lost by the older release's stop, as by any (volumetrigger_test.go).
		if _, err := in.createTrigger(ctx, t); err != nil {
			t.Errorf("make the trigger again: %v", err)
		}
	}
	// The older release's Secrets, Secret Manager's payloads among them,
	// were stored unencrypted; this one rewrote them encrypted (#3385).
	secretsEncrypted(ctx, t, stateDir, name)
	checkStateFormat(t, filepath.Join(stateDir, name), rel, before)

	// The older archive, loaded into this release.
	cli(t, newBin, append([]string{"state", "load", archive}, moved...)...)
	report(t, "state load", verify(ctx, t, cur, expected(seeded, rel.inArchive)))
	if volumeRevision != "" {
		if err := newRunIdentityInstance(cur, stateDir, name).verifyTrigger(ctx, t, triggerSub); err != nil {
			t.Errorf("the older release's trigger subscription: %v", err)
		}
	}
	if t.Failed() {
		bundle()
	}

	// And a directory a newer release wrote is refused, before anything
	// is touched (#2624).
	cli(t, newBin, "stop", "--name", name, "--state-dir", stateDir)
	refusesNewerFormat(t, newBin, filepath.Join(stateDir, name), append([]string{"--mode", "persistent"}, moved...))
}

// diagnoseTime bounds `cloudburrow diagnose` after a failure, and
// evidenceTime is what the test keeps of go test's -timeout for that and for
// stopping and deleting the instance.
const (
	diagnoseTime = time.Minute
	evidenceTime = 2*time.Minute + 30*time.Second
)

// testBudget is how long the test's own work may take: d, or less when go
// test's -timeout comes sooner, less evidenceTime. That timeout ends the
// process at once, with no cleanup, so a wait it cut short said neither what
// it waited for nor left a bundle (#3430: 4 of 10 infra jobs).
func testBudget(t *testing.T, d time.Duration) time.Duration {
	if end, ok := t.Deadline(); ok {
		d = min(d, time.Until(end)-evidenceTime)
	}
	return d
}

// secretsEncrypted fails the test if the instance's etcd holds a Secret
// stored without secretbox encryption (#3385), read from etcd itself in the
// node, and checks the key is owner-only in the state directory.
func secretsEncrypted(ctx context.Context, t *testing.T, stateDir, name string) {
	t.Helper()
	if fi, err := os.Stat(filepath.Join(stateDir, name, "etcd-encryption-key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("etcd encryption key: %v, mode %v; want a 0600 file", err, fi)
	}
	cluster := "cloudburrow"
	if name != cluster {
		cluster += "-" + name
	}
	out, err := kubectl(ctx, filepath.Join(stateDir, name, "kubeconfig"), "", "-n", "kube-system", "exec", "etcd-"+cluster+"-control-plane", "--",
		"etcdctl", "--endpoints=https://127.0.0.1:2379", "--cacert=/etc/kubernetes/pki/etcd/ca.crt",
		"--cert=/etc/kubernetes/pki/etcd/server.crt", "--key=/etc/kubernetes/pki/etcd/server.key",
		"get", "/registry/secrets/", "--prefix", "-w", "json")
	if err != nil {
		t.Errorf("read Secrets from etcd: %v", err)
		return
	}
	var resp struct {
		KVs []struct {
			Key   []byte `json:"key"`
			Value []byte `json:"value"`
		} `json:"kvs"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil || len(resp.KVs) == 0 {
		t.Errorf("read Secrets from etcd: %v, %d keys", err, len(resp.KVs))
		return
	}
	for _, kv := range resp.KVs {
		if !strings.HasPrefix(string(kv.Value), "k8s:enc:secretbox:v1:") {
			t.Errorf("etcd holds %s unencrypted", kv.Key)
		}
	}
}

// olderStateFormat checks the record the older release left in its stopped
// directory, and returns it: none from a release before the record (every
// one up to v0.16.0), its own format from one since v1.0.0.
func olderStateFormat(t *testing.T, dir, tag string, rel olderRelease) *statefmt.Record {
	t.Helper()
	rec, err := statefmt.Read(dir)
	switch {
	case err != nil:
		t.Fatalf("%s's state format record: %v", tag, err)
	case rel.format == statefmt.Legacy && rec != nil:
		t.Errorf("%s wrote a state format record, which olderReleases says it predates: %+v", tag, rec)
	case rel.format != statefmt.Legacy && (rec == nil || rec.Format != rel.format || rec.WrittenBy != tag):
		t.Errorf("%s's state format record: %+v, want format %d written by %s", tag, rec, rel.format, tag)
	}
	return rec
}

// checkStateFormat checks that this release recorded the directory in its
// format (#2624): migrated from the older release's, one step at a time,
// when that is older, with the older release's own migrations kept, and
// with no step added when the older release wrote this format already.
func checkStateFormat(t *testing.T, dir string, rel olderRelease, before *statefmt.Record) {
	t.Helper()
	rec, err := statefmt.Read(dir)
	if err != nil || rec == nil {
		t.Errorf("state format record after the upgrade: %+v, %v", rec, err)
		return
	}
	if rec.Format != statefmt.Current {
		t.Errorf("state format record after the upgrade: %+v, want format %d", rec, statefmt.Current)
		return
	}
	var kept []statefmt.Migration
	if before != nil {
		kept = before.Migrations
	}
	if len(rec.Migrations) < len(kept) {
		t.Errorf("state format record after the upgrade: %+v, lost the migrations the older release recorded (%+v)", rec, kept)
		return
	}
	for i, m := range kept {
		if rec.Migrations[i].From != m.From || rec.Migrations[i].To != m.To || rec.Migrations[i].By != m.By {
			t.Errorf("state format record after the upgrade: migration %d is %+v, the older release recorded %+v", i, rec.Migrations[i], m)
		}
	}
	added := rec.Migrations[len(kept):]
	if rel.format == statefmt.Current {
		if len(added) != 0 {
			t.Errorf("state format record after the upgrade: %+v, migrated a directory already in format %d", rec, statefmt.Current)
		}
		return
	}
	if len(added) == 0 || added[0].From != rel.format || added[len(added)-1].To != statefmt.Current {
		t.Errorf("state format record after the upgrade: %+v, want format %d migrated from %d", rec, statefmt.Current, rel.format)
	}
}

// refusesNewerFormat marks the stopped instance's directory as a newer
// release's, wants `up` to refuse it with the downgrade message and to
// leave the record as it was, then puts the record back.
func refusesNewerFormat(t *testing.T, bin, dir string, flags []string) {
	t.Helper()
	rec, err := statefmt.Read(dir)
	if err != nil || rec == nil {
		t.Fatalf("state format record: %+v, %v", rec, err)
	}
	newer := *rec
	newer.Format, newer.WrittenBy = statefmt.Current+1, "v99.0.0"
	if err := statefmt.Write(dir, newer); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bin, append([]string{"up", "--detach", "--detach-timeout", "2m"}, flags...)...).CombinedOutput()
	if err == nil {
		t.Errorf("up of a directory in state format %d succeeded:\n%s", newer.Format, redact(out))
	} else if !strings.Contains(string(out), "downgrading is not supported") || !strings.Contains(string(out), "v99.0.0") {
		t.Errorf("up of a newer state format: %v, without the downgrade message:\n%s", err, redact(out))
	}
	if got, err := statefmt.Read(dir); err != nil || got == nil || got.Format != newer.Format {
		t.Errorf("the refusal changed the record: %+v, %v", got, err)
	}
	if err := statefmt.Write(dir, *rec); err != nil {
		t.Fatal(err)
	}
}

// expected is the services that were seeded and that kept their state.
func expected(seeded map[string]error, kept map[string]bool) map[string]bool {
	out := map[string]bool{}
	for s, err := range seeded {
		if err == nil && kept[s] {
			out[s] = true
		}
	}
	return out
}

// bytesOnly checks Cloud Storage's buckets and bytes, not its objects'
// content type and metadata, which v0.1.0's server forgot itself across a
// restart of its cluster (seen with v0.1.0 alone), so its volume does not hold them.
func bytesOnly(want map[string]bool) map[string]bool {
	if want["storage"] {
		delete(want, "storage")
		want["storage-bytes"] = true
	}
	return want
}

func report(t *testing.T, what string, rs map[string]error) {
	t.Helper()
	for _, s := range sortedKeys(rs) {
		if rs[s] != nil {
			t.Errorf("%s: %s: %v", what, s, rs[s])
		}
	}
}

// olderBinary is the older release's CLI: the published one that
// CLOUDBURROW_UPGRADE_OLD_BIN names, which must say it is that release, or
// else one built from the tag.
func olderBinary(t *testing.T, tag, dir string) string {
	t.Helper()
	bin := os.Getenv("CLOUDBURROW_UPGRADE_OLD_BIN")
	if bin == "" {
		return buildRelease(t, tag, dir)
	}
	out, err := exec.Command(bin, "version").CombinedOutput()
	if err != nil {
		t.Fatalf("%s version: %v\n%s", bin, err, out)
	}
	if !strings.HasPrefix(string(out), "cloudburrow "+tag+" ") {
		t.Fatalf("CLOUDBURROW_UPGRADE_OLD_BIN is not %s: %s", tag, out)
	}
	return bin
}

// buildRelease builds the CLI at tag into dir, from a worktree of this
// repository.
func buildRelease(t *testing.T, tag, dir string) string {
	t.Helper()
	src := filepath.Join(dir, "src-"+tag)
	if out, err := exec.Command("git", "worktree", "add", "--detach", src, tag).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add %s: %v\n%s", tag, err, out)
	}
	t.Cleanup(func() { _ = exec.Command("git", "worktree", "remove", "--force", src).Run() })
	bin := filepath.Join(dir, "cloudburrow-"+tag)
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags",
		"-X github.com/cloudburrow/cloudburrow/internal/version.Version="+tag, "-o", bin, "./cmd/cloudburrow")
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", tag, err, out)
	}
	return bin
}

func cli(t *testing.T, bin string, args ...string) {
	t.Helper()
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", filepath.Base(bin), args[0], err, redact(out))
	}
}

func up(t *testing.T, bin string, args []string) {
	t.Helper()
	cli(t, bin, append([]string{"up", "--detach", "--detach-timeout", "20m"}, args...)...)
}

var pgHost = regexp.MustCompile(`cloudsql host (127\.0\.0\.1:\d+)`)

// connect reads the running instance's endpoints.
func connect(t *testing.T, bin, name, stateDir string, common []string) instance {
	t.Helper()
	in := instance{env: readEnv(t, bin, common...), project: name}
	if log, err := os.ReadFile(filepath.Join(stateDir, name, "up.log")); err == nil {
		if m := pgHost.FindAllSubmatch(log, -1); len(m) > 0 {
			in.pgAddr = string(m[len(m)-1][1])
		}
	}
	if p := in.env["GOOGLE_CLOUD_PROJECT"]; p != "" {
		in.project = p
	}
	return in
}

var tokenish = regexp.MustCompile(`(?i)((token|password)[^=:]*[=:]\s*['"]?)[A-Za-z0-9._~+/=-]+`)

func redact(b []byte) string { return tokenish.ReplaceAllString(string(b), "$1<redacted>") }

// TestSeedRunning and TestVerifyRunning seed, and read back, an instance
// that is already running, for checking an upgrade by hand. They take the
// binary and the flags the instance was started with:
//
//	CLOUDBURROW_UPGRADE_RUNNING="bin|--name x --state-dir y ..." go test -tags upgrade -run TestSeedRunning ./test/upgrade/
//
// CLOUDBURROW_UPGRADE_EXPECT is "dir" or "archive", the set TestVerifyRunning
// checks, of the release CLOUDBURROW_UPGRADE_OLDER names (default OlderRelease).
func TestSeedRunning(t *testing.T) {
	in := running(t)
	// Seeding is of the older release, which may mint no token.
	in.env[checksNoCredential] = "running"
	for s, err := range seed(context.Background(), t, in) {
		if err != nil {
			t.Logf("not seeded: %s: %v", s, err)
		}
	}
}

func TestVerifyRunning(t *testing.T) {
	in := running(t)
	_, rel := older(t)
	all := map[string]error{}
	for s := range rel.kept {
		all[s] = nil
	}
	want := rel.dirExpected(all)
	if os.Getenv("CLOUDBURROW_UPGRADE_EXPECT") == "archive" {
		want = rel.inArchive
	}
	report(t, "verify", verify(context.Background(), t, in, want))
}

func running(t *testing.T) instance {
	t.Helper()
	spec := os.Getenv("CLOUDBURROW_UPGRADE_RUNNING")
	if spec == "" {
		t.Skip("set CLOUDBURROW_UPGRADE_RUNNING to bin|flags")
	}
	bin, flags, _ := strings.Cut(spec, "|")
	args := strings.Fields(flags)
	var name, stateDir string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--name":
			name = args[i+1]
		case "--state-dir":
			stateDir = args[i+1]
		}
	}
	return connect(t, bin, name, stateDir, args)
}
