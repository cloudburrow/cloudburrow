package netfwd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// The tunnel to a pod, in process (#2521).
//
// kubectl port-forward (client-go's PortForwarder) carries every
// connection over one connection to the API server, and ends all of it
// when the pod side reports an error on any one connection's stream: it
// closes that connection, which ends every other connection through it,
// and exits "lost connection to pod". A connection the backend resets is
// such an error. A plain-TCP client of a TLS-only Memorystore node is
// reset by the server, and so it took the node's port down: the clients
// that came next, and every client connected then, were reset too, until
// the supervisor had a new kubectl carrying (#2521: five dial attempts of
// a TLS client, all reset before any ServerHello).
//
// The in-process tunnel listens where kubectl would, and carries each
// connection over a port-forward session of its own: one WebSocket to the
// pod's portforward subresource (the v4 channel protocol the kubelet's,
// and containerd's, streaming server speaks), so a reset ends that
// connection alone, as it would a direct TCP connection to the backend.
// An error from the pod side that is not about the one connection (the pod
// or its sandbox gone, nothing listening) ends the tunnel as kubectl's
// did, and the supervisor binds again.

// directForward makes a tunnel to a pod in process rather than through
// kubectl, when the Forwarder has a kubeconfig. The package's tests turn
// it off: they fake kubectl on PATH.
var directForward = true

// portForwardProtocol is the kubelet streaming server's v4 binary channel
// protocol for port-forward over a WebSocket: each message starts with its
// channel, 0 for the port's data and 1 for its errors, and the server's
// first message on each channel is the port, two bytes little-endian.
const portForwardProtocol = "v4.channel.k8s.io"

const (
	dataChannel  = 0
	errorChannel = 1
)

// directDialTimeout bounds one session's WebSocket handshake.
var directDialTimeout = 10 * time.Second

// directHalfCloseIdle is how long a session the client half-closed stays
// open with nothing from the pod (#2537). It is longer than the second
// containerd gives the other direction once one has ended, so a backend
// that closes or resets the connection has its session ended from the pod
// side first, with the pod's error, which the tunnel reports.
var directHalfCloseIdle = 2 * time.Second

// directChunk is the most the tunnel reads from a local connection, and
// so carries in one message. The streaming server (wsstream, over
// golang.org/x/net/websocket) takes each WebSocket frame for a whole
// message and its first byte for the channel, so every message has to go
// in a single frame: the dialer's write buffer holds a whole one, its
// channel byte included, where gorilla's default of 4096 bytes split a
// larger write into frames, and the streaming server dropped or misrouted
// all but the first (#2521).
const directChunk = 32 * 1024

// directRESTConfig is the API server the kubeconfig names, at its current
// context, or at context when that is set.
func directRESTConfig(kubeconfig, context string) (*rest.Config, error) {
	rules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: context}).ClientConfig()
}

// startDirect is kubectl port-forward --address listenAddr pod/POD
// LOCAL:REMOTE, in process: it listens on listenAddr:local and carries
// each connection there to the pod's remote port. It writes kubectl's own
// words for what it does to stderr, which launch reads: "unable to listen
// on" when the port is taken, and the pod's "error forwarding port" for a
// stream it refused.
func startDirect(cfg *rest.Config, namespace, pod, listenAddr string, local, remote int, stderr io.Writer) (k8s.Process, error) {
	p, err := newDirect(cfg, namespace, pod, remote, stderr)
	if err != nil {
		return nil, err
	}
	addr := net.JoinHostPort(listenAddr, strconv.Itoa(local))
	ln, err := portrange.Listen("tcp", addr) // a port chosen from the range (freePort)
	if err != nil {
		writeLine(stderr, "Unable to listen on port %d: unable to listen on %s: %v", local, addr, err)
		// Ended already: a Kill after the Wait closes nothing twice.
		p := &directProcess{done: make(chan struct{}), err: err, ended: true}
		close(p.done)
		return p, nil
	}
	p.ln = ln
	writeLine(stderr, "Forwarding from %s -> %d", addr, remote)
	go p.serve()
	return p, nil
}

// newDirect is a tunnel to the pod's remote port that carries nothing yet.
func newDirect(cfg *rest.Config, namespace, pod string, remote int, stderr io.Writer) (*directProcess, error) {
	u, err := url.Parse(cfg.Host)
	if err != nil || u.Host == "" {
		if u, err = url.Parse("https://" + cfg.Host); err != nil {
			return nil, fmt.Errorf("API server address %q: %w", cfg.Host, err)
		}
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return nil, fmt.Errorf("API server address %q: scheme %q", cfg.Host, u.Scheme)
	}
	u.Path = path.Join(u.Path, "api/v1/namespaces", namespace, "pods", pod, "portforward")
	u.RawQuery = url.Values{"ports": {strconv.Itoa(remote)}}.Encode()
	tlsConfig, err := rest.TLSConfigFor(cfg)
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	if cfg.BearerToken != "" {
		header.Set("Authorization", "Bearer "+cfg.BearerToken)
	} else if cfg.Username != "" {
		r, _ := http.NewRequest(http.MethodGet, "/", nil)
		r.SetBasicAuth(cfg.Username, cfg.Password)
		header.Set("Authorization", r.Header.Get("Authorization"))
	}
	p := &directProcess{
		url:    u.String(),
		header: header,
		// The API server is the instance's own, on loopback: no proxy,
		// unless the kubeconfig names one.
		dialer: &websocket.Dialer{
			TLSClientConfig:  tlsConfig,
			HandshakeTimeout: directDialTimeout,
			Subprotocols:     []string{portForwardProtocol},
			WriteBufferSize:  directChunk + 1,
		},
		remote:        remote,
		halfCloseIdle: directHalfCloseIdle,
		stderr:        stderr,
		local:         map[net.Conn]struct{}{},
		done:          make(chan struct{}),
	}
	if cfg.Proxy != nil {
		p.dialer.Proxy = cfg.Proxy
	}
	return p, nil
}

// PodDialer connects to pods' ports through the API server, as kubectl
// port-forward does, one port-forward session per connection, with no
// local listener: Cloud Workstations' gateway carries each request and
// tunnel to a workstation's pod this way (#3374).
type PodDialer struct {
	cfg *rest.Config
}

// NewPodDialer is a PodDialer for the API server kubeconfig names.
func NewPodDialer(kubeconfig string) (*PodDialer, error) {
	cfg, err := directRESTConfig(kubeconfig, "")
	if err != nil {
		return nil, err
	}
	return &PodDialer{cfg: cfg}, nil
}

// Dial is a connection to the pod's port. Its session opens as the
// connection is used: a pod that refuses it (nothing listening) closes the
// connection, as kubectl port-forward's client sees it.
func (d *PodDialer) Dial(ctx context.Context, namespace, pod string, port int) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := newDirect(d.cfg, namespace, pod, port, io.Discard)
	if err != nil {
		return nil, err
	}
	client, server := net.Pipe()
	if !p.track(server, nil) {
		_ = client.Close()
		_ = server.Close()
		return nil, errors.New("tunnel ended")
	}
	go func() {
		p.carry(server)
		p.end(nil)
	}()
	return client, nil
}

func writeLine(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}
}

// directProcess is one in-process tunnel, a k8s.Process: Wait returns when
// it ends, and Kill ends it.
type directProcess struct {
	url    string
	header http.Header
	dialer *websocket.Dialer
	remote int
	// halfCloseIdle is directHalfCloseIdle when the tunnel started: its
	// sessions read it while a test may set the variable for the next.
	halfCloseIdle time.Duration
	stderr        io.Writer
	ln            net.Listener
	done          chan struct{}

	mu    sync.Mutex
	ended bool
	// unsupported is a session the API server refused to upgrade, or that
	// spoke another protocol: the Forwarder goes back to kubectl.
	unsupported bool
	err         error
	// local is every connection being carried, and its session, closed
	// when the tunnel ends.
	local map[net.Conn]struct{}
	ws    map[*websocket.Conn]struct{}
}

func (p *directProcess) Wait() error {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *directProcess) Kill() error {
	p.end(errors.New("killed"))
	return nil
}

// end ends the tunnel once: the listener and every connection it carries.
func (p *directProcess) end(err error) {
	p.mu.Lock()
	if p.ended {
		p.mu.Unlock()
		return
	}
	p.ended = true
	p.err = err
	var closers []io.Closer
	for c := range p.local {
		closers = append(closers, c)
	}
	for c := range p.ws {
		closers = append(closers, c.NetConn())
	}
	p.mu.Unlock()
	if p.ln != nil {
		_ = p.ln.Close()
	}
	for _, c := range closers {
		_ = c.Close()
	}
	close(p.done)
}

func (p *directProcess) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			p.end(err)
			return
		}
		if !p.track(c, nil) {
			_ = c.Close()
			return
		}
		go p.carry(c)
	}
}

func (p *directProcess) track(c net.Conn, ws *websocket.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return false
	}
	if c != nil {
		p.local[c] = struct{}{}
	}
	if ws != nil {
		if p.ws == nil {
			p.ws = map[*websocket.Conn]struct{}{}
		}
		p.ws[ws] = struct{}{}
	}
	return true
}

func (p *directProcess) untrack(c net.Conn, ws *websocket.Conn) {
	p.mu.Lock()
	if c != nil {
		delete(p.local, c)
	}
	if ws != nil {
		delete(p.ws, ws)
	}
	p.mu.Unlock()
}

// carry copies one local connection over a port-forward session of its
// own, and ends the tunnel only when the pod reports an error that is not
// about this connection.
func (p *directProcess) carry(c net.Conn) {
	defer func() {
		p.untrack(c, nil)
		_ = c.Close()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), directDialTimeout)
	ws, resp, err := p.dialer.DialContext(ctx, p.url, p.header)
	cancel()
	if err != nil {
		msg := err.Error()
		if resp != nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			msg = fmt.Sprintf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
			// A pod that is gone is 404; anything else refused the
			// protocol itself.
			if resp.StatusCode != http.StatusNotFound {
				p.setUnsupported()
			}
		}
		// kubectl's words for a stream the pod side refused, which launch
		// reads; the tunnel ends, and the supervisor binds again.
		writeLine(p.stderr, "error forwarding port %d: %s", p.remote, msg)
		p.end(errors.New(msg))
		return
	}
	if !p.track(nil, ws) {
		_ = ws.Close()
		return
	}
	defer func() {
		p.untrack(nil, ws)
		_ = ws.Close()
	}()
	if ws.Subprotocol() != portForwardProtocol {
		p.setUnsupported()
		writeLine(p.stderr, "error forwarding port %d: unable to negotiate protocol: want %q, server returned %q", p.remote, portForwardProtocol, ws.Subprotocol())
		p.end(errors.New("unable to negotiate protocol"))
		return
	}

	// The local side to the pod. A WebSocket allows one writer at a time,
	// and only this goroutine writes, but for the close below. localEOF is
	// set, before localDone closes, when the client half-closed: it read
	// EOF, rather than an error, from the local connection.
	var writeMu sync.Mutex
	var localEOF bool
	localDone := make(chan struct{})
	go func() {
		defer close(localDone)
		buf := make([]byte, directChunk)
		for {
			n, err := c.Read(buf)
			if n > 0 {
				msg := make([]byte, n+1)
				msg[0] = dataChannel
				copy(msg[1:], buf[:n])
				writeMu.Lock()
				werr := ws.WriteMessage(websocket.BinaryMessage, msg)
				writeMu.Unlock()
				if werr != nil {
					return
				}
			}
			if err != nil {
				localEOF = errors.Is(err, io.EOF)
				return
			}
		}
	}()

	// The pod to the local side, and its errors. Every message carried to
	// the client is signalled on podSent, which keeps a half-closed
	// session open while the pod is still sending.
	var errMsg strings.Builder
	remoteDone := make(chan struct{})
	podSent := make(chan struct{}, 1)
	go func() {
		defer close(remoteDone)
		seen := map[byte]bool{}
		for {
			_, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if len(msg) == 0 {
				continue
			}
			ch, data := msg[0], msg[1:]
			if !seen[ch] {
				// The port, two bytes, first on each channel.
				seen[ch] = true
				if len(data) >= 2 {
					data = data[2:]
				}
			}
			switch ch {
			case dataChannel:
				if len(data) > 0 {
					if _, err := c.Write(data); err != nil {
						return
					}
					select {
					case podSent <- struct{}{}:
					default:
					}
				}
			case errorChannel:
				errMsg.Write(data)
			}
		}
	}()

	select {
	case <-remoteDone:
		// The pod's side ended: the backend closed, or reset, the
		// connection, and the streaming server closed the session after
		// its own grace (containerd gives the other direction a second).
		// The client reads EOF after everything the pod sent.
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	case <-localDone:
		// The client half-closed: it is done sending, and reads on (#2537).
		// What the pod sends still reaches it, for as long as the pod
		// sends, until the pod's side ends, as through a TCP connection.
		// The v4 channel protocol has no half-close of a channel (only
		// v5.channel.k8s.io has its close signal, and the streaming
		// servers speak v4 for port-forward), so the backend never reads
		// EOF; nor would it through kubectl, whose SPDY half-close
		// containerd ends with the whole connection a second later. A pod
		// silent for directHalfCloseIdle ends the session, as containerd's
		// grace (socat's -t) would.
		//
		// Or the client reset its connection (or the session would not
		// take its bytes): nothing more reaches it, but the pod's verdict
		// on the session may still be on its way. A stream the pod refused
		// (nothing listening, the pod or its sandbox gone) is reported on
		// the error channel only after the session opened, and kubectl
		// waits for that channel's end whatever its client did. Closing
		// the session at once lost the refusal, and the tunnel stayed up
		// on a pod that refuses every connection, where it has to end for
		// the supervisor to bind again (#3107). So the session waits for
		// the pod's side to end here too, as long as for a half-close;
		// anything the pod sends says its backend took the connection, and
		// there is no refusal to wait for.
		idle := time.NewTimer(p.halfCloseIdle)
	clientDone:
		for {
			select {
			case <-remoteDone:
				break clientDone
			case <-podSent:
				if !localEOF {
					break clientDone
				}
				// Go 1.23 timers: Reset leaves no stale tick to drain.
				idle.Reset(p.halfCloseIdle)
			case <-idle.C:
				break clientDone
			}
		}
		idle.Stop()
	}
	writeMu.Lock()
	_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	writeMu.Unlock()
	_ = ws.NetConn().Close()
	<-remoteDone
	// Neither goroutine outlives the connection: closing it ends the
	// local read.
	_ = c.Close()
	<-localDone
	if msg := strings.TrimSpace(errMsg.String()); msg != "" {
		writeLine(p.stderr, "an error occurred forwarding %d: %s", p.remote, msg)
		if !connectionScoped(msg) {
			p.end(errors.New(msg))
		}
	}
}

func (p *directProcess) setUnsupported() {
	p.mu.Lock()
	p.unsupported = true
	p.mu.Unlock()
}

// directUnsupported reports whether proc is an in-process tunnel whose
// session the API server would not carry.
func directUnsupported(proc k8s.Process) bool {
	p, ok := proc.(*directProcess)
	if !ok {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.unsupported
}

// connectionScoped reports whether the pod's error is about the one
// connection its session carried, and not about the tunnel: the backend
// reset it, or stopped reading, which a client connected directly would
// have seen the same, and which says nothing of the pod.
func connectionScoped(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "connection reset by peer") || strings.Contains(m, "broken pipe")
}
