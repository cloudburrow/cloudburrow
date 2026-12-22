package repo

import (
	"bytes"
	"fmt"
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

// #3364: main run 51009628246's run 4/31 had both copies of one 32 MB
// range of compat-tools-image crawl at about 250 KB/s (above the 1 KB/s a
// stall is) until setup's deadline, 416 of its 450 MB there in 31 s; the
// range was requested again once only. Its next download then had no time
// left, the setup step failed, and the part was not retried, so its 92
// tests ran nowhere. Now a crawling range is requested again each
// FETCH_HEDGE_SECONDS, up to FETCH_HEDGES more copies; fetch-artifact.sh
// notes a download it could not finish in FETCH_ARTIFACT_FAILED; and the
// compat job's setup refuses the part on it (compat-refusal.sh
// download-failed), to be retried as a part whose setup ran long is.

// crawlServer serves the fake run's artifacts, but the first crawls
// requests for the range of big's zip from 4 MiB on send a byte a second
// until the client goes; it counts the requests for that range.
func crawlServer(t *testing.T, name string, crawls int) (*httptest.Server, []byte, func() int) {
	t.Helper()
	f := fakeRunArtifacts(t)
	big, data := bigFakeArtifact(t, name)
	f.arts = append([]*fakeArtifact{big}, f.arts...)
	var mu sync.Mutex
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blob/5000" && strings.HasPrefix(r.Header.Get("Range"), "bytes=4194304-") {
			mu.Lock()
			asked++
			crawl := asked <= crawls
			mu.Unlock()
			if crawl {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 4194304-5242879/%d", len(big.zip)))
				w.Header().Set("Content-Length", "1048576")
				w.WriteHeader(http.StatusPartialContent)
				for i := 0; i < 1<<20; i++ {
					select {
					case <-r.Context().Done():
						return
					case <-time.After(time.Second):
					}
					w.Write(big.zip[4194304+i : 4194304+i+1])
					w.(http.Flusher).Flush()
				}
				return
			}
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, data, func() int { mu.Lock(); defer mu.Unlock(); return asked }
}

// The range's first copy and its first re-request both crawl: the second
// re-request, FETCH_HEDGE_SECONDS after the first, gets it, and the
// artifact is whole long before the invocation's bound.
func TestFetchArtifactRerequestsACrawlingRangeAgain3364(t *testing.T) {
	requireTools(t, "bash", "curl", "jq", "unzip", "sha256sum")
	srv, data, asked := crawlServer(t, "compat-tools-image", 2)
	dest := t.TempDir()
	failed := filepath.Join(t.TempDir(), "failed.tsv")
	err, out, took := runCIScript(t, "fetch-artifact.sh", []string{
		"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + srv.URL,
		"FETCH_CHUNK_MB=1", "FETCH_STREAMS=4", "FETCH_HEDGE_SECONDS=2", "FETCH_STALL_SECONDS=60",
		"FETCH_ARTIFACT_SECONDS=40", "FETCH_ARTIFACT_FAILED=" + failed,
	}, dest, "compat-tools-image")
	if err != nil {
		t.Fatalf("fetch-artifact.sh: %v (after %s)\n%s", err, took, out)
	}
	if took > 25*time.Second {
		t.Errorf("took %s: the range was not requested again after its re-request crawled too\n%s", took, out)
	}
	for _, want := range []string{
		"range 4194304-5242879: on its way for", "requesting it again (1 of 5)", "requesting it again (2 of 5)",
		"compat-tools-image: 9 MB in",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if n := asked(); n != 3 {
		t.Errorf("the crawling range was asked for %d times, want 3 (its claim and two re-requests)\n%s", n, out)
	}
	got, err := os.ReadFile(filepath.Join(dest, "big.tar"))
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("big.tar: %d bytes, %v; want the artifact's %d", len(got), err, len(data))
	}
	if b, err := os.ReadFile(failed); err == nil && len(b) > 0 {
		t.Errorf("FETCH_ARTIFACT_FAILED holds %q for an artifact that came whole", b)
	}
}

// Every copy crawls: the range is asked for FETCH_HEDGES more times and no
// more, the artifact fails at the invocation's bound, and the failure is
// noted in FETCH_ARTIFACT_FAILED for the compat job's refusal.
func TestFetchArtifactStopsRerequestingAtFetchHedges3364(t *testing.T) {
	requireTools(t, "bash", "curl", "jq", "unzip", "sha256sum")
	srv, _, asked := crawlServer(t, "compat-tools-image", 1000)
	failed := filepath.Join(t.TempDir(), "failed.tsv")
	err, out, took := runCIScript(t, "fetch-artifact.sh", []string{
		"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + srv.URL,
		"FETCH_CHUNK_MB=1", "FETCH_STREAMS=4", "FETCH_HEDGE_SECONDS=1", "FETCH_HEDGES=2", "FETCH_STALL_SECONDS=60",
		"FETCH_ARTIFACT_SECONDS=10", "FETCH_ARTIFACT_FAILED=" + failed,
	}, t.TempDir(), "compat-tools-image")
	if err == nil {
		t.Fatalf("fetch-artifact.sh passed with every copy of a range crawling:\n%s", out)
	}
	if took > 30*time.Second {
		t.Errorf("took %s, past its 10 s bound\n%s", took, out)
	}
	if n := asked(); n != 3 {
		t.Errorf("the crawling range was asked for %d times, want 3 (its claim and FETCH_HEDGES=2 re-requests)\n%s", n, out)
	}
	if strings.Contains(out, "requesting it again (3 of") {
		t.Errorf("a third re-request with FETCH_HEDGES=2:\n%s", out)
	}
	b, _ := os.ReadFile(failed)
	if !strings.HasPrefix(string(b), "compat-tools-image\t") || !strings.Contains(string(b), "a range failed") || strings.Count(string(b), "\n") != 1 {
		t.Errorf("FETCH_ARTIFACT_FAILED = %q, want one line for compat-tools-image's failed range", b)
	}
}

// What is noted: an artifact the API could not be asked about, never one
// that does not exist (its part's retry would not find it either), and
// nothing for --from-main, whose artifacts are optional.
func TestFetchArtifactNotesWhatItCouldNotFetch3364(t *testing.T) {
	requireTools(t, "bash", "curl", "jq", "unzip", "sha256sum")
	t.Run("the API stalls", func(t *testing.T) {
		failed := filepath.Join(t.TempDir(), "failed.tsv")
		err, out, _ := runCIScript(t, "fetch-artifact.sh", []string{
			"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + stalledListener(t),
			"FETCH_API_SECONDS=1", "FETCH_ARTIFACT_SECONDS=4", "FETCH_ARTIFACT_FAILED=" + failed,
		}, t.TempDir(), "compat-test-image-predictor")
		if err == nil {
			t.Fatalf("passed against a stalled API:\n%s", out)
		}
		if b, _ := os.ReadFile(failed); string(b) != "compat-test-image-predictor\tthe run's artifacts could not be listed\n" {
			t.Errorf("FETCH_ARTIFACT_FAILED = %q", b)
		}
	})
	t.Run("no such artifact", func(t *testing.T) {
		srv := httptest.NewServer(fakeRunArtifacts(t))
		t.Cleanup(srv.Close)
		failed := filepath.Join(t.TempDir(), "failed.tsv")
		err, out, _ := runCIScript(t, "fetch-artifact.sh", []string{
			"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + srv.URL,
			"FETCH_ARTIFACT_FAILED=" + failed,
		}, t.TempDir(), "no-such-artifact")
		if err == nil || !strings.Contains(out, "has no artifact no-such-artifact") {
			t.Fatalf("a missing artifact: %v\n%s", err, out)
		}
		if b, err := os.ReadFile(failed); err == nil && len(b) > 0 {
			t.Errorf("FETCH_ARTIFACT_FAILED = %q for an artifact that does not exist", b)
		}
	})
	t.Run("--from-main", func(t *testing.T) {
		failed := filepath.Join(t.TempDir(), "failed.tsv")
		err, out, _ := runCIScript(t, "fetch-artifact.sh", []string{
			"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + stalledListener(t),
			"FETCH_API_SECONDS=1", "FETCH_ARTIFACT_SECONDS=4", "FETCH_ARTIFACT_FAILED=" + failed,
		}, "--from-main", t.TempDir(), "maven-downloads-relayclients-0123")
		if err == nil {
			t.Fatalf("passed against a stalled API:\n%s", out)
		}
		if b, err := os.ReadFile(failed); err == nil && len(b) > 0 {
			t.Errorf("FETCH_ARTIFACT_FAILED = %q for an optional --from-main artifact", b)
		}
	})
}

// compat-refusal.sh download-failed refuses the part, as the "setup ran
// long" gates do, when fetch-artifact.sh noted a download it could not
// finish; otherwise, and in the retry, it fails.
func TestCompatRefusalDownloadFailed3364(t *testing.T) {
	requireTools(t, "sh", "awk")
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-refusal.sh"))
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		out, env, marker string
		code             int
	}
	run := func(t *testing.T, notes string, extra ...string) result {
		t.Helper()
		dir := t.TempDir()
		tmp := t.TempDir()
		ghEnv := filepath.Join(tmp, "github-env")
		failed := filepath.Join(tmp, "fetch-artifact-failed.tsv")
		if err := os.WriteFile(ghEnv, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if notes != "" {
			if err := os.WriteFile(failed, []byte(notes), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "compat.log"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", script, "download-failed")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), append([]string{"SHARD=run", "PART=4", "PARTS=31", "JOB_START=1",
			"GITHUB_ENV=" + ghEnv, "COMPAT_RETRY=", "FETCH_ARTIFACT_FAILED=" + failed}, extra...)...)
		out, err := cmd.CombinedOutput()
		r := result{out: string(out)}
		if err != nil {
			ee, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatal(err)
			}
			r.code = ee.ExitCode()
		}
		e, _ := os.ReadFile(ghEnv)
		m, _ := os.ReadFile(filepath.Join(dir, "compat-refused.tsv"))
		r.env, r.marker = string(e), string(m)
		return r
	}
	const notes = "compat-test-image-predictor\tthe run's artifacts could not be listed\n" +
		"compat-test-image-predictor\tthe run's artifacts could not be listed\n" +
		"cloudsql-ml-images-17\t12.0 of 122.6 MB came in 123 s, and a range failed\n"

	t.Run("a download failed", func(t *testing.T) {
		r := run(t, notes)
		if r.code != 0 || r.env != "COMPAT_REFUSED=1\n" {
			t.Fatalf("download-failed = %d, GITHUB_ENV %q:\n%s", r.code, r.env, r.out)
		}
		want := "a download failed: compat-test-image-predictor (the run's artifacts could not be listed), cloudsql-ml-images-17 (12.0 of 122.6 MB came in 123 s, and a range failed) (the fetch-artifact.sh lines above). The tests were not started."
		if !strings.Contains(r.out, "::warning title=setup ran long; part retried::") || !strings.Contains(r.out, want) ||
			!strings.Contains(r.out, "official SDK compatibility retry (run 4/31)") {
			t.Errorf("download-failed's warning:\n%s", r.out)
		}
		f := strings.Split(strings.TrimSuffix(r.marker, "\n"), "\t")
		if len(f) != 5 || f[0] != "run" || f[1] != "4" || f[2] != "31" || !strings.Contains(f[4], want) {
			t.Errorf("compat-refused.tsv = %q", r.marker)
		}
	})
	t.Run("no download failed", func(t *testing.T) {
		r := run(t, "")
		if r.code == 0 || r.env != "" || r.marker != "" {
			t.Errorf("download-failed with nothing noted = %d, GITHUB_ENV %q, marker %q:\n%s", r.code, r.env, r.marker, r.out)
		}
	})
	t.Run("in the retry", func(t *testing.T) {
		r := run(t, notes, "COMPAT_RETRY=-retry")
		if r.code == 0 || r.env != "" || r.marker != "" || !strings.Contains(r.out, "not retried again") {
			t.Errorf("download-failed in the retry = %d, GITHUB_ENV %q, marker %q:\n%s", r.code, r.env, r.marker, r.out)
		}
	})
}

// ci.yml's compat job: FETCH_ARTIFACT_FAILED is set from the job's first
// step; each setup step that downloads a required artifact ends a failed
// download with compat-refusal.sh download-failed, and the optional ones
// note nothing; and every setup step after the first download skips once
// the part is refused, so a refused part passes and is retried.
func TestCompatSetupDownloadFailureIsRetried3364(t *testing.T) {
	jobs := ciWorkflowYAML(t)
	steps := retryJobSteps(t, jobs["compat"], "compat")
	if !strings.Contains(stepString(steps[0], "run"), `echo "FETCH_ARTIFACT_FAILED=$RUNNER_TEMP/fetch-artifact-failed.tsv"`) {
		t.Errorf("the compat job's first step does not set FETCH_ARTIFACT_FAILED:\n%s", stepString(steps[0], "run"))
	}
	const hook = "{ scripts/compat-refusal.sh download-failed && exit 0; exit 1; }"
	first, clock := -1, -1
	for i, s := range steps {
		switch stepString(s, "name") {
		case "Download the CLI and the test binaries":
			first = i
		case "Start an instance and run the compatibility suite":
			clock = i
		}
	}
	if first < 0 || clock < 0 {
		t.Fatal("the compat job has no CLI download or suite step")
	}
	optional := map[string]bool{"Restore the shard's instance images": true, "Download the compat tools image": true}
	var hooked []string
	for i, s := range steps {
		name, run, uses := stepString(s, "name"), stepString(s, "run"), stepString(s, "uses")
		if strings.Contains(run, ".github/scripts/fetch-artifact.sh") {
			switch {
			case optional[name]:
				if !strings.HasPrefix(run, "FETCH_ARTIFACT_FAILED='' .github/scripts/fetch-artifact.sh ") || stepString(s, "continue-on-error") != "true" {
					t.Errorf("the optional download %q notes its failure: %q", name, run)
				}
			case !strings.Contains(run, hook):
				t.Errorf("the compat job's step %q downloads an artifact and does not refuse the part when the download fails", name)
			default:
				hooked = append(hooked, name)
			}
		}
		if uses == "./.github/actions/load-alloydb-images" || uses == "./.github/actions/load-cloudsql-ml-images" {
			hooked = append(hooked, name)
		}
		if i <= first || i >= clock {
			continue
		}
		cond := stepString(s, "if")
		if strings.Contains(cond, "always()") {
			continue
		}
		if cond != "env.COMPAT_REFUSED != '1'" && !strings.HasSuffix(cond, " && env.COMPAT_REFUSED != '1'") {
			t.Errorf("the compat job's setup step %q (if %q) runs in a part refused at setup", name, cond)
		}
		// A condition with || is grouped, or the gate binds to its last term.
		if c := strings.TrimSuffix(cond, " && env.COMPAT_REFUSED != '1'"); strings.Contains(c, "||") && !(strings.HasPrefix(c, "(") && strings.HasSuffix(c, ")")) {
			t.Errorf("the compat job's setup step %q's gate binds to the last term of %q", name, cond)
		}
	}
	for _, want := range []string{"Download the CLI and the test binaries", "Download Compute Engine's VM images",
		"Take the localai-models job's copy of the generation model", "Download the stand-in tests' binaries",
		"Load AlloyDB's server images", "Load Cloud SQL's google_ml_integration images", "Load the compat test images"} {
		found := false
		for _, h := range hooked {
			found = found || h == want
		}
		if !found {
			t.Errorf("the compat job's %q does not refuse the part on a failed download (hooked: %v)", want, hooked)
		}
	}
	for _, a := range []string{"load-alloydb-images", "load-cloudsql-ml-images"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", a, "action.yml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `{ [ -n "${FETCH_ARTIFACT_FAILED:-}" ] && scripts/compat-refusal.sh download-failed && exit 0; exit 1; }`) {
			t.Errorf(".github/actions/%s does not refuse a compat part whose download failed", a)
		}
	}
}
