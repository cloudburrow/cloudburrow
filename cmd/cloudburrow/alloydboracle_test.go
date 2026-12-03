package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// fakeOracleBuild stands in for the docker build that downloads Oracle
// Instant Client (#2316): it records what it was asked to build and never
// runs Docker, so nothing is downloaded and no terms are accepted.
type fakeOracleBuild struct {
	mu    sync.Mutex
	calls []fakeOracleCall
	err   error
}

type fakeOracleCall struct {
	tag, dockerfile string
	args            []string
}

func (f *fakeOracleBuild) build(_ context.Context, tag string, args []string, dockerfile string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeOracleCall{tag, dockerfile, append([]string(nil), args...)})
	return f.err
}

func (f *fakeOracleBuild) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// oracleTestEngine is an engine whose every image build is fake: the
// extensions, PostGIS and plv8 and rdkit images are "built" by tag, loads
// succeed, and the oracle_fdw build is f's. None asks this machine's Docker
// which images it has (#2397): the plv8 and rdkit build, left unset, did,
// so the server's image was the PostGIS one only while that image was not
// built here.
func oracleTestEngine(cfg config.Config, f *fakeOracleBuild) *alloyDBEngine {
	e := newAlloyDBEngine(cfg, nil)
	e.buildExt = func(_ context.Context, v string) (string, error) {
		tag, _, _ := components.AlloyDBExtBuild(v)
		return tag, nil
	}
	e.buildPostGIS = func(_ context.Context, v, base string) (string, error) {
		tag, _, _ := components.AlloyDBPostGISBuild(v, base)
		return tag, nil
	}
	e.buildPLV8RDKit = func(_ context.Context, v, base string) (string, error) {
		tag, _, _ := components.AlloyDBPLV8RDKitBuild(v, base, alloyDBRDKitTag())
		return tag, nil
	}
	e.loadImage = func(context.Context, string) error { return nil }
	e.buildOracle = f.build
	return e
}

// alloyDBRDKitTag is RDKit's libraries' image's tag, from which a plv8 and rdkit
// image's tag is made.
func alloyDBRDKitTag() string {
	tag, _ := components.AlloyDBRDKitBuild("")
	return tag
}

// TestOracleFDWAcceptancePlumbedToTheBuild: the acceptance travels from
// `up`'s flag (parsed in process: the test sets no flag or variable of its
// own environment) to the recorded state, to the cluster's record and its
// servers' spec, to the oracle_fdw image's build, whose arguments pin
// Instant Client and oracle_fdw; there it stops, at the fake that stands
// in for the download. The server then runs that image. Without an
// acceptance nothing is built, and the server runs its plv8 and rdkit image as
// before.
func TestOracleFDWAcceptancePlumbedToTheBuild(t *testing.T) {
	state := t.TempDir()
	cfg, err := config.Load(config.Options{Args: []string{"--accept-oracle-instant-client-terms", "--state-dir", state},
		Getenv: func(string) string { return "" }, WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	terms := oracleTermsOf(cfg, "2026-12-01T12:00:00Z")
	if terms == nil || terms.Via != alloydb.OracleViaFlag || terms.AcceptedBy == "" {
		t.Fatalf("the flag's acceptance: %+v", terms)
	}
	if settingsOf(cfg).AcceptOracleInstantClientTerms != true {
		t.Error("the runtime file does not record the acceptance")
	}
	if err := recordOracleTerms(cfg, terms); err != nil {
		t.Fatal(err)
	}
	if st := readOracleTermsStatus(cfg); st.Up == nil || *st.Up != *terms {
		t.Errorf("recorded: %+v", st.Up)
	}

	api, err := alloydb.NewServer("", "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	api.AcceptOracleTerms(terms)
	const loc = "projects/p1/locations/us-central1"
	op, err := api.CreateCluster(context.Background(), &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "ora",
		Cluster: &alloydbpb.Cluster{DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_17,
			NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: "projects/p1/global/networks/default"}}})
	if err != nil || op.GetError() != nil {
		t.Fatalf("CreateCluster: %v %v", err, op.GetError())
	}
	api.Wait()
	rec := api.OracleOf(loc + "/clusters/ora")
	if rec == nil || *rec != *terms {
		t.Fatalf("the cluster's record: %+v, want %+v", rec, terms)
	}

	f := &fakeOracleBuild{}
	e := oracleTestEngine(cfg, f)
	spec := alloydb.ServerSpec{Server: "alloydb-ora", Version: "POSTGRES_17", Flags: map[string]string{}, OracleFDW: rec}
	e.ensureExt(context.Background(), spec)
	base := e.backend(spec).Image
	ext17, _, _ := components.AlloyDBExtBuild("POSTGRES_17")
	gis17, _, _ := components.AlloyDBPostGISBuild("POSTGRES_17", ext17)
	chem17, _, _ := components.AlloyDBPLV8RDKitBuild("POSTGRES_17", gis17, alloyDBRDKitTag())
	if base != chem17 {
		t.Fatalf("before the oracle_fdw build: %s, want the plv8 and rdkit image %s", base, chem17)
	}
	for i := 0; i < 2; i++ {
		e.ensureOracleFDW(context.Background(), spec)
	}
	if f.n() != 1 {
		t.Fatalf("%d oracle_fdw builds, want one", f.n())
	}
	call := f.calls[0]
	want, wantArgs, _ := components.AlloyDBOracleFDWBuild("POSTGRES_17", base)
	if call.tag != want || strings.Join(call.args, "\n") != strings.Join(wantArgs, "\n") || call.dockerfile != components.AlloyDBOracleFDWDockerfile {
		t.Errorf("the build: %s %v", call.tag, call.args)
	}
	all := strings.Join(call.args, "\n")
	for _, arch := range []string{"amd64", "arm64"} {
		ic := components.AlloyDBInstantClient[arch]
		for _, z := range []components.InstantClientZip{ic.Basic, ic.SDK} {
			if !strings.Contains(all, z.URL+"@"+z.SHA256) {
				t.Errorf("the build args lack %s's pinned %s", arch, z.URL)
			}
		}
	}
	if !strings.Contains(all, "BASE="+base) {
		t.Errorf("the build is not over the server's image: %v", call.args)
	}
	b := e.backend(spec)
	if b.Image != want || b.PullPolicy != "Never" {
		t.Errorf("the server's image: %s %s, want %s", b.Image, b.PullPolicy, want)
	}
	// Its preloads are the plv8 and rdkit image's: oracle_fdw needs none.
	if got := alloyDBPreloads(b.Args); got != "pg_stat_statements,pg_textsearch,alloydb_extensions,pg_squeeze,alloydb_tqf,pg_prewarm,alloydb_insights_explain" {
		t.Errorf("preloads %s", got)
	}

	// No acceptance: nothing is built, and the server runs as before.
	plain := alloydb.ServerSpec{Server: "alloydb-plain", Version: "POSTGRES_17", Flags: map[string]string{}}
	for _, a := range []*alloydb.OracleAcceptance{nil, {}, {AcceptedBy: "dev"}, {AcceptedAt: "now"}} {
		plain.OracleFDW = a
		e.ensureOracleFDW(context.Background(), plain)
		if b := e.backend(plain); b.Image != chem17 {
			t.Errorf("acceptance %+v: %s, want the plv8 and rdkit image", a, b.Image)
		}
	}
	if f.n() != 1 {
		t.Errorf("%d oracle_fdw builds after servers without an acceptance, want still one", f.n())
	}
	// An Omni server keeps Omni's image.
	omni := alloydb.ServerSpec{Server: "alloydb-o", Version: "POSTGRES_16", Flags: map[string]string{}, OracleFDW: rec,
		Omni: &alloydb.OmniAcceptance{AcceptedBy: "dev", AcceptedAt: "t", Via: alloydb.OmniViaFlag}}
	e.ensureOracleFDW(context.Background(), omni)
	if b := e.backend(omni); b.Image != components.AlloyDBOmni16Image || f.n() != 1 {
		t.Errorf("Omni: %s, %d builds", b.Image, f.n())
	}
}

// A failed oracle_fdw build leaves the server on its image, says why, and
// is not retried.
func TestOracleFDWBuildFailureKeepsTheImage(t *testing.T) {
	f := &fakeOracleBuild{err: errors.New("Instant Client: no network")}
	var log strings.Builder
	e := oracleTestEngine(config.Config{}, f)
	e.logw = &log
	spec := alloydb.ServerSpec{Server: "alloydb-f", Version: "POSTGRES_16", Flags: map[string]string{},
		OracleFDW: &alloydb.OracleAcceptance{AcceptedBy: "dev", AcceptedAt: "t", Via: alloydb.OracleViaEnv}}
	e.ensureExt(context.Background(), spec)
	before := e.backend(spec).Image
	e.ensureOracleFDW(context.Background(), spec)
	e.ensureOracleFDW(context.Background(), spec)
	if f.n() != 1 || e.backend(spec).Image != before {
		t.Errorf("%d builds, image %s, want one and %s", f.n(), e.backend(spec).Image, before)
	}
	if !strings.Contains(log.String(), "oracle_fdw is not available") {
		t.Errorf("log: %q", log.String())
	}
}

// status says the terms are not accepted, naming the flag, and reports
// each cluster's acceptance; a running up whose settings say it was not
// given one does not report an earlier up's.
func TestOracleTermsStatus(t *testing.T) {
	cfg := config.Config{Name: "t", StateDir: t.TempDir()}
	if got := oracleTermsLines(readOracleTermsStatus(cfg)); len(got) != 1 || !strings.Contains(got[0], "not accepted") ||
		!strings.Contains(got[0], "--accept-oracle-instant-client-terms") {
		t.Errorf("no acceptance: %q", got)
	}
	if oracleTermsReportOf(readOracleTermsStatus(cfg)) != nil {
		t.Error("a report with nothing to report")
	}
	for src, via := range map[string]string{"flag": alloydb.OracleViaFlag, "env": alloydb.OracleViaEnv, "file": alloydb.OracleViaFile} {
		c := config.Config{}
		c.AlloyDB.AcceptOracleInstantClientTerms = true
		c.Source.OracleTerms = src
		if a := oracleTermsOf(c, "now"); a == nil || a.Via != via {
			t.Errorf("%s: %+v", src, a)
		}
	}
	if a := oracleTermsOf(config.Config{}, "now"); a != nil {
		t.Errorf("no acceptance: %+v", a)
	}
	a := &alloydb.OracleAcceptance{AcceptedBy: "dev", AcceptedAt: "2026-12-01T00:00:00Z", Via: alloydb.OracleViaFlag}
	if err := recordOracleTerms(cfg, a); err != nil {
		t.Fatal(err)
	}
	st := readOracleTermsStatus(cfg)
	st.Clusters = map[string]*alloydb.OracleAcceptance{"projects/p/locations/l/clusters/c1": a}
	lines := oracleTermsLines(st)
	if len(lines) != 2 || !strings.Contains(lines[0], "accepted by dev") || !strings.Contains(lines[1], "clusters/c1: has oracle_fdw") {
		t.Errorf("status: %q", lines)
	}
	if got := runningOracleTerms(st, runtimeInfo{Settings: &instanceSettings{}}, true); got.Up != nil || len(got.Clusters) != 1 {
		t.Errorf("a running up without the acceptance: %+v", got)
	}
	if err := recordOracleTerms(cfg, nil); err != nil {
		t.Fatal(err)
	}
	if st := readOracleTermsStatus(cfg); st.Up != nil {
		t.Errorf("after an up with no acceptance: %+v", st.Up)
	}
}

// The console's Create cluster page has the terms' checkbox, unchecked by
// default, naming and linking Oracle's licence; checked, the cluster's
// record names the user's acceptance through the console; unchecked, none.
// No image is built: the fake build fails the test if it is reached.
func TestConsoleAlloyDBOracleCheckbox(t *testing.T) {
	_, fields := alloyDBProvider{}.CreateForm()
	var box *console.Field
	for i := range fields {
		if fields[i].Name == "oracleTerms" {
			box = &fields[i]
		}
	}
	if box == nil || box.Type != "checkbox" || box.Default == "true" || len(box.Links) == 0 || box.Links[0].URL != alloydb.OracleTermsURL ||
		!strings.Contains(box.Label, "Oracle's licence terms for Oracle Instant Client") || !strings.Contains(box.Links[0].Label, "License Terms for Instant Client") {
		t.Fatalf("the checkbox: %+v", box)
	}
	api, err := alloydb.NewServer("", "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeOracleBuild{err: errors.New("the console test reached the build")}
	p := alloyDBProvider{svc: &alloyDBService{api: api, engine: oracleTestEngine(config.Config{}, f)}}
	values := map[string]string{"clusterId": "ticked", "password": "pw", "version": "POSTGRES_17", "region": "us-central1",
		"network": "default", "instanceId": "primary", "cpu": "2", "oracleTerms": "true"}
	_, _ = p.Create(context.Background(), "p1", values)
	if a := api.OracleOf("projects/p1/locations/us-central1/clusters/ticked"); !a.Accepted() || a.Via != alloydb.OracleViaConsole {
		t.Errorf("checked: %+v", a)
	}
	values["clusterId"], values["oracleTerms"] = "unticked", ""
	_, _ = p.Create(context.Background(), "p1", values)
	if a := api.OracleOf("projects/p1/locations/us-central1/clusters/unticked"); a != nil {
		t.Errorf("unchecked: %+v", a)
	}
	if f.n() != 0 {
		t.Errorf("the console test reached the oracle_fdw build %d times", f.n())
	}
	if got := oracleFDWLabel(nil); !strings.HasPrefix(got, "Not available") {
		t.Errorf("the label without acceptance: %q", got)
	}
	if config.OracleInstantClientTermsURL != alloydb.OracleTermsURL || components.OracleInstantClientTermsURL != alloydb.OracleTermsURL {
		t.Error("the terms' address differs between packages")
	}
}
