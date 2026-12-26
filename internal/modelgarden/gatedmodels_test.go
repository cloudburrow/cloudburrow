package modelgarden

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests of BigQuery's gated models (#2295). None of them accepts a
// licence or reaches Hugging Face: the acceptances are fixtures of the
// ledger's own type, the hub is an httptest server serving bytes that are
// no checkpoint, and the cluster is fakeCluster.

// TestGatedModelPins: every checkpoint is pinned by a commit and every file
// by its size and one hash, as fetch_pinned.py reads them.
func TestGatedModelPins(t *testing.T) {
	models := []GatedModel{TimesFM3Model, TabFMModels["1.0.0"], TabFMModels["1.1.0"]}
	for _, m := range models {
		if len(m.Revision) != 40 || strings.Trim(m.Revision, "0123456789abcdef") != "" {
			t.Errorf("%s: revision %q is not a commit", m.HFID, m.Revision)
		}
		if !strings.HasPrefix(m.LicenceURL, "https://huggingface.co/"+m.HFID+"/blob/"+m.Revision+"/") || !strings.Contains(m.Licence, "Non-Commercial") {
			t.Errorf("%s: licence %q at %q", m.HFID, m.Licence, m.LicenceURL)
		}
		for _, f := range m.Files {
			if f.Size <= 0 || (f.SHA256 == "") == (f.GitSHA1 == "") || len(f.SHA256+f.GitSHA1) != map[bool]int{true: 64, false: 40}[f.SHA256 != ""] {
				t.Errorf("%s: %+v is not pinned by its size and one hash", m.HFID, f)
			}
		}
	}
	if m, err := TabFMModel(""); err != nil || m.HFID != "google/tabfm-1.1.0-pytorch" {
		t.Errorf("the default TabFM = %v %v", m.HFID, err)
	}
	if _, err := TabFMModel("2.0.0"); err == nil {
		t.Error("TabFM 2.0.0 was accepted")
	}
	if TermsFlag(TermsTimesFM) != "--accept-timesfm-noncommercial-terms" || TermsEnv(TermsTabFM) != "CLOUDBURROW_ACCEPT_TABFM_NONCOMMERCIAL_TERMS" ||
		TermsHeader(TermsTimesFM) != "X-CloudBurrow-Accept-TimesFM-NonCommercial-Terms" {
		t.Error("the opt-in's names changed")
	}
}

// fixtureAcceptance is an acceptance record for the tests, made by
// nobody: it is a value of the ledger's type, never the user's.
func fixtureAcceptance(key string) *TermsAcceptance {
	l, u := LicenceOf(key, "")
	return &TermsAcceptance{Licence: l, LicenceURL: u, AcceptedBy: "go test (record fixture)", AcceptedAt: "2026-12-01T00:00:00Z", Via: TermsViaFixture}
}

// TestGatedWorkload: the pod fetches the pinned files under the recorded
// acceptance first, from Hugging Face unless a fixture names its hub, and
// runs the model's own server.
func TestGatedWorkload(t *testing.T) {
	a := fixtureAcceptance(TermsTimesFM)
	w := GatedWorkload(TimesFM3ServiceName, EngineTimesFM3, TimesFM3Model, a, "")
	for k, v := range map[string]string{"RUNTIME": EngineTimesFM3, "MODEL_ID": "google/timesfm-3.0-pytorch", "HF_REVISION": TimesFM3Model.Revision,
		"TERMS_ACCEPTED_BY": a.AcceptedBy, "TERMS_ACCEPTED_AT": a.AcceptedAt, "TERMS_LICENCE": "TimesFM Non-Commercial License v1.0",
		"HF_HUB_DISABLE_IMPLICIT_TOKEN": "1", "HF_HUB_OFFLINE": "1",
		"MODEL_PINS": "config.json 1273 gitsha1:c1de41214b9c86940224b802a0d1744d65ad7781\n" +
			"model.safetensors 1322898824 sha256:a7592b0a8432baee54483254e5647856911ce69e09d09a9bb65904b2d98f17da"} {
		if w.Env[k] != v {
			t.Errorf("env %s = %q, want %q", k, w.Env[k], v)
		}
	}
	if _, ok := w.Env["HF_ENDPOINT"]; ok {
		t.Error("a real workload names a hub other than Hugging Face's")
	}
	if w.Files["fetch_pinned.py"] == "" || w.Files["timesfm3_server.py"] == "" || w.Files["fetch.py"] != "" ||
		!strings.Contains(w.Files["requirements.txt"], "timesfm==3.0.2") || w.Labels["cloudburrow.dev/service"] != "bigquery" {
		t.Errorf("workload files %v, labels %v", len(w.Files), w.Labels)
	}
	// The pinned fetch runs before anything is installed.
	sh := w.Files["start.sh"]
	if i, j := strings.Index(sh, "fetch_pinned.py /data/model"), strings.Index(sh, "pip install"); i < 0 || i > j {
		t.Error("start.sh does not fetch the pinned checkpoint before it installs the runtime")
	}
	tab := GatedWorkload(TabFMServiceName, EngineTabFM, TabFMModels["1.1.0"], fixtureAcceptance(TermsTabFM), "http://hub.test")
	if tab.Env["HF_ENDPOINT"] != "http://hub.test" || tab.Files["tabfm_server.py"] == "" || !strings.Contains(tab.Files["requirements.txt"], "tabfm==1.0.1") ||
		strings.Count(tab.Env["MODEL_PINS"], "\n") != 3 {
		t.Errorf("tabfm workload env %v", tab.Env)
	}
}

// gatedEngine is fakeCluster's engine: a model server that records what
// it was asked.
func gatedEngine(got *[]string, mu *sync.Mutex) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/predict":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			*got = append(*got, string(b))
			mu.Unlock()
			_, _ = io.WriteString(w, `{"predictions":[{"point_forecast":[[1]]}]}`)
		}
	})
}

// TestGatedServiceRefusesWithoutAcceptance: with no acceptance nothing is
// applied to the cluster and the answer names the licence and the three
// ways to accept it.
func TestGatedServiceRefusesWithoutAcceptance(t *testing.T) {
	c := &fakeCluster{engine: http.NotFoundHandler()}
	s := &GatedService{Cluster: c, Terms: &TermsLedger{Path: filepath.Join(t.TempDir(), TermsFile)}}
	h := httptest.NewServer(s)
	defer h.Close()
	for path, key := range map[string]string{TimesFM3ForecastPath: TermsTimesFM, TabFMPredictPath: TermsTabFM} {
		resp, err := http.Post(h.URL+path, "application/json", strings.NewReader(`{"instances":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		var e map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&e)
		resp.Body.Close()
		licence, url := LicenceOf(key, "")
		if resp.StatusCode != http.StatusForbidden || e["code"] != TermsRefusedErrorCode {
			t.Errorf("%s = %d %v", path, resp.StatusCode, e)
		}
		for _, want := range []string{licence, url, TermsFlag(key), TermsEnv(key) + "=Y", "Query settings", "forbids production and commercial use", "Nothing was run or downloaded"} {
			if !strings.Contains(e["error"], want) {
				t.Errorf("%s's refusal %q does not say %q", path, e["error"], want)
			}
		}
	}
	if len(c.applied) != 0 {
		t.Errorf("a workload was applied without an acceptance: %v", c.applied)
	}
	if _, err := os.Stat(s.Terms.Path); !os.IsNotExist(err) {
		t.Errorf("an acceptance was recorded: %v", err)
	}
	var st GatedStatus
	resp, _ := http.Get(h.URL + GatedTermsPath)
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st.Models[TermsTimesFM].Accepted != nil || st.Models[TermsTabFM].Model != "google/tabfm-1.1.0-pytorch" || st.Fixture {
		t.Errorf("status = %+v", st)
	}
}

// TestGatedServiceRecordsTheConsoleAcceptance: the console's header
// records who accepted, when and how, then starts the workload under that
// acceptance (its pod downloads the pinned checkpoint) and proxies.
func TestGatedServiceRecordsTheConsoleAcceptance(t *testing.T) {
	var got []string
	var mu sync.Mutex
	c := &fakeCluster{engine: gatedEngine(&got, &mu)}
	path := filepath.Join(t.TempDir(), TermsFile)
	at := time.Date(2026, 12, 1, 15, 4, 5, 0, time.UTC)
	s := &GatedService{Cluster: c, Terms: &TermsLedger{Path: path}, ReadyTimeout: time.Minute,
		User: func() string { return "alice" }, Now: func() time.Time { return at }}
	h := httptest.NewServer(s)
	defer h.Close()
	req, _ := http.NewRequest(http.MethodPost, h.URL+TimesFM3ForecastPath, strings.NewReader(`{"instances":[{"targets":[[1,2,3]],"horizon":1}]}`))
	req.Header.Set(TermsHeader(TermsTimesFM), "Y")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "point_forecast") || len(got) != 1 {
		t.Fatalf("= %d %s, model asked %v", resp.StatusCode, body, got)
	}
	rec := ReadTermsLedger(path)[TermsTimesFM]
	if rec == nil || rec.AcceptedBy != "alice" || rec.AcceptedAt != "2026-12-01T15:04:05Z" || rec.Via != TermsViaConsole ||
		rec.Licence != "TimesFM Non-Commercial License v1.0" || !strings.Contains(rec.Describe(TermsTimesFM), TermsHeader(TermsTimesFM)) {
		t.Errorf("recorded %+v", rec)
	}
	w := c.applied[TimesFM3ServiceName]
	if w.Env["TERMS_ACCEPTED_BY"] != "alice" || w.Env["TERMS_ACCEPTED_AT"] != "2026-12-01T15:04:05Z" || w.Env["MODEL_ID"] != TimesFM3Model.HFID ||
		w.Env["HF_REVISION"] != TimesFM3Model.Revision || w.Env["HF_ENDPOINT"] != "" {
		t.Errorf("applied %v", w.Env)
	}
	// Later queries need no header: the acceptance is recorded.
	resp, err = http.Post(h.URL+TimesFM3ForecastPath, "application/json", strings.NewReader(`{"instances":[]}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("second query = %v %v", resp.StatusCode, err)
	}
	resp.Body.Close()
	// TabFM's licence is its own.
	resp, _ = http.Post(h.URL+TabFMPredictPath, "application/json", strings.NewReader(`{}`))
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("TabFM without its acceptance = %d", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestGatedServiceRemovesAFailedWorkload: a pod that failed (a download
// that did not match its pin) is removed, so it does not download again,
// and the error carries its log.
func TestGatedServiceRemovesAFailedWorkload(t *testing.T) {
	c := &fakeCluster{engine: http.NotFoundHandler(), failWith: "CrashLoopBackOff"}
	l := &TermsLedger{}
	_ = l.Record(TermsTabFM, fixtureAcceptance(TermsTabFM))
	s := &GatedService{Cluster: c, Terms: l, ReadyTimeout: time.Minute}
	_, err := s.Ensure(context.Background(), TermsTabFM, l.Get(TermsTabFM))
	if err == nil || !strings.Contains(err.Error(), "TabFM 1.1.0 did not start") || !strings.Contains(err.Error(), "pod log") {
		t.Fatalf("Ensure = %v", err)
	}
	if _, ok := c.servers[TabFMServiceName]; ok {
		t.Error("the failed workload was kept")
	}
}

// TestGatedServiceKeepsAPinFailure: a checkpoint that failed its pinned
// hash is not started (nor downloaded) again until `up`, and the broker
// says so with its own code, which the front makes a failure no client
// retries.
func TestGatedServiceKeepsAPinFailure(t *testing.T) {
	c := &fakeCluster{engine: http.NotFoundHandler(), failWith: "The serving container exited: cloudburrow: config.json failed its pin"}
	l := &TermsLedger{}
	_ = l.Record(TermsTimesFM, fixtureAcceptance(TermsTimesFM))
	s := &GatedService{Cluster: c, Terms: l, ReadyTimeout: time.Minute}
	_, err := s.Ensure(context.Background(), TermsTimesFM, l.Get(TermsTimesFM))
	var pf pinFailure
	if !errors.As(err, &pf) {
		t.Fatalf("Ensure = %v, want a pin failure", err)
	}
	c.mu.Lock()
	c.applied = nil
	c.mu.Unlock()
	_, err = s.Ensure(context.Background(), TermsTimesFM, l.Get(TermsTimesFM))
	if !errors.As(err, &pf) || !strings.Contains(err.Error(), "not started again") || len(c.applied) != 0 {
		t.Errorf("again = %v, applied %v", err, c.applied)
	}
	h := httptest.NewServer(s)
	defer h.Close()
	resp, err := http.Post(h.URL+TimesFM3ForecastPath, "application/json", strings.NewReader(`{"instances":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(b), TermsPinFailedCode) {
		t.Errorf("served = %d %s", resp.StatusCode, b)
	}
}

// TestTermsLedgerStartUp: `up` with a flag records it; without, it
// removes the flag's or variable's record and keeps the console's.
func TestTermsLedgerStartUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), TermsFile)
	l := &TermsLedger{Path: path}
	flag := fixtureAcceptance(TermsTimesFM)
	flag.Via = TermsViaFlag
	console := fixtureAcceptance(TermsTabFM)
	console.Via = TermsViaConsole
	if err := l.StartUp(map[string]*TermsAcceptance{TermsTimesFM: flag}); err != nil {
		t.Fatal(err)
	}
	_ = l.Record(TermsTabFM, console)
	if got := ReadTermsLedger(path); got[TermsTimesFM] == nil || got[TermsTabFM] == nil {
		t.Fatalf("ledger = %v", got)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("ledger file %v %v", fi, err)
	}
	if err := (&TermsLedger{Path: path}).StartUp(nil); err != nil {
		t.Fatal(err)
	}
	got := ReadTermsLedger(path)
	if got[TermsTimesFM] != nil || got[TermsTabFM] == nil || got[TermsTabFM].Via != TermsViaConsole {
		t.Errorf("after an up without the flag: %v", got)
	}
}

// TestGatedServiceFixture: the compat tests' fixture answers its headers
// and never the user's: the fixture's accept header starts the workload
// against the broker's fake hub, whose bytes are no checkpoint, and the
// stub header answers the runtimes' shapes with nothing applied.
func TestGatedServiceFixture(t *testing.T) {
	var got []string
	var mu sync.Mutex
	c := &fakeCluster{engine: gatedEngine(&got, &mu)}
	s := &GatedService{Cluster: c, Terms: &TermsLedger{}, ReadyTimeout: time.Minute, Fixture: true, FakeHubKey: "k3y",
		FakeHubURL: "http://cloudburrow-host.test/v1/gated-models/fakehub/k3y"}
	h := httptest.NewServer(s)
	defer h.Close()
	post := func(path, body string, hdr ...string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, h.URL+path, strings.NewReader(body))
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	// The user's header is not the fixture's: a fixture accepts nothing.
	if code, _ := post(TimesFM3ForecastPath, `{}`, TermsHeader(TermsTimesFM), "Y"); code != http.StatusForbidden || len(c.applied) != 0 {
		t.Fatalf("the user's header on a fixture = %d, applied %v", code, c.applied)
	}
	// The stub.
	code, body := post(TimesFM3ForecastPath, `{"instances":[{"targets":[[1,2,3],[5,null,5]],"horizon":2}]}`, FixtureModelHeader, "stub")
	var p struct {
		Predictions []map[string][][]float64 `json:"predictions"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &p) != nil || len(p.Predictions) != 1 ||
		fmt.Sprint(p.Predictions[0]["point_forecast"]) != "[[3 3] [5 5]]" || len(p.Predictions[0]["p90"]) != 2 || len(c.applied) != 0 {
		t.Errorf("stub forecast = %d %s", code, body)
	}
	code, body = post(TabFMPredictPath, `{"task":"classification","label":["a","b","b"],"test":[[1],[2]]}`, FixtureModelHeader, "stub")
	if code != http.StatusOK || body != "{\"predictions\":[\"b\",\"b\"]}\n" {
		t.Errorf("stub classification = %d %s", code, body)
	}
	code, body = post(TabFMPredictPath, `{"task":"regression","label":[1,2,6],"test":[[1]]}`, FixtureModelHeader, "stub")
	if code != http.StatusOK || body != "{\"predictions\":[3]}\n" {
		t.Errorf("stub regression = %d %s", code, body)
	}
	// The fixture's acceptance: recorded, and the workload downloads from
	// the fake hub.
	if code, body := post(TimesFM3ForecastPath, `{"instances":[]}`, FixtureAcceptHeader, TermsTimesFM); code != http.StatusOK {
		t.Fatalf("fixture-accepted = %d %s", code, body)
	}
	w := c.applied[TimesFM3ServiceName]
	if w.Env["HF_ENDPOINT"] != s.FakeHubURL || w.Env["TERMS_VIA"] != TermsViaFixture {
		t.Errorf("fixture workload env %v", w.Env)
	}
	if a := s.Terms.Get(TermsTimesFM); a == nil || a.Via != TermsViaFixture {
		t.Errorf("fixture acceptance %+v", a)
	}
	// Without the hub's key, which only the workload is given, it serves
	// and logs nothing.
	for _, path := range []string{"google/timesfm-3.0-pytorch/resolve/r/f", "wrong/google/f", "", "k3y2/f"} {
		resp, err := http.Get(h.URL + "/v1/gated-models/fakehub/" + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("fake hub %q without its key = %d, want 404", path, resp.StatusCode)
		}
	}
	resp, err := http.Get(h.URL + "/v1/gated-models/fakehub/k3y/google/timesfm-3.0-pytorch/resolve/" + TimesFM3Model.Revision + "/model.safetensors")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(b), "cloudburrow test fixture: not ") {
		t.Errorf("fake hub served %q", b)
	}
	// The fixture's acceptance holds for its own request only: one
	// without the header is refused still, and the status accepts nothing.
	if st := s.Status(); !st.Fixture || len(st.FakeHubRequests) != 1 || strings.Contains(st.FakeHubRequests[0], "k3y") || st.Models[TermsTimesFM].Accepted != nil {
		t.Errorf("status = %+v", st)
	}
	if code, _ := post(TimesFM3ForecastPath, `{"instances":[]}`, "X-Other", "1"); code != http.StatusForbidden {
		t.Errorf("after the fixture's acceptance, a request without it = %d, want 403", code)
	}
	// A non-fixture broker has no fake hub.
	plain := httptest.NewServer(&GatedService{Terms: &TermsLedger{}})
	defer plain.Close()
	if resp, _ := http.Get(plain.URL + "/v1/gated-models/fakehub/x/resolve/y/z"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a plain broker's fake hub = %d", resp.StatusCode)
	}
}

// TestFetchPinned runs runtime/fetch_pinned.py against a local fake hub:
// without an acceptance it requests nothing; with one it requests each
// pinned file at the pinned revision, keeps those that match their pins,
// and deletes and refuses one that does not.
func TestFetchPinned(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	files := map[string][]byte{"config.json": []byte(`{"fake": true}`), "sub/model.safetensors": []byte("fake weights, no checkpoint")}
	var mu sync.Mutex
	var requested []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requested = append(requested, r.URL.Path)
		mu.Unlock()
		const prefix = "/example/fake-model/resolve/0123456789abcdef0123456789abcdef01234567/"
		if b, ok := files[strings.TrimPrefix(r.URL.Path, prefix)]; ok && strings.HasPrefix(r.URL.Path, prefix) {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer hub.Close()
	gitsha1 := func(b []byte) string {
		h := sha1.New()
		fmt.Fprintf(h, "blob %d\x00", len(b))
		h.Write(b)
		return hex.EncodeToString(h.Sum(nil))
	}
	sum := sha256.Sum256(files["sub/model.safetensors"])
	pins := fmt.Sprintf("config.json %d gitsha1:%s\nsub/model.safetensors %d sha256:%s", len(files["config.json"]), gitsha1(files["config.json"]),
		len(files["sub/model.safetensors"]), hex.EncodeToString(sum[:]))
	script, _ := filepath.Abs(filepath.Join("runtime", "fetch_pinned.py"))
	run := func(dir, pins string, accepted bool) (string, error) {
		mu.Lock()
		requested = nil
		mu.Unlock()
		cmd := exec.Command(py, "-I", script, dir)
		// HF_ENDPOINT is the fake hub: never Hugging Face.
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "MODEL_ID=example/fake-model", "HF_REVISION=0123456789abcdef0123456789abcdef01234567",
			"MODEL_PINS=" + pins, "HF_ENDPOINT=" + hub.URL, "TERMS_LICENCE=Example Licence"}
		if accepted {
			cmd.Env = append(cmd.Env, "TERMS_ACCEPTED_BY=go test (record fixture)", "TERMS_ACCEPTED_AT=2026-12-01T00:00:00Z", "TERMS_VIA=test-fixture")
		}
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		return out.String(), err
	}
	dir := t.TempDir()
	if out, err := run(dir, pins, false); err == nil || !strings.Contains(out, "nobody accepted") || len(requested) != 0 {
		t.Fatalf("without an acceptance: %v %s, requested %v", err, out, requested)
	}
	out, err := run(dir, pins, true)
	if err != nil || !strings.Contains(out, "every file matches its pin") || len(requested) != 2 {
		t.Fatalf("matching pins: %v %s, requested %v", err, out, requested)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "sub", "model.safetensors")); !bytes.Equal(b, files["sub/model.safetensors"]) {
		t.Error("the file was not written")
	}
	// Files in place are checked, not downloaded again.
	if out, err := run(dir, pins, true); err != nil || len(requested) != 0 {
		t.Errorf("second run: %v %s, requested %v", err, out, requested)
	}
	// A download that does not match: deleted, and the script fails.
	bad := strings.Replace(pins, hex.EncodeToString(sum[:]), strings.Repeat("0", 64), 1)
	_ = os.Remove(filepath.Join(dir, "sub", "model.safetensors"))
	out, err = run(dir, bad, true)
	if err == nil || !strings.Contains(out, "sub/model.safetensors failed its pin") || !strings.Contains(out, "nothing is served") {
		t.Errorf("mismatch: %v %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "model.safetensors")); !os.IsNotExist(err) {
		t.Error("the mismatching file was kept")
	}
}
