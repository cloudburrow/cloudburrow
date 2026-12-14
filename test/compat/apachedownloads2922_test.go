//go:build compat

package compat

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// apacheMirrors are where apacheDownload fetches a pinned Apache release
// from, in order, when CI's copy (APACHE_DOWNLOADS) lacks it: Apache's
// CDN, which serves only current releases, then its archive, which keeps
// every release and throttles. .github/scripts/apache-downloads.sh fetches
// from the same, and this file is the only test code that may name them
// (test/repo's TestNoJobFetchesFromApacheBeyondItsCache).
var apacheMirrors = []string{"https://dlcdn.apache.org/", "https://archive.apache.org/dist/"}

// apachePins are the Apache releases compat tests download (#2922): each
// one's path under apacheMirrors, and the SHA-512 Apache publishes beside
// it. apache-downloads.sh's pins are the same (test/repo checks).
var apachePins = map[string]string{
	hbaseRelease: hbaseSHA512,
}

// apacheDownload answers the path of the pinned Apache release rel (a key
// of apachePins), under the temporary directory, which gcloud's tools
// container mounts (as imageArchive's), checked against its SHA-512. In
// CI it comes from APACHE_DOWNLOADS, which the parts that run such a test
// fill once a pin (.github/actions/apache-downloads: an earlier main
// run's artifact): the test binary runs behind gocage, which refuses
// Apache's servers, so nightly run 49085529600 lost
// TestDataflowProvidedBigtableChangeStreamsToHBase to its own download.
// Without it (a developer's run, or a part whose fetch came up short)
// the release is downloaded from apacheMirrors, a 429 or 503's
// Retry-After waited out and other failures retried with backoff, within
// a budget: 10 minutes, or 1 when APACHE_DOWNLOADS was set, as CI's fetch
// spent its own already.
func apacheDownload(t *testing.T, rel string) string {
	t.Helper()
	sum, ok := apachePins[rel]
	if !ok {
		t.Fatalf("apacheDownload(%q): not in apachePins (and apache-downloads.sh's pins)", rel)
	}
	imageArchiveMu.Lock()
	defer imageArchiveMu.Unlock()
	name := path.Base(rel)
	dir := filepath.Join(os.TempDir(), "cloudburrow-compat-images", "apache-"+sum[:12])
	p := filepath.Join(dir, name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	budget := 10 * time.Minute
	if d := os.Getenv("APACHE_DOWNLOADS"); d != "" {
		err := apacheCopy(filepath.Join(d, name), p, sum)
		if err == nil {
			setupLogf("%s: from APACHE_DOWNLOADS (%s), 0 downloads", name, d)
			return p
		}
		setupLogf("%s: not in APACHE_DOWNLOADS (%v); downloading it", name, err)
		budget = time.Minute
	}
	var urls []string
	for _, m := range apacheMirrors {
		urls = append(urls, m+rel)
	}
	n, err := apacheFetch(context.Background(), urls, p, sum, budget, time.Sleep)
	if err != nil {
		t.Fatalf("download %s: %v", name, err)
	}
	setupLogf("%s: %d download(s)", name, n)
	return p
}

// apacheCopy copies src to dst, checked against the SHA-512 sum, through a
// temporary file, so dst is there only when it is whole and checked.
func apacheCopy(src, dst, sum string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return apacheWrite(in, dst, sum)
}

// apacheWrite writes r to dst, checked against the SHA-512 sum, through a
// temporary file.
func apacheWrite(r io.Reader, dst, sum string) error {
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	h := sha512.New()
	if _, err := io.Copy(io.MultiWriter(f, h), r); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return fmt.Errorf("SHA-512 %s; want %s", got, sum)
	}
	return os.Rename(tmp, dst)
}

// apacheFetch downloads the first of urls that serves the file with the
// SHA-512 sum to dst, in rounds over urls until budget runs out: after a
// round, it waits the last 429 or 503's Retry-After (delay-seconds or an
// HTTP date), or else 2, 4, 8 ... 60 s, and gives up when the wait would
// pass the budget. Each request has what is left of the budget. It
// answers the number of requests made.
func apacheFetch(ctx context.Context, urls []string, dst, sum string, budget time.Duration, sleep func(time.Duration)) (int, error) {
	deadline := time.Now().Add(budget)
	n := 0
	var errs []error
	for round := 1; ; round++ {
		var retryAfter time.Duration = -1
		for _, u := range urls {
			n++
			ra, err := apacheGet(ctx, u, dst, sum, deadline)
			if err == nil {
				return n, nil
			}
			errs = append(errs, fmt.Errorf("%s: %w", u, err))
			if ra >= 0 {
				retryAfter = ra
			}
		}
		wait := time.Duration(1<<min(round, 6)) * time.Second
		if wait > time.Minute {
			wait = time.Minute
		}
		if retryAfter >= 0 {
			wait = retryAfter
		}
		if ctx.Err() != nil || time.Now().Add(wait).After(deadline) {
			return n, fmt.Errorf("gave up after %d round(s), the next %s away, past the %s budget: %v", round, wait, budget, errs[len(errs)-len(urls):])
		}
		sleep(wait)
	}
}

// apacheGet is one request of apacheFetch: nil when dst holds the file,
// else the error and, for a 429 or 503 with one, its Retry-After (-1
// otherwise).
func apacheGet(ctx context.Context, u, dst, sum string, deadline time.Time) (time.Duration, error) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return -1, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		ra := time.Duration(-1)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			ra = retryAfter(resp.Header.Get("Retry-After"), time.Now())
		}
		return ra, fmt.Errorf("%s", resp.Status)
	}
	return -1, apacheWrite(resp.Body, dst, sum)
}

// retryAfter is a Retry-After header's wait from now: delay-seconds or an
// HTTP date, never negative; -1 when there is none or it is neither.
func retryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return -1
	}
	if s, err := strconv.Atoi(v); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil {
		return max(at.Sub(now), 0)
	}
	return -1
}
