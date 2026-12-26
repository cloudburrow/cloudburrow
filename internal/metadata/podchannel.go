package metadata

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// The pods' channel (#3388).
//
// A GKE node serves the metadata server to its pods at 169.254.169.254
// and knows which pod asks: the GKE metadata server names the pod's own
// service account. Here a pod's connection reaches this machine through
// Docker, from an address that says nothing about it, and so would any
// local process's. So each node of the instance's clusters runs a relay
// (cluster.MetadataNodeScript) that listens at 169.254.169.254:80 in
// place of the address translation it had, and begins every connection
// to this server with a PROXY protocol version 2 header (as Compute
// Engine's VM relay does, internal/vmrelay): the pod's address as the
// source, and the node's relay token (Credentials.NodeRelayToken) in the
// header's token TLV. The token is in a root-only file on the node, never
// in a pod; a process on this machine without the state directory cannot
// make one.
//
// The listener reads the header only at the start of a connection whose
// first bytes are the PROXY signature, and closes a connection whose
// header or token does not verify. Every other connection is served as
// before, as a caller on this machine.

// proxySignature begins every PROXY protocol version 2 header.
var proxySignature = []byte("\r\n\r\n\x00\r\nQUIT\n")

// relayHeaderTimeout bounds how long a new connection may take to send its
// first bytes before the listener decides which kind it is.
const relayHeaderTimeout = 10 * time.Second

// podCaller is a pod's connection, as its node's relay vouched for it.
type podCaller struct {
	// Cluster is the kind cluster the node relay's token names.
	Cluster string
	// IP is the pod's address in that cluster.
	IP netip.Addr
}

// podConn is a relayed connection.
type podConn struct {
	*vmrelay.Conn
	pod podCaller
}

// plainConn is a connection whose first bytes were read to decide it was
// not relayed.
type plainConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *plainConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// relayListener accepts ln's connections, telling relayed ones from plain
// ones off the accept loop, so a slow client holds up nobody.
type relayListener struct {
	net.Listener
	creds *Credentials
	acc   chan net.Conn
	errc  chan error
	done  chan struct{}
	once  sync.Once
}

func newRelayListener(ln net.Listener, creds *Credentials) *relayListener {
	l := &relayListener{Listener: ln, creds: creds, acc: make(chan net.Conn), errc: make(chan error, 1), done: make(chan struct{})}
	go l.loop()
	return l
}

func (l *relayListener) loop() {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			l.errc <- err
			return
		}
		go l.classify(c)
	}
}

func (l *relayListener) classify(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(relayHeaderTimeout))
	br := bufio.NewReader(c)
	head, err := br.Peek(len(proxySignature))
	var out net.Conn
	switch {
	case err == nil && bytes.Equal(head, proxySignature):
		h, err := vmrelay.Read(br)
		if err != nil || h.UDP {
			_ = c.Close()
			return
		}
		cluster, ok := l.creds.relayCluster(h.Token)
		if !ok {
			// A header without the instance's token: someone on this
			// machine claiming to be a pod.
			_ = c.Close()
			return
		}
		out = &podConn{Conn: vmrelay.NewConn(c, br, h.Src, h.Dst), pod: podCaller{Cluster: cluster, IP: h.Src.Addr().Unmap()}}
	case len(head) == 0 && err != nil:
		_ = c.Close()
		return
	default:
		// A plain client, whose first bytes stay buffered for the server.
		out = &plainConn{Conn: c, r: br}
	}
	_ = c.SetReadDeadline(time.Time{})
	select {
	case l.acc <- out:
	case <-l.done:
		_ = c.Close()
	}
}

func (l *relayListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.acc:
		return c, nil
	case err := <-l.errc:
		l.errc <- err
		return nil, err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *relayListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

// podKey is the request context's key for its podCaller.
type podKey struct{}

// connContext marks a relayed connection's requests with their pod.
func connContext(ctx context.Context, c net.Conn) context.Context {
	if pc, ok := c.(*podConn); ok {
		return context.WithValue(ctx, podKey{}, pc.pod)
	}
	return ctx
}

// podOf is the pod a request came from, through its node's relay.
func podOf(r *http.Request) (podCaller, bool) {
	p, ok := r.Context().Value(podKey{}).(podCaller)
	return p, ok
}

// PodResolver names the service account of the pod at ip in the kind
// cluster named cluster, when that pod is a workload with an account of
// its own (a Cloud Run revision's), and reports false for any other pod,
// which is answered as the project's Compute Engine default service
// account, as a GKE node's pods without Workload Identity are told the
// node's.
type PodResolver func(ctx context.Context, cluster string, ip netip.Addr) (email string, ok bool)

// WithPods names, to a pod that reaches the server through its node's
// relay, its own account (#3388). It is set before Start.
func (s *Server) WithPods(r PodResolver) *Server {
	s.pods = r
	return s
}

// podCacheTTL is how long a pod's account is remembered by its address:
// short, since an address is reused once its pod is gone.
const podCacheTTL = 10 * time.Second

// ServicePodResolver reports whether the pod at ip in the kind cluster
// named cluster is one of the instance's own service pods (a front the
// instance deployed, #3413), whose tokens are minted as a service's
// (IssuedToken.Service).
type ServicePodResolver func(ctx context.Context, cluster string, ip netip.Addr) bool

// WithServicePods tells, to the metadata server, which pods are the
// instance's own services. It is set before Start.
func (s *Server) WithServicePods(r ServicePodResolver) *Server {
	s.servicePods = r
	return s
}

// WithAgentTokens lets the instance's own service pods (WithServicePods)
// ask for a Google service agent's token at
// /computeMetadata/v1/instance/service-accounts/AGENT/token (#3413), minted
// by mint: a front acting as a product's service agent presents it, as the
// product does on Google. No other pod gets one. It is set before Start.
func (s *Server) WithAgentTokens(mint func(email string) string) *Server {
	s.agentTokens = mint
	return s
}

// serviceAgentRE is a Google-managed service agent's email: a product's
// per-project agent (service-NUMBER@gcp-sa-PRODUCT.iam.gserviceaccount.com,
// service-NUMBER@gs-project-accounts.iam.gserviceaccount.com) or one of a
// product's per-resource accounts under its gcp-sa- domain (a BigQuery
// connection's bqcx-...@gcp-sa-bigquery-condel.iam.gserviceaccount.com).
var serviceAgentRE = regexp.MustCompile(`^(service-[0-9]+@[a-z0-9-]+|[a-z0-9-]+@gcp-sa-[a-z0-9-]+)\.iam\.gserviceaccount\.com$`)

// IsServiceAgentEmail reports a Google-managed service agent's email.
func IsServiceAgentEmail(email string) bool {
	return serviceAgentRE.MatchString(strings.ToLower(email))
}

type podEntry struct {
	email   string
	ok      bool
	service bool
	at      time.Time
}

// servicePod reports whether r is a pod's, answered as its node's account
// (no account host of its own), that is one of the instance's own
// service pods.
func (s *Server) servicePod(r *http.Request) bool {
	p, ok := podOf(r)
	if !ok || s.servicePods == nil {
		return false
	}
	if _, ok := s.workloadAccount(r); ok {
		return false
	}
	s.podAccount(r, p)
	s.podMu.Lock()
	e := s.podCache[p.Cluster+"/"+p.IP.String()]
	s.podMu.Unlock()
	return e.service && !e.ok
}

// podAccount is the account a pod's request is answered as: its own, or
// the Compute Engine default service account of the project r is
// answered for. Never the instance's.
func (s *Server) podAccount(r *http.Request, p podCaller) string {
	if s.pods != nil {
		key := p.Cluster + "/" + p.IP.String()
		s.podMu.Lock()
		e, hit := s.podCache[key]
		s.podMu.Unlock()
		if !hit || time.Since(e.at) > podCacheTTL {
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			email, ok := s.pods(ctx, p.Cluster, p.IP)
			service := false
			if !ok && s.servicePods != nil {
				service = s.servicePods(ctx, p.Cluster, p.IP)
			}
			cancel()
			e = podEntry{email: email, ok: ok, service: service, at: time.Now()}
			s.podMu.Lock()
			if s.podCache == nil {
				s.podCache = map[string]podEntry{}
			}
			for k, old := range s.podCache {
				if time.Since(old.at) > podCacheTTL {
					delete(s.podCache, k)
				}
			}
			s.podCache[key] = e
			s.podMu.Unlock()
		}
		if e.ok && e.email != "" {
			return e.email
		}
	}
	return DefaultComputeAccount(s.projectOf(r))
}

// PodHandler answers a path that is not the metadata server's own, for the
// pods of the instance's cluster alone (WithPodPath): cluster and ip are
// the pod's, as its node's relay vouched for them.
type PodHandler func(w http.ResponseWriter, r *http.Request, cluster string, ip netip.Addr)

// WithPodPath serves path to a pod that reaches the server through its
// node's relay, and answers 404, as for any path the server does not have,
// to every other caller (#3413). It is for what Google's infrastructure
// beside a workload does with no credential the workload could be given:
// Knative's queue-proxy and activator export Cloud Run's request spans
// with no way to be told a credential, and the node's relay says which
// pod is asking, which is what a token would. The Metadata-Flavor rule
// does not apply to it, as those callers send no such header; a relayed
// connection cannot come from a web page. It is set before Start.
func (s *Server) WithPodPath(path string, h PodHandler) *Server {
	if s.podPaths == nil {
		s.podPaths = map[string]PodHandler{}
	}
	s.podPaths[path] = h
	return s
}

// servePodPath serves r when it is for a WithPodPath path, and reports
// whether it was.
func (s *Server) servePodPath(w http.ResponseWriter, r *http.Request) bool {
	h, ok := s.podPaths[r.URL.Path]
	if !ok {
		return false
	}
	p, ok := podOf(r)
	if !ok {
		return false
	}
	h(w, r, p.Cluster, p.IP)
	return true
}
