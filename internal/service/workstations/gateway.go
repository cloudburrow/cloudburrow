package workstations

// The gateway: every workstation's ports at its host, as Google's cluster
// gateway serves https://[PORT-]WORKSTATION.cluster-HASH.cloudworkstations.dev
// ("Connect to HTTP servers running on a workstation", read 2026-12-23):
// port 80 without a prefix, another port with PORT- before the
// workstation's label, each only when the configuration's allowed_ports
// has it.
//
// Access needs an access token from generateAccessToken (the
// authentication page): an "Authorization: Bearer TOKEN" header, or the
// _workstationAccessToken=TOKEN URL parameter, which "sets an
// authentication cookie in your browser that allows access for your
// current workstation session". A token for one port opens only that port.
// A request with neither is sent to the cluster's
// workstation_authorization_url, with a base64 state naming the workstation
// and the host, or, when the cluster names none, to the instance's own
// authorization page (Options.AuthorizeURL), as Google sends a browser to
// sign in; a request whose token is wrong or expired is refused 401.
//
// /_workstation/tcp/PORT, a WebSocket, carries a TCP connection to the
// port, as gcloud's start-tcp-tunnel and ssh use it
// (googlecloudsdk/api_lib/workstations/workstations.py: wss://HOST/_workstation/tcp/PORT
// with the bearer token, a 503 when nothing listens), unless the
// configuration disables TCP connections, or SSH for port 22.

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/workstations/apiv1/workstationspb"
	"github.com/gorilla/websocket"
)

const (
	// TokenParam is the URL parameter that carries an access token.
	TokenParam = "_workstationAccessToken"
	// tokenCookie is the cookie the parameter sets, for the host alone.
	tokenCookie = "cloudburrow_workstation_token"
	tcpPrefix   = "/_workstation/tcp/"
)

// route is what a gateway host names.
type route struct {
	name string
	port int
	w    *pb.Workstation
	cfg  *pb.WorkstationConfig
	c    *pb.WorkstationCluster
}

// resolve finds the workstation and port a host names; the caller holds
// mu.
func (s *Server) resolve(host string) (route, bool) {
	h := host
	if i := strings.LastIndex(h, ":"); i >= 0 && !strings.Contains(h[i:], "]") {
		h = h[:i]
	}
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	rest, ok := strings.CutSuffix(h, "."+HostDomain)
	if !ok {
		return route{}, false
	}
	dot := strings.LastIndex(rest, ".")
	if dot <= 0 {
		return route{}, false
	}
	label, cl := rest[:dot], rest[dot+1:]
	port := 80
	if i := strings.Index(label, "-"); i > 0 {
		if p, err := strconv.Atoi(label[:i]); err == nil {
			if p < 1 || p > 65535 {
				return route{}, false
			}
			port, label = p, label[i+1:]
		}
	}
	var found route
	for _, k := range sortedKeys(s.workstations, "") {
		if k[strings.LastIndex(k, "/")+1:] != label {
			continue
		}
		c := s.clusters[clusterOf(k)]
		if c == nil || clusterLabel(c) != cl {
			continue
		}
		r := route{name: k, port: port, w: s.workstations[k], cfg: s.configs[configOf(k)], c: c}
		// Two configurations of a cluster may have workstations of one ID:
		// the running one is served.
		if found.w == nil || r.w.GetState() == pb.Workstation_STATE_RUNNING {
			found = r
		}
	}
	return found, found.w != nil
}

func portAllowed(cfg *pb.WorkstationConfig, port int) bool {
	ranges := cfg.GetAllowedPorts()
	if len(ranges) == 0 {
		return port == 22 || port == 80 || (port >= 1024 && port <= 65535)
	}
	for _, r := range ranges {
		if int32(port) >= r.GetFirst() && int32(port) <= r.GetLast() {
			return true
		}
	}
	return false
}

// tokenOf is the request's access token and where it came from.
func tokenOf(r *http.Request) (tok string, fromParam bool) {
	if a := r.Header.Get("Authorization"); a != "" {
		if t, ok := strings.CutPrefix(a, "Bearer "); ok {
			return strings.TrimSpace(t), false
		}
		return a, false
	}
	if t := r.URL.Query().Get(TokenParam); t != "" {
		return t, true
	}
	if c, err := r.Cookie(tokenCookie); err == nil {
		return c.Value, false
	}
	return "", false
}

// authorized reports whether tok opens port of the workstation name; the
// caller holds mu.
func (s *Server) authorized(tok, name string, port int) bool {
	if tok == "" {
		return false
	}
	now := s.now()
	for t, a := range s.tokens {
		if subtle.ConstantTimeCompare([]byte(t), []byte(tok)) != 1 {
			continue
		}
		return a.workstation == name && now.Before(a.expires) && (a.port == 0 || int(a.port) == port)
	}
	return false
}

// Gateway serves the workstations' hosts.
func (s *Server) Gateway() http.Handler {
	return http.HandlerFunc(s.serveGateway)
}

func (s *Server) serveGateway(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	rt, ok := s.resolve(r.Host)
	var running bool
	var launch, authURL, name string
	if ok {
		running = rt.w.GetState() == pb.Workstation_STATE_RUNNING
		launch, authURL, name = rt.c.GetWorkstationLaunchUrl(), rt.c.GetWorkstationAuthorizationUrl(), rt.name
	}
	s.mu.Unlock()
	if !ok {
		gatewayError(w, http.StatusNotFound, "No workstation is served at "+r.Host+".")
		return
	}
	tok, fromParam := tokenOf(r)
	if !running && launch != "" && tok == "" {
		// "Requests sent to unstarted workstations will be redirected to
		// this URL", with workstation and project parameters.
		u, err := url.Parse(launch)
		if err == nil {
			q := u.Query()
			q.Set("workstation", name)
			q.Set("project", strings.Split(name, "/")[1])
			u.RawQuery = q.Encode()
			http.Redirect(w, r, u.String(), http.StatusFound)
			return
		}
	}
	if tok == "" {
		if authURL == "" && s.opts.AuthorizeURL != nil {
			authURL = s.opts.AuthorizeURL()
		}
		if authURL == "" {
			gatewayError(w, http.StatusUnauthorized, "This workstation needs an access token: generate one with generateAccessToken.")
			return
		}
		state, _ := json.Marshal(map[string]string{"workstation": name, "hostname": r.Host})
		u, err := url.Parse(authURL)
		if err != nil {
			gatewayError(w, http.StatusInternalServerError, "The cluster's workstation_authorization_url is not a URL.")
			return
		}
		q := u.Query()
		q.Set("state", base64.URLEncoding.EncodeToString(state))
		u.RawQuery = q.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
		return
	}
	port := rt.port
	tcp := -1
	if p, ok := strings.CutPrefix(r.URL.Path, tcpPrefix); ok {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			gatewayError(w, http.StatusBadRequest, "Not a port: "+p)
			return
		}
		tcp = n
		port = n
	}
	s.mu.Lock()
	allowed := s.authorized(tok, name, port)
	s.mu.Unlock()
	if !allowed {
		gatewayError(w, http.StatusUnauthorized, "The access token is not valid for this workstation and port, or has expired.")
		return
	}
	if fromParam {
		// The cookie, for this host alone, and the URL without the token.
		http.SetCookie(w, &http.Cookie{Name: tokenCookie, Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
		q := r.URL.Query()
		q.Del(TokenParam)
		r.URL.RawQuery = q.Encode()
	}
	if !running {
		gatewayError(w, http.StatusServiceUnavailable, "The workstation is not running. Start it, then try again.")
		return
	}
	if !portAllowed(rt.cfg, port) {
		gatewayError(w, http.StatusForbidden, fmt.Sprintf("Port %d is not one of the workstation configuration's allowed ports.", port))
		return
	}
	b := s.opts.Backend
	if b == nil {
		gatewayError(w, http.StatusServiceUnavailable, "Workstations cannot run on this CloudBurrow instance.")
		return
	}
	s.Touch(name)
	if tcp > 0 {
		// gce_instance.disable_ssh is SSH to the host VM ("Whether to disable
		// SSH access to the VM"), which gcloud's configs create sets by
		// default; it does not close the container's port 22.
		if rt.cfg.GetDisableTcpConnections() {
			gatewayError(w, http.StatusForbidden, "TCP connections to this workstation are disabled by its configuration.")
			return
		}
		s.tunnel(w, r, b, name, tcp)
		return
	}
	s.proxy(w, r, b, name, port)
}

func gatewayError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	fmt.Fprintf(w, "<!doctype html><title>%d %s</title><h1>%s</h1><p>%s</p>\n", code, http.StatusText(code), http.StatusText(code), html.EscapeString(msg))
}

// stripAuth removes the access token from what reaches the workstation.
func stripAuth(r *http.Request) {
	r.Header.Del("Authorization")
	var keep []string
	for _, c := range r.Cookies() {
		if c.Name != tokenCookie {
			keep = append(keep, c.Name+"="+c.Value)
		}
	}
	r.Header.Del("Cookie")
	if len(keep) > 0 {
		r.Header.Set("Cookie", strings.Join(keep, "; "))
	}
}

func (s *Server) proxy(w http.ResponseWriter, r *http.Request, b Backend, name string, port int) {
	k := key(name)
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "workstation"
			pr.Out.Host = r.Host
			stripAuth(pr.Out)
			pr.SetXForwarded()
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return b.Dial(ctx, k, port) },
			// One workstation's connections are few; none is kept long.
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     30 * time.Second,
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			gatewayError(w, http.StatusServiceUnavailable, fmt.Sprintf("The workstation does not have a server running on port %d.", port))
		},
	}
	rp.ServeHTTP(w, r)
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  32 * 1024,
	WriteBufferSize: 32 * 1024,
	// The bearer token, not the origin, authorizes a tunnel.
	CheckOrigin: func(*http.Request) bool { return true },
}

// tunnel carries a TCP connection to the workstation's port over the
// request's WebSocket: each message from the client is bytes for the port
// (gcloud sends them as text frames), and the port's bytes go back as
// binary messages.
func (s *Server) tunnel(w http.ResponseWriter, r *http.Request, b Backend, name string, port int) {
	if !websocket.IsWebSocketUpgrade(r) {
		gatewayError(w, http.StatusBadRequest, "A TCP tunnel is a WebSocket.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	conn, err := b.Dial(ctx, key(name), port)
	cancel()
	if err != nil {
		gatewayError(w, http.StatusServiceUnavailable, fmt.Sprintf("The workstation does not have a server running on port %d.", port))
		return
	}
	defer conn.Close()
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		br := bufio.NewReaderSize(conn, 32*1024)
		buf := make([]byte, 32*1024)
		for {
			n, err := br.Read(buf)
			if n > 0 {
				if werr := ws.WriteMessage(websocket.BinaryMessage, buf[:n]); werr != nil {
					return
				}
				s.Touch(name)
			}
			if err != nil {
				_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
				return
			}
		}
	}()
	for {
		_, rd, err := ws.NextReader()
		if err != nil {
			break
		}
		if _, err := io.Copy(conn, rd); err != nil {
			break
		}
		s.Touch(name)
	}
	if tc, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = tc.CloseWrite()
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

// ErrNotRunning is a Dial to a workstation that is not running.
var ErrNotRunning = errors.New("the workstation is not running")
