package managedkafka

// The Google API relay (#2358 round 2): how Managed Kafka Connect's
// workers reach the instance's Pub/Sub, Cloud Storage and BigQuery at
// Google's own names, as Google's workers reach Google's. The workers
// resolve pubsub.googleapis.com, storage.googleapis.com,
// bigquery.googleapis.com and www.googleapis.com to this relay (their
// pods' host aliases) and trust the front's CA; the relay answers TLS
// with a certificate for the name, signed by that CA, and hands the
// request to the instance's service:
//
//   - gRPC (HTTP/2, Pub/Sub) is carried as it is to the service's
//     plaintext HTTP/2 port;
//   - HTTP/1.1 (the Cloud Storage and BigQuery JSON APIs) is proxied, the
//     Host the service's own, as CloudBurrow's listeners accept only
//     their own names.
//
// Round 4 adds sqladmin.googleapis.com, the Cloud SQL Admin API Google's
// Cloud SQL socket factory asks for an instance's addresses and an
// ephemeral certificate (the Cloud SQL for PostgreSQL Source, debezium.go).
// Its requests carry the host name pods reach the instance's services at
// (hostguard.ClusterHostService), so connect.get answers the address
// pods reach the instance's Cloud SQL connector at, port 3307.
//
// The relay serves only those names: a worker can reach nothing else of
// Google's, as no CloudBurrow component ever does.

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// GoogleAPINames are the names the relay answers for.
var GoogleAPINames = []string{"pubsub.googleapis.com", "storage.googleapis.com", "bigquery.googleapis.com", "www.googleapis.com", "sqladmin.googleapis.com"}

// connectNetworksHeader is sqladmin.ConnectNetworksHeader (a service
// package does not import another's).
const connectNetworksHeader = "X-Cloudburrow-Connect-Networks"

// podHost is the host name pods reach the CLI's services at
// (hostguard.ClusterHostService; a service package does not import the
// CLI's).
const podHost = "cloudburrow-host"

// APIRelay is the Google API relay.
type APIRelay struct {
	front *Front
	// Backend is the host address of a service ("pubsub", "storage",
	// "bigquery"), or "" when the instance does not serve it.
	Backend func(service string) string
	ln      net.Listener
	srv     *http.Server
	cert    *tls.Certificate
	wg      sync.WaitGroup
	logf    func(format string, args ...any)
}

// NewAPIRelay listens at addr.
func NewAPIRelay(f *Front, addr string, backend func(string) string) (*APIRelay, error) {
	cert, err := f.issueNames(GoogleAPINames, time.Now())
	if err != nil {
		return nil, err
	}
	ln, err := portrange.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	r := &APIRelay{front: f, Backend: backend, ln: ln, cert: cert, logf: f.logf}
	r.srv = &http.Server{Handler: http.HandlerFunc(r.proxy), ReadHeaderTimeout: 30 * time.Second,
		// HTTP/2 is relayed raw, never served here.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){}}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.serve()
	}()
	return r, nil
}

// Addr is the relay's bound address.
func (r *APIRelay) Addr() string { return r.ln.Addr().String() }

// Close stops the relay.
func (r *APIRelay) Close() error {
	err := r.ln.Close()
	_ = r.srv.Close()
	r.wg.Wait()
	return err
}

// service is the instance service a Google name (and path) is.
func service(host, path string) string {
	switch strings.ToLower(host) {
	case "pubsub.googleapis.com":
		return "pubsub"
	case "storage.googleapis.com":
		return "storage"
	case "bigquery.googleapis.com":
		return "bigquery"
	case "sqladmin.googleapis.com":
		return "sqladmin"
	case "www.googleapis.com":
		switch {
		case strings.HasPrefix(path, "/storage/"), strings.HasPrefix(path, "/upload/storage/"), strings.HasPrefix(path, "/batch/storage/"):
			return "storage"
		case strings.HasPrefix(path, "/bigquery/"), strings.HasPrefix(path, "/upload/bigquery/"):
			return "bigquery"
		}
	}
	return ""
}

// connListener hands the HTTP/1.1 connections to the HTTP server.
type connListener struct {
	ch   chan net.Conn
	addr net.Addr
	done chan struct{}
	once sync.Once
}

func (l *connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *connListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *connListener) Addr() net.Addr { return l.addr }

func (r *APIRelay) serve() {
	h1 := &connListener{ch: make(chan net.Conn), addr: r.ln.Addr(), done: make(chan struct{})}
	defer h1.Close()
	go func() { _ = r.srv.Serve(h1) }()
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*r.cert},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if service(hello.ServerName, "/storage/") == "" && service(hello.ServerName, "/") == "" {
				return nil, errors.New("not a name this relay serves")
			}
			c := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*r.cert}, NextProtos: []string{"http/1.1"}}
			if strings.EqualFold(hello.ServerName, "pubsub.googleapis.com") {
				c.NextProtos = []string{"h2", "http/1.1"}
			}
			return c, nil
		}}
	for {
		raw, err := r.ln.Accept()
		if err != nil {
			return
		}
		go func() {
			c := tls.Server(raw, cfg)
			_ = c.SetDeadline(time.Now().Add(30 * time.Second))
			if err := c.Handshake(); err != nil {
				_ = raw.Close()
				return
			}
			_ = c.SetDeadline(time.Time{})
			st := c.ConnectionState()
			if st.NegotiatedProtocol == "h2" {
				r.pipe(c, service(st.ServerName, "/"))
				return
			}
			select {
			case h1.ch <- c:
			case <-h1.done:
				_ = c.Close()
			}
		}()
	}
}

// pipe carries an HTTP/2 connection to the service as it is.
func (r *APIRelay) pipe(c net.Conn, svc string) {
	defer c.Close()
	addr := r.Backend(svc)
	if addr == "" {
		return
	}
	up, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		r.logf("managedkafka: the Google API relay: %s at %s: %v", svc, addr, err)
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	<-done
}

// proxy relays an HTTP/1.1 request to its service.
func (r *APIRelay) proxy(w http.ResponseWriter, req *http.Request) {
	host := req.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	svc := service(host, req.URL.Path)
	addr := ""
	if svc != "" {
		addr = r.Backend(svc)
	}
	if addr == "" {
		http.Error(w, "CloudBurrow does not serve "+host+req.URL.Path+" to Managed Kafka Connect", http.StatusNotFound)
		return
	}
	// The Cloud SQL socket factory's path names its Connect cluster
	// (debezium.go): taken off, and the cluster's networks sent on, which
	// connect.get's PRIVATE address depends on (#2358 round 5).
	var networks []string
	connectPath := false
	if svc == "sqladmin" {
		if rest, ok := strings.CutPrefix(req.URL.Path, "/"+relayConnectPrefix); ok {
			if p := strings.SplitN(rest, "/", 4); len(p) == 4 {
				connectPath = true
				if r.front != nil && r.front.srv != nil {
					networks = r.front.srv.connectNetworks("projects/" + p[0] + "/locations/" + p[1] + "/connectClusters/" + p[2])
				}
				// A client whose method paths leave the version to the
				// service path gets it back.
				if !strings.HasPrefix(p[3], "sql/") {
					p[3] = "sql/v1beta4/" + p[3]
				}
				req.URL.Path = "/" + p[3]
				req.URL.RawPath = ""
			}
		}
	}
	(&httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", addr, addr
			pr.Out.Header.Del(connectNetworksHeader)
			if connectPath {
				pr.Out.Header.Set(connectNetworksHeader, strings.Join(networks, ","))
			}
			if svc == "sqladmin" {
				// connect.get answers a pod with the address pods dial.
				_, port, _ := net.SplitHostPort(addr)
				pr.Out.Host = net.JoinHostPort(podHost+"."+InternalNamespace+".svc.cluster.local", port)
			}
		},
		// The service names its own address in the URLs it answers with
		// (a resumable upload's Location, a media link): the worker must
		// come back through Google's name, which is the relay.
		ModifyResponse: func(resp *http.Response) error {
			if loc := resp.Header.Get("Location"); loc != "" {
				if u, err := url.Parse(loc); err == nil && u.Host == addr {
					u.Scheme, u.Host = "https", req.Host
					resp.Header.Set("Location", u.String())
				}
			}
			return nil
		},
		FlushInterval: -1,
	}).ServeHTTP(w, req)
}
