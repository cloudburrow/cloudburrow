package mysqlvector

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
)

// The vector front (#2545): Cloud SQL for MySQL's vector syntax
// (VECTOR(n) USING VARBINARY, CREATE VECTOR INDEX, approx_distance's
// search, the information_schema.innodb_vector_indexes* names) and the DDL
// a table with a vector index refuses (#2464) are the server's on Cloud
// SQL, on every connection to it (docs.cloud.google.com/sql/docs/mysql/work-with-vectors,
// create-manage-vector-indexes and vector-search, read 2026-12-07: none of
// them names a client, a connection path or a protocol feature they need).
// Stock mysqld parses none of it, so the front, a process in the server's
// pod (`cloudburrow-storage mysql-vector-front`), serves the server's port:
// the instance's Service targets it, so every path to the server, the
// connectors and the Auth Proxy (through the connector listener), Cloud
// SQL Studio and CloudBurrow's own calls (through the CLI's tunnel), a
// direct connection to the public IP (the tunnel's gate), the private IP,
// Private Service Connect and the console's terminal (pods and VMs on the
// cluster's network), comes through it. It relays each session to mysqld:
// TLS when the client asks for it, the authentication exchange as it is,
// then the command phase, with the compressed protocol taken off and put
// back on (compress.go), the statements rewritten and checked
// (vectorwire.go), and the MUTATIONS triggers made to follow the indexes
// (#2470, #2475, #2506) through a management connection of its own.

// Front serves the vector front in front of a MySQL server.
type Front struct {
	// Upstream is the server's address on the pod's loopback; PodUpstream,
	// when set, is the one a connection from outside the pod is made to,
	// so the server sees it come from the pod's address, as it did through
	// the Service, and not from localhost (whose accounts are the managed
	// service's own).
	Upstream, PodUpstream string
	// TLS serves a client that asks for it.
	TLS *tls.Config
	// Meta is the server's vector index metadata; nil checks and syncs
	// nothing.
	Meta Meta
	// Logf, when set, logs a connection's failure.
	Logf func(format string, args ...any)
	// MySQL97 is a MySQL 9.7 server's vector syntax (#3027); NoVector a
	// server with cloudsql_vector off, whose statements are rewritten
	// only as 9.7's columns are (none before 9.7).
	MySQL97, NoVector bool
	// SkipCharsetHandshake is skip_character_set_client_handshake on a
	// server whose mysqld has no such option, MySQL 8.4 or 9.7 (#3027):
	// each session gets the server's character sets (skipHandshakeSQL).
	SkipCharsetHandshake bool
}

// Meta is what the front asks of the server's vector index metadata and
// changes in it, on a connection of its own.
type Meta interface {
	// HasIndexNamed reports whether a table of the name has a vector index
	// (schema "": in any schema).
	HasIndexNamed(ctx context.Context, schema, tbl string) (bool, error)
	// HasVectorColumnNamed reports whether a table of the name has a
	// vector embedding column (schema "": in any schema), #2716.
	HasVectorColumnNamed(ctx context.Context, schema, tbl string) (bool, error)
	// EnsureTriggers makes the MUTATIONS triggers follow the indexes.
	EnsureTriggers(ctx context.Context) error
	// DropTriggersFor drops the triggers of the tables rename q names.
	DropTriggersFor(ctx context.Context, q string) error
}

// NearestMeta is what NEAREST..TO (#2666) reads of the server's metadata,
// when Meta has it.
type NearestMeta interface {
	// NearestIndex is the distance measure and num_neighbors of the vector
	// index of table db.tbl; found is false when it has none.
	NearestIndex(ctx context.Context, db, tbl string) (measure string, neighbors int, found bool, err error)
	// TablesWithColumn is which of tables have a column named col.
	TablesWithColumn(ctx context.Context, tables []vecTable, col string) ([]vecTable, error)
}

// metaTimeout bounds each of the front's management calls.
const metaTimeout = 15 * time.Second

// ErrUsage is a command line Run refused.
var ErrUsage = errors.New("usage")

// Run is `cloudburrow-storage mysql-vector-front`. The management account
// is CLOUDSQL_ADMIN_USER with CLOUDSQL_ADMIN_PASSWORD, or root with
// MYSQL_ROOT_PASSWORD on a server that has no such account yet.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mysql-vector-front", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "", "address the front serves the MySQL protocol on")
	upstream := fs.String("upstream", "", "the address on the pod's loopback sessions are relayed to")
	server := fs.String("server", "", "the server's own address on the pod's loopback, for the management connection")
	mysql97 := fs.Bool("mysql97", false, "the server is MySQL 9.7: its VECTOR columns are MySQL's own (#3027)")
	vector := fs.String("cloudsql-vector", "on", "the instance's cloudsql_vector flag: off rewrites no vector index, ANN search or view")
	skipHandshake := fs.Bool("skip-character-set-client-handshake", false, "give each session the server's character sets, as mysqld's option of that name did")
	if err := fs.Parse(args); err != nil {
		return ErrUsage
	}
	if fs.NArg() > 0 || *listen == "" || *upstream == "" || *server == "" || (*vector != "on" && *vector != "off") {
		fmt.Fprintln(stderr, "mysql-vector-front: --listen, --upstream and --server are required")
		return ErrUsage
	}
	cert, err := selfSigned()
	if err != nil {
		return err
	}
	meta := &dbMeta{addr: *server, user: os.Getenv("CLOUDSQL_ADMIN_USER"), password: os.Getenv("CLOUDSQL_ADMIN_PASSWORD"),
		rootPassword: os.Getenv("MYSQL_ROOT_PASSWORD")}
	defer meta.close()
	logf := func(format string, a ...any) { fmt.Fprintf(stderr, "mysql-vector-front: "+format+"\n", a...) }
	f := &Front{Upstream: *upstream, PodUpstream: podAddr(*upstream), Meta: meta, Logf: logf,
		TLS:     &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		MySQL97: *mysql97, NoVector: *vector == "off", SkipCharsetHandshake: *skipHandshake}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	fmt.Fprintf(stdout, "mysql-vector-front: on %s for %s\n", ln.Addr(), *upstream)
	err = f.Serve(ln)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// podAddr is upstream at the pod's own address, or "" when the host name
// does not resolve to one.
func podAddr(upstream string) string {
	_, port, err := net.SplitHostPort(upstream)
	if err != nil {
		return ""
	}
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return ""
	}
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil && !v4.IsLoopback() {
			return net.JoinHostPort(v4.String(), port)
		}
	}
	return ""
}

// selfSigned is a certificate made now, as mysqld makes its own when it
// is given none.
func selfSigned() (tls.Certificate, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:   pkix.Name{CommonName: "MySQL_Server_Auto_Generated_Server_Certificate"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}, nil
}

// Serve serves ln until it is closed.
func (f *Front) Serve(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			if err := f.serve(c); err != nil && f.Logf != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				f.Logf("%s: %v", c.RemoteAddr(), err)
			}
		}()
	}
}

// conn is one side of a session: a connection read through a buffer.
type conn struct {
	net.Conn
	r *bufio.Reader
}

func newConn(c net.Conn) *conn { return &conn{Conn: c, r: bufio.NewReaderSize(c, 32<<10)} }

func (c *conn) Read(p []byte) (int, error) { return c.r.Read(p) }

// packet is one logical packet: its frames' bytes as read (headers
// included), and its payload joined.
type packet struct {
	raw     []byte
	payload []byte
}

// readPacket reads one logical packet.
func (c *conn) readPacket() (*packet, error) {
	p := &packet{}
	for {
		var h [4]byte
		if _, err := io.ReadFull(c.r, h[:]); err != nil {
			return nil, err
		}
		n := int(h[0]) | int(h[1])<<8 | int(h[2])<<16
		buf := make([]byte, 4+n)
		copy(buf, h[:])
		if _, err := io.ReadFull(c.r, buf[4:]); err != nil {
			return nil, err
		}
		p.raw = append(p.raw, buf...)
		p.payload = append(p.payload, buf[4:]...)
		if n < myMaxPayload {
			return p, nil
		}
	}
}

// Capability flags the front reads
// (https://dev.mysql.com/doc/dev/mysql-server/latest/group__group__cs__capabilities__flags.html).
const (
	capProtocol41 = 1 << 9
	capSSL        = 1 << 11
)

func (f *Front) serve(raw net.Conn) error {
	defer raw.Close()
	up := f.Upstream
	if f.PodUpstream != "" {
		if a, ok := raw.RemoteAddr().(*net.TCPAddr); ok && !a.IP.IsLoopback() {
			up = f.PodUpstream
		}
	}
	srv, err := net.DialTimeout("tcp", up, 10*time.Second)
	if err != nil {
		return fmt.Errorf("the server: %w", err)
	}
	defer srv.Close()
	client, server := newConn(raw), newConn(srv)
	caps, db, ok, err := f.connect(&client, &server)
	if err != nil || !ok {
		return err
	}
	return f.commands(client, server, caps, db)
}

// connect is the connection phase: the server's greeting, TLS when the
// client asks for it, and the authentication exchange, relayed. It
// answers the session's capabilities (the client's that the server
// offered), the database it connects with, and ok once the server has
// signed the client in.
func (f *Front) connect(client, server **conn) (uint32, string, bool, error) {
	caps, resp, ok, err := f.connectResp(client, server)
	return caps, handshakeDB(resp), ok, err
}

// connectResp is connect, with the client's handshake response.
func (f *Front) connectResp(client, server **conn) (uint32, []byte, bool, error) {
	g, err := (*server).readPacket()
	if err != nil {
		return 0, nil, false, err
	}
	if _, err := (*client).Write(g.raw); err != nil {
		return 0, nil, false, err
	}
	if len(g.payload) > 0 && g.payload[0] == 0xff {
		return 0, nil, false, nil
	}
	serverCaps, err := greetingCaps(g.payload)
	if err != nil {
		return 0, nil, false, err
	}
	resp, err := (*client).readPacket()
	if err != nil {
		return 0, nil, false, err
	}
	if len(resp.payload) < 4 {
		return 0, nil, false, errors.New("a handshake response too short")
	}
	caps := binary.LittleEndian.Uint32(resp.payload)
	if caps&capProtocol41 == 0 {
		return 0, nil, false, errors.New("a client of the protocol before 4.1")
	}
	if caps&capSSL != 0 && len(resp.payload) == 32 {
		// An SSLRequest: TLS on both sides.
		if f.TLS == nil {
			return 0, nil, false, errors.New("TLS asked for, and the front has no certificate")
		}
		if _, err := (*server).Write(resp.raw); err != nil {
			return 0, nil, false, err
		}
		tc := tls.Client(*server, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}) //nolint:gosec // the pod's own server, over its loopback.
		if err := tc.Handshake(); err != nil {
			return 0, nil, false, fmt.Errorf("TLS to the server: %w", err)
		}
		*server = newConn(tc)
		// The client's conn, not its socket: its buffer may hold the
		// ClientHello, sent right after the SSLRequest.
		ts := tls.Server(*client, f.TLS)
		if err := ts.Handshake(); err != nil {
			return 0, nil, false, fmt.Errorf("TLS with the client: %w", err)
		}
		*client = newConn(ts)
		if resp, err = (*client).readPacket(); err != nil {
			return 0, nil, false, err
		}
		if len(resp.payload) >= 4 {
			caps = binary.LittleEndian.Uint32(resp.payload)
		}
	}
	if _, err := (*server).Write(resp.raw); err != nil {
		return 0, nil, false, err
	}
	ok, err := relayAuth(*client, *server)
	return caps & serverCaps, resp.payload, ok, err
}

// greetingCaps reads the capabilities of a server's greeting (protocol
// version 10).
func greetingCaps(p []byte) (uint32, error) {
	if len(p) < 1 || p[0] != 10 {
		return 0, fmt.Errorf("a greeting of protocol %v", p[:min(1, len(p))])
	}
	i := 1
	for i < len(p) && p[i] != 0 {
		i++
	}
	i++         // the version's NUL
	i += 4 + 9  // connection id, auth data part 1 and its filler
	lo := i     // capabilities, lower two bytes
	hi := i + 5 // after them, the character set and the status flags
	if hi+2 > len(p) {
		return 0, errors.New("a greeting too short")
	}
	return uint32(binary.LittleEndian.Uint16(p[lo:])) | uint32(binary.LittleEndian.Uint16(p[hi:]))<<16, nil
}

// relayAuth relays the authentication exchange until the server's OK
// (true) or ERR (false).
func relayAuth(client, server *conn) (bool, error) {
	for {
		p, err := server.readPacket()
		if err != nil {
			return false, err
		}
		if _, err := client.Write(p.raw); err != nil {
			return false, err
		}
		if len(p.payload) == 0 {
			return false, errors.New("an empty packet in the authentication exchange")
		}
		switch p.payload[0] {
		case 0x00:
			return true, nil
		case 0xff:
			return false, nil
		case 0x01:
			if len(p.payload) == 2 && p.payload[1] == 0x03 {
				// caching_sha2_password's fast authentication: its OK follows.
				continue
			}
		}
		c, err := client.readPacket()
		if err != nil {
			return false, err
		}
		if _, err := server.Write(c.raw); err != nil {
			return false, err
		}
	}
}

// commands relays the command phase both ways, through the rewrite.
func (f *Front) commands(client, server *conn, caps uint32, db string) error {
	var cr, sr io.Reader = client, server
	var cw, sw io.Writer = client, server
	if caps&(capCompress|capZstd) != 0 {
		zstdAlgo := caps&capCompress == 0
		cs, err := newCompSide(client.r, client.Conn, zstdAlgo, false)
		if err != nil {
			return err
		}
		defer cs.close()
		ss, err := newCompSide(server.r, server.Conn, zstdAlgo, true)
		if err != nil {
			return err
		}
		defer ss.close()
		cr, cw, sr, sw = cs, cs, ss, ss
	} else {
		// Both copies write to the client: a refusal, and the replies.
		cw = &lockedWriter{w: client}
	}
	h := f.hooks()
	h.session = &sessionDB{db: db}
	plain := caps &^ (capCompress | capZstd)
	if f.SkipCharsetHandshake {
		if err := skipHandshake(sw, sr, plain); err != nil {
			return err
		}
		lw := &lockedWriter{w: sw}
		sw = lw
		h.skipHandshake, h.up = skipHandshakeCommand(plain), lw
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = copyReplies(cw, sr, plain, h)
		_ = client.Close()
	}()
	err := copyCommands(sw, cr, cw, plain, h)
	_ = server.Close()
	_ = client.Close()
	wg.Wait()
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// hooks are one session's: its prepared statements, and the front's
// metadata calls.
func (f *Front) hooks() *hooks {
	h := &hooks{armed: new(atomic.Bool), always: new(atomic.Bool), stmts: newPreparedArms(), v97: f.MySQL97, noVector: f.NoVector}
	if f.Meta == nil || f.NoVector {
		return h
	}
	call := func(what string, fn func(context.Context) error) {
		ctx, cancel := context.WithTimeout(context.Background(), metaTimeout)
		defer cancel()
		if err := fn(ctx); err != nil && f.Logf != nil {
			f.Logf("%s: %v", what, err)
		}
	}
	h.has = func(db, tbl string) bool {
		var ok bool
		call("the vector indexes of "+tbl, func(ctx context.Context) error {
			var err error
			ok, err = f.Meta.HasIndexNamed(ctx, db, tbl)
			return err
		})
		return ok
	}
	if !f.MySQL97 {
		// 9.7's vector columns have no COMMENT or CONSTRAINT to keep (#3027).
		h.vecCol = func(db, tbl string) bool {
			var ok bool
			call("the vector columns of "+tbl, func(ctx context.Context) error {
				var err error
				ok, err = f.Meta.HasVectorColumnNamed(ctx, db, tbl)
				return err
			})
			return ok
		}
	}
	if nm, ok := f.Meta.(NearestMeta); ok {
		h.nearest = func(db, tbl string) nearestInfo {
			info := nearestDefault
			call("the vector index of "+tbl, func(ctx context.Context) error {
				m, n, found, err := nm.NearestIndex(ctx, db, tbl)
				if err == nil && found {
					info = nearestInfo{Measure: m, Neighbors: n}
				}
				return err
			})
			return info
		}
		h.withColumn = func(tables []vecTable, col string) []vecTable {
			var has []vecTable
			call("the tables with column "+col, func(ctx context.Context) error {
				var err error
				has, err = nm.TablesWithColumn(ctx, tables, col)
				return err
			})
			return has
		}
	}
	h.onIndex = func() { call("the MUTATIONS triggers", f.Meta.EnsureTriggers) }
	h.beforeRename = func(q string) {
		call("the MUTATIONS triggers of a rename", func(ctx context.Context) error { return f.Meta.DropTriggersFor(ctx, q) })
	}
	return h
}

// lockedWriter serialises writes from the two copies.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// dbMeta is Meta on a management connection to the server: its management
// account, or root on a server made before it had one.
type dbMeta struct {
	addr, user, password, rootPassword string

	mu sync.Mutex
	db *sql.DB
}

func (m *dbMeta) open(user, password string) (*sql.DB, error) {
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = user, password, "tcp", m.addr
	cfg.AllowNativePasswords = true
	cfg.Timeout = 10 * time.Second
	c, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(4)
	db.SetConnMaxIdleTime(time.Minute)
	return db, nil
}

// conn is the management connection, made at the first call.
func (m *dbMeta) conn(ctx context.Context) (*sql.DB, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db != nil {
		return m.db, nil
	}
	var last error
	for _, a := range [][2]string{{m.user, m.password}, {"root", m.rootPassword}} {
		if a[0] == "" {
			continue
		}
		db, err := m.open(a[0], a[1])
		if err == nil {
			if err = db.PingContext(ctx); err == nil {
				m.db = db
				return db, nil
			}
			_ = db.Close()
		}
		last = err
	}
	if last == nil {
		last = errors.New("no management account")
	}
	return nil, last
}

func (m *dbMeta) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db != nil {
		_ = m.db.Close()
	}
}

func (m *dbMeta) HasIndexNamed(ctx context.Context, schema, tbl string) (bool, error) {
	db, err := m.conn(ctx)
	if err != nil {
		return false, err
	}
	return HasIndexNamed(ctx, db, schema, tbl)
}

func (m *dbMeta) HasVectorColumnNamed(ctx context.Context, schema, tbl string) (bool, error) {
	db, err := m.conn(ctx)
	if err != nil {
		return false, err
	}
	return HasVectorColumnNamed(ctx, db, schema, tbl)
}

func (m *dbMeta) NearestIndex(ctx context.Context, schema, tbl string) (string, int, bool, error) {
	db, err := m.conn(ctx)
	if err != nil {
		return "", 0, false, err
	}
	return NearestIndex(ctx, db, schema, tbl)
}

func (m *dbMeta) TablesWithColumn(ctx context.Context, tables []vecTable, col string) ([]vecTable, error) {
	db, err := m.conn(ctx)
	if err != nil {
		return nil, err
	}
	return TablesWithColumn(ctx, db, tables, col)
}

func (m *dbMeta) EnsureTriggers(ctx context.Context) error {
	db, err := m.conn(ctx)
	if err != nil {
		return err
	}
	return EnsureTriggers(ctx, db)
}

func (m *dbMeta) DropTriggersFor(ctx context.Context, q string) error {
	db, err := m.conn(ctx)
	if err != nil {
		return err
	}
	return DropTriggersFor(ctx, db, q)
}
