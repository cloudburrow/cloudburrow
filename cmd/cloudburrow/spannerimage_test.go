package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/doctor"
	"github.com/cloudburrow/cloudburrow/internal/emulatorbuild"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/spannerimage"
)

// When this CLI embeds no patched Spanner emulator for the nodes, up runs
// Google's image and warns, naming the GQL ORDER BY bug it has (#2029), the
// archive that is missing and the exact command that fetches it (#2392).
func TestSpannerFallbackWarningNamesTheOrderByBug(t *testing.T) {
	_, err := spannerimage.Build(context.Background(), nil, "riscv64", "w")
	w := spannerFallbackWarning("arm64", err)
	for _, want := range []string{"warning:", components.SpannerImage, "RETURN ... ORDER BY", "out of order",
		"PROPERTY_EXISTS", "ANY CHEAPEST", "PostgreSQL placements", "NOT CloudBurrow's patched build",
		"internal/spannerimage/bin/spanner-emulator-" + spannerimage.Version + "-linux-arm64.tar.gz",
		"sh scripts/spanner-emulator-fetch.sh -arch arm64 -repo cloudburrow/cloudburrow", "make build fetches it"} {
		if !strings.Contains(w, want) {
			t.Errorf("the warning does not name %q:\n%s", want, w)
		}
	}
}

// archKubectl answers the loader's kubectl with a node architecture, and
// fails anything else: no test reaches a real kubectl or cluster.
type archKubectl struct{ arch string }

func (k archKubectl) Run(_ context.Context, _ string, args ...string) (string, error) {
	if strings.Contains(strings.Join(args, " "), "get nodes") {
		return k.arch, nil
	}
	return "", errors.New("unexpected kubectl " + strings.Join(args, " "))
}

// noDocker fails every docker or kind call.
type noDocker struct{}

func (noDocker) Run(_ context.Context, name string, args ...string) (string, error) {
	return "", errors.New("unexpected " + name + " " + strings.Join(args, " "))
}

// A CLI built without the archive says so (#2392): up's spanner-image
// component warns, records the stock build for status and the Instance
// page, and leaves the pod on Google's image.
func TestSpannerImageComponentWithoutTheArchiveSaysSo(t *testing.T) {
	t.Cleanup(spannerimage.UseBinaries(emptyBins()))
	comps := &components.LifecycleComponent{}
	builds := &emulatorbuild.Registry{}
	var out bytes.Buffer
	s := &spannerImageComponent{
		loader: &images.Loader{ClusterName: "c", Runner: noDocker{}, Kube: archKubectl{"amd64"}},
		build: func(ctx context.Context, arch string) (string, error) {
			return spannerimage.Build(ctx, nil, arch, "w")
		},
		comps: comps, builds: builds, out: &out,
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := builds.All()
	if len(got) != 1 || !got[0].IsStock() || got[0].Service != "spanner" || got[0].Image != components.SpannerImage ||
		got[0].Archive != spannerimage.ArchivePath("amd64") || got[0].Fetch != spannerimage.FetchCommand("amd64") ||
		got[0].Reason != "no linux/amd64 build of "+spannerimage.Version {
		t.Fatalf("recorded %+v", got)
	}
	if !strings.Contains(out.String(), "running Google's stock emulator image") || !strings.Contains(out.String(), got[0].Fetch) {
		t.Errorf("up said:\n%s", out.String())
	}
	// After the startup summary, and on a detached up's terminal, again.
	var again bytes.Buffer
	printStockEmulators(&again, got)
	if again.String() != out.String() {
		t.Errorf("the repeated warning differs:\n%s", again.String())
	}
	printStockEmulators(&again, []emulatorbuild.Build{spannerPatchedBuild("amd64", "dev.local/x:y")})
	if again.String() != out.String() {
		t.Error("a patched build was warned about")
	}
}

// status names the build the running instance's Spanner pod runs: STOCK,
// with why and the fetch command, or the patched version (#2392).
func TestStatusPrintsTheEmulatorBuilds(t *testing.T) {
	stock := spannerStockBuild("arm64", &spannerimage.NotEmbeddedError{Arch: "arm64", Reason: "no linux/arm64 build of " + spannerimage.Version})
	patched := emulatorbuild.Build{Service: "bigquery", Kind: emulatorbuild.Patched, Version: "0.8.1", Image: "dev.local/bq:1", Arch: "arm64"}
	var w bytes.Buffer
	printEmulatorBuilds(&w, config.Config{}, runtimeInfo{Emulators: []emulatorbuild.Build{patched, stock}}, true)
	for _, want := range []string{
		"emulators (as the running `up` built them):",
		"bigquery         patched 0.8.1 (linux/arm64), image dev.local/bq:1",
		"spanner          STOCK (Google's " + components.SpannerImage + ", not CloudBurrow's patched build); missing " + spannerimage.ArchivePath("arm64"),
		"why: no linux/arm64 build of " + spannerimage.Version,
		"fetch: " + spannerimage.FetchCommand("arm64"),
	} {
		if !strings.Contains(w.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, w.String())
		}
	}
	// An up from before #2392, or one still starting, recorded none.
	w.Reset()
	printEmulatorBuilds(&w, config.Config{}, runtimeInfo{}, true)
	if w.Len() != 0 {
		t.Errorf("status printed %q for no recorded builds", w.String())
	}

	// status --format json carries them.
	r, _ := buildStatusReport(config.Config{Name: "x"}, &liveState{info: runtimeInfo{Emulators: []emulatorbuild.Build{stock}}}, "running", "")
	b, _ := json.Marshal(r)
	for _, want := range []string{`"emulators":[{"service":"spanner","build":"stock"`, `"fetch":"sh scripts/spanner-emulator-fetch.sh -arch arm64 -repo cloudburrow/cloudburrow"`} {
		if !bytes.Contains(b, []byte(want)) {
			t.Errorf("status --format json lacks %s:\n%s", want, b)
		}
	}
}

// doctor warns, without blocking, when up would run the stock emulator.
func TestSpannerEmbedResult(t *testing.T) {
	t.Cleanup(spannerimage.UseBinaries(emptyBins()))
	cfg := config.Config{Services: []config.Service{config.ServiceSpanner}}
	res := spannerEmbedResult(cfg, "arm64")
	if res.Level != doctor.LevelWarn || !strings.Contains(res.Detail, "stock emulator") ||
		!strings.Contains(res.Remedy, spannerimage.FetchCommand("arm64")) || !strings.Contains(res.Remedy, spannerimage.ArchivePath("arm64")) {
		t.Errorf("doctor row = %+v", res)
	}
	if res := spannerEmbedResult(config.Config{Services: []config.Service{config.ServiceStorage}}, "arm64"); res.Level != doctor.LevelOK {
		t.Errorf("without Spanner, doctor row = %+v", res)
	}
}

// emptyBins is the embedded directory of a CLI built without the archive.
func emptyBins() fstest.MapFS {
	return fstest.MapFS{"bin/README.md": {Data: []byte("x")}}
}
