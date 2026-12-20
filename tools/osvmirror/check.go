package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/osvscan"
)

// v1.0.0 was tagged and built with a Debian pin OSV no longer served and
// no earlier release had mirrored, so its osv-mirror job failed after the
// release was published (#3262). check is the gate scheduled-release.sh
// runs before it tags: the same sources stage tries, asked only whether
// they still serve the pinned bytes.

// Bounds of one check: each request, the tries of a request that got no
// answer (a transport error or a 5xx), and the pause between them.
var (
	checkRequestTimeout = 30 * time.Second
	checkTries          = 2
	checkRetryPause     = 2 * time.Second
)

var (
	pinLineRE  = regexp.MustCompile(`\{"([A-Za-z0-9.:-]+)", "([0-9]+)", "([0-9a-f]{64}|)", ([0-9]+)\}`)
	mirroredRE = regexp.MustCompile(`(?s)var Mirrored = \[\]string\{(.*?)\}`)
	quotedRE   = regexp.MustCompile(`"([^"]+)"`)
)

// parsePins reads the snapshot pins and the Mirrored list from a pins.go,
// as bump writes it. Each snapshot line is one of Snapshots' elements.
func parsePins(src string) ([]osvscan.Snapshot, []string, error) {
	start := strings.Index(src, "var Snapshots = []Snapshot{")
	if start < 0 {
		return nil, nil, errors.New("pins.go: no Snapshots")
	}
	body := src[start:]
	if end := strings.Index(body, "\n}\n"); end >= 0 {
		body = body[:end]
	}
	var snaps []osvscan.Snapshot
	for _, m := range pinLineRE.FindAllStringSubmatch(body, -1) {
		size, err := strconv.ParseInt(m[4], 10, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("pins.go: %s size %q", m[1], m[4])
		}
		snaps = append(snaps, osvscan.Snapshot{Ecosystem: m[1], Generation: m[2], SHA256: m[3], Size: size})
	}
	if len(snaps) == 0 {
		return nil, nil, errors.New("pins.go: no snapshot lines in Snapshots")
	}
	mm := mirroredRE.FindStringSubmatch(src)
	if mm == nil {
		return nil, nil, errors.New("pins.go: no Mirrored list")
	}
	var mirrored []string
	for _, q := range quotedRE.FindAllStringSubmatch(mm[1], -1) {
		mirrored = append(mirrored, q[1])
	}
	if len(mirrored) == 0 {
		return nil, nil, errors.New("pins.go: Mirrored is empty")
	}
	return snaps, mirrored, nil
}

// pinResult is one mirrored snapshot's answer.
type pinResult struct {
	snap     osvscan.Snapshot
	servedBy string   // the first source serving the pinned size, or ""
	tried    []string // why each source before it did not
}

// probe asks one source for the first byte of its file, and reports
// whether it serves a file of the pinned size. why says what it got when
// it does not.
func probe(ctx context.Context, u string, size int64) (ok bool, why string) {
	for try := 1; ; try++ {
		ok, why, again := probeOnce(ctx, u, size)
		if !again || try >= checkTries || ctx.Err() != nil {
			return ok, why
		}
		select {
		case <-ctx.Done():
			return false, why
		case <-time.After(checkRetryPause):
		}
	}
}

// probeOnce is one try; again is true when the source gave no answer
// (a transport error or a 5xx), which another try may get.
func probeOnce(ctx context.Context, u string, size int64) (ok bool, why string, again bool) {
	rctx, cancel := context.WithTimeout(ctx, checkRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err.Error(), false
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := client.Do(req)
	if err != nil {
		return false, err.Error(), true
	}
	// Never the body: a source that ignores Range would send it all.
	defer resp.Body.Close()
	var got int64 = -1
	switch resp.StatusCode {
	case http.StatusPartialContent:
		// Content-Range: bytes 0-0/<total>
		cr := resp.Header.Get("Content-Range")
		if i := strings.LastIndex(cr, "/"); i >= 0 {
			if n, err := strconv.ParseInt(cr[i+1:], 10, 64); err == nil {
				got = n
			}
		}
		if got < 0 {
			return false, fmt.Sprintf("206 with Content-Range %q", cr), false
		}
	case http.StatusOK:
		got = resp.ContentLength
	default:
		return false, resp.Status, resp.StatusCode >= 500
	}
	if got >= 0 && got != size {
		return false, fmt.Sprintf("serves %d bytes, the pin is %d", got, size), false
	}
	return true, "", false
}

func runCheck(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	pinsFile := fs.String("pins", "", "the pins.go to check (default: this build's pins)")
	mirrors := fs.String("mirror", "", "comma-separated release download bases tried after upstream, as stage's")
	timeout := fs.Duration("timeout", 5*time.Minute, "the bound on the whole check")
	if err := fs.Parse(args); err != nil {
		return err
	}
	snaps, mirrored := osvscan.Snapshots, osvscan.Mirrored
	if *pinsFile != "" {
		b, err := os.ReadFile(*pinsFile)
		if err != nil {
			return err
		}
		if snaps, mirrored, err = parsePins(string(b)); err != nil {
			return fmt.Errorf("%s: %w", *pinsFile, err)
		}
	}
	isMirrored := func(e string) bool {
		for _, m := range mirrored {
			if strings.EqualFold(m, e) {
				return true
			}
		}
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	bases := splitList(*mirrors)
	var results []*pinResult
	for _, s := range snaps {
		// What stage stages: stageItems.
		if isMirrored(s.Ecosystem) && s.SHA256 != "" {
			results = append(results, &pinResult{snap: s})
		}
	}
	if len(results) == 0 {
		return errors.New("no mirrored snapshot pins to check")
	}
	var wg sync.WaitGroup
	for _, r := range results {
		wg.Add(1)
		go func(r *pinResult) {
			defer wg.Done()
			for _, u := range withMirrors(osvscan.SnapshotURL(r.snap), osvscan.MirrorSnapshotAsset(r.snap), bases) {
				ok, why := probe(ctx, u, r.snap.Size)
				if ok {
					r.servedBy = u
					return
				}
				r.tried = append(r.tried, u+": "+why)
			}
		}(r)
	}
	wg.Wait()
	var missing []string
	for _, r := range results {
		name := r.snap.Ecosystem + " generation " + r.snap.Generation
		if r.servedBy != "" {
			fmt.Fprintf(out, "%s: served by %s\n", name, r.servedBy)
			continue
		}
		missing = append(missing, name)
		fmt.Fprintf(out, "%s: NOT SERVED (%s, %d bytes): %s\n", name, osvscan.MirrorSnapshotAsset(r.snap), r.snap.Size, strings.Join(r.tried, "; "))
	}
	if len(missing) > 0 {
		fmt.Fprintf(out, "missing: %s\n", strings.Join(missing, ", "))
		return fmt.Errorf("%d of %d mirrored OSV pins are served by neither OSV nor any mirror base given: %s", len(missing), len(results), strings.Join(missing, ", "))
	}
	fmt.Fprintf(out, "all %d mirrored OSV pins are served\n", len(results))
	return nil
}
