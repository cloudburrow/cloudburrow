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
// #2680 adds the BigQuery Storage API (gRPC, the BigQuery sink's Storage
// Write API), every region's Pub/Sub endpoints (a Pub/Sub connector's
// cps.endpoint) and Managed Kafka's own API (a converter's schema
// registry), and answers the other Google names the connectors' libraries
// can dial (refusedNames) only to refuse them. A connector or worker
// configuration that names any other Google host is refused by the API
// (checkGoogleHosts), so a worker can reach nothing of Google's, as no
// CloudBurrow component ever does.

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http2"

	"github.com/cloudburrow/cloudburrow/internal/locations"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// servedNames are the Google names the relay serves, and the instance
// service each is (#2680 adds the BigQuery Storage API, which the BigQuery
// sink's useStorageWriteApi dials, and Managed Kafka's own API, whose
// schema registries a converter's schema.registry.url names). The Pub/Sub
// connector's cps.endpoint may name a locational or regional endpoint
// (REGION-pubsub.googleapis.com, pubsub.REGION.rep.googleapis.com;
// pubsub/docs/reference/service_apis_overview, read 2026-12-11): each
// region's is served too (init).
var servedNames = map[string]string{
	"pubsub.googleapis.com":          "pubsub",
	"storage.googleapis.com":         "storage",
	"bigquery.googleapis.com":        "bigquery",
	"bigquerystorage.googleapis.com": "bigquery-storage",
	"sqladmin.googleapis.com":        "sqladmin",
	"managedkafka.googleapis.com":    "managedkafka",
	// By path (service).
	"www.googleapis.com": "",
}

// refusedNames are the other Google names the connectors' libraries can
// dial (their jars' endpoint constants, listed 2026-12-11: the Pub/Sub
// connector 1.3.3, Aiven's BigQuery sink 2.15.0 and Cloud Storage sink
// 3.4.4, Google's Cloud SQL socket factory 1.31.1): a token exchange of a
// service account key (oauth2, accounts.google.com), impersonation and
// workload identity federation (iamcredentials, sts), the mTLS endpoints,
// Cloud Storage's gRPC metrics (monitoring) and DirectPath. (The metadata
// server's name is the cluster DNS's, #2641.) The workers
// resolve them to the relay too, which refuses them with
// PERMISSION_DENIED: they are never dialled out (#2680).
var refusedNames = []string{
	"oauth2.googleapis.com", "accounts.google.com", "iamcredentials.googleapis.com", "sts.googleapis.com", "iam.googleapis.com",
	"pubsub.mtls.googleapis.com", "storage.mtls.googleapis.com", "bigquery.mtls.googleapis.com", "bigquerystorage.mtls.googleapis.com",
	"sqladmin.mtls.googleapis.com", "managedkafka.mtls.googleapis.com", "monitoring.googleapis.com", "monitoring.mtls.googleapis.com",
	"cloudresourcemanager.googleapis.com", "longrunning.googleapis.com", "cloudkms.googleapis.com", "pubsublite.googleapis.com",
	"private.googleapis.com", "restricted.googleapis.com", "directpath-pa.googleapis.com", "traffic-director-c2p.xds.googleapis.com",
}

// metadataHost is the metadata server's name, which the cluster's DNS
// answers with the instance's own (#2641): never the relay's.
const metadataHost = "metadata.google.internal"

// GoogleAPINames are the names the relay answers for, sorted: the workers
// resolve each to it (their pods' host aliases).
var GoogleAPINames []string

func init() {
	for _, r := range pubsubRegions() {
		servedNames[r+"-pubsub.googleapis.com"] = "pubsub"
		servedNames["pubsub."+r+".rep.googleapis.com"] = "pubsub"
	}
	for n := range servedNames {
		GoogleAPINames = append(GoogleAPINames, n)
	}
	GoogleAPINames = append(GoogleAPINames, refusedNames...)
	sort.Strings(GoogleAPINames)
}

// hostsLineBytes bounds a line of the workers' /etc/hosts. The workers'
// image is Alpine's, whose musl reads /etc/hosts a 512-byte line at a
// time: a name past that is not matched and falls through to DNS, which on
// a user's machine is Google's (#2680's run: one line of every name sent
// the workers' pubsub.googleapis.com to the cluster's DNS).
const hostsLineBytes = 300

// HostAliasGroups are GoogleAPINames split into groups whose /etc/hosts
// line (an IPv4 address, then the names) stays within hostsLineBytes: one
// host alias each.
func HostAliasGroups() [][]string {
	var out [][]string
	var cur []string
	n := len("255.255.255.255")
	for _, name := range GoogleAPINames {
		if len(cur) > 0 && n+1+len(name) > hostsLineBytes {
			out = append(out, cur)
			cur, n = nil, len("255.255.255.255")
		}
		cur = append(cur, name)
		n += 1 + len(name)
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// pubsubRegions are the regions whose Pub/Sub endpoints are served.
func pubsubRegions() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range append(append([]string{}, locations.Regions...), locations.ComputeRegions()...) {
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

// isRefused is whether the relay answers name only to refuse it.
func isRefused(name string) bool {
	for _, n := range refusedNames {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// RelayAnswers is whether the workers resolve host (a name, lower case or
// not) to the relay, which serves or refuses it: a connector may name it.
func RelayAnswers(host string) bool {
	host = strings.ToLower(host)
	if _, ok := servedNames[host]; ok {
		return true
	}
	return isRefused(host)
}

// reachesLocally is whether a worker dialling host reaches the instance:
// the relay, or the metadata server.
func reachesLocally(host string) bool {
	return RelayAnswers(host) || strings.EqualFold(host, metadataHost)
}

// isGRPCName is whether name's clients speak gRPC (HTTP/2) to it.
func isGRPCName(name string) bool {
	switch servedNames[strings.ToLower(name)] {
	case "pubsub", "bigquery-storage":
		return true
	}
	return false
}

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
	host = strings.ToLower(host)
	if host == "www.googleapis.com" {
		switch {
		case strings.HasPrefix(path, "/storage/"), strings.HasPrefix(path, "/upload/storage/"), strings.HasPrefix(path, "/batch/storage/"):
			return "storage"
		case strings.HasPrefix(path, "/bigquery/"), strings.HasPrefix(path, "/upload/bigquery/"):
			return "bigquery"
		}
		return ""
	}
	return servedNames[host]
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
			if !RelayAnswers(hello.ServerName) {
				return nil, errors.New("not a name this relay serves")
			}
			c := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*r.cert}, NextProtos: []string{"http/1.1"}}
			if isGRPCName(hello.ServerName) || isRefused(hello.ServerName) {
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
				if isRefused(st.ServerName) {
					// Answered, to refuse it (a gRPC client's status).
					(&http2.Server{}).ServeConn(c, &http2.ServeConnOpts{Handler: http.HandlerFunc(r.refuse)})
					_ = c.Close()
					return
				}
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

// refuse answers a request for a refusedNames host: PERMISSION_DENIED, as
// gRPC's status or Google's JSON error, never relayed.
func (r *APIRelay) refuse(w http.ResponseWriter, req *http.Request) {
	host := req.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	msg := "CloudBurrow does not serve " + host + " to Managed Kafka Connect, and never sends it to Google: the workers take their tokens from the instance's metadata server"
	if r.logf != nil {
		r.logf("managedkafka: the Google API relay refused %s%s", host, req.URL.Path)
	}
	if strings.HasPrefix(req.Header.Get("Content-Type"), "application/grpc") {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Grpc-Status", "7")
		w.Header().Set("Grpc-Message", url.PathEscape(msg))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, `{"error":{"code":403,"message":`+strconv.Quote(msg)+`,"status":"PERMISSION_DENIED"}}`)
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
	if isRefused(host) {
		r.refuse(w, req)
		return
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
