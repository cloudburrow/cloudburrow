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
	addr := net.JoinHostPort(listenAddr, strconv.Itoa(local))
	ln, err := portrange.Listen("tcp", addr) // a port chosen from the range (freePort)
	if err != nil {
		writeLine(stderr, "Unable to listen on port %d: unable to listen on %s: %v", local, addr, err)
		p := &directProcess{done: make(chan struct{}), err: err}
		close(p.done)
		return p, nil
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
		remote: remote,
		stderr: stderr,
		ln:     ln,
		local:  map[net.Conn]struct{}{},
		done:   make(chan struct{}),
	}
	if cfg.Proxy != nil {
		p.dialer.Proxy = cfg.Proxy
	}
	writeLine(stderr, "Forwarding from %s -> %d", addr, remote)
	go p.serve()
	return p, nil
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
	stderr io.Writer
	ln     net.Listener
	done   chan struct{}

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
	// and only this goroutine writes, but for the close below.
	var writeMu sync.Mutex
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
				return
			}
		}
	}()

	// The pod to the local side, and its errors.
	var errMsg strings.Builder
	remoteDone := make(chan struct{})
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
				}
			case errorChannel:
				errMsg.Write(data)
			}
		}
	}()

	select {
	case <-remoteDone:
		// The pod's side ended: the backend closed, or reset, the
		// connection. The client sees the same.
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	case <-localDone:
		// The client is done sending. The v4 protocol cannot half-close a
		// channel, so the session ends: what the pod still had to send is
		// given a moment to arrive first.
		select {
		case <-remoteDone:
		case <-time.After(time.Second):
		}
	}
	writeMu.Lock()
	_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	writeMu.Unlock()
	_ = ws.NetConn().Close()
	<-remoteDone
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
