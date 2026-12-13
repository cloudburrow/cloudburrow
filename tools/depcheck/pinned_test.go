package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeRepo serves an apt Packages index listing google-guest-agent at
// aptVersion, a yum repomd.xml and gzipped primary.xml listing it at
// yumVersion (once per architecture, as Google's does), and the pool files
// in served; any other path is 404. The tests never reach the network.
func fakeRepo(t *testing.T, aptVersion, yumVersion string, served ...string) *httptest.Server {
	t.Helper()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`<metadata><package type="rpm"><name>google-guest-agent</name><arch>x86_64</arch>` +
		`<version epoch="1" ver="` + yumVersion + `" rel="g1.el9"/></package>` +
		`<package type="rpm"><name>google-guest-agent</name><arch>aarch64</arch>` +
		`<version epoch="1" ver="` + yumVersion + `" rel="g1.el9"/></package>` +
		`<package type="rpm"><name>google-compute-engine-oslogin</name><version epoch="1" ver="1" rel="1"/></package></metadata>`))
	_ = zw.Close()
	files := map[string]bool{}
	for _, f := range served {
		files[f] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case p == "/apt/Packages":
			_, _ = w.Write([]byte("Package: google-compute-engine-oslogin\nVersion: 1:20261114.00-g1+deb12\n\n" +
				"Package: google-guest-agent\nVersion: " + aptVersion + "\nDescription: agent\n multi-line\n\n"))
		case p == "/yum/repodata/repomd.xml":
			_, _ = w.Write([]byte(`<repomd><data type="other"><location href="repodata/other.xml.gz"/></data>` +
				`<data type="primary"><location href="repodata/primary.xml.gz"/></data></repomd>`))
		case p == "/yum/repodata/primary.xml.gz":
			_, _ = w.Write(gz.Bytes())
		case files[p]:
			if r.Header.Get("Range") != "bytes=0-0" {
				http.Error(w, "want a one-byte range", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("x"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func guestAgent(srv string) component {
	return component{Version: "20261204.00", PinnedFiles: map[string]pinnedFile{
		"debian12-amd64": {Package: "google-guest-agent", Version: "1:20261204.00-g1", URL: srv + "/apt/pool/agent.deb", Index: srv + "/apt/Packages"},
		"rocky9-x86_64":  {Package: "google-guest-agent", Version: "1:20261204.00-g1.el9", URL: srv + "/yum/Packages/agent.rpm", Index: srv + "/yum/repodata/repomd.xml"},
	}}
}

// Every pinned file served and every index listing its pin is current.
func TestPinnedFilesServedAndListedAreCurrent(t *testing.T) {
	t.Parallel()
	srv := fakeRepo(t, "1:20261204.00-g1", "20261204.00", "/apt/pool/agent.deb", "/yum/Packages/agent.rpm")
	if r := classify(srv.Client(), "", guestAgent(srv.URL)); r.Status != statusCurrent {
		t.Errorf("status = %s (%s), want current", r.Status, r.Detail)
	}
}

// An index listing only a newer version, while the pinned file is still
// served, is a candidate naming the version the index lists.
func TestPinnedFilesNewerListedIsACandidate(t *testing.T) {
	t.Parallel()
	srv := fakeRepo(t, "1:20261211.00-g1", "20261211.00", "/apt/pool/agent.deb", "/yum/Packages/agent.rpm")
	r := classify(srv.Client(), "", guestAgent(srv.URL))
	if r.Status != statusCandidate || r.Latest == "" ||
		!bytes.Contains([]byte(r.Latest), []byte("1:20261211.00-g1")) || !bytes.Contains([]byte(r.Latest), []byte("1:20261211.00-g1.el9")) {
		t.Errorf("result = %+v, want a candidate naming 1:20261211.00-g1 and 1:20261211.00-g1.el9", r)
	}
}

// A pinned file the pool answers 404 for is withdrawn, as 1:20261021.00-g1
// was when Google's index moved to 1:20261204.00-g1 (#2254), and fails the
// run rather than reading as a candidate.
func TestPinnedFilesNoLongerServedAreWithdrawn(t *testing.T) {
	t.Parallel()
	srv := fakeRepo(t, "1:20261211.00-g1", "20261204.00", "/yum/Packages/agent.rpm")
	r := classify(srv.Client(), "", guestAgent(srv.URL))
	if r.Status != statusWithdrawn || !bytes.Contains([]byte(r.Detail), []byte("debian12-amd64")) {
		t.Errorf("result = %+v, want withdrawn naming debian12-amd64", r)
	}
	var out, errOut bytes.Buffer
	report(&out, &errOut, []result{r})
	if !bytes.Contains(errOut.Bytes(), []byte("no longer serves")) || !bytes.Contains(out.Bytes(), []byte("1 withdrawn")) {
		t.Errorf("report printed %q / %q", out.String(), errOut.String())
	}
}

// pinnedFiles is read from dependencies.json, and a component with them is
// checked against its repositories even though its source is on GitHub.
func TestPinnedFilesAreReadFromTheInventory(t *testing.T) {
	t.Parallel()
	srv := fakeRepo(t, "1:20261204.00-g1", "20261204.00", "/apt/pool/agent.deb", "/yum/Packages/agent.rpm")
	c := guestAgent(srv.URL)
	c.Source = "https://github.com/GoogleCloudPlatform/guest-agent"
	raw, err := json.Marshal(map[string]any{"components": map[string]any{"computeGuest": map[string]any{
		"$comment": "x", "guestAgent": map[string]any{"version": c.Version, "source": c.Source, "pinnedFiles": c.PinnedFiles},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	gh := fakeGitHub(t, map[string]string{"GoogleCloudPlatform/guest-agent": "20261211.00"})
	results, err := check(raw, srv.Client(), gh.URL)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != statusCurrent {
		t.Errorf("results = %+v, want guestAgent current from its repositories, not a GitHub candidate", results)
	}
}
