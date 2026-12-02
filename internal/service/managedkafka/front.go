package managedkafka

// The front is the clusters' client listener, as Google documents it
// (docs.cloud.google.com/managed-service-for-apache-kafka/docs/authentication-kafka,
// read 2026-12-01): "All connections must use TLS ... use
// security.protocol=SASL_SSL", with SASL OAUTHBEARER ("recommended",
// Google's GcpLoginCallbackHandler) or PLAIN ("the username is the
// principal's email ... the password is the access token"), and the
// principal holding managedkafka.clusters.connect.
//
// One port serves every cluster. A client's TLS server name says which
// cluster and broker it means: bootstrap.DOMAIN is the cluster, and
// broker-N.DOMAIN its broker N, the names the brokers advertise, with this
// port. The front answers ApiVersions through the broker, and the SASL
// handshake itself; once the client has authenticated, it carries the
// connection to the broker's client listener, unchanged, both ways.
//
// What differs from Google's (docs/managedkafka.md): the certificate is
// of the instance's own CA (CLOUDBURROW_MANAGEDKAFKA_CA_FILE), not a
// public one; the names do not resolve on the host, so a client maps them
// to the front's address; a session is not re-authenticated when its
// token expires; and PLAIN with a service account key's JSON as the
// password is not built yet.

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// SASLPort is the port Google's bootstrap address names (gcloud's
// SASL_PORT), the front's default.
const SASLPort = 9092

// Where the instance directory keeps the front's CA.
const (
	CAFile    = "managedkafka-ca.pem"
	caKeyFile = "managedkafka-ca-key.pem"
)

// Authorizer checks an access token may connect to cluster
// (managedkafka.clusters.connect) and answers the principal's email.
type Authorizer func(ctx context.Context, cluster, token string) (email string, err error)

// FrontOptions configure the front.
type FrontOptions struct {
	// Dir keeps the CA (CAFile); "" makes one in memory.
	Dir string
	// Authorize checks each client's credentials.
	Authorize Authorizer
	// Logf logs what a connection does wrong; nil logs nothing.
	Logf func(format string, args ...any)
}

// Front is the clusters' SASL_SSL listener.
type Front struct {
	ln   net.Listener
	opts FrontOptions

	ca     *x509.Certificate
	caKey  *ecdsa.PrivateKey
	caPEM  []byte
	mu     sync.Mutex
	routes map[string]route            // by server name
	certs  map[string]*tls.Certificate // by cluster domain
	conns  map[net.Conn]struct{}
	closed bool
}

type route struct {
	cluster string
	addr    string
}

// NewFront listens on addr and serves s's clusters there.
func NewFront(s *Server, addr string, opts FrontOptions) (*Front, error) {
	f := &Front{opts: opts, routes: map[string]route{}, certs: map[string]*tls.Certificate{}, conns: map[net.Conn]struct{}{}}
	if err := f.loadCA(time.Now()); err != nil {
		return nil, fmt.Errorf("the Managed Service for Apache Kafka CA: %w", err)
	}
	ln, err := portrange.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	f.ln = ln
	s.OnBrokers(f.setRoutes)
	go f.serve()
	return f, nil
}

// Addr is the bound address.
func (f *Front) Addr() string { return f.ln.Addr().String() }

// Port is the bound port, the one the brokers advertise.
func (f *Front) Port() int { return f.ln.Addr().(*net.TCPAddr).Port }

// CAPEM is the CA clients trust, PEM.
func (f *Front) CAPEM() []byte { return f.caPEM }

// Close stops listening and ends every connection.
func (f *Front) Close() error {
	f.mu.Lock()
	f.closed = true
	for c := range f.conns {
		_ = c.Close()
	}
	f.mu.Unlock()
	return f.ln.Close()
}

func (f *Front) logf(format string, args ...any) {
	if f.opts.Logf != nil {
		f.opts.Logf(format, args...)
	}
}

func (f *Front) setRoutes(name string, spec *Spec, addrs []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for host, r := range f.routes {
		if r.cluster == name {
			delete(f.routes, host)
		}
	}
	if addrs == nil {
		delete(f.certs, spec.Domain)
		return
	}
	f.routes["bootstrap."+spec.Domain] = route{name, addrs[0]}
	for i, a := range addrs {
		f.routes[spec.BrokerHost(i)] = route{name, a}
	}
}

func (f *Front) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

func (f *Front) track(c net.Conn, on bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if on {
		if f.closed {
			return false
		}
		f.conns[c] = struct{}{}
		return true
	}
	delete(f.conns, c)
	return true
}

// handle serves one client connection: TLS, the SASL handshake, then the
// broker.
func (f *Front) handle(raw net.Conn) {
	if !f.track(raw, true) {
		_ = raw.Close()
		return
	}
	defer f.track(raw, false)
	defer raw.Close()
	conn := tls.Server(raw, &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: f.certificate})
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
	up, err := net.DialTimeout("tcp", rt.addr, 10*time.Second)
	if err != nil {
		f.logf("managedkafka: %s: broker %s: %v", rt.cluster, rt.addr, err)
		return
	}
	defer up.Close()
	in := bufio.NewReader(conn)
	if !f.authenticate(conn, in, up, rt.cluster) {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, in); _ = up.(*net.TCPConn).CloseWrite(); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, up); _ = conn.CloseWrite(); done <- struct{}{} }()
	<-done
	<-done
}

// maxPreAuthFrame bounds a request before authentication, as Kafka's
// sasl.server.max.receive.size (512 KiB) does.
const maxPreAuthFrame = 512 << 10

func readFrame(r io.Reader, limit int) ([]byte, error) {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return nil, err
	}
	size := int(int32(binary.BigEndian.Uint32(n[:])))
	if size < 0 || size > limit {
		return nil, fmt.Errorf("a request of %d bytes before authentication", size)
	}
	b := make([]byte, size)
	_, err := io.ReadFull(r, b)
	return b, err
}

func writeFrame(w io.Writer, b []byte) error {
	out := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(b)), uint32(len(b)))
	_, err := w.Write(append(out, b...))
	return err
}

// header is a request's header.
type header struct {
	key, version int16
	corr         int32
	body         []byte
}

func parseHeader(b []byte, flexible func(key, version int16) bool) (header, error) {
	if len(b) < 10 {
		return header{}, errors.New("short request header")
	}
	h := header{key: int16(binary.BigEndian.Uint16(b)), version: int16(binary.BigEndian.Uint16(b[2:])), corr: int32(binary.BigEndian.Uint32(b[4:]))}
	n := int(int16(binary.BigEndian.Uint16(b[8:])))
	rest := b[10:]
	if n > 0 {
		if n > len(rest) {
			return header{}, errors.New("short client id")
		}
		rest = rest[n:]
	}
	if flexible(h.key, h.version) {
		count, k := binary.Uvarint(rest)
		if k <= 0 {
			return header{}, errors.New("bad tagged fields")
		}
		rest = rest[k:]
		for i := uint64(0); i < count; i++ {
			_, k := binary.Uvarint(rest)
			if k <= 0 {
				return header{}, errors.New("bad tagged field")
			}
			rest = rest[k:]
			size, k := binary.Uvarint(rest)
			if k <= 0 || int(size) > len(rest[k:]) {
				return header{}, errors.New("bad tagged field")
			}
			rest = rest[k+int(size):]
		}
	}
	h.body = rest
	return h, nil
}

func requestFlexible(key, version int16) bool {
	switch key {
	case 36: // SaslAuthenticate
		return version >= 2
	default: // SaslHandshake is never flexible.
		return false
	}
}

// respond writes a response: the correlation id, the header's tagged
// fields when flexible, and body.
func respond(w io.Writer, corr int32, flexible bool, body []byte) error {
	b := binary.BigEndian.AppendUint32(nil, uint32(corr))
	if flexible {
		b = append(b, 0)
	}
	return writeFrame(w, append(b, body...))
}

// SASL error codes.
const (
	errIllegalSASLState         = 34
	errUnsupportedSASLMechanism = 33
	errSASLAuthenticationFailed = 58
	errUnsupportedVersion       = 35
	mechanismOAuthBearer        = "OAUTHBEARER"
	mechanismPlain              = "PLAIN"
)

// authenticate runs the connection's requests until it has authenticated
// (true) or failed (false). ApiVersions goes to the broker.
func (f *Front) authenticate(conn net.Conn, in *bufio.Reader, up net.Conn, cluster string) bool {
	mechanism := ""
	for {
		frame, err := readFrame(in, maxPreAuthFrame)
		if err != nil {
			return false
		}
		h, err := parseHeader(frame, requestFlexible)
		if err != nil {
			return false
		}
		switch h.key {
		case 18: // ApiVersions, before and between the SASL requests.
			if writeFrame(up, frame) != nil {
				return false
			}
			resp, err := readFrame(up, 1<<20)
			if err != nil || writeFrame(conn, resp) != nil {
				return false
			}
		case 17: // SaslHandshake
			req := kmsg.NewPtrSASLHandshakeRequest()
			req.Version = h.version
			if h.version > 1 || req.ReadFrom(h.body) != nil {
				return false
			}
			resp := kmsg.NewPtrSASLHandshakeResponse()
			resp.Version = h.version
			resp.SupportedMechanisms = []string{mechanismOAuthBearer, mechanismPlain}
			switch strings.ToUpper(req.Mechanism) {
			case mechanismOAuthBearer, mechanismPlain:
				mechanism = strings.ToUpper(req.Mechanism)
			default:
				resp.ErrorCode = errUnsupportedSASLMechanism
			}
			if respond(conn, h.corr, false, resp.AppendTo(nil)) != nil || resp.ErrorCode != 0 {
				return false
			}
			if h.version == 0 {
				// SaslHandshake v0: the token follows as a bare frame, and
				// the answer is a bare frame, empty on success.
				tok, err := readFrame(in, maxPreAuthFrame)
				if err != nil {
					return false
				}
				if _, err := f.check(mechanism, tok, cluster); err != nil {
					f.logf("managedkafka: %s: %s: %v", cluster, mechanism, err)
					return false
				}
				return writeFrame(conn, nil) == nil
			}
		case 36: // SaslAuthenticate
			req := kmsg.NewPtrSASLAuthenticateRequest()
			req.Version = h.version
			flexible := h.version >= 2
			if h.version > 2 || req.ReadFrom(h.body) != nil {
				return false
			}
			resp := kmsg.NewPtrSASLAuthenticateResponse()
			resp.Version = h.version
			var authErr error
			if mechanism == "" {
				resp.ErrorCode = errIllegalSASLState
				authErr = errors.New("SaslAuthenticate before SaslHandshake")
			} else if _, authErr = f.check(mechanism, req.SASLAuthBytes, cluster); authErr != nil {
				resp.ErrorCode = errSASLAuthenticationFailed
			}
			if authErr != nil {
				msg := authErr.Error()
				resp.ErrorMessage = &msg
				f.logf("managedkafka: %s: %s: %v", cluster, mechanism, authErr)
			}
			if respond(conn, h.corr, flexible, resp.AppendTo(nil)) != nil {
				return false
			}
			return authErr == nil
		default:
			// Anything else before authentication: the broker of a SASL
			// listener closes the connection.
			return false
		}
	}
}

// check authenticates one SASL exchange and answers the principal.
// UNVERIFIED wording of the failures: Google publishes none. Docs
// re-read 2026-12-01, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/authentication-kafka.
func (f *Front) check(mechanism string, auth []byte, cluster string) (string, error) {
	var user, token string
	switch mechanism {
	case mechanismPlain:
		parts := strings.Split(string(auth), "\x00")
		if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
			return "", errors.New("Authentication failed: malformed PLAIN credentials")
		}
		user, token = parts[1], parts[2]
		if keyJSON(token) {
			return "", errors.New("Authentication failed: a service account key as the PLAIN password is not built yet in CloudBurrow (#2358); use an access token")
		}
	case mechanismOAuthBearer:
		tok, err := bearerOf(auth)
		if err != nil {
			return "", fmt.Errorf("Authentication failed: %v", err)
		}
		user, token, err = googleToken(tok)
		if err != nil {
			return "", fmt.Errorf("Authentication failed: %v", err)
		}
	default:
		return "", errors.New("Authentication failed: no SASL mechanism")
	}
	if f.opts.Authorize == nil {
		return "", errors.New("Authentication failed: this instance checks no credentials")
	}
	email, err := f.opts.Authorize(context.Background(), cluster, token)
	if err != nil {
		return "", fmt.Errorf("Authentication failed: %v", err)
	}
	if !strings.EqualFold(email, user) {
		return "", fmt.Errorf("Authentication failed: the username %q is not the principal of the access token", user)
	}
	return email, nil
}

// keyJSON is whether a PLAIN password is a base64 service account key.
func keyJSON(p string) bool {
	b, err := base64.StdEncoding.DecodeString(p)
	if err != nil {
		return false
	}
	var k struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(b, &k) == nil && k.Type == "service_account"
}

// bearerOf is the token of an OAUTHBEARER client's first message (RFC
// 7628): "n,,\x01auth=Bearer TOKEN\x01...\x01\x01".
func bearerOf(msg []byte) (string, error) {
	gs2, rest, ok := strings.Cut(string(msg), "\x01")
	if !ok || !strings.HasPrefix(gs2, "n,") && !strings.HasPrefix(gs2, "y,") {
		return "", errors.New("malformed OAUTHBEARER message")
	}
	for _, kv := range strings.Split(rest, "\x01") {
		if v, ok := strings.CutPrefix(kv, "auth="); ok {
			scheme, tok, ok := strings.Cut(v, " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") || tok == "" {
				return "", errors.New("malformed OAUTHBEARER auth value")
			}
			return tok, nil
		}
	}
	return "", errors.New("no auth in the OAUTHBEARER message")
}

// googleToken reads the token Google's GcpLoginCallbackHandler and local
// auth server make: base64url(header).base64url(claims).base64url(access
// token), the header {"typ":"JWT","alg":"GOOG_OAUTH2_TOKEN"} and the
// claims' sub the principal's email.
func googleToken(tok string) (sub, access string, err error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", "", errors.New("the OAUTHBEARER token is not Google's three-part token")
	}
	dec := func(s string) ([]byte, error) {
		return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	}
	hb, err := dec(parts[0])
	if err != nil {
		return "", "", errors.New("the OAUTHBEARER token's header is not base64url")
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(hb, &hdr) != nil || hdr.Alg != "GOOG_OAUTH2_TOKEN" {
		return "", "", errors.New(`the OAUTHBEARER token's header is not {"typ":"JWT","alg":"GOOG_OAUTH2_TOKEN"}`)
	}
	cb, err := dec(parts[1])
	if err != nil {
		return "", "", errors.New("the OAUTHBEARER token's claims are not base64url")
	}
	var claims struct {
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(cb, &claims) != nil || claims.Sub == "" {
		return "", "", errors.New("the OAUTHBEARER token's claims name no sub")
	}
	ab, err := dec(parts[2])
	if err != nil || len(ab) == 0 {
		return "", "", errors.New("the OAUTHBEARER token carries no access token")
	}
	return claims.Sub, string(ab), nil
}

// certificate is the certificate of the cluster a client names.
func (f *Front) certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	name := strings.ToLower(hello.ServerName)
	f.mu.Lock()
	_, ok := f.routes[name]
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no Managed Service for Apache Kafka cluster is %q", hello.ServerName)
	}
	_, domain, _ := strings.Cut(name, ".")
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.certs[domain]; c != nil && time.Until(c.Leaf.NotAfter) > 24*time.Hour {
		return c, nil
	}
	c, err := f.issue(domain, time.Now())
	if err != nil {
		return nil, err
	}
	f.certs[domain] = c
	return c, nil
}

// issue makes a cluster's server certificate: *.DOMAIN, which is
// bootstrap.DOMAIN and every broker-N.DOMAIN.
func (f *Front) issue(domain string, now time.Time) (*tls.Certificate, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{Organization: []string{"CloudBurrow"}, CommonName: "*." + domain},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"*." + domain},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, f.ca, &k.PublicKey, f.caKey)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}, nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

// loadCA reads the CA from Dir, or makes it (and keeps it there), so a
// client's CA file stays valid across `stop` and `up`.
func (f *Front) loadCA(now time.Time) error {
	if f.opts.Dir != "" {
		cp, err1 := os.ReadFile(filepath.Join(f.opts.Dir, CAFile))
		kp, err2 := os.ReadFile(filepath.Join(f.opts.Dir, caKeyFile))
		if err1 == nil && err2 == nil {
			cb, _ := pem.Decode(cp)
			kb, _ := pem.Decode(kp)
			if cb == nil || kb == nil {
				return fmt.Errorf("%s or %s holds no PEM (delete both to make a new CA)", CAFile, caKeyFile)
			}
			ca, err := x509.ParseCertificate(cb.Bytes)
			if err != nil {
				return err
			}
			key, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
			if err != nil {
				return err
			}
			ek, ok := key.(*ecdsa.PrivateKey)
			if !ok {
				return fmt.Errorf("%s is not an ECDSA key", caKeyFile)
			}
			f.ca, f.caKey, f.caPEM = ca, ek, cp
			return nil
		}
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{Organization: []string{"CloudBurrow"}, CommonName: "CloudBurrow Managed Service for Apache Kafka CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return err
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return err
	}
	f.ca, f.caKey = ca, k
	f.caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if f.opts.Dir == "" {
		return nil
	}
	if err := os.MkdirAll(f.opts.Dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(f.opts.Dir, caKeyFile), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(f.opts.Dir, CAFile), f.caPEM, 0o600)
}
