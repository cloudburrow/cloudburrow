package repo

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// .github/scripts/fetch-artifact.sh against a fake of the artifacts API.
// Main's run 47571039571 lost alloydb-images-16 to it: the glob
// 'alloydb-images-*' printed four of the five downloads and exited 0, and
// the load step failed on the missing tar. The run's artifacts list is
// paged by offset, newest first, while the run's other jobs add and delete
// artifacts, so a row can move onto a page already read.

type fakeArtifact struct {
	id     int64
	name   string
	zip    []byte
	digest string
}

type fakeArtifactAPI struct {
	mu   sync.Mutex
	arts []*fakeArtifact // newest (highest id) first, as the API lists them
	// afterPage, when set, runs once after the first unfiltered page it
	// names has been served.
	afterPage   map[int]func()
	pagedCalls  int
	namedCalls  int
	fetchedBlob map[int64]int
}

func newFakeArtifact(t *testing.T, id int64, name string) *fakeArtifact {
	t.Helper()
	return newFakeArtifactFile(t, id, name, name+".tar")
}

// newFakeArtifactFile is an artifact holding one file, of that name, whose
// contents name the artifact.
func newFakeArtifactFile(t *testing.T, id int64, name, file string) *fakeArtifact {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(w, "contents of %s\n", name)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return &fakeArtifact{id: id, name: name, zip: buf.Bytes(), digest: "sha256:" + hex.EncodeToString(sum[:])}
}

func (f *fakeArtifactAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/repos/o/r/actions/runs/7/artifacts":
		q := r.URL.Query()
		perPage, _ := strconv.Atoi(q.Get("per_page"))
		page, _ := strconv.Atoi(q.Get("page"))
		if perPage == 0 {
			perPage = 30
		}
		if page == 0 {
			page = 1
		}
		var list []*fakeArtifact
		for _, a := range f.arts {
			if q.Get("name") == "" || q.Get("name") == a.name {
				list = append(list, a)
			}
		}
		if q.Get("name") != "" {
			f.namedCalls++
		} else {
			f.pagedCalls++
		}
		type row struct {
			ID      int64  `json:"id"`
			Name    string `json:"name"`
			Size    int    `json:"size_in_bytes"`
			Digest  string `json:"digest"`
			Expired bool   `json:"expired"`
		}
		rows := []row{}
		for i := (page - 1) * perPage; i < page*perPage && i < len(list); i++ {
			rows = append(rows, row{list[i].id, list[i].name, len(list[i].zip), list[i].digest, false})
		}
		json.NewEncoder(w).Encode(map[string]any{"total_count": len(list), "artifacts": rows})
		if q.Get("name") == "" {
			if hook := f.afterPage[page]; hook != nil {
				delete(f.afterPage, page)
				hook()
			}
		}
	case strings.HasPrefix(r.URL.Path, "/repos/o/r/actions/artifacts/") && strings.HasSuffix(r.URL.Path, "/zip"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/artifacts/"), "/zip")
		http.Redirect(w, r, "http://"+r.Host+"/blob/"+id, http.StatusFound)
	case strings.HasPrefix(r.URL.Path, "/blob/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/blob/"), 10, 64)
		for _, a := range f.arts {
			if a.id == id {
				f.fetchedBlob[id]++
				http.ServeContent(w, r, "a.zip", time.Time{}, bytes.NewReader(a.zip))
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

// fakeRunArtifacts is a run of 150 artifacts, ids 2000 down, with the five
// alloydb-images-* at rows 62, 88, 103, 138 and 141 as run 47571039571 had
// them when its sqlreplicas part listed them, and the others filler.
func fakeRunArtifacts(t *testing.T) *fakeArtifactAPI {
	t.Helper()
	at := map[int]string{62: "alloydb-images-18", 88: "alloydb-images-14", 103: "alloydb-images-16", 138: "alloydb-images-15", 141: "alloydb-images-17", 120: "test-binaries"}
	f := &fakeArtifactAPI{afterPage: map[int]func(){}, fetchedBlob: map[int64]int{}}
	for row := 1; row <= 150; row++ {
		name, ok := at[row]
		if !ok {
			name = fmt.Sprintf("compat-log-filler-%d", row)
		}
		f.arts = append(f.arts, newFakeArtifact(t, int64(2001-row), name))
	}
	return f
}

// runFetchArtifact runs the script against the fake with args, and returns
// its exit error, its output and the directory it extracted into.
func runFetchArtifact(t *testing.T, f *fakeArtifactAPI, args ...string) (error, string, string) {
	t.Helper()
	for _, tool := range []string{"bash", "curl", "jq", "unzip", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	script, err := filepath.Abs(filepath.Join("..", "..", ".github", "scripts", "fetch-artifact.sh"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	tmp := t.TempDir()
	dest := filepath.Join(tmp, "out")
	var flags []string
	for len(args) > 0 && strings.HasPrefix(args[0], "--") {
		flags, args = append(flags, args[0]), args[1:]
	}
	cmd := exec.Command("bash", append(append(append([]string{script}, flags...), dest), args...)...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + tmp,
		"GH_TOKEN=fake",
		"GITHUB_REPOSITORY=o/r",
		"GITHUB_RUN_ID=7",
		"GITHUB_API_URL=" + srv.URL,
		"RUNNER_TEMP=" + tmp,
	}
	out, err := cmd.CombinedOutput()
	return err, string(out), dest
}

// A glob gets every match although an artifact ahead of a page boundary is
// deleted while the script pages through the list (an overwrite: true
// upload, or a re-run part's). Without the whole-list check the row
// alloydb-images-16 sat on moved onto page 1, already read, and the glob
// fetched four of five and exited 0.
func TestFetchArtifactGlobGetsEveryMatchWhileTheListMoves(t *testing.T) {
	f := fakeRunArtifacts(t)
	f.afterPage[1] = func() {
		// Three filler rows on page 1 go, as overwrite: true deletes them.
		f.arts = append(f.arts[:9:9], f.arts[12:]...)
		if f.arts[99].name != "alloydb-images-16" {
			t.Errorf("the fake's move put %s at row 100, not alloydb-images-16", f.arts[99].name)
		}
	}
	err, out, dest := runFetchArtifact(t, f, "alloydb-images-*")
	if err != nil {
		t.Fatalf("fetch-artifact.sh 'alloydb-images-*': %v\n%s", err, out)
	}
	if len(f.afterPage) != 0 {
		t.Fatal("the list never moved under the script")
	}
	for _, major := range []string{"14", "15", "16", "17", "18"} {
		if _, err := os.Stat(filepath.Join(dest, "alloydb-images-"+major+".tar")); err != nil {
			t.Errorf("alloydb-images-%s was not extracted: %v\n%s", major, err, out)
		}
	}
	if !strings.Contains(out, "alloydb-images-*: all 5 matches") {
		t.Errorf("the script did not name its five matches:\n%s", out)
	}
	if !strings.Contains(out, "changed while pass 1 paged") {
		t.Errorf("the script did not page through the moved list again:\n%s", out)
	}
	if len(f.fetchedBlob) != 5 {
		t.Errorf("the script fetched %d artifacts, want the 5 matches: %v", len(f.fetchedBlob), f.fetchedBlob)
	}
}

// A glob gets every match although an overwrite moves rows while the
// script pages through the list and its total stays the same. The API
// lists a run's artifacts by id, highest first, but an artifact's id does
// not follow its upload: in main's run 47749768980 vm-image-debian-12,
// uploaded at 04:31:32, has id 16029995733, and vet-warm-macos-latest-
// go1.27-2, uploaded at 04:38:39, has 16029074015. So an overwrite: true
// upload deletes a row the script has read and adds its new copy on a page
// it has not: the rows between move back one, the first of them onto the
// page already read, and the pass still counts total_count distinct rows.
// served 9/27 of that run listed 'vm-image-*' as two matches, without
// vm-image-debian-12 (row 429 of 466, uploaded 36 minutes before), and
// failed for want of the debian-12 VM image.
func TestFetchArtifactGlobGetsEveryMatchWhenAnOverwriteMovesRows(t *testing.T) {
	f := fakeRunArtifacts(t)
	f.afterPage[1] = func() {
		// Three filler rows of page 1 are uploaded again (overwrite:
		// true): each old row goes, and each new copy's id puts it after
		// row 140, on page 2.
		var moved []*fakeArtifact
		for _, a := range f.arts[9:12] {
			moved = append(moved, newFakeArtifact(t, a.id+10000, a.name))
		}
		f.arts = append(f.arts[:9:9], f.arts[12:]...)
		rest := append([]*fakeArtifact{}, f.arts[137:]...)
		f.arts = append(append(f.arts[:137:137], moved...), rest...)
		if f.arts[99].name != "alloydb-images-16" || len(f.arts) != 150 {
			t.Errorf("the fake's move put %s at row 100 of %d, not alloydb-images-16 of 150", f.arts[99].name, len(f.arts))
		}
	}
	err, out, dest := runFetchArtifact(t, f, "alloydb-images-*")
	if err != nil {
		t.Fatalf("fetch-artifact.sh 'alloydb-images-*': %v\n%s", err, out)
	}
	if len(f.afterPage) != 0 {
		t.Fatal("the list never moved under the script")
	}
	for _, major := range []string{"14", "15", "16", "17", "18"} {
		if _, err := os.Stat(filepath.Join(dest, "alloydb-images-"+major+".tar")); err != nil {
			t.Errorf("alloydb-images-%s was not extracted: %v\n%s", major, err, out)
		}
	}
	if !strings.Contains(out, "alloydb-images-*: all 5 matches") {
		t.Errorf("the script did not name its five matches:\n%s", out)
	}
	if !strings.Contains(out, "pass 2 saw other artifacts than the pass before it") {
		t.Errorf("the script did not page through the list again when its second pass saw other artifacts:\n%s", out)
	}
}

// A match that fails to download fails the script, naming it, rather than
// leaving the next step to find its file missing.
func TestFetchArtifactGlobFailsWhenAMatchFails(t *testing.T) {
	f := fakeRunArtifacts(t)
	for _, a := range f.arts {
		if a.name == "alloydb-images-16" {
			a.digest = "sha256:" + strings.Repeat("0", 64)
		}
	}
	err, out, _ := runFetchArtifact(t, f, "alloydb-images-*")
	if err == nil {
		t.Fatalf("fetch-artifact.sh exited 0 with alloydb-images-16's digest wrong:\n%s", out)
	}
	if !strings.Contains(out, "alloydb-images-16: digest") {
		t.Errorf("the failure does not name alloydb-images-16's digest:\n%s", out)
	}
}

// A glob that matches nothing fails.
func TestFetchArtifactGlobWithNoMatchFails(t *testing.T) {
	err, out, _ := runFetchArtifact(t, fakeRunArtifacts(t), "vm-image-*")
	if err == nil || !strings.Contains(out, "has no artifact vm-image-*") {
		t.Fatalf("fetch-artifact.sh 'vm-image-*' with no match: %v\n%s", err, out)
	}
}

// A plain name is asked of the API by name: no paging, so nothing to skip.
func TestFetchArtifactPlainNameAsksByName(t *testing.T) {
	f := fakeRunArtifacts(t)
	err, out, dest := runFetchArtifact(t, f, "test-binaries")
	if err != nil {
		t.Fatalf("fetch-artifact.sh test-binaries: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "test-binaries.tar")); err != nil {
		t.Errorf("test-binaries was not extracted: %v", err)
	}
	if f.pagedCalls != 0 || f.namedCalls != 1 {
		t.Errorf("a plain name listed %d pages and asked by name %d times; want 0 and 1", f.pagedCalls, f.namedCalls)
	}
	err, out, _ = runFetchArtifact(t, fakeRunArtifacts(t), "no-such-artifact")
	if err == nil || !strings.Contains(out, "has no artifact no-such-artifact") {
		t.Errorf("a missing plain name: %v\n%s", err, out)
	}
}

// --each extracts every match into a directory of its own, named for the
// artifact, as actions/download-artifact does with a pattern and no
// merge-multiple: ci.yml's compat-coverage reads each part's compat.log
// from logs/compat-log-<shard>-<part>, and every part's log has the same
// name, so merged they would overwrite one another (#2816).
func TestFetchArtifactEachKeepsEveryArtifactApart(t *testing.T) {
	f := fakeRunArtifacts(t)
	parts := []string{"compat-log-storage-1", "compat-log-storage-2", "compat-log-sql-1"}
	for i, name := range parts {
		f.arts = append([]*fakeArtifact{newFakeArtifactFile(t, int64(5000+i), name, "compat.log")}, f.arts...)
	}
	err, out, dest := runFetchArtifact(t, f, "--each", "compat-log-s*-[0-9]")
	if err != nil {
		t.Fatalf("fetch-artifact.sh --each: %v\n%s", err, out)
	}
	for _, name := range parts {
		got, err := os.ReadFile(filepath.Join(dest, name, "compat.log"))
		if err != nil {
			t.Errorf("%s/compat.log was not extracted: %v\n%s", name, err, out)
			continue
		}
		if want := "contents of " + name + "\n"; string(got) != want {
			t.Errorf("%s/compat.log holds %q, want %q: the artifacts were merged", name, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dest, "compat.log")); err == nil {
		t.Error("--each also extracted a compat.log into the directory itself")
	}
	entries, _ := os.ReadDir(dest)
	if len(entries) != len(parts) {
		t.Errorf("--each made %d entries in the directory, want the %d matches", len(entries), len(parts))
	}
	if !strings.Contains(out, "all 3 matches") {
		t.Errorf("the script did not name its three matches:\n%s", out)
	}
}

// As download-artifact's pattern, a glob --each matches nothing with is no
// failure: compat-coverage names each part whose log is missing, which a
// failure here would hide. A plain name must still exist, and a match that
// fails still fails the script.
func TestFetchArtifactEachWithNoMatchIsNoFailure(t *testing.T) {
	err, out, dest := runFetchArtifact(t, fakeRunArtifacts(t), "--each", "compat-log-nowhere-*")
	if err != nil {
		t.Fatalf("fetch-artifact.sh --each with no match: %v\n%s", err, out)
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Errorf("--each with no match extracted %d entries", len(entries))
	}
	err, out, _ = runFetchArtifact(t, fakeRunArtifacts(t), "--each", "no-such-artifact")
	if err == nil || !strings.Contains(out, "has no artifact no-such-artifact") {
		t.Errorf("--each with a missing plain name: %v\n%s", err, out)
	}
	f := fakeRunArtifacts(t)
	for _, a := range f.arts {
		if a.name == "alloydb-images-16" {
			a.digest = "sha256:" + strings.Repeat("0", 64)
		}
	}
	err, out, _ = runFetchArtifact(t, f, "--each", "alloydb-images-*")
	if err == nil || !strings.Contains(out, "alloydb-images-16: digest") {
		t.Errorf("--each exited %v with alloydb-images-16's digest wrong:\n%s", err, out)
	}
}
