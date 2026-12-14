package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/httpfetch/httpfetchtest"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// offlineUp runs the rest of the test as an `up --offline` instance would.
func offlineUp(t *testing.T) {
	t.Helper()
	upOffline.Store(true)
	t.Cleanup(func() { upOffline.Store(false) })
}

// #2759 (live): an `up --offline` instance whose cache was prefetched with
// --dataproc-versions=1.2,2.2,2.3 fetched the BigQuery connector for Spark
// 4.0 from Maven Central when a runtime 3.0 session started. Offline, a
// pinned download the cache lacks is refused, naming it, and nothing is
// requested; one the cache holds is used.
func TestOfflineUpRefusesAnUncachedDownload2759(t *testing.T) {
	fastPinnedFetch(t)
	jar := []byte("spark-4.0-bigquery")
	srv := httpfetchtest.New(t, jar)
	dir := t.TempDir()
	missing := filepath.Join(dir, "spark-4.0-bigquery.jar")
	offlineUp(t)
	_, err := fetchPinned(context.Background(), missing, srv.URL+"/spark-4.0-bigquery.jar", hexSum(jar),
		"the BigQuery connector for Spark 4.0", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "up --offline") ||
		!strings.Contains(err.Error(), "the BigQuery connector for Spark 4.0") || !strings.Contains(err.Error(), "--dataproc-versions") {
		t.Fatalf("fetchPinned offline = %v, want a refusal naming the connector and --dataproc-versions", err)
	}
	if n := len(srv.Requests()); n != 0 {
		t.Fatalf("offline fetchPinned sent %d requests", n)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("offline fetchPinned left a file: %v", err)
	}
	cached := filepath.Join(dir, "spark-3.5-bigquery.jar")
	if err := os.WriteFile(cached, jar, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := fetchPinned(context.Background(), cached, srv.URL+"/x.jar", hexSum(jar), "cached", io.Discard); err != nil || got != cached {
		t.Fatalf("offline fetchPinned of a cached file = %q, %v", got, err)
	}
	if n := len(srv.Requests()); n != 0 {
		t.Fatalf("offline fetchPinned of a cached file sent %d requests", n)
	}
}

// dockerHasRunner answers `docker image inspect` for the references in has
// alone, and records every command.
type dockerHasRunner struct {
	mu   sync.Mutex
	has  map[string]bool
	cmds []string
}

func (r *dockerHasRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cmds = append(r.cmds, name+" "+strings.Join(args, " "))
	if len(args) == 3 && args[0] == "image" && args[1] == "inspect" && r.has[args[2]] {
		return "[]", nil
	}
	return "", errNoHost
}

func (r *dockerHasRunner) RunStdout(ctx context.Context, _ io.Writer, name string, args ...string) error {
	_, err := r.Run(ctx, name, args...)
	return err
}

// #2759 (live): the same instance's Docker pulled apache/spark for
// runtimes 3.0 and 4.0 from Docker Hub. Offline, an image of a Dataproc
// version the cache lacks is refused before Docker runs, creates, pulls or
// builds from it, unless Docker holds it already; online, and for an image
// no on-demand group names, nothing changes.
func TestOfflineUpRefusesAnUncachedDataprocImage2759(t *testing.T) {
	p := planFor2696(t, "arm64", "dataproc")
	refs := p.OnDemandHost[onDemandDataproc]
	if len(refs) < 2 {
		t.Fatalf("the dataproc group names %d host images", len(refs))
	}
	var spark string
	for _, ref := range refs {
		if strings.HasPrefix(ref, "apache/spark@sha256:") {
			spark = ref
			break
		}
	}
	if spark == "" {
		t.Fatalf("no apache/spark image in the dataproc group: %v", refs)
	}
	held := refs[0]
	if held == spark {
		held = refs[1]
	}
	c := prefetch.Cache{Dir: t.TempDir(), Arch: "arm64"}
	r := &dockerHasRunner{has: map[string]bool{held: true}}

	// Online: left to be pulled, as before, and nothing is run.
	o := newOnDemandImports(c, p, "cloudburrow-plan-2759", "", r, io.Discard)
	if err := o.ensure(context.Background(), spark); err != nil {
		t.Fatalf("online ensure(%s) = %v", spark, err)
	}
	if len(r.cmds) != 0 {
		t.Fatalf("online ensure ran %v", r.cmds)
	}

	offlineUp(t)
	o = newOnDemandImports(c, p, "cloudburrow-plan-2759", "", r, io.Discard)
	if o.empty() {
		t.Fatal("offline, an instance whose plan names uncached host images is empty, and up would not set its ensure")
	}
	err := o.ensure(context.Background(), spark)
	if !errors.Is(err, prefetch.ErrMissing) || !strings.Contains(err.Error(), "up --offline") || !strings.Contains(err.Error(), spark) {
		t.Fatalf("offline ensure(%s) = %v, want up --offline's missing-image refusal naming it", spark, err)
	}
	if err := o.ensure(context.Background(), held); err != nil {
		t.Fatalf("offline ensure of an image Docker holds = %v", err)
	}
	if err := o.ensure(context.Background(), "registry.example/own@sha256:"+strings.Repeat("0", 64)); err != nil {
		t.Fatalf("offline ensure of an image no group names = %v", err)
	}
	for _, cmd := range r.cmds {
		if !strings.HasPrefix(cmd, "docker image inspect ") {
			t.Errorf("offline ensure ran %q", cmd)
		}
	}

	// Through the hook sparkproc's docker commands and builds call.
	prefetch.SetHostEnsure(o.ensure)
	t.Cleanup(func() { prefetch.SetHostEnsure(nil) })
	if err := prefetch.EnsureHostImages(context.Background(), "run", "--rm", spark, "true"); !errors.Is(err, prefetch.ErrMissing) {
		t.Fatalf("EnsureHostImages(docker run %s) = %v, want the refusal", spark, err)
	}
}
