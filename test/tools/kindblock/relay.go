package main

// The Model Garden relay: the one way out of the block, for the hosts a
// Model Garden deployment's pod downloads its runtime and its model from,
// none of them Google's. A deployment on the instance's cluster installs its
// Python runtime from PyPI and PyTorch's CPU index (and, for the PyTorch
// runtime, Hugging Face's inference toolkit from GitHub), and fetches the
// model's weights from Hugging Face, inside the pod (internal/modelgarden,
// runtime/start.sh; TEI and llama.cpp's server fetch the weights
// themselves). Behind the block none of that can happen (PR #2456's run
// 47148810910: localai 8 and 9, bqforecast, mgtimesfm1).
//
// The relay is an HTTPS CONNECT proxy on the host, run by the watch, and
// only the pods the instance gives it reach it: `up --model-garden-proxy`
// sets HTTPS_PROXY in Model Garden's pods on the instance's cluster alone,
// so the cluster has no general route out, and every other pod and the
// nodes are blocked as before. It listens on a host address the block
// already lets through (the Docker bridge's gateway, in the private ranges),
// and it:
//
//   - takes CONNECT to port 443 of a host in relayHosts, exactly (no
//     suffix match), dials it and splices the TLS stream through, unread;
//   - refuses everything else: any other method (a plain-HTTP proxy
//     request), any other port, any other host, a Google host above all,
//     with 403 or 405, before dialling anything;
//   - logs every request, one line in relay.log: RELAYED HOST:443 from IP,
//     or REFUSED and what was asked. check prints the RELAYED lines and
//     fails the run on any REFUSED one, as on any Google host.
//
// relayHosts was read from the hosts the runtimes' downloads actually reach
// (curl -IL along each redirect, 2026-12-03, from a US runner's side of the
// CDN): pip's index and files; PyTorch's CPU index, whose wheels are on
// download-r2.pytorch.org; the Hub's API and resolve URLs, which redirect
// LFS and Xet-stored files to its CDN ({us,eu}.aws.cdn.hf.co), and hf_xet's
// CAS server; the toolkit's GitHub archive, which redirects to
// codeload.github.com. The older LFS CDN names are listed too: a Hub
// answer may still send a client there.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

var relayHosts = map[string]bool{
	"pypi.org":                    true,
	"files.pythonhosted.org":      true,
	"download.pytorch.org":        true,
	"download-r2.pytorch.org":     true,
	"huggingface.co":              true,
	"us.aws.cdn.hf.co":            true,
	"eu.aws.cdn.hf.co":            true,
	"cas-server.xethub.hf.co":     true,
	"cas-bridge.xethub.hf.co":     true,
	"transfer.xethub.hf.co":       true,
	"cdn-lfs.hf.co":               true,
	"cdn-lfs-us-1.hf.co":          true,
	"cdn-lfs-eu-1.hf.co":          true,
	"cdn-lfs.huggingface.co":      true,
	"cdn-lfs-us-1.huggingface.co": true,
	"cdn-lfs-eu-1.huggingface.co": true,
	"github.com":                  true,
	"codeload.github.com":         true,
}

// relay is the CONNECT proxy. dial is net.Dialer's in the watch, a fake in
// the tests; logf writes one relay.log line.
type relay struct {
	allow map[string]bool
	dial  func(ctx context.Context, network, addr string) (net.Conn, error)
	logf  func(format string, args ...any)
	wg    sync.WaitGroup
}

// serve answers each connection on ln until ln is closed.
func (r *relay) serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.handle(c)
		}()
	}
}

// allowed reports whether host:port is one the relay dials, and why not.
func (r *relay) allowed(method, hostport string) (string, bool) {
	if method != http.MethodConnect {
		return "not CONNECT", false
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return "no host:port", false
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if isGoogle("EGRESS dns "+host) || isGoogle("EGRESS tcp "+net.JoinHostPort(host, port)) {
		return "a Google host", false
	}
	if !r.allow[host] {
		return "not on the list", false
	}
	if port != "443" {
		return "not port 443", false
	}
	return "", true
}

func (r *relay) handle(c net.Conn) {
	defer c.Close()
	from, _, _ := net.SplitHostPort(c.RemoteAddr().String())
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		r.logf("REFUSED an unreadable request (%v) from %s", err, from)
		return
	}
	target := req.Host
	if req.Method != http.MethodConnect && req.URL != nil && req.URL.Host != "" {
		target = req.URL.Host
	}
	if why, ok := r.allowed(req.Method, target); !ok {
		r.logf("REFUSED %s %s (%s) from %s", req.Method, target, why, from)
		status := http.StatusForbidden
		if req.Method != http.MethodConnect {
			status = http.StatusMethodNotAllowed
		}
		fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", status, http.StatusText(status))
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	up, err := r.dial(ctx, "tcp", target)
	cancel()
	if err != nil {
		// Not a refusal: the host is allowed, and was not reached.
		r.logf("UNREACHED %s (%v) from %s", target, err, from)
		fmt.Fprint(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	defer up.Close()
	r.logf("RELAYED %s from %s", target, from)
	if _, err := fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	// What the client sent after the request (its TLS hello, often in
	// the same packet) is in br already.
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(up, br)
		if tc, ok := up.(interface{ CloseWrite() error }); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(c, up)
		if tc, ok := c.(interface{ CloseWrite() error }); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}

// startRelay listens on addr (HOST:PORT, port 0 for any), serves the relay
// until ctx ends, and returns its URL for HTTPS_PROXY.
func (w *watcher) startRelay(ctx context.Context, addr string) (string, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", fmt.Errorf("the Model Garden relay: %w", err)
	}
	d := &net.Dialer{}
	r := &relay{allow: relayHosts, dial: d.DialContext, logf: w.relayf}
	go r.serve(ln)
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	return "http://" + ln.Addr().String(), nil
}

// relayf records one relay line on the host, stamped as egress.log's are.
func (w *watcher) relayf(format string, args ...any) {
	l := fmt.Sprintf("%d %s\n", time.Now().Unix(), fmt.Sprintf(format, args...))
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.relayLog != nil {
		_, _ = w.relayLog.WriteString(l)
	}
}

// relayLines reads relay.log for check: the RELAYED lines, which are
// printed, and the REFUSED ones, which fail the run.
func relayLines(b []byte) (relayed, refused, other []string) {
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		switch f[1] {
		case "RELAYED":
			relayed = append(relayed, l)
		case "REFUSED":
			refused = append(refused, l)
		default:
			other = append(other, l)
		}
	}
	return relayed, refused, other
}
