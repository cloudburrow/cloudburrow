package prefetch

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestMirrorServesAnotherPlatformsImageByDigest2696: on an arm64 host the
// cache keeps an image published for linux/amd64 only (XtraBackup 2.4,
// MySQL 5.7's server) under images/linux-amd64/ (Artifact.Platform), and
// a node asks the mirror for it by its pinned digest. The mirror serves
// it, so the node's pull never fails UNPREFETCHED (it did in #2696's
// offline run of TestCloudSQLExternalMySQL57Physical, before up's
// on-pull import). A tag is still answered from the host platform's
// directory only: another platform's archive of the same tag is not the
// node's image.
func TestMirrorServesAnotherPlatformsImageByDigest2696(t *testing.T) {
	cache := Cache{Dir: t.TempDir(), Arch: "arm64"}
	amd := Cache{Dir: cache.Dir, Arch: "amd64"}
	xb, _ := randomIndex(t)
	xbDigest, _ := xb.Digest()
	writeLayoutTar(t, amd.imagesDir(), "xb.tar", "docker.io/percona/percona-xtrabackup:2.4@"+xbDigest.String(), xb)
	own, _ := randomIndex(t)
	ownDigest, _ := own.Digest()
	writeLayoutTar(t, cache.imagesDir(), "mysql.tar", "docker.io/library/mysql:8.4", own)
	amdMySQL, _ := randomIndex(t)
	writeLayoutTar(t, amd.imagesDir(), "mysql.tar", "docker.io/library/mysql:8.4", amdMySQL)

	var log strings.Builder
	srv := httptest.NewServer(&Mirror{Cache: cache, LocalOnly: true, Out: &log})
	defer srv.Close()
	get := func(path string) *http.Response {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if r := get("/v2/percona/percona-xtrabackup/manifests/" + xbDigest.String() + "?ns=docker.io"); r.StatusCode != 200 ||
		r.Header.Get("Docker-Content-Digest") != xbDigest.String() {
		t.Fatalf("linux/amd64-only image by digest on arm64: %d %v", r.StatusCode, r.Header)
	}
	if r := get("/v2/percona/percona-xtrabackup/manifests/2.4?ns=docker.io"); r.StatusCode != 404 {
		t.Fatalf("another platform's tag: %d, want 404", r.StatusCode)
	}
	if r := get("/v2/library/mysql/manifests/8.4?ns=docker.io"); r.StatusCode != 200 ||
		r.Header.Get("Docker-Content-Digest") != ownDigest.String() {
		t.Fatalf("mysql:8.4 answered %s, want the arm64 archive's %s", r.Header.Get("Docker-Content-Digest"), ownDigest)
	}
	if strings.Contains(log.String(), "percona-xtrabackup@"+xbDigest.String()) {
		t.Fatalf("logged the stored image UNPREFETCHED:\n%s", log.String())
	}
}
