package bigqueryfront

// The emulator's own Cloud Storage calls (#3413). A Parquet, Avro, ORC or
// newline-delimited JSON load, and an extract, are the emulator's: its Go
// storage client dials STORAGE_EMULATOR_HOST and, in that mode, sends no
// credential, which the instance's Cloud Storage answers with 401. On
// Google these are BigQuery's service agent's calls. The emulator is given
// this proxy on its pod's loopback instead: each request goes on to the
// instance's Cloud Storage, and nowhere else, with the pod's credential,
// as the front's own reads (gcsload.go) present it.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
)

// serveStorageProxy serves the proxy of storage (http://host:port) on
// listen, a loopback address, and returns the call that stops it.
func serveStorageProxy(listen, storage string, logf func(string, ...any)) (func(), error) {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return nil, fmt.Errorf("--storage-proxy-listen %q: %w", listen, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("--storage-proxy-listen %q: the proxy lends the pod's credential, so it listens on loopback alone", listen)
	}
	target, err := url.Parse(storage)
	if err != nil || target.Host == "" {
		return nil, fmt.Errorf("--storage %q is not a URL", storage)
	}
	l, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", listen, err)
	}
	dial := (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	base := &http.Transport{Proxy: nil, DisableCompression: true, MaxIdleConnsPerHost: 16,
		// Every dial is of the instance's Cloud Storage.
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) { return dial(ctx, network, target.Host) }}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", target.Host
			pr.Out.Host = target.Host
		},
		Transport: apiauth.PodTransport(base, target.Host),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				logf("bigquery front: the Cloud Storage proxy: %s %s: %v", r.Method, r.URL.Path, err)
			}
			http.Error(w, "cloudburrow: the instance's Cloud Storage did not answer", http.StatusBadGateway)
		},
		ErrorLog: log.New(logWriter(logf), "", 0),
	}
	srv := &http.Server{Handler: hostguard.Wrap(proxy), ReadHeaderTimeout: 30 * time.Second,
		ErrorLog: log.New(logWriter(logf), "", 0)}
	go func() { _ = srv.Serve(l) }()
	logf("bigquery front: proxying Cloud Storage on %s for the emulator", l.Addr())
	return func() { _ = srv.Close() }, nil
}

// logWriter is a printf as an io.Writer, for a server's error log.
type logWriter func(string, ...any)

func (l logWriter) Write(p []byte) (int, error) {
	l("bigquery front: %s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}
