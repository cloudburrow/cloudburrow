package managedkafka

// A client's session through the front (#2358 round 2).
//
// The client authenticates to the front as Google documents
// (authentication-kafka, read 2026-12-01): OAUTHBEARER with Google's
// token, or PLAIN with the principal's email and either an access token or
// its service account key's JSON, base64-encoded ("The provided username
// matches the service account whose key is used in the password"). The
// front then signs in to the broker as that principal, with SCRAM-SHA-512
// and a password only the front holds, so the broker's StandardAuthorizer
// enforces the cluster's ACLs on User:EMAIL, as Google's brokers do.
//
// A session lasts at most MaxSession (Google's connections.max.reauth.ms,
// 30 minutes) and never past the expiry of the access token it was
// authenticated with: SaslAuthenticate answers that lifetime, and the
// client re-authenticates on the same connection before it ends (KIP-368,
// which the front answers itself, the connection to the broker kept). A
// session whose time is up is closed: at once, and on any request but a
// re-authentication, as Kafka's brokers close one (KIP-368: "the server
// will close the connection").

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/sasl/scram"
)

// maxFrame bounds a request after authentication, as Kafka's
// socket.request.max.bytes (100 MiB) does.
const maxFrame = 100 << 20

// principal is who a SASL exchange authenticated, and until when.
type principal struct {
	email   string
	expires time.Time // zero: MaxSession only
	// noExpiry is an mTLS session's: SSL has no re-authentication, so
	// the session lasts as long as the connection.
	noExpiry bool
}

// session is one client connection after TLS.
type session struct {
	f       *Front
	cluster string
	conn    net.Conn
	in      *bufio.Reader
	up      net.Conn
	upIn    *bufio.Reader

	wmu sync.Mutex // writes to the client

	mu       sync.Mutex
	cond     *sync.Cond
	inflight int
	email    string
	deadline time.Time // when the session ends unless re-authenticated
	timer    *time.Timer
	closed   bool
	// mtls is a session of the mTLS listener: no SASL on it.
	mtls bool
}

// handle serves one client connection: TLS, the SASL handshake, the
// front's own sign-in to the broker, then the client's requests.
func (f *Front) handle(raw net.Conn) {
	if !f.track(raw, true) {
		_ = raw.Close()
		return
	}
	defer f.track(raw, false)
	defer raw.Close()
	conn := tlsServer(f, raw)
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if err := conn.Handshake(); err != nil {
		// Plaintext Kafka, or a name the front does not serve.
		f.logf("managedkafka: %s: TLS: %v", raw.RemoteAddr(), err)
		return
	}
	f.mu.Lock()
	rt, ok := f.routes[strings.ToLower(conn.ConnectionState().ServerName)]
	f.mu.Unlock()
	if !ok {
		return
	}
	// A public address reaches only a public cluster that allows it
	// (public.go, #2358 round 4).
	if !f.admits(rt.cluster, raw.RemoteAddr()) {
		f.logf("managedkafka: %s: %s is not in the cluster's allowed source IP ranges", rt.cluster, raw.RemoteAddr())
		return
	}
	up, err := net.DialTimeout("tcp", rt.addr, 10*time.Second)
	if err != nil {
		f.logf("managedkafka: %s: broker %s: %v", rt.cluster, rt.addr, err)
		return
	}
	ss := &session{f: f, cluster: rt.cluster, conn: conn, in: bufio.NewReader(conn), up: up, upIn: bufio.NewReader(up)}
	ss.cond = sync.NewCond(&ss.mu)
	defer ss.close()
	p, ok := ss.authenticate()
	if !ok {
		return
	}
	// The front signs in to the broker as the principal.
	signIn := (*session).signIn
	if f.signIn != nil {
		signIn = f.signIn
	}
	if err := signIn(ss, rt.addr, p.email); err != nil {
		f.logf("managedkafka: %s: sign %s in to the broker: %v", rt.cluster, p.email, err)
		return
	}
	_ = conn.SetDeadline(time.Time{})
	ss.run(p)
}

// run carries the signed-in session both ways until either side ends.
func (ss *session) run(p principal) {
	ss.email = p.email
	ss.start(p)
	done := make(chan struct{}, 2)
	go func() { ss.fromBroker(); done <- struct{}{} }()
	go func() { ss.fromClient(); done <- struct{}{} }()
	<-done
	ss.close()
	<-done
}

// handleMTLS serves one connection of the mTLS listener: TLS with a
// client certificate of the cluster's trust store, the certificate's
// principal, the front's sign-in to the broker's MTLS listener as it,
// then the client's requests.
func (f *Front) handleMTLS(raw net.Conn) {
	if !f.track(raw, true) {
		_ = raw.Close()
		return
	}
	defer f.track(raw, false)
	defer raw.Close()
	conn := tls.Server(raw, &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: f.mtlsConfig})
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if err := conn.Handshake(); err != nil {
		f.logf("managedkafka: %s: mTLS: %v", raw.RemoteAddr(), err)
		return
	}
	name := strings.ToLower(conn.ConnectionState().ServerName)
	f.mu.Lock()
	rt, ok := f.routes[name]
	f.mu.Unlock()
	if !ok {
		return
	}
	if !f.admits(rt.cluster, raw.RemoteAddr()) {
		f.logf("managedkafka: %s: %s is not in the cluster's allowed source IP ranges", rt.cluster, raw.RemoteAddr())
		return
	}
	ts := f.srv.trustOf(rt.cluster)
	peers := conn.ConnectionState().PeerCertificates
	if ts.empty() || len(peers) == 0 {
		return
	}
	who, err := mtlsPrincipal(ts, peers[0])
	if err != nil {
		f.logf("managedkafka: %s: mTLS principal: %v", rt.cluster, err)
		return
	}
	if f.srv.reservedPrincipal(rt.cluster, who) {
		// CloudBurrow's own users on the brokers (its admin and the
		// service agent, both super users) are never a certificate's.
		f.logf("managedkafka: %s: mTLS principal %q is reserved", rt.cluster, who)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	n := brokerIndex(name)
	addr, err := f.srv.mtlsAddr(ctx, rt.cluster, n, false)
	var up net.Conn
	if err == nil {
		up, err = net.DialTimeout("tcp", addr, 10*time.Second)
	}
	if err != nil {
		// A broker restarted since its tunnel opened: reopen it.
		if addr, err = f.srv.mtlsAddr(ctx, rt.cluster, n, true); err == nil {
			up, err = net.DialTimeout("tcp", addr, 10*time.Second)
		}
	}
	if err != nil {
		f.logf("managedkafka: %s: broker %d's mTLS listener: %v", rt.cluster, n, err)
		return
	}
	ss := &session{f: f, cluster: rt.cluster, conn: conn, in: bufio.NewReader(conn), up: up, upIn: bufio.NewReader(up), mtls: true}
	ss.cond = sync.NewCond(&ss.mu)
	defer ss.close()
	signIn := (*session).signIn
	if f.signIn != nil {
		signIn = f.signIn
	}
	if err := signIn(ss, addr, who); err != nil {
		f.logf("managedkafka: %s: sign %s in to the broker: %v", rt.cluster, who, err)
		return
	}
	_ = conn.SetDeadline(time.Time{})
	ss.run(principal{email: who, noExpiry: true})
}

// lifetime is a principal's session lifetime from now.
func (ss *session) lifetime(p principal) time.Duration {
	max := ss.f.opts.MaxSession
	if max <= 0 {
		max = MaxSession
	}
	d := max
	if !p.expires.IsZero() {
		if until := time.Until(p.expires); until < d {
			d = until
		}
	}
	if d < 0 {
		d = 0
	}
	return d
}

// start (re)starts the session's clock for p.
func (ss *session) start(p principal) {
	if p.noExpiry {
		return
	}
	d := ss.lifetime(p)
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.deadline = time.Now().Add(d)
	if ss.timer != nil {
		ss.timer.Stop()
	}
	ss.timer = time.AfterFunc(d, func() {
		ss.f.logf("managedkafka: %s: %s's session expired without re-authentication; closing it", ss.cluster, ss.email)
		ss.close()
	})
}

func (ss *session) close() {
	ss.mu.Lock()
	if ss.closed {
		ss.mu.Unlock()
		return
	}
	ss.closed = true
	if ss.timer != nil {
		ss.timer.Stop()
	}
	ss.cond.Broadcast()
	ss.mu.Unlock()
	_ = ss.conn.Close()
	_ = ss.up.Close()
}

func (ss *session) expired() bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return !ss.deadline.IsZero() && time.Now().After(ss.deadline)
}

// writeClient writes a frame to the client.
func (ss *session) writeClient(b []byte) error {
	ss.wmu.Lock()
	defer ss.wmu.Unlock()
	return writeFrame(ss.conn, b)
}

// fromBroker carries the broker's responses to the client.
func (ss *session) fromBroker() {
	for {
		frame, err := readFrame(ss.upIn, maxFrame)
		if err != nil {
			return
		}
		if ss.writeClient(frame) != nil {
			return
		}
		ss.mu.Lock()
		if ss.inflight > 0 {
			ss.inflight--
		}
		ss.cond.Broadcast()
		ss.mu.Unlock()
	}
}

// fromClient carries the client's requests to the broker, and answers its
// re-authentications itself.
func (ss *session) fromClient() {
	mechanism := ""
	for {
		frame, err := readFrame(ss.in, maxFrame)
		if err != nil || len(frame) < 8 {
			return
		}
		key := int16(binary.BigEndian.Uint16(frame))
		if ss.mtls && (key == 17 || key == 36) {
			// No SASL on an SSL listener: the broker closes the connection.
			return
		}
		if (key == 0 || key == 1) && ss.f.srv.KeyBlocked(ss.cluster) {
			// The cluster's Cloud KMS key cannot be used: publishing and
			// delivery fail (cmek.go), answered in order.
			if !ss.answerBlocked(frame) {
				return
			}
			continue
		}
		if key == 17 || key == 36 {
			// Re-authentication (KIP-368): answered once the broker has
			// answered every request sent before it, in order.
			ss.mu.Lock()
			for ss.inflight > 0 && !ss.closed {
				ss.cond.Wait()
			}
			closed := ss.closed
			ss.mu.Unlock()
			if closed {
				return
			}
			h, err := parseHeader(frame, requestFlexible)
			if err != nil {
				return
			}
			if key == 17 {
				var ok bool
				if mechanism, ok = ss.handshake(h); !ok {
					return
				}
				continue
			}
			p, resp, err := ss.authenticateOnce(h, mechanism)
			if err == nil && !strings.EqualFold(p.email, ss.email) {
				// "re-authentication ... must use the same principal".
				err = fmt.Errorf("Authentication failed: re-authentication as %s on a session of %s", p.email, ss.email)
				resp.ErrorCode = errSASLAuthenticationFailed
				msg := saslFailed
				resp.ErrorMessage = &msg
			}
			if err == nil {
				resp.SessionLifetimeMillis = ss.lifetime(p).Milliseconds()
			}
			_ = ss.respond(h, resp)
			if err != nil {
				ss.f.logf("managedkafka: %s: re-authentication: %v", ss.cluster, err)
				return
			}
			ss.start(p)
			mechanism = ""
			continue
		}
		if ss.expired() {
			ss.f.logf("managedkafka: %s: %s's session expired; closing it", ss.cluster, ss.email)
			return
		}
		if expectsResponse(frame) {
			ss.mu.Lock()
			ss.inflight++
			ss.mu.Unlock()
		}
		if writeFrame(ss.up, frame) != nil {
			return
		}
	}
}

// expectsResponse is whether a request is answered: all but a Produce
// with acks 0.
func expectsResponse(frame []byte) bool {
	key := int16(binary.BigEndian.Uint16(frame))
	version := int16(binary.BigEndian.Uint16(frame[2:]))
	if key != 0 {
		return true
	}
	h, err := parseHeader(frame, func(k, v int16) bool { return k == 0 && v >= 9 })
	if err != nil {
		return true
	}
	b := h.body
	// transactional_id: nullable string, compact from version 9.
	if version >= 9 {
		n, k := binary.Uvarint(b)
		if k <= 0 {
			return true
		}
		b = b[k:]
		if n > 0 {
			if int(n-1) > len(b) {
				return true
			}
			b = b[n-1:]
		}
	} else {
		if len(b) < 2 {
			return true
		}
		n := int(int16(binary.BigEndian.Uint16(b)))
		b = b[2:]
		if n > 0 {
			if n > len(b) {
				return true
			}
			b = b[n:]
		}
	}
	if len(b) < 2 {
		return true
	}
	return int16(binary.BigEndian.Uint16(b)) != 0
}

// authenticate runs the connection's requests until it has authenticated
// (true) or failed (false). ApiVersions goes to the broker.
func (ss *session) authenticate() (principal, bool) {
	mechanism := ""
	for {
		frame, err := readFrame(ss.in, maxPreAuthFrame)
		if err != nil {
			return principal{}, false
		}
		h, err := parseHeader(frame, requestFlexible)
		if err != nil {
			return principal{}, false
		}
		switch h.key {
		case 18: // ApiVersions, before and between the SASL requests.
			if writeFrame(ss.up, frame) != nil {
				return principal{}, false
			}
			resp, err := readFrame(ss.upIn, 1<<20)
			if err != nil || writeFrame(ss.conn, resp) != nil {
				return principal{}, false
			}
		case 17: // SaslHandshake
			m, ok := ss.handshake(h)
			if !ok {
				return principal{}, false
			}
			mechanism = m
			if h.version == 0 {
				// SaslHandshake v0: the token follows as a bare frame, and
				// the answer is a bare frame, empty on success.
				tok, err := readFrame(ss.in, maxPreAuthFrame)
				if err != nil {
					return principal{}, false
				}
				p, err := ss.f.check(mechanism, tok, ss.cluster)
				if err != nil {
					ss.f.logf("managedkafka: %s: %s: %v", ss.cluster, mechanism, err)
					return principal{}, false
				}
				return p, writeFrame(ss.conn, nil) == nil
			}
		case 36: // SaslAuthenticate
			p, resp, err := ss.authenticateOnce(h, mechanism)
			if err == nil {
				resp.SessionLifetimeMillis = ss.lifetime(p).Milliseconds()
			}
			if ss.respond(h, resp) != nil {
				return principal{}, false
			}
			return p, err == nil
		default:
			// Anything else before authentication: the broker of a SASL
			// listener closes the connection.
			return principal{}, false
		}
	}
}

// handshake answers a SaslHandshake: the mechanism, or false.
func (ss *session) handshake(h header) (string, bool) {
	req := kmsg.NewPtrSASLHandshakeRequest()
	req.Version = h.version
	if h.version > 1 || req.ReadFrom(h.body) != nil {
		return "", false
	}
	resp := kmsg.NewPtrSASLHandshakeResponse()
	resp.Version = h.version
	resp.SupportedMechanisms = []string{mechanismOAuthBearer, mechanismPlain}
	mechanism := ""
	switch strings.ToUpper(req.Mechanism) {
	case mechanismOAuthBearer, mechanismPlain:
		mechanism = strings.ToUpper(req.Mechanism)
	default:
		resp.ErrorCode = errUnsupportedSASLMechanism
	}
	ss.wmu.Lock()
	err := respond(ss.conn, h.corr, false, resp.AppendTo(nil))
	ss.wmu.Unlock()
	return mechanism, err == nil && resp.ErrorCode == 0
}

// authenticateOnce checks a SaslAuthenticate request.
func (ss *session) authenticateOnce(h header, mechanism string) (principal, *kmsg.SASLAuthenticateResponse, error) {
	req := kmsg.NewPtrSASLAuthenticateRequest()
	req.Version = h.version
	resp := kmsg.NewPtrSASLAuthenticateResponse()
	resp.Version = h.version
	if h.version > 2 || req.ReadFrom(h.body) != nil {
		resp.ErrorCode = errIllegalSASLState
		return principal{}, resp, errors.New("malformed SaslAuthenticate")
	}
	var p principal
	var err error
	if mechanism == "" {
		resp.ErrorCode = errIllegalSASLState
		err = errors.New("SaslAuthenticate before SaslHandshake")
	} else if p, err = ss.f.check(mechanism, req.SASLAuthBytes, ss.cluster); err != nil {
		resp.ErrorCode = errSASLAuthenticationFailed
	}
	if err != nil {
		msg := err.Error()
		if resp.ErrorCode == errSASLAuthenticationFailed {
			// Google answers every failed sign-in alike
			// (troubleshooting/troubleshoot-clusters, read 2026-12-01: a
			// malformed password, a principal without
			// managedkafka.clusters.connect, or a username that is not the
			// credential's principal); the reason is logged.
			msg = saslFailed
		}
		resp.ErrorMessage = &msg
		ss.f.logf("managedkafka: %s: %s: %v", ss.cluster, mechanism, err)
	}
	return p, resp, err
}

// saslFailed is Google's answer to a failed SASL sign-in.
const saslFailed = "Authentication failed: Invalid username or password"

func (ss *session) respond(h header, resp *kmsg.SASLAuthenticateResponse) error {
	ss.wmu.Lock()
	defer ss.wmu.Unlock()
	return respond(ss.conn, h.corr, h.version >= 2, resp.AppendTo(nil))
}

// signIn signs the connection to the broker in as email, with the SCRAM
// password the front keeps for it (made on first use). A login just made
// may not have reached every broker: the sign-in is retried, on a new
// connection, for a few seconds.
func (ss *session) signIn(addr, email string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		var pass string
		pass, err = ss.f.srv.login(ctx, ss.cluster, email)
		if err != nil {
			return err
		}
		if attempt > 0 {
			// SASL failure closes the broker's side: dial again.
			_ = ss.up.Close()
			up, derr := net.DialTimeout("tcp", addr, 10*time.Second)
			if derr != nil {
				return derr
			}
			ss.up, ss.upIn = up, bufio.NewReader(up)
		}
		if err = scramSignIn(ctx, ss.up, ss.upIn, addr, email, pass); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(200*(attempt+1)) * time.Millisecond):
		}
	}
	return err
}

// The front's own requests to the broker use correlation IDs of their own.
const frontCorrelation = 0x46524e54

// scramSignIn runs a SCRAM-SHA-512 exchange on up: SaslHandshake v1, then
// SaslAuthenticate v1 until the server's final message checks.
func scramSignIn(ctx context.Context, up net.Conn, upIn *bufio.Reader, addr, user, pass string) error {
	_ = up.SetDeadline(time.Now().Add(15 * time.Second))
	defer up.SetDeadline(time.Time{})
	send := func(key, version int16, body []byte) ([]byte, error) {
		b := binary.BigEndian.AppendUint16(nil, uint16(key))
		b = binary.BigEndian.AppendUint16(b, uint16(version))
		b = binary.BigEndian.AppendUint32(b, frontCorrelation)
		b = binary.BigEndian.AppendUint16(b, uint16(len("cloudburrow-front")))
		b = append(b, "cloudburrow-front"...)
		if err := writeFrame(up, append(b, body...)); err != nil {
			return nil, err
		}
		resp, err := readFrame(upIn, 1<<20)
		if err != nil {
			return nil, err
		}
		if len(resp) < 4 {
			return nil, errors.New("short response")
		}
		return resp[4:], nil
	}
	hs := kmsg.NewPtrSASLHandshakeRequest()
	hs.Version = 1
	hs.Mechanism = "SCRAM-SHA-512"
	rb, err := send(17, 1, hs.AppendTo(nil))
	if err != nil {
		return err
	}
	hr := kmsg.NewPtrSASLHandshakeResponse()
	hr.Version = 1
	if err := hr.ReadFrom(rb); err != nil {
		return err
	}
	if hr.ErrorCode != 0 {
		return fmt.Errorf("SaslHandshake: error %d", hr.ErrorCode)
	}
	sess, msg, err := scram.Auth{User: user, Pass: pass}.AsSha512Mechanism().Authenticate(ctx, addr)
	if err != nil {
		return err
	}
	for {
		ar := kmsg.NewPtrSASLAuthenticateRequest()
		ar.Version = 1
		ar.SASLAuthBytes = msg
		rb, err := send(36, 1, ar.AppendTo(nil))
		if err != nil {
			return err
		}
		resp := kmsg.NewPtrSASLAuthenticateResponse()
		resp.Version = 1
		if err := resp.ReadFrom(rb); err != nil {
			return err
		}
		if resp.ErrorCode != 0 {
			m := ""
			if resp.ErrorMessage != nil {
				m = *resp.ErrorMessage
			}
			return fmt.Errorf("SaslAuthenticate: error %d: %s", resp.ErrorCode, m)
		}
		done, next, err := sess.Challenge(resp.SASLAuthBytes)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		msg = next
	}
}

// login is the SCRAM password the front signs email in to cluster's
// brokers with, made (and given to the brokers) on its first use.
func (s *Server) login(ctx context.Context, cluster, email string) (string, error) {
	s.mu.Lock()
	if p, ok := s.logins[cluster][email]; ok {
		s.mu.Unlock()
		return p, nil
	}
	s.mu.Unlock()
	a, err := s.adminOf(cluster)
	if err != nil {
		return "", err
	}
	pass := newSecret()
	if err := a.upsertSCRAM(ctx, email, pass); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logins[cluster] == nil {
		s.logins[cluster] = map[string]string{}
	}
	if p, ok := s.logins[cluster][email]; ok {
		// Another connection made one meanwhile; keep the one the brokers
		// have last, which is ours.
		_ = p
	}
	s.logins[cluster][email] = pass
	return pass, nil
}

// forgetLogins drops a cluster's SCRAM passwords (its brokers are gone).
func (s *Server) forgetLoginsLocked(cluster string) { delete(s.logins, cluster) }

// check authenticates one SASL exchange and answers the principal. The
// client is told only Google's "Authentication failed: Invalid username or
// password" (troubleshoot-clusters documents it for every cause); the
// reasons here are the CLI's log's.
func (f *Front) check(mechanism string, auth []byte, cluster string) (principal, error) {
	var user, token string
	switch mechanism {
	case mechanismPlain:
		parts := strings.Split(string(auth), "\x00")
		if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
			return principal{}, errors.New("Authentication failed: Invalid username or password")
		}
		user, token = parts[1], parts[2]
		if key, ok := keyJSON(token); ok {
			if f.opts.AuthorizeKey == nil {
				return principal{}, errors.New("Authentication failed: this instance checks no service account keys")
			}
			email, err := f.opts.AuthorizeKey(context.Background(), cluster, key)
			if err != nil {
				return principal{}, fmt.Errorf("Authentication failed: %v", err)
			}
			if !strings.EqualFold(email, user) {
				return principal{}, fmt.Errorf("Authentication failed: the username %q is not the service account whose key is the password", user)
			}
			return principal{email: email}, nil
		}
	case mechanismOAuthBearer:
		tok, err := bearerOf(auth)
		if err != nil {
			return principal{}, fmt.Errorf("Authentication failed: %v", err)
		}
		user, token, err = googleToken(tok)
		if err != nil {
			return principal{}, fmt.Errorf("Authentication failed: %v", err)
		}
	default:
		return principal{}, errors.New("Authentication failed: no SASL mechanism")
	}
	if f.opts.Authorize == nil {
		return principal{}, errors.New("Authentication failed: this instance checks no credentials")
	}
	email, expires, err := f.opts.Authorize(context.Background(), cluster, token)
	if err != nil {
		return principal{}, fmt.Errorf("Authentication failed: %v", err)
	}
	if !strings.EqualFold(email, user) {
		return principal{}, fmt.Errorf("Authentication failed: the username %q is not the principal of the access token", user)
	}
	return principal{email: email, expires: expires}, nil
}

// keyJSON is a PLAIN password's service account key: base64 of its JSON
// ("base64 -w 0 < my_service_account_key.json").
func keyJSON(p string) ([]byte, bool) {
	b, err := base64.StdEncoding.DecodeString(p)
	if err != nil {
		if b, err = base64.RawStdEncoding.DecodeString(p); err != nil {
			return nil, false
		}
	}
	if !strings.Contains(string(b), `"service_account"`) {
		return nil, false
	}
	return b, true
}
