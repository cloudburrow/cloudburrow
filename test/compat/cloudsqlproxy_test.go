//go:build compat

package compat

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// EnvCloudSQLProxy names Google's Cloud SQL Auth Proxy binary, the release
// `make cloud-sql-proxy` fetches and checks against its pinned SHA-256
// (#1421).
const EnvCloudSQLProxy = "CLOUDBURROW_TEST_CLOUD_SQL_PROXY"

// cloudSQLProxyVersion is the release the Makefile pins, the one the Cloud
// Run adapter's sidecar image is.
const cloudSQLProxyVersion = "2.19.0"

// freeLocalPort is a loopback port nothing listens on now.
func freeLocalPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// syncBuffer is the proxy's output, written by its process and read by the
// test.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The Auth Proxy runs in the tools container (#2280), as gcloud and
// Terraform do (#2174): on an internal Docker network whose one route is
// the relay to the host's loopback, where the instance listens, with no
// proxy variable in its environment. Every attempt it makes to reach a
// Google host is a DNS query the sink answers with 198.18.0.1, routed
// nowhere, and a connection the sink refuses; each is logged, and fails
// the test that ran it (containedTools). TestCloudSQLAuthProxyEscapeIsCaught
// is the control: the same binary, left at Google's Admin API, is stopped
// and counted.

// cloudSQLProxyUser is the uid:gid the proxy runs as in the tools
// container: the test's own, as the tools run, never root, whose loopback
// connections init.sh keeps in the container rather than relaying.
func cloudSQLProxyUser() string {
	if os.Getuid() == 0 {
		return "65532:65532"
	}
	return fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
}

// cloudSQLProxyInContainer copies bin, the linux/amd64 release `make
// cloud-sql-proxy` fetches, into a directory the tools container mounts at
// the same path, checks there that it is the pinned release, and returns
// its path.
func cloudSQLProxyInContainer(t *testing.T, s *toolsStack, bin string) string {
	t.Helper()
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "cloud-sql-proxy")
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	v, err := exec.Command("docker", "exec", "-u", cloudSQLProxyUser(), s.container, "env", "-i", p, "--version").CombinedOutput()
	if err != nil || !strings.Contains(string(v), "version "+cloudSQLProxyVersion+"+") {
		t.Fatalf("%s --version in the tools container: %q, %v; want %s, the pinned linux/amd64 release (make -s cloud-sql-proxy)",
			bin, v, err, cloudSQLProxyVersion)
	}
	return p
}

// containerProc is a process the test started in the tools container.
type containerProc struct {
	s       *toolsStack
	cmd     *exec.Cmd
	out     *syncBuffer
	pidFile string
	done    chan error
	once    sync.Once
	stopErr error
}

// startInTools runs argv in the tools container as cloudSQLProxyUser, with
// an environment of HOME and PATH alone (env -i: no proxy variable, and
// nothing the container itself was started with), and returns once a line
// of its output contains ready. stop, which the test's cleanup also calls,
// sends it SIGTERM.
func startInTools(t *testing.T, s *toolsStack, ready string, argv ...string) *containerProc {
	t.Helper()
	p := &containerProc{s: s, out: &syncBuffer{}, pidFile: filepath.Join(t.TempDir(), "pid"), done: make(chan error, 1)}
	args := append([]string{"exec", "-u", cloudSQLProxyUser(), s.container, "env", "-i", "HOME=/tmp", "PATH=/usr/bin:/bin",
		"bash", "-c", `echo $$ > "$0" && exec "$@"`, p.pidFile}, argv...)
	p.cmd = exec.Command("docker", args...)
	pr, pw := io.Pipe()
	p.cmd.Stdout, p.cmd.Stderr = io.MultiWriter(p.out, pw), io.MultiWriter(p.out, pw)
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	up := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(pr)
		closed := false
		for sc.Scan() {
			if !closed && strings.Contains(sc.Text(), ready) {
				close(up)
				closed = true
			}
		}
	}()
	go func() { p.done <- p.cmd.Wait(); _ = pw.Close() }()
	t.Cleanup(func() {
		if err := p.stop(); err != nil {
			t.Error(err)
		}
	})
	select {
	case <-up:
	case err := <-p.done:
		p.done <- err
		t.Fatalf("%s exited (%v):\n%s", filepath.Base(argv[0]), err, lastLines(p.out.String(), 20))
	case <-time.After(time.Minute):
		t.Fatalf("%s did not become ready:\n%s", filepath.Base(argv[0]), lastLines(p.out.String(), 20))
	}
	return p
}

// pid is the process's pid in the container.
func (p *containerProc) pid() (int, error) {
	b, err := os.ReadFile(p.pidFile)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

// environ is the process's environment, as the container's kernel has it.
func (p *containerProc) environ() ([]string, error) {
	pid, err := p.pid()
	if err != nil {
		return nil, err
	}
	var stderr strings.Builder
	cmd := exec.Command("docker", "exec", "-u", cloudSQLProxyUser(), p.s.container, "cat", fmt.Sprintf("/proc/%d/environ", pid))
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("read /proc/%d/environ in the tools container: %v: %s", pid, err, strings.TrimSpace(stderr.String()))
	}
	return strings.FieldsFunc(string(b), func(r rune) bool { return r == 0 }), nil
}

// signal sends sig to the process, by its pid in the container (bash's
// kill: the image has no kill binary).
func (p *containerProc) signal(sig string, pid int) error {
	b, err := exec.Command("docker", "exec", "-u", "0", p.s.container, "bash", "-c", `kill -"$0" "$1"`, sig, strconv.Itoa(pid)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(b)))
	}
	return nil
}

// stop sends the process SIGTERM, by its pid in the container, and waits
// for it: an error unless it exits 0 within 30 seconds.
func (p *containerProc) stop() error {
	p.once.Do(func() {
		pid, err := p.pid()
		if err == nil {
			err = p.signal("TERM", pid)
		}
		if err != nil {
			select {
			case werr := <-p.done:
				p.stopErr = fmt.Errorf("the process had exited (%v) before SIGTERM:\n%s", werr, lastLines(p.out.String(), 20))
			default:
				p.stopErr = fmt.Errorf("SIGTERM in the tools container: %v", err)
			}
			return
		}
		select {
		case err := <-p.done:
			if err != nil {
				p.stopErr = fmt.Errorf("the process exited with %v after SIGTERM:\n%s", err, lastLines(p.out.String(), 20))
			}
		case <-time.After(30 * time.Second):
			_ = p.signal("KILL", pid)
			_ = p.cmd.Process.Kill()
			p.stopErr = fmt.Errorf("the process did not stop on SIGTERM:\n%s", lastLines(p.out.String(), 20))
		}
	})
	return p.stopErr
}

// startCloudSQLProxy runs the proxy binary in the tools container for the
// connection names, each at its port on the container's 127.0.0.1, against
// the instance's Admin API, with the credentials file cloudburrow env
// exports (#3413) and Automatic IAM Authentication off, and stops it at the end of the test, which fails if
// it tried to leave the machine. It returns once the proxy reports it is
// ready. A client reaches a port with proxyDial, in the container.
//
// The proxy dials the address connectSettings reports at 3307, always; on
// an instance whose connector listens elsewhere (--cloudsql-connector, as
// beside the demo's), the relay carries the container's 3307 to that port.
func startCloudSQLProxy(t *testing.T, h *Harness, bin string, ports map[string]int) {
	t.Helper()
	s := containedTools(t)
	path := cloudSQLProxyInContainer(t, s, bin)
	if c := cloudSQLConnectorRedirect(t); c != "" {
		_, p, err := net.SplitHostPort(c)
		to, perr := strconv.Atoi(p)
		if err != nil || perr != nil {
			t.Fatalf("the Cloud SQL connector listener %s: want host:port", c)
		}
		if to != 3307 {
			s.remapPort(t, 3307, to)
		}
	}
	args := []string{"--sqladmin-api-endpoint", "http://" + h.Endpoint(EnvSQLAdmin) + "/",
		"--credentials-file", credentialsFixture(t), "--auto-iam-authn=false", "--address", "127.0.0.1", "--exit-zero-on-sigterm"}
	for conn, port := range ports {
		args = append(args, fmt.Sprintf("%s?port=%d", conn, port))
	}
	p := startInTools(t, s, "ready for new connections", append([]string{path}, args...)...)
	env, err := p.environ()
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); proxyVariable(k) {
			t.Fatalf("the proxy's environment names a proxy, %s; the containment is the network's alone (#2280)", kv)
		}
	}
	t.Logf("cloud-sql-proxy %s (in the tools container, environment %v)", strings.Join(args, " "), env)
}

// proxyDial connects to the Auth Proxy's port addr, on the tools
// container's loopback (toolDial), for pgx's DialFunc.
func proxyDial(ctx context.Context, network, addr string) (net.Conn, error) {
	return toolDial(addr, 10*time.Second)
}

// proxyPGConnect is pgx.Connect to url through proxyDial.
func proxyPGConnect(ctx context.Context, url string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.DialFunc = proxyDial
	return pgx.ConnectConfig(ctx, cfg)
}

// proxyMySQLNet is the go-sql-driver/mysql network name of proxyDial.
const proxyMySQLNet = "cbtools"

var proxyMySQLOnce sync.Once

func registerProxyMySQL() {
	proxyMySQLOnce.Do(func() {
		mysql.RegisterDialContext(proxyMySQLNet, func(ctx context.Context, addr string) (net.Conn, error) {
			return proxyDial(ctx, "tcp", addr)
		})
	})
}

// TestCloudSQLAuthProxyEscapeIsCaught is the control for the Auth Proxy's
// containment (#2280): the pinned binary, run in the tools container as
// startCloudSQLProxy runs it but with no --sqladmin-api-endpoint, tries
// Google's Admin API, sqladmin.googleapis.com, when a client connects, for
// the instance's connect settings. The lookup and the connection to its
// answer are stopped at the network layer and counted, and the client is
// served nothing. Were the block or the count missing, this fails, and so
// would the claim that the other Auth Proxy tests reached nothing.
func TestCloudSQLAuthProxyEscapeIsCaught(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvSQLAdmin) // the sql shard, where the binary is installed
	bin := os.Getenv(EnvCloudSQLProxy)
	if bin == "" {
		t.Skip("needs " + EnvCloudSQLProxy + ": export " + EnvCloudSQLProxy + "=$(make -s cloud-sql-proxy)")
	}
	s := containedTools(t)
	path := cloudSQLProxyInContainer(t, s, bin)
	escapes := expectEscapes(t, []string{"sqladmin.googleapis.com"}, 443)
	port := freeLocalPort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	p := startInTools(t, s, "ready for new connections", path, "--token", "cloudburrow", "--auto-iam-authn=false",
		"--address", "127.0.0.1", "--exit-zero-on-sigterm", fmt.Sprintf("p-escape-control:us-central1:i?port=%d", port))

	has := func(lines []string, prefix string) bool {
		for _, l := range lines {
			if strings.HasPrefix(l, prefix) {
				return true
			}
		}
		return false
	}
	caught := func(lines []string) bool {
		return has(lines, "EGRESS dns sqladmin.googleapis.com") && has(lines, "EGRESS tcp 198.18.0.1:443")
	}
	// The proxy names the host in its output when a client's connection
	// fails, after its retries of the Admin API: so at least one client
	// connects, and the loop runs until the attempts are counted and the
	// output names the host. Stopping it as soon as they were counted
	// failed main run 46893405408 (sql 10/16, 0.37 s): the proxy's refresh
	// at startup had been counted before any client connected, so the loop
	// never dialed, and the output ended at the SIGTERM with no error.
	named := func() bool { return strings.Contains(p.out.String(), "sqladmin.googleapis.com") }
	var served []byte
	deadline := time.Now().Add(2 * time.Minute)
	for dialed := false; !(dialed && caught(escapes()) && named()) && time.Now().Before(deadline); dialed = true {
		if dialed {
			time.Sleep(200 * time.Millisecond)
		}
		c, err := toolDial(addr, 10*time.Second)
		if err != nil {
			t.Fatalf("dial the proxy's port %s in the tools container: %v", addr, err)
		}
		_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
		b, _ := io.ReadAll(c)
		served = append(served, b...)
		_ = c.Close()
	}
	// Stopped first, so that no retry of its lands after the last count.
	if err := p.stop(); err != nil {
		t.Error(err)
	}
	got := escapes()
	if !caught(got) {
		t.Fatalf("the proxy's attempt on sqladmin.googleapis.com was not counted: want its lookup and a connection to "+
			"198.18.0.1:443 logged, got %v\nproxy output:\n%s", got, lastLines(p.out.String(), 20))
	}
	if len(served) > 0 {
		t.Errorf("a client of the proxy was served %q, with Google's Admin API out of reach", served)
	}
	if !named() {
		t.Errorf("the proxy's output does not name the host it failed to reach:\n%s", lastLines(p.out.String(), 20))
	}
	t.Logf("stopped and counted: %v", got)
}

// TestCloudSQLAuthProxyBinary (#1421): Google's own Cloud SQL Auth Proxy
// binary, v2.19.0 as `make cloud-sql-proxy` fetches it (pinned by its
// SHA-256), pointed at the instance with --sqladmin-api-endpoint and a
// credentials file, Automatic IAM Authentication off, serves each instance by
// connection name on a local port: pgx through it reads the rows a
// parallel import restored on PostgreSQL, and go-sql-driver/mysql the rows
// a parallel import restored on MySQL and those of a clone to binary log
// coordinates. Under it the proxy does what it does against Google:
// connectSettings, generateEphemeralCert for its own key, and TLS 1.3 to
// the address connectSettings reports, at port 3307.
//
// The proxy runs in the tools container (startCloudSQLProxy, #2280), and
// the test fails on any attempt of its to leave the machine. It has no
// flag for the server port: it always dials 3307, which the relay carries
// to the connector's port where that is elsewhere (--cloudsql-connector).
// covers: sql.connect.get, sql.connect.generateEphemeral, sql.instances.import, sql.instances.clone
func TestCloudSQLAuthProxyBinary(t *testing.T) {
	h := New(t)
	bin := os.Getenv(EnvCloudSQLProxy)
	if bin == "" {
		t.Skip("needs " + EnvCloudSQLProxy + ": export " + EnvCloudSQLProxy + "=$(make -s cloud-sql-proxy)")
	}
	engines := sqlTransferEngines(t, h)
	svc := sqlAdminService(t, h)
	p := h.Project()
	bh := sqlTransferBucket(t, h, "sqlproxy")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Rows each engine's parallel import wrote, read through the proxy below.
	ports := map[string]int{}
	connName := map[string]string{}
	const want = "1=one;2=two;3=three"
	for _, e := range engines {
		e.exec(t, "DROP TABLE IF EXISTS xfer_rows", "CREATE TABLE xfer_rows (id INT PRIMARY KEY, name VARCHAR(40))",
			`INSERT INTO xfer_rows VALUES (1, 'one'), (2, 'two'), (3, 'three')`)
		t.Cleanup(func() { e.exec(t, "DROP TABLE IF EXISTS xfer_rows") })
		uri := "gs://" + bh.BucketName() + "/" + e.instance + "-par"
		x := &sqladmin.ExportContext{Uri: uri, FileType: "SQL", Databases: []string{"cloudburrow"},
			SqlExportOptions: &sqladmin.ExportContextSqlExportOptions{Parallel: true, Threads: 2}}
		if e.instance == "mysql" {
			x.SqlExportOptions.Tables = []string{"xfer_rows"}
		}
		op, err := svc.Instances.Export(p, e.instance, &sqladmin.InstancesExportRequest{ExportContext: x}).Do()
		if err != nil {
			t.Fatal(err)
		}
		if op = waitSQLOpDone(t, svc, p, op); op.Error != nil {
			t.Fatalf("parallel export of %s: %s", e.instance, op.Error.Errors[0].Message)
		}
		e.exec(t, "DROP TABLE xfer_rows")
		op, err = svc.Instances.Import(p, e.instance, &sqladmin.InstancesImportRequest{ImportContext: &sqladmin.ImportContext{
			Uri: uri, FileType: "SQL", Database: "cloudburrow",
			SqlImportOptions: &sqladmin.ImportContextSqlImportOptions{Parallel: true, Threads: 2}}}).Do()
		if err != nil {
			t.Fatal(err)
		}
		if op = waitSQLOpDone(t, svc, p, op); op.Error != nil {
			t.Fatalf("parallel import into %s: %s", e.instance, op.Error.Errors[0].Message)
		}
		in, err := svc.Instances.Get(p, e.instance).Do()
		if err != nil {
			t.Fatal(err)
		}
		connName[e.instance] = in.ConnectionName
		ports[in.ConnectionName] = freeLocalPort(t)
	}

	// A clone of a MySQL instance with binary logging, to the coordinates
	// after its first row and before its second.
	var clone string
	if os.Getenv(EnvMySQL) != "" {
		suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
		src := "px-src-" + suffix
		in := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: src, DatabaseVersion: "MYSQL_8_4", RootPassword: "Root-pass1",
			Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", BackupConfiguration: &sqladmin.BackupConfiguration{Enabled: true, BinaryLogEnabled: true}}})
		waitRecoverable(t, svc, p, src)
		db := sqlEngine{mysql: true}.root(t, h, in.ConnectionName)
		for _, q := range []string{"CREATE DATABASE app", "CREATE TABLE app.t (id INT PRIMARY KEY)", "INSERT INTO app.t VALUES (1)"} {
			q := q
			eventually(t, q, func() error { _, err := db.Exec(q); return err })
		}
		var file, doDB, ignoreDB, gtids string
		var pos int64
		if err := db.QueryRow("SHOW BINARY LOG STATUS").Scan(&file, &pos, &doDB, &ignoreDB, &gtids); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO app.t VALUES (2)"); err != nil {
			t.Fatal(err)
		}
		dest := src + "-bl"
		op, err := svc.Instances.Clone(p, src, &sqladmin.InstancesCloneRequest{CloneContext: &sqladmin.CloneContext{
			DestinationInstanceName: dest, BinLogCoordinates: &sqladmin.BinLogCoordinates{BinLogFileName: file, BinLogPosition: pos}}}).Do()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if d, err := svc.Instances.Delete(p, dest).Do(); err == nil {
				waitSQLOpDone(t, svc, p, d)
			}
		})
		if op = waitSQLOpDone(t, svc, p, op); op.Error != nil {
			t.Fatalf("clone to %s:%d: %s", file, pos, op.Error.Errors[0].Message)
		}
		got, err := svc.Instances.Get(p, dest).Do()
		if err != nil {
			t.Fatal(err)
		}
		clone = got.ConnectionName
		ports[clone] = freeLocalPort(t)
	}

	startCloudSQLProxy(t, h, bin, ports)

	if c := connName["postgres"]; c != "" {
		t.Run("pgx", func(t *testing.T) {
			var got string
			eventually(t, "read through the proxy", func() error {
				conn, err := proxyPGConnect(ctx, upPGURL(fmt.Sprintf("127.0.0.1:%d", ports[c]), "cloudburrow"))
				if err != nil {
					return err
				}
				defer conn.Close(context.Background())
				return conn.QueryRow(ctx, "SELECT string_agg(id::text || '=' || name, ';' ORDER BY id) FROM xfer_rows").Scan(&got)
			})
			if got != want {
				t.Errorf("PostgreSQL rows through the proxy at %s: %q, want %q", c, got, want)
			}
		})
	}
	mysqlQuery := func(t *testing.T, conn, user, password, database, q string) string {
		t.Helper()
		registerProxyMySQL()
		cfg := mysql.NewConfig()
		cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = user, password, proxyMySQLNet, fmt.Sprintf("127.0.0.1:%d", ports[conn]), database
		db, err := sql.Open("mysql", cfg.FormatDSN())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var got sql.NullString
		eventually(t, "read through the proxy", func() error { return db.QueryRowContext(ctx, q).Scan(&got) })
		return got.String
	}
	if c := connName["mysql"]; c != "" {
		t.Run("mysql", func(t *testing.T) {
			got := mysqlQuery(t, c, "cloudburrow", os.Getenv(EnvMySQLPassword), "cloudburrow",
				"SELECT GROUP_CONCAT(CONCAT(id, '=', name) ORDER BY id SEPARATOR ';') FROM xfer_rows")
			if got != want {
				t.Errorf("MySQL rows through the proxy at %s: %q, want %q", c, got, want)
			}
		})
	}
	if clone != "" {
		t.Run("mysql-binlog-clone", func(t *testing.T) {
			if got := mysqlQuery(t, clone, "root", "Root-pass1", "app", "SELECT GROUP_CONCAT(id ORDER BY id) FROM t"); got != "1" {
				t.Errorf("rows in the binary log clone through the proxy at %s: %q, want 1", clone, got)
			}
		})
	}
}
