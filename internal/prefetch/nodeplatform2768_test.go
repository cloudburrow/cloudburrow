package prefetch

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

const (
	mysql56Ref = "mysql:5.6@sha256:897086d07d1efa876224b147397ea8d3147e61dd84dce963aace1d5e9dc2802d"
	mysql84Ref = "mysql:8.4@sha256:0744ee5ef89ce6ccfa13de3e579fe6b9e27f93dd70da9c06d2c908b1b193fb8d"
)

func arm64NodePrefetcher(t *testing.T, r Runner, out *bytes.Buffer) *Prefetcher {
	t.Helper()
	return &Prefetcher{Cache: Cache{Dir: t.TempDir(), Arch: "arm64"}, Runner: r, Platform: "linux/arm64", Out: out,
		Node: func(context.Context) (string, func(), error) { return "helper-node", func() {}, nil }}
}

// The on-demand node images of a plan carry the one platform each is
// published for (#2768): MySQL 5.6's server is linux/amd64 only.
func TestOnDemandNodeImagesCarryTheirPlatform2768(t *testing.T) {
	t.Parallel()
	plan := Plan{OnDemand: map[string][]string{"mysql": {mysql56Ref, mysql84Ref}},
		OnDemandNodePlatform: map[string]string{mysql56Ref: "linux/amd64"}}
	got := map[string]string{}
	for _, a := range OnDemandArtifacts(plan) {
		got[a.Ref] = a.Platform
	}
	if got[mysql56Ref] != "linux/amd64" || got[mysql84Ref] != "" {
		t.Errorf("platforms %v, want MySQL 5.6's linux/amd64 alone", got)
	}
}

// On an arm64 host, an on-demand node image published for linux/amd64
// only is pulled, fetched and exported for linux/amd64 and stored under
// images/linux-amd64/, checked for that platform (#2768).
func TestStoreNodeImagesStoresAnAMD64OnlyImageOnARM64_2768(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{present: map[string]bool{}, archive: platformArchive(t, "linux", "amd64")}
	var out bytes.Buffer
	p := arm64NodePrefetcher(t, r, &out)
	a := Artifact{Kind: NodeImage, Ref: mysql56Ref, Optional: true, Group: "mysql", Platform: "linux/amd64"}
	if err := p.StoreNodeImages(context.Background(), []Artifact{a}); err != nil {
		t.Fatal(err)
	}
	calls := r.joined()
	for _, step := range []string{" images pull --platform linux/amd64 ", " content fetch --platform linux/amd64 ",
		" images export --platform linux/amd64 "} {
		if !strings.Contains(calls, step) {
			t.Errorf("no%s:\n%s", step, calls)
		}
	}
	if strings.Contains(calls, "linux/arm64") {
		t.Errorf("asked for linux/arm64:\n%s", calls)
	}
	if !p.Cache.Has(a) || filepath.Base(filepath.Dir(p.Cache.Path(a))) != "linux-amd64" {
		t.Fatalf("not cached under images/linux-amd64/: %s (has %v)", p.Cache.Path(a), p.Cache.Has(a))
	}
	if got, err := ArchivePlatform(p.Cache.Path(a)); err != nil || got != "linux/amd64" {
		t.Errorf("cached as %q (%v)", got, err)
	}
}

// An optional node image that cannot be stored (exported for another
// platform than the cache's, or its content fetch failing) is left out
// in one line, after one export, and the rest are stored: prefetch goes
// on (#2768). A required one still fails.
func TestStoreNodeImagesLeavesOutAnOptionalImageItCannotStore2768(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{present: map[string]bool{}, archive: platformArchive(t, "linux", "amd64")}
	var out bytes.Buffer
	p := arm64NodePrefetcher(t, r, &out)
	a := Artifact{Kind: NodeImage, Ref: mysql56Ref, Optional: true, Group: "mysql"}
	if err := p.StoreNodeImages(context.Background(), []Artifact{a}); err != nil {
		t.Fatalf("an optional image of another platform: %v", err)
	}
	if n := strings.Count(r.joined(), " images export "); n != 1 {
		t.Errorf("exported %d times, want 1: another platform's archive is that every time", n)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, "  not storing the on-demand "+mysql56Ref+": ") || !strings.Contains(last, "is for linux/amd64, not linux/arm64") {
		t.Errorf("the skip is not said in one line naming it: %q", out.String())
	}
	if p.Cache.Has(a) {
		t.Error("cached an archive of another platform")
	}
	a.Optional = false
	err := p.StoreNodeImages(context.Background(), []Artifact{a})
	var wrong *WrongPlatformError
	if !errors.As(err, &wrong) {
		t.Errorf("a required image of another platform: %v, want WrongPlatformError", err)
	}

	f := &fetchFails{fakeRunner: fakeRunner{present: map[string]bool{}, archive: platformArchive(t, "linux", "arm64")}, ref: mysql56Ref}
	out.Reset()
	p = arm64NodePrefetcher(t, f, &out)
	arts := []Artifact{{Kind: NodeImage, Ref: mysql56Ref, Optional: true, Group: "mysql"},
		{Kind: NodeImage, Ref: mysql84Ref, Optional: true, Group: "mysql"}}
	if err := p.StoreNodeImages(context.Background(), arts); err != nil {
		t.Fatalf("an optional image whose content fetch fails: %v", err)
	}
	if p.Cache.Has(arts[0]) || !p.Cache.Has(arts[1]) {
		t.Errorf("cached %v and %v, want the second alone", p.Cache.Has(arts[0]), p.Cache.Has(arts[1]))
	}
	if !strings.Contains(out.String(), "  not storing the on-demand "+mysql56Ref+": fetch "+mysql56Ref+"'s content: ") {
		t.Errorf("the skip is not said: %q", out.String())
	}
}

// fetchFails is fakeRunner whose node's content fetch of ref fails.
type fetchFails struct {
	fakeRunner
	ref string
}

func (f *fetchFails) Run(ctx context.Context, name string, args ...string) (string, error) {
	c := name + " " + strings.Join(args, " ")
	if strings.Contains(c, " content fetch ") && strings.HasSuffix(c, CanonicalName(f.ref)) {
		f.record(name, args)
		return "", errors.New("no match for platform in manifest: not found")
	}
	return f.fakeRunner.Run(ctx, name, args...)
}
