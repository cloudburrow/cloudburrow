// Package httpfetchtest is a flaky file server for the tests of
// httpfetch's callers: it answers each request with the next of a script
// of failures (a status, a body cut short) before serving the file, with
// byte ranges, as a release CDN does.
package httpfetchtest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Step is one scripted answer. Status, when not 0, is sent with
// RetryAfter; otherwise the file is served (honouring a Range) and cut
// after Cut bytes of the body when Cut > 0.
type Step struct {
	Status     int
	RetryAfter string
	Cut        int
}

// Request is what the server saw of one request.
type Request struct {
	Path, Range, IfRange, Authorization string
}

// Server serves Body at every path, answering the n-th request with
// Script[n] while the script lasts, and the whole body after it.
type Server struct {
	*httptest.Server
	Body []byte
	// NoRanges leaves out Accept-Ranges and ignores Range.
	NoRanges bool

	mu       sync.Mutex
	script   []Step
	requests []Request
}

// ETag is the validator the server sends.
const ETag = `"httpfetchtest"`

// New starts a Server for the test, closed at its end.
func New(t testing.TB, body []byte, script ...Step) *Server {
	t.Helper()
	s := &Server{Body: body, script: script}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Requests are the requests served so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Ranges are the Range headers of the requests so far ("" for none).
func (s *Server) Ranges() []string {
	var out []string
	for _, r := range s.Requests() {
		out = append(out, r.Range)
	}
	return out
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, Request{Path: r.URL.Path, Range: r.Header.Get("Range"),
		IfRange: r.Header.Get("If-Range"), Authorization: r.Header.Get("Authorization")})
	var step Step
	if len(s.script) > 0 {
		step, s.script = s.script[0], s.script[1:]
	}
	s.mu.Unlock()
	if step.Status != 0 {
		if step.RetryAfter != "" {
			w.Header().Set("Retry-After", step.RetryAfter)
		}
		http.Error(w, http.StatusText(step.Status), step.Status)
		return
	}
	w.Header().Set("ETag", ETag)
	body, from := s.Body, 0
	if !s.NoRanges {
		w.Header().Set("Accept-Ranges", "bytes")
		if rg := r.Header.Get("Range"); rg != "" && (r.Header.Get("If-Range") == "" || r.Header.Get("If-Range") == ETag) {
			n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
			if err != nil || n >= len(s.Body) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			from = n
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(s.Body)-1, len(s.Body)))
		}
	}
	body = body[from:]
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if from > 0 {
		w.WriteHeader(http.StatusPartialContent)
	}
	if step.Cut > 0 && step.Cut < len(body) {
		// Promise the whole body, send part, close: a download dropped
		// mid-stream.
		_, _ = w.Write(body[:step.Cut])
		w.(http.Flusher).Flush()
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
		return
	}
	_, _ = w.Write(body)
}
