package httpfetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// FileOptions tunes File. The zero value of each field is its default.
type FileOptions struct {
	// Options are Get's. Budget bounds the time spent without progress:
	// an attempt that adds bytes past the furthest any attempt reached
	// starts the count of attempts and the budget again, so a large file
	// cut off now and then still completes. PerAttempt bounds one request
	// with its body only when set; Stall bounds it otherwise. MaxBytes 0
	// is Size when Size is set.
	Options
	// SHA256 is the pinned hex SHA-256 of the file; File removes a
	// download of other bytes and fails with ErrChecksum, without retrying.
	// Empty checks only Size.
	SHA256 string
	// Size is the file's length in bytes, when known: a body cut short of
	// it is resumed, one longer fails.
	Size int64
	// Mode is the file's permissions; 0 is 0o644.
	Mode os.FileMode
	// Header is added to every request (an Authorization a host needs); a
	// User-Agent here replaces UserAgent.
	Header http.Header
	// Stall ends an attempt that receives no response, or no byte of its
	// body, for this long; 0 is 60 s.
	Stall time.Duration
	// Progress, when set, is told of the bytes each write adds, and of a
	// negative count when a server that cannot resume makes File start
	// the file again.
	Progress func(delta int64)
}

// DefaultStall is FileOptions.Stall's default.
const DefaultStall = 60 * time.Second

// ErrChecksum is a downloaded file whose SHA-256 is not the pinned one.
var ErrChecksum = errors.New("SHA-256 mismatch")

// ChecksumError is ErrChecksum with the digests: the downloaded file's
// and the pinned one, for a caller that names both (errors.As).
type ChecksumError struct{ Got, Want string }

func (e *ChecksumError) Error() string {
	return fmt.Sprintf("%v: %s, not the pinned %s", ErrChecksum, e.Got, e.Want)
}

// Is makes errors.Is(err, ErrChecksum) hold.
func (e *ChecksumError) Is(target error) bool { return target == ErrChecksum }

// errStalled is an attempt that received nothing for FileOptions.Stall.
var errStalled = fmt.Errorf("no byte received within the stall timeout: %w", context.DeadlineExceeded)

// File downloads rawURL to dst and returns the bytes it received. The
// body is written to a temporary file beside dst, which replaces dst only
// once its SHA-256 (and size, when known) matches; on failure it is
// removed and dst is left as it was. A transient failure (Get's) is
// retried; a body cut short is resumed with a Range request when the
// server accepts ranges (Accept-Ranges: bytes, guarded with If-Range by
// the first response's validator), and otherwise fetched again from the
// start. A mismatch of the pin, a 4xx other than 408 and 429, and a body
// past MaxBytes are never retried.
func File(ctx context.Context, rawURL, dst string, o FileOptions) (int64, error) {
	attempts := o.Attempts
	if attempts <= 0 {
		attempts = DefaultAttempts
	}
	budget := o.Budget
	if budget <= 0 {
		budget = DefaultBudget
	}
	base := o.BaseDelay
	if base <= 0 {
		base = DefaultBaseDelay
	}
	if o.MaxBytes <= 0 && o.Size > 0 {
		o.MaxBytes = o.Size
	}
	mode := o.Mode
	if mode == 0 {
		mode = 0o644
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".part-*")
	if err != nil {
		return 0, err
	}
	d := &download{url: rawURL, o: o, f: tmp, h: sha256.New()}
	defer func() {
		if d.f != nil {
			_ = d.f.Close()
			_ = os.Remove(tmp.Name())
		}
	}()

	start, delay, n, furthest := time.Now(), base, 1, int64(0)
	for {
		err := d.attempt(ctx)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return d.received, &Error{URL: rawURL, Attempts: n, Err: err}
		}
		wait, transient := retryable(err)
		if !transient {
			return d.received, &Error{URL: rawURL, Attempts: n, Err: err}
		}
		if d.written > furthest {
			// Progress: the attempts and the budget start again.
			furthest, start, delay, n = d.written, time.Now(), base, 1
		}
		wait = o.capRetryAfter(wait)
		if wait <= 0 {
			wait = delay
		}
		if n >= attempts || time.Since(start)+wait > budget {
			return d.received, &Error{URL: rawURL, Attempts: n, Transient: true, Err: err}
		}
		if o.Logf != nil {
			o.Logf("  %v; retrying in %s\n", err, wait.Round(time.Millisecond))
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return d.received, &Error{URL: rawURL, Attempts: n, Err: err}
		case <-t.C:
		}
		delay *= 2
		n++
	}

	if err := d.f.Close(); err != nil {
		return d.received, err
	}
	name := d.f.Name()
	d.f = nil
	fail := func(err error) (int64, error) {
		_ = os.Remove(name)
		return d.received, err
	}
	if o.Size > 0 && d.written != o.Size {
		return fail(&Error{URL: rawURL, Err: fmt.Errorf("GET %s: %d bytes, want %d", rawURL, d.written, o.Size)})
	}
	if o.SHA256 != "" {
		if got := hex.EncodeToString(d.h.Sum(nil)); !strings.EqualFold(got, o.SHA256) {
			return fail(&Error{URL: rawURL, Err: fmt.Errorf("GET %s: %w", rawURL, &ChecksumError{Got: got, Want: o.SHA256})})
		}
	}
	if err := os.Chmod(name, mode); err != nil {
		return fail(err)
	}
	if err := os.Rename(name, dst); err != nil {
		return fail(err)
	}
	return d.received, nil
}

// download is File's state across its attempts.
type download struct {
	url string
	o   FileOptions
	f   *os.File
	h   hash.Hash
	// written is the bytes in f, all hashed into h; received counts every
	// byte read, those of a restarted attempt included.
	written, received int64
	// ranges is whether the server said it accepts byte ranges, and
	// validator the If-Range value from the first full response.
	ranges    bool
	validator string
}

// restart empties f and h, for a full response after a partial one.
func (d *download) restart() error {
	if d.written == 0 {
		return nil
	}
	if _, err := d.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := d.f.Truncate(0); err != nil {
		return err
	}
	if d.o.Progress != nil {
		d.o.Progress(-d.written)
	}
	d.h.Reset()
	d.written = 0
	return nil
}

func (d *download) attempt(ctx context.Context) error {
	if d.o.PerAttempt > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d.o.PerAttempt)
		defer cancel()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.url, nil)
	if err != nil {
		return err
	}
	if d.o.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", UserAgent)
	}
	for k, vs := range d.o.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resume := d.written > 0 && d.ranges
	if resume {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(d.written, 10)+"-")
		if d.validator != "" {
			req.Header.Set("If-Range", d.validator)
		}
	}
	c := d.o.Client
	if c == nil {
		c = http.DefaultClient
	}
	// Stall bounds the wait for the response's headers too, not only the
	// gaps in its body: main run 49198198654's prefetch sent every Kafka
	// Connect jar's request to Maven Central, got no answer to any, and
	// waited until its own 6-minute timeout ended them all (#2907).
	stall := d.o.Stall
	if stall <= 0 {
		stall = DefaultStall
	}
	var stalled atomic.Bool
	timer := time.AfterFunc(stall, func() { stalled.Store(true); cancel() })
	defer timer.Stop()
	resp, err := c.Do(req)
	if err != nil {
		if stalled.Load() && ctx.Err() != nil {
			return fmt.Errorf("GET %s: no response: %w", d.url, errStalled)
		}
		return err
	}
	defer resp.Body.Close()
	want := int64(-1) // the bytes this response should carry
	switch {
	case resume && resp.StatusCode == http.StatusPartialContent:
		first, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || first != d.written || (d.o.Size > 0 && total >= 0 && total != d.o.Size) {
			// Not the range asked for: start again without one.
			had := d.written
			d.ranges = false
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			if err := d.restart(); err != nil {
				return err
			}
			return fmt.Errorf("GET %s: %w: a 206 for %q, after %d bytes", d.url, io.ErrUnexpectedEOF, resp.Header.Get("Content-Range"), had)
		}
		want = resp.ContentLength
	case resp.StatusCode == http.StatusOK:
		// A full body: a first attempt, a server that ignored the Range, or
		// a file changed since (If-Range).
		if err := d.restart(); err != nil {
			return err
		}
		d.ranges = strings.EqualFold(strings.TrimSpace(resp.Header.Get("Accept-Ranges")), "bytes")
		d.validator = ""
		if et := resp.Header.Get("ETag"); et != "" && !strings.HasPrefix(et, "W/") {
			d.validator = et
		} else if lm := resp.Header.Get("Last-Modified"); lm != "" {
			d.validator = lm
		}
		want = resp.ContentLength
	case resume && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		if d.o.Size > 0 && d.written == d.o.Size {
			return nil // everything was there already
		}
		d.ranges = false
		if err := d.restart(); err != nil {
			return err
		}
		return fmt.Errorf("GET %s: %w: range refused (%s)", d.url, io.ErrUnexpectedEOF, resp.Status)
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return &StatusError{URL: d.url, StatusCode: resp.StatusCode, Status: resp.Status,
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}

	timer.Reset(stall)
	buf := make([]byte, 256<<10)
	var got int64
	for {
		k, rerr := resp.Body.Read(buf)
		if k > 0 {
			timer.Reset(stall)
			d.received += int64(k)
			if d.o.MaxBytes > 0 && d.written+int64(k) > d.o.MaxBytes {
				return fmt.Errorf("GET %s: %w of %d bytes", d.url, ErrTooLarge, d.o.MaxBytes)
			}
			if _, werr := d.f.Write(buf[:k]); werr != nil {
				return werr
			}
			d.h.Write(buf[:k])
			d.written += int64(k)
			got += int64(k)
			if d.o.Progress != nil {
				d.o.Progress(int64(k))
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if stalled.Load() {
				return fmt.Errorf("GET %s: %w", d.url, errStalled)
			}
			return fmt.Errorf("GET %s: reading the body: %w", d.url, rerr)
		}
	}
	if want >= 0 && got != want {
		return fmt.Errorf("GET %s: %w: got %d of %d bytes", d.url, io.ErrUnexpectedEOF, got, want)
	}
	if d.o.Size > 0 && d.written < d.o.Size {
		return fmt.Errorf("GET %s: %w: got %d of %d bytes", d.url, io.ErrUnexpectedEOF, d.written, d.o.Size)
	}
	return nil
}

// parseContentRange reads "bytes first-last/total" (total "*" is -1).
func parseContentRange(v string) (first, total int64, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(v), "bytes ")
	if !found {
		return 0, 0, false
	}
	span, size, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, false
	}
	a, _, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, false
	}
	first, err := strconv.ParseInt(a, 10, 64)
	if err != nil || first < 0 {
		return 0, 0, false
	}
	if size == "*" {
		return first, -1, true
	}
	total, err = strconv.ParseInt(size, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return first, total, true
}

// FileHasSHA256 reports whether the file at path has the hex SHA-256 sum,
// and the sum it has ("" when it cannot be read).
func FileHasSHA256(path, sum string) (bool, string) {
	f, err := os.Open(path)
	if err != nil {
		return false, ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, ""
	}
	got := hex.EncodeToString(h.Sum(nil))
	return strings.EqualFold(got, sum), got
}
