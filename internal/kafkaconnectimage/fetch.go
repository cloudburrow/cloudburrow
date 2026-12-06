package kafkaconnectimage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/egress"
	"github.com/cloudburrow/cloudburrow/internal/httpfetch"
)

// The plugins and jars are fetched by the CLI, not by the image build's
// ADD: main run 47680580110's managedkafka parts 4 and 8 failed when Maven
// Central answered every one of the build's 89 ADDs with the same wrong
// body (a "digest mismatch" for each), and an ADD is never retried. Each
// download is now checked against its pin, retried with backoff on a
// transient failure (httpfetch) and on a body of other bytes, and kept in
// the state directory's cache (CacheDir), where `cloudburrow prefetch`
// stores them too: CI's instance-images job does so once a run, and the
// managedkafka parts restore its copy, so they fetch nothing.

// Download is one file the image's build context carries: its path under
// the context's dl/ (and the image's /dl), its URL and its pinned SHA-256.
type Download struct {
	File, URL, SHA256 string
}

// Downloads are every plugin and jar the image carries.
func Downloads() []Download {
	var out []Download
	for _, p := range Plugins {
		f := filepath.Base(p.URL)
		if p.Tar {
			f = p.Name + ".tar"
		}
		out = append(out, Download{File: f, URL: p.URL, SHA256: p.SHA256})
	}
	for _, j := range SocketFactoryJars {
		out = append(out, Download{File: "sf/" + filepath.Base(j.Path), URL: MavenCentral + j.Path, SHA256: j.SHA256})
	}
	return out
}

// CacheDir is where the downloads are kept under a prefetch cache
// directory (prefetch.CacheDir).
func CacheDir(cache string) string { return filepath.Join(cache, "kafka-connect-plugins") }

// cachePath is d's file in dir, named by its digest so that a new pin of
// the same file name is a new file.
func cachePath(dir string, d Download) string {
	return filepath.Join(dir, d.SHA256[:16]+"-"+filepath.Base(d.File))
}

// FetchOptions tunes Fetch. The zero value is the default for every field.
type FetchOptions struct {
	// Options are each request's (httpfetch.File's retries of a transient
	// failure). A nil Client is one behind the egress guard.
	httpfetch.Options
	// Rounds is how many times a download is started over when it ends
	// with other bytes than the pin's or still failing transiently; 0 is
	// 4. A 4xx (but 408 and 429) is not retried.
	Rounds int
	// RoundDelay is the wait before the second round, doubled for each
	// later one; 0 is 5 s.
	RoundDelay time.Duration
	// Parallel is how many downloads run at once; 0 is 4.
	Parallel int
}

// FetchError is a download that failed for good: which file, from where,
// the last HTTP status it got, and the digest it got against the pin.
type FetchError struct {
	File, URL string
	// Status is the last response's status line ("" when no response
	// came), ContentType its Content-Type.
	Status, ContentType string
	// Got is the SHA-256 of the last body ("" when none was whole), Want
	// the pin.
	Got, Want string
	Rounds    int
	Err       error
}

func (e *FetchError) Error() string {
	status := e.Status
	if status == "" {
		status = "no response"
	} else {
		status = "HTTP " + status
		if e.ContentType != "" {
			status += " (Content-Type " + e.ContentType + ")"
		}
	}
	got := e.Got
	if got == "" {
		got = "none (no whole body)"
	}
	return fmt.Sprintf("kafka connect image: %s from %s: %s; got sha256 %s, want sha256 %s; after %d round(s): %v",
		e.File, e.URL, status, got, e.Want, e.Rounds, e.Err)
}

func (e *FetchError) Unwrap() error { return e.Err }

// Fetch makes sure every download is in dir with its pinned digest,
// fetching what is missing, and returns each one's path there by its
// Download.File.
func Fetch(ctx context.Context, dir string, o FetchOptions) (map[string]string, error) {
	return fetchAll(ctx, dir, Downloads(), o)
}

func fetchAll(ctx context.Context, dir string, downloads []Download, o FetchOptions) (map[string]string, error) {
	if o.Client == nil {
		o.Client = egress.Client(nil)
	}
	if o.Rounds <= 0 {
		o.Rounds = 4
	}
	if o.RoundDelay <= 0 {
		o.RoundDelay = 5 * time.Second
	}
	if o.Parallel <= 0 {
		o.Parallel = 4
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	paths := make(map[string]string, len(downloads))
	var (
		mu   sync.Mutex
		errs []error
		wg   sync.WaitGroup
		sem  = make(chan struct{}, o.Parallel)
	)
	for _, d := range downloads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			p, err := fetchOne(ctx, dir, d, o)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			paths[d.File] = p
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return paths, nil
}

// fetchOne is d's file in dir, fetched unless it is there with its pin.
func fetchOne(ctx context.Context, dir string, d Download, o FetchOptions) (string, error) {
	p := cachePath(dir, d)
	if ok, _ := httpfetch.FileHasSHA256(p, d.SHA256); ok {
		return p, nil
	}
	rec := &lastResponse{next: o.Client.Transport}
	client := *o.Client
	client.Transport = rec
	fo := httpfetch.FileOptions{Options: o.Options, SHA256: d.SHA256}
	fo.Client = &client
	if o.Logf != nil {
		fo.Logf = func(format string, a ...any) {
			o.Logf("kafka connect image: %s:"+format, append([]any{d.File}, a...)...)
		}
	}
	delay := o.RoundDelay
	for round := 1; ; round++ {
		_, err := httpfetch.File(ctx, d.URL, p, fo)
		if err == nil {
			return p, nil
		}
		var sum *httpfetch.ChecksumError
		mismatch := errors.As(err, &sum)
		var he *httpfetch.Error
		transient := errors.As(err, &he) && he.Transient
		if (!mismatch && !transient) || round >= o.Rounds || ctx.Err() != nil {
			fe := &FetchError{File: d.File, URL: d.URL, Want: d.SHA256, Rounds: round, Err: err}
			fe.Status, fe.ContentType = rec.get()
			if mismatch {
				fe.Got = sum.Got
			}
			return "", fe
		}
		if o.Logf != nil {
			status, ctype := rec.get()
			o.Logf("kafka connect image: %s from %s: %v (HTTP %s, %s); starting again in %s\n", d.File, d.URL, err, status, ctype, delay)
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", &FetchError{File: d.File, URL: d.URL, Want: d.SHA256, Rounds: round, Err: ctx.Err()}
		case <-t.C:
		}
		delay *= 2
	}
}

// lastResponse is a transport that remembers the status line and
// Content-Type of the last response through it.
type lastResponse struct {
	next          http.RoundTripper
	mu            sync.Mutex
	status, ctype string
}

func (l *lastResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	next := l.next
	if next == nil {
		next = http.DefaultTransport
	}
	resp, err := next.RoundTrip(r)
	if err == nil {
		l.mu.Lock()
		l.status, l.ctype = resp.Status, resp.Header.Get("Content-Type")
		l.mu.Unlock()
	}
	return resp, err
}

func (l *lastResponse) get() (status, ctype string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status, l.ctype
}

// stage puts each download's cached file at dl/<File> under the build
// context ctxDir: a hard link where it can, a copy otherwise.
func stage(ctxDir string, paths map[string]string) error {
	for file, src := range paths {
		dst := filepath.Join(ctxDir, "dl", filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Link(src, dst); err == nil {
			continue
		}
		if err := copyFile(src, dst); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
