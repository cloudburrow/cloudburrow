package alloydb

// The instances' addresses (#2191). On Google every instance of a
// private-services-access cluster has a private IP address of its own,
// where it serves PostgreSQL on port 5432 (and its managed connection
// pooler on 6432), and the connectors reach it at that address on port
// 5433 (docs.cloud.google.com/alloydb/docs/connect-overview, read
// 2026-11-23). The connectors dial the address GetConnectionInfo answers
// and send no TLS server name for an address, so the address dialled is
// how the server-side proxy tells the instances apart.
//
// Here each instance takes a loopback address of its own from
// Options.InstanceAddresses (127.0.0.2 onwards: every address of
// 127.0.0.0/8 is the host's on Linux; on macOS only those an
// administrator aliased onto lo0), and the server listens there on the
// connectors' port, on 5432 and on 6432. An instance that finds no free
// address shares Options.ConnectorHost (the bind address), where a
// connection reaches the one instance of the client certificate's cluster
// that has no address of its own, or its primary; such an instance is
// reached directly only through the console's or `cloudburrow env`'s
// server address.
//
// A direct connection on 5432 (or 6432) speaks PostgreSQL's SSL
// negotiation (an SSLRequest, or TLS at once, PostgreSQL 17's direct SSL)
// with a certificate the cluster's CA signs for the address, as Google's
// servers do; a plaintext one is refused unless the instance's
// ssl_config.ssl_mode is ALLOW_UNENCRYPTED_AND_ENCRYPTED, and every one is
// refused when client_connection_config.require_connectors is set.

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydb/connectors/apiv1alpha/connectorspb"

	"github.com/cloudburrow/cloudburrow/internal/pgwire"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// DirectPort is the port an instance serves PostgreSQL on at its address.
const DirectPort = 5432

// DefaultInstanceAddresses are the loopback addresses instances take, in
// order: 127.0.0.2 to 127.0.0.254.
func DefaultInstanceAddresses() []string {
	out := make([]string, 0, 253)
	for i := 2; i <= 254; i++ {
		out = append(out, "127.0.0."+strconv.Itoa(i))
	}
	return out
}

// ListenPorts move the instance addresses' ports, for tests: 0 for
// Connector is the shared listener's.
type ListenPorts struct{ Connector, Direct, Pooler int }

type listenKind int

const (
	kindConnector listenKind = iota
	kindDirect
	kindPooler
)

// Connector is the server's listeners: the connectors' on the shared
// address, and each instance's own.
type Connector struct {
	s     *Server
	ports [3]int // by listenKind

	mu     sync.Mutex
	shared net.Listener
	// own are the listeners at each instance address, by address.
	own map[string][]net.Listener
	// named are the listeners on the ports of their own of the instances
	// that have no address of their own (hostports.go), by instance.
	named map[string][]net.Listener
	// private are the host listeners of each private IP's 5433, 5432
	// and 6432, by address (privateip.go).
	private map[string][]net.Listener
	wg      sync.WaitGroup
}

// ServeConnector listens on addr (host:5433) for the connectors, and at
// the recorded instances' own addresses, until Close.
func (s *Server) ServeConnector(addr string) (*Connector, error) {
	ln, err := portrange.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return s.ServeConnectorOn(ln), nil
}

// ServeConnectorOn is ServeConnector on a listener already bound: one
// from the instance's port range (#2376).
func (s *Server) ServeConnectorOn(ln net.Listener) *Connector {
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(p)
	c := &Connector{s: s, shared: ln, own: map[string][]net.Listener{}, named: map[string][]net.Listener{}}
	c.ports = [3]int{port, DirectPort, PoolerPort}
	if p := s.opts.Ports; p != nil {
		c.ports[kindDirect], c.ports[kindPooler] = p.Direct, p.Pooler
		if p.Connector != 0 {
			c.ports[kindConnector] = p.Connector
		}
	}
	c.wg.Add(1)
	go c.accept(ln, kindConnector, "", "")
	s.mu.Lock()
	s.conn = c
	host := s.connectorHost()
	var addrs []string
	for _, k := range sortedKeys(s.instances, "") {
		if ip := s.hostAddrLocked(k, s.instances[k]); ip != "" && ip != host && !s.isPrivateIP(ip) {
			addrs = append(addrs, ip)
		}
	}
	// Then the instances with a private IP (#2448): their host address,
	// the first free, and their private IP's listeners.
	for _, k := range sortedKeys(s.instances, "") {
		s.placePrivateLocked(k, s.instances[k])
	}
	s.mu.Unlock()
	for _, ip := range addrs {
		if err := c.listenAt(ip); err != nil {
			s.logf("alloydb: listening at instance address %s: %v", ip, err)
		}
	}
	// The ports of their own of the instances with no address of their
	// own (hostports.go).
	s.mu.Lock()
	s.syncHostPorts()
	s.mu.Unlock()
	return c
}

// Addr is the shared listener's address.
func (c *Connector) Addr() string {
	if c == nil || c.shared == nil {
		return ""
	}
	return c.shared.Addr().String()
}

// Close stops every listener; connections in progress go on.
func (c *Connector) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	err := c.shared.Close()
	for _, lns := range c.own {
		for _, ln := range lns {
			_ = ln.Close()
		}
	}
	for _, lns := range c.named {
		for _, ln := range lns {
			_ = ln.Close()
		}
	}
	for _, lns := range c.private {
		for _, ln := range lns {
			_ = ln.Close()
		}
	}
	c.own, c.private = map[string][]net.Listener{}, nil
	c.named = map[string][]net.Listener{}
	c.mu.Unlock()
	c.wg.Wait()
	return err
}

// listenAt listens at an instance's own address ip on the connectors',
// the direct and the pooler's ports. The connectors' port must bind; a
// direct port that another program holds is skipped, and logged.
func (c *Connector) listenAt(ip string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.own[ip]; ok {
		return nil
	}
	first, err := portrange.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(c.ports[kindConnector])))
	if err != nil {
		return err
	}
	lns := []net.Listener{first}
	c.wg.Add(1)
	go c.accept(first, kindConnector, ip, "")
	for _, k := range []listenKind{kindDirect, kindPooler} {
		ln, err := portrange.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(c.ports[k])))
		if err != nil {
			c.s.logf("alloydb: instance address %s serves no connections on port %d: %v", ip, c.ports[k], err)
			continue
		}
		lns = append(lns, ln)
		c.wg.Add(1)
		go c.accept(ln, k, ip, "")
	}
	c.own[ip] = lns
	return nil
}

// release stops the listeners at ip.
func (c *Connector) release(ip string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	lns := c.own[ip]
	delete(c.own, ip)
	c.mu.Unlock()
	for _, ln := range lns {
		_ = ln.Close()
	}
}

// allocateAddress is an address for a new instance: the first of
// Options.InstanceAddresses no instance has that the listeners bind, or
// the shared address; the caller holds mu.
func (s *Server) allocateAddress() string {
	host := s.connectorHost()
	if s.conn == nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return host
	}
	taken := map[string]bool{}
	for _, in := range s.instances {
		taken[in.GetIpAddress()] = true
	}
	for _, a := range s.listen {
		taken[a] = true
	}
	for _, ip := range s.opts.InstanceAddresses {
		if taken[ip] || ip == host {
			continue
		}
		err := s.conn.listenAt(ip)
		if err == nil {
			return ip
		}
		if !errors.Is(err, syscall.EADDRNOTAVAIL) {
			s.logf("alloydb: instance address %s: %v", ip, err)
		}
	}
	return host
}

// releaseAddress stops the listeners at a removed instance's own address;
// the caller holds mu.
func (s *Server) releaseAddress(in *alloydbpb.Instance) {
	if s.isPrivateIP(in.GetIpAddress()) {
		s.conn.releasePrivate(in.GetIpAddress())
	}
	if ip := s.hostAddrLocked(in.GetName(), in); ip != "" && ip != s.connectorHost() && !s.isPrivateIP(ip) {
		s.conn.release(ip)
	}
	delete(s.listen, in.GetName())
}

// accept serves ln's connections: of the instance address ip, or, for an
// instance's own port at the shared address, of the instance named name.
func (c *Connector) accept(ln net.Listener, kind listenKind, ip, name string) {
	defer c.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		switch kind {
		case kindConnector:
			go c.serveConnector(conn, ip)
		default:
			go c.serveDirect(conn, ip, name, kind == kindPooler)
		}
	}
}

// tlsConfig is the TLS configuration of a listener at the address local.
// A client that sends no server name (the connectors dialling an address)
// gets a certificate for local that also names the IP addresses of the
// instances served there, private and public, as Google's instance
// certificate names its PSC, private and public IPs: a connector checks
// the address GetConnectionInfo answered, the private IP, though the
// connection reached the instance at its listener (#2461: an instance on
// a network with private services access has a private IP of its range).
func (c *Connector) tlsConfig(local string, clientCert bool) *tls.Config {
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName != "" {
				return c.s.ca.serverCert(hello.ServerName)
			}
			return c.s.ca.serverCert(local, c.s.servedIPs(local)...)
		},
	}
	if clientCert {
		cfg.MinVersion = tls.VersionTLS13
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		cfg.ClientCAs = c.s.ca.pool
	}
	return cfg
}

// serveConnector serves one connector's connection: TLS with its client
// certificate, the metadata exchange, and then the instance's PostgreSQL.
// ip is the instance address it was made to, "" for the shared one.
func (c *Connector) serveConnector(raw net.Conn, ip string) {
	defer raw.Close()
	host := ip
	if host == "" {
		host = hostOnly(raw.LocalAddr().String())
		if h := c.s.connectorHost(); net.ParseIP(h) != nil {
			host = h
		}
	}
	_ = raw.SetDeadline(time.Now().Add(30 * time.Second))
	conn := tls.Server(raw, c.tlsConfig(host, true))
	if err := conn.Handshake(); err != nil {
		return
	}
	st := conn.ConnectionState()
	if len(st.PeerCertificates) == 0 {
		return
	}
	client := st.PeerCertificates[0]
	cluster := client.Subject.CommonName
	mdx := false
	for _, ou := range client.Subject.OrganizationalUnit {
		mdx = mdx || ou == mdxMarker
	}
	r := bufio.NewReader(conn)
	var authType connectorspb.MetadataExchangeRequest_AuthType
	var token string
	if mdx {
		req, err := readMDX(r)
		if err != nil {
			return
		}
		authType, token = req.GetAuthType(), req.GetOauth2Token()
	}
	addr, psv, err := c.s.route(cluster, st.ServerName, ip, authType, token)
	if mdx {
		resp := &connectorspb.MetadataExchangeResponse{ResponseCode: connectorspb.MetadataExchangeResponse_OK}
		if err != nil {
			resp = &connectorspb.MetadataExchangeResponse{ResponseCode: connectorspb.MetadataExchangeResponse_ERROR, Error: err.Error()}
		}
		if werr := writeMDX(conn, resp); werr != nil {
			return
		}
	}
	if err != nil {
		return
	}
	email := ""
	if authType == connectorspb.MetadataExchangeRequest_AUTO_IAM && c.s.opts.IAMToken != nil {
		email, _ = c.s.opts.IAMToken(token)
	}
	c.s.signInAndPipe(conn, r, raw, cluster, email, addr, psv)
}

// signInAndPipe reads the client's startup message and connects it to the
// server at addr (#2208). A built-in user's sign-in is the server's, which
// checks its password. An IAM user's is checked here: by the token of an
// AUTO_IAM connection (autoEmail, its principal), or by the token the
// client sends as its password, which must be this instance's, for that
// user's principal; the proxy then signs in as the user's role with the
// role's own password, as Google's proxy signs an IAM connection in. With
// psv (the instance's parameterized_views.enabled flag on), the client's
// SQL is rewritten for parameterized secure views (psv.go, #2317).
func (s *Server) signInAndPipe(client net.Conn, r *bufio.Reader, raw net.Conn, cluster, autoEmail, addr string, psv bool) {
	startup, err := pgwire.ReadStartup(r)
	if err != nil {
		return
	}
	if pgwire.Code(startup) == pgwire.CancelRequest {
		_ = raw.SetDeadline(time.Time{})
		pipe(client, io.MultiReader(bytes.NewReader(startup), r), addr)
		return
	}
	// A pooler's statistics console (#2386, statsconsole.go).
	startup, addr, console, refusal := s.statsConsole(startup, addr)
	if refusal != nil {
		_, _ = client.Write(refusal)
		return
	}
	if console != "" {
		psv = false
	}
	var messages io.Reader = r
	if psv {
		messages = newPSVFrontend(r)
	}
	user := pgwire.StartupParams(startup)["user"]
	iam := s.isIAMRole(cluster, user)
	if !iam && autoEmail == "" {
		_ = raw.SetDeadline(time.Time{})
		s.pipePooled(client, io.MultiReader(bytes.NewReader(startup), messages), addr, console, startup, raw.RemoteAddr())
		return
	}
	email := autoEmail
	if email == "" {
		token, err := pgwire.ReadPassword(client, r)
		if err != nil {
			return
		}
		ok := false
		if s.opts.IAMToken != nil {
			email, ok = s.opts.IAMToken(token)
		}
		if !ok {
			// UNVERIFIED: Google's words for a refused IAM sign-in (re-read 2026-11-24:
			// docs.cloud.google.com/alloydb/docs/database-users/manage-iam-auth names none).
			_, _ = client.Write(pgwire.Fatal("28P01", "IAM authentication failed for user \""+user+"\""))
			return
		}
	}
	if !iam || roleName(strings.ToLower(email)) != user {
		_, _ = client.Write(pgwire.Fatal("28P01", "IAM authentication failed for user \""+user+"\""))
		return
	}
	// A pooled sign-in is matched to the pooler's client (poolerclients.go).
	var match *clientMatch
	if s.isPoolerAddr(addr) {
		match = s.clients.track(addr, startup, raw.RemoteAddr())
		defer match.done()
	}
	backend, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		_, _ = client.Write(pgwire.Fatal("08006", err.Error()))
		return
	}
	defer backend.Close()
	br := bufio.NewReader(backend)
	_ = backend.SetDeadline(time.Now().Add(30 * time.Second))
	// An IAM user's session: its role's own setting
	// (cloudburrow.iam_authenticated, markIAMRoles) keeps transparent
	// query forwarding from forwarding its queries, through the pooler
	// too (#2354).
	if err := pgwire.SignIn(backend, br, startup, user, s.iamRolePassword(user), client); err != nil {
		return
	}
	_ = backend.SetDeadline(time.Time{})
	_ = raw.SetDeadline(time.Time{})
	answers := match.watch(br)
	if console != "" {
		answers = s.consoleReader(answers, console, addr)
	}
	splice(client, messages, backend, answers)
}

// isIAMRole is whether role is the role of one of cluster's IAM users.
func (s *Server) isIAMRole(cluster, role string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range sortedKeys(s.users, cluster+"/users/") {
		if s.users[k].GetUserType() == alloydbpb.User_ALLOYDB_IAM_USER &&
			roleName(strings.ToLower(k[strings.LastIndex(k, "/")+1:])) == role {
			return true
		}
	}
	return false
}

// pipe copies between client (read through r) and the server at addr.
func pipe(client net.Conn, r io.Reader, addr string) {
	backend, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return
	}
	defer backend.Close()
	splice(client, r, backend, backend)
}

// pipePooled is pipe for a sign-in with startup, from the address from:
// at a pooler's address, matched to the pooler's client
// (poolerclients.go), and with the answers of a pooler's statistics
// console, named console, as the client sees them (consoleReader),
// unless console is "".
func (s *Server) pipePooled(client net.Conn, r io.Reader, addr, console string, startup []byte, from net.Addr) {
	var match *clientMatch
	if s.isPoolerAddr(addr) {
		match = s.clients.track(addr, startup, from)
		defer match.done()
	}
	backend, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return
	}
	defer backend.Close()
	answers := match.watch(backend)
	if console != "" {
		answers = s.consoleReader(answers, console, addr)
	}
	splice(client, r, backend, answers)
}

// splice copies between client (read through r) and backend (read
// through br) until both directions end.
func splice(client net.Conn, r io.Reader, backend net.Conn, br io.Reader) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(backend, r); closeWrite(backend); done <- struct{}{} }()
	go func() {
		_, _ = io.Copy(client, br)
		if t, ok := client.(*tls.Conn); ok {
			_ = t.CloseWrite()
		} else {
			closeWrite(client)
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}

// The PostgreSQL protocol's negotiation codes.
const (
	pgSSLRequest    = 80877103
	pgGSSENCRequest = 80877104
)

// pgRefuse sends a FATAL ErrorResponse with code and msg.
func pgRefuse(w io.Writer, code, msg string) {
	var body []byte
	for _, f := range []struct {
		t byte
		v string
	}{{'S', "FATAL"}, {'V', "FATAL"}, {'C', code}, {'M', msg}} {
		body = append(append(append(body, f.t), f.v...), 0)
	}
	body = append(body, 0)
	out := []byte{'E', 0, 0, 0, 0}
	binary.BigEndian.PutUint32(out[1:], uint32(len(body)+4))
	_, _ = w.Write(append(out, body...))
}

// serveDirect serves one direct connection to an instance's address: on
// 5432 its PostgreSQL, on 6432 its pooler. With name, it is a connection
// to the port of its own (hostports.go) of the instance named name, at
// the shared address ip.
func (c *Connector) serveDirect(raw net.Conn, ip, name string, pooled bool) {
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(30 * time.Second))
	in, ok := c.s.instanceAt(ip)
	if name != "" {
		in, ok = c.s.instanceNamed(name)
	}
	if !ok {
		return
	}
	if pooled && publicConn(in, ip) {
		// "Managed connection pooling isn't supported for public IP
		// connections" (#2574, publicip.go): reset at once, as a port
		// nothing serves.
		c.s.logf("alloydb: refused a connection from %s to port 6432 of the public IP of %s: managed connection pooling isn't supported for public IP connections", raw.RemoteAddr(), in.GetName())
		resetConn(raw)
		return
	}
	if publicConn(in, ip) && !authorizedSource(in, raw.RemoteAddr()) {
		// Not from one of the instance's authorized external networks
		// (publicip.go, #2548).
		c.s.logf("alloydb: refused a direct connection from %s to the public IP of %s: not in its authorized external networks", raw.RemoteAddr(), in.GetName())
		return
	}
	var client net.Conn = raw
	r := bufio.NewReader(raw)
	encrypted := false
	for {
		first, err := r.Peek(1)
		if err != nil {
			return
		}
		if first[0] == 0x16 {
			// TLS at once: PostgreSQL 17's sslnegotiation=direct.
			t := tls.Server(&peekedConn{Conn: raw, r: r}, c.tlsConfig(ip, false))
			if err := t.Handshake(); err != nil {
				return
			}
			client, r, encrypted = t, bufio.NewReader(t), true
			break
		}
		head, err := r.Peek(8)
		if err != nil {
			return
		}
		code := binary.BigEndian.Uint32(head[4:])
		if code == pgGSSENCRequest {
			_, _ = r.Discard(8)
			_, _ = raw.Write([]byte{'N'})
			continue
		}
		if code == pgSSLRequest && !encrypted {
			_, _ = r.Discard(8)
			_, _ = raw.Write([]byte{'S'})
			t := tls.Server(&peekedConn{Conn: raw, r: r}, c.tlsConfig(ip, false))
			if err := t.Handshake(); err != nil {
				return
			}
			client, r, encrypted = t, bufio.NewReader(t), true
		}
		break
	}
	cc := in.GetClientConnectionConfig()
	switch {
	case cc.GetRequireConnectors():
		// UNVERIFIED: Google's message.
		// (re-read 2026-11-23: docs.cloud.google.com/alloydb/docs/configure-connectivity.)
		pgRefuse(client, "28000", "this instance only accepts connections through the AlloyDB Auth Proxy or connectors (require_connectors)")
		return
	case !encrypted && cc.GetSslConfig().GetSslMode() != alloydbpb.SslConfig_ALLOW_UNENCRYPTED_AND_ENCRYPTED:
		pgRefuse(client, "28000", "connection requires SSL: the instance's ssl_mode is "+cc.GetSslConfig().GetSslMode().String())
		return
	}
	addr, err := c.s.serverAddr(in, pooled, false)
	if err != nil {
		pgRefuse(client, "08006", err.Error())
		return
	}
	c.s.signInAndPipe(client, r, raw, in.GetName()[:strings.Index(in.GetName(), "/instances/")], "", addr, psvOn(in))
}

// instanceNamed is the instance named name.
func (s *Server) instanceNamed(name string) (*alloydbpb.Instance, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.instances[name]
	if !ok {
		return nil, false
	}
	return clone(in), true
}

// peekedConn reads what a bufio.Reader buffered before the connection.
type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *peekedConn) Read(b []byte) (int, error) { return p.r.Read(b) }

// instanceAt is the instance whose own address ip is.
func (s *Server) instanceAt(ip string) (*alloydbpb.Instance, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range sortedKeys(s.instances, "") {
		if s.instances[k].GetIpAddress() == ip || s.listen[k] == ip {
			return clone(s.instances[k]), true
		}
	}
	return nil, false
}

// serverAddr is the address of in's PostgreSQL, or of its pooler when
// pooled (the connectors' pool when connectors).
func (s *Server) serverAddr(in *alloydbpb.Instance, pooled, connectors bool) (string, error) {
	if in.GetState() != alloydbpb.Instance_READY {
		return "", fmt.Errorf("instance %s is %s", in.GetName(), in.GetState())
	}
	if s.opts.Engine == nil {
		return "", errors.New("no engine runs AlloyDB instances here")
	}
	if pooled {
		if !in.GetConnectionPoolConfig().GetEnabled() {
			return "", fmt.Errorf("instance %s does not pool connections (connection_pool_config.enabled)", in.GetName())
		}
		if a := s.nodeAddr(in, true, connectors); a != "" {
			return a, nil
		}
		return "", fmt.Errorf("the connection pooler of instance %s does not answer", in.GetName())
	}
	// A read pool's next serving node (nodes.go).
	if a := s.nodeAddr(in, false, false); a != "" {
		return a, nil
	}
	return "", fmt.Errorf("instance %s does not answer", in.GetName())
}

// route is the PostgreSQL address of the instance a connector's
// connection reaches: the instance whose PSC DNS name sni is; or the one
// whose own address ip is; or, at the shared address, the one instance of
// cluster that has none of its own, or else its primary. An instance that
// pools connections is reached through its pooler. An AUTO_IAM
// connection's token must be one this instance minted, for a principal
// the cluster has an IAM user for. psv is whether the instance's
// parameterized_views.enabled flag is on (psv.go).
func (s *Server) route(cluster, sni, ip string, auth connectorspb.MetadataExchangeRequest_AuthType, token string) (addr string, psv bool, err error) {
	s.mu.Lock()
	var in *alloydbpb.Instance
	insts := sortedKeys(s.instances, cluster+"/instances/")
	switch {
	case sni != "" && net.ParseIP(sni) == nil:
		for _, k := range insts {
			if PSCDNSName(k) == strings.TrimSuffix(strings.ToLower(sni), ".") {
				in = s.instances[k]
			}
		}
		if in == nil {
			s.mu.Unlock()
			return "", false, fmt.Errorf("no instance of cluster %s is named %s", cluster, sni)
		}
	case ip != "":
		for _, k := range insts {
			if s.instances[k].GetIpAddress() == ip || s.listen[k] == ip {
				in = s.instances[k]
			}
		}
		if in == nil {
			s.mu.Unlock()
			return "", false, fmt.Errorf("no instance of cluster %s has the address %s", cluster, ip)
		}
	default:
		host := s.connectorHost()
		var shared []*alloydbpb.Instance
		for _, k := range insts {
			if s.hostAddrLocked(k, s.instances[k]) == host {
				shared = append(shared, s.instances[k])
			}
		}
		if len(shared) == 1 {
			in = shared[0]
		} else {
			in = s.primaryOf(cluster)
		}
	}
	if in == nil {
		s.mu.Unlock()
		return "", false, fmt.Errorf("cluster %s has no primary instance", cluster)
	}
	in = clone(in)
	var iamUsers []string
	for _, k := range sortedKeys(s.users, cluster+"/users/") {
		if s.users[k].GetUserType() == alloydbpb.User_ALLOYDB_IAM_USER {
			iamUsers = append(iamUsers, strings.ToLower(k[strings.LastIndex(k, "/")+1:]))
		}
	}
	s.mu.Unlock()
	if auth == connectorspb.MetadataExchangeRequest_AUTO_IAM {
		if s.opts.IAMToken == nil {
			return "", false, errors.New("IAM database authentication: no token can be checked here")
		}
		email, ok := s.opts.IAMToken(token)
		if !ok {
			return "", false, errors.New("IAM database authentication failed: the OAuth 2.0 token is not valid")
		}
		found := false
		for _, u := range iamUsers {
			found = found || u == strings.ToLower(email)
		}
		if !found {
			return "", false, fmt.Errorf("IAM database authentication failed: %s is not an IAM user of cluster %s", email, cluster)
		}
	}
	addr, err = s.serverAddr(in, in.GetConnectionPoolConfig().GetEnabled(), true)
	return addr, psvOn(in), err
}

// servedIPs are the IP addresses (ip_address and public_ip_address), sorted,
// of the instances a listener at local serves: those whose own address,
// private IP or shared host address it is.
func (s *Server) servedIPs(local string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	for k, in := range s.instances {
		if s.hostAddrLocked(k, in) != local && in.GetIpAddress() != local {
			continue
		}
		for _, ip := range []string{in.GetIpAddress(), in.GetPublicIpAddress()} {
			if net.ParseIP(ip) != nil && ip != local {
				seen[ip] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for ip := range seen {
		out = append(out, ip)
	}
	sort.Strings(out)
	return out
}
