//go:build compat

package compat

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQLVectorMySQLClient2545 (#2545): the mysql client
// (MySQL 8.4's, from the official mysql image) through Google's Cloud SQL
// Auth Proxy, in a container on an internal Docker network as
// TestGcloudSQLConnectInContainer runs them, gets Cloud SQL for MySQL's
// vector syntax and its DDL checks with what the client adds to the
// protocol: the compressed protocol with zstd and with zlib
// (--compression-algorithms, which the server's Compression_algorithm
// status confirms the session runs), and query attributes with values
// (the client's query_attributes command, which sends them in COM_QUERY
// ahead of the statement); and on SQL prepared statements, PREPARE ... FROM
// and EXECUTE, whose string is rewritten and checked. Each session makes a
// VECTOR(3) table under query attributes and fills it, makes one through
// PREPARE and EXECUTE, is refused (1846) ALTER TABLE books FORCE with a
// RENAME in the same statement and under query attributes, which leaves
// the name, and runs an instant ALTER TABLE that renames the table into
// the session's own schema.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLMySQLVectorMySQLClient2545(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvSQLAdmin)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	if os.Getenv(EnvCLI) == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker is not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()
	svc := sqlAdminService(t, h)
	p := h.Project()
	name := "ct-vecclient-" + fmt.Sprint(time.Now().UnixNano()%1e6)
	in := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0", RootPassword: "Root-pass1",
		Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"}}}})
	root := sqlEngine{mysql: true}.root(t, h, in.ConnectionName)
	root.SetMaxOpenConns(1)
	vectorBooks(t, func(q string) {
		t.Helper()
		if _, err := root.ExecContext(ctx, q); err != nil {
			t.Fatalf("%.120s: %v", q, err)
		}
	})

	run := mysqlClientSandbox(ctx, t)
	for _, c := range []struct{ mode, flag, status string }{
		{"zstd", "--compression-algorithms=zstd", "zstd"},
		{"zlib", "--compression-algorithms=zlib", "zlib"},
		{"none", "--compression-algorithms=uncompressed", ""},
	} {
		t.Run(c.mode, func(t *testing.T) {
			m := c.mode
			var rows []string
			for i := 1; i <= 50; i++ {
				rows = append(rows, fmt.Sprintf("(%d, string_to_vector('[%d,%d,%d]'))", i, i, i, i))
			}
			script := strings.Join([]string{
				"query_attributes trace one n 7",
				"CREATE TABLE qa_" + m + " (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY);",
				"query_attributes trace two",
				"INSERT INTO qa_" + m + " VALUES " + strings.Join(rows, ", ") + ";",
				"SELECT CONCAT('ROWS=', COUNT(*), ' CHECK=', (SELECT COUNT(*) FROM information_schema.CHECK_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = DATABASE() AND CONSTRAINT_NAME = 'qa_" + m + "_cloudsql_vector')) FROM qa_" + m + ";",
				"PREPARE s FROM 'CREATE TABLE pf_" + m + " (id INT PRIMARY KEY, e VECTOR(2) USING VARBINARY)';",
				"EXECUTE s;",
				"DEALLOCATE PREPARE s;",
				"SELECT CONCAT('PF=', COUNT(*)) FROM information_schema.CHECK_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = DATABASE() AND CONSTRAINT_NAME = 'pf_" + m + "_cloudsql_vector';",
				"PREPARE r FROM 'ALTER TABLE books FORCE';",
				"EXECUTE r;",
				"query_attributes trace three",
				"ALTER TABLE books FORCE, RENAME TO books_" + m + ";",
				"SELECT CONCAT('KEPT=', COUNT(*)) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'books';",
				"ALTER TABLE books ADD COLUMN q_" + m + " INT, RENAME TO books_" + m + ";",
				"SELECT CONCAT('MOVED=', COUNT(*)) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'books_" + m + "' AND INDEX_NAME = 'books_idx';",
				"RENAME TABLE books_" + m + " TO books;",
				"SELECT CONCAT('STATUS=', VARIABLE_VALUE, '.') FROM performance_schema.session_status WHERE VARIABLE_NAME = 'Compression_algorithm';",
				"",
			}, "\n")
			// --force runs every statement; the refusals make the client's
			// exit status 1, which run.sh prints as EXIT 1.
			out, err := runWithStdin(t, run, script, in.ConnectionName, c.flag)
			t.Logf("the mysql client:\n%s", out)
			if err != nil && !strings.Contains(out, "EXIT 1") {
				t.Fatalf("the client did not run: %v", err)
			}
			for _, want := range []string{"\nROWS=50 CHECK=1\n", "\nPF=1\n", "\nKEPT=1\n", "\nMOVED=1\n", "\nSTATUS=" + c.status + ".\n"} {
				if !strings.Contains(out, want) {
					t.Errorf("the client's output lacks %q", strings.TrimSpace(want))
				}
			}
			if n := len(regexp.MustCompile(`ERROR 1846 \(0A000\) at line \d+`).FindAllString(out, -1)); n != 2 {
				t.Errorf("%d refusals (ERROR 1846) of ALTER TABLE books FORCE, prepared and with RENAME; want 2", n)
			}
			if n := strings.Count(out, "ERROR"); n != 2 {
				t.Errorf("%d errors; want only the 2 refusals", n)
			}
		})
	}
}

// runWithStdin runs the mysql client through the Auth Proxy with script as
// its standard input.
func runWithStdin(t *testing.T, run mysqlClientRun, script, conn, flag string) (string, error) {
	t.Helper()
	return run(t, script, []string{"-e", "MYSQL_PWD=Root-pass1"}, "proxy", conn, "6543",
		"mysql", "-h", "127.0.0.1", "-P", "6543", "-u", "root", "-N", "--force", flag, "dbname")
}

// mysqlClientRun runs testdata/sqlconnect's run.sh in the mysql client's
// container with stdin and the extra docker run arguments. It returns the
// container's stdout (run.sh's PROXY and EXIT lines, the client's rows and
// warnings), then its stderr (the client's errors, in the order the
// statements ran), each whole: they are read apart, so neither splits the
// other's lines.
type mysqlClientRun func(t *testing.T, stdin string, extra []string, script ...string) (string, error)

// joinStreams is stdout then stderr, with a newline between them when
// stdout lacks its last one.
func joinStreams(stdout, stderr string) string {
	if stdout != "" && stderr != "" && !strings.HasSuffix(stdout, "\n") {
		stdout += "\n"
	}
	return stdout + stderr
}

// mysqlClientSandbox is TestGcloudSQLConnectInContainer's mysql container
// on an internal Docker network, whose relay alone reaches the instance's
// ports that `cloudburrow env` names and its connector listener (the
// container's 3307), so nothing it runs reaches Google.
func mysqlClientSandbox(ctx context.Context, t *testing.T) mysqlClientRun {
	t.Helper()
	vars := envVarsFromCLI(t)
	for _, k := range []string{"CLOUDSDK_API_ENDPOINT_OVERRIDES_SQL", "GOOGLE_APPLICATION_CREDENTIALS"} {
		if vars[k] == "" {
			t.Fatalf("cloudburrow env exported no %s", k)
		}
	}
	// The instance's own listener, never another's 3307 (#3031).
	connector := cloudSQLConnectorAddress(t)
	fixture := vars["GOOGLE_APPLICATION_CREDENTIALS"]
	adc, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("the exported fixture: %v", err)
	}
	portRE := regexp.MustCompile(`127\.0\.0\.1:([0-9]+)`)
	portSet := map[string]bool{}
	var envFile strings.Builder
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := vars[k]
		// What a client reads; no admin credential goes into the container.
		if strings.Contains(k, "TOKEN") && !strings.HasSuffix(k, "TOKEN_HOST") || strings.Contains(k, "PASSWORD") || k == "MYSQL_PWD" {
			continue
		}
		fmt.Fprintf(&envFile, "%s=%s\n", k, v)
		for _, m := range portRE.FindAllStringSubmatch(v, -1) {
			portSet[m[1]] = true
		}
	}
	for _, m := range portRE.FindAllStringSubmatch(string(adc), -1) {
		portSet[m[1]] = true
	}
	ports := make([]string, 0, len(portSet))
	for p := range portSet {
		ports = append(ports, p)
	}
	sort.Strings(ports)
	arch, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("docker version: %v", err)
	}
	dir := t.TempDir()
	build := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(dir, "sink"), "./testdata/egress/sink")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)), "CGO_ENABLED=0")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the sink: %v\n%s", err, b)
	}
	script, err := os.ReadFile(filepath.Join("testdata", "sqlconnect", "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "env"), []byte(envFile.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	image := sqlConnectImage(ctx, t, "mysql")
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e9)
	network, relay := "cb-sqlvector-"+suffix, "cb-sqlvector-relay-"+suffix
	if b, err := exec.CommandContext(ctx, "docker", "network", "create", "--internal", network).CombinedOutput(); err != nil {
		t.Fatalf("create the internal network: %v\n%s", err, b)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })
	args := []string{"run", "--pull=never", "-d", "--name", relay, "-v", dir + ":/egress:ro", "--entrypoint", "/egress/sink"}
	hostIP := "127.0.0.1"
	if runtime.GOOS == "linux" {
		hostIP = bridgeGateway(ctx, t)
		args = append(args, "--add-host", "host.docker.internal:"+hostIP)
	}
	args = append(args, image)
	for _, p := range ports {
		args = append(args, "-forward", "0.0.0.0:"+p+"=host.docker.internal:"+hostForwarder(t, hostIP, "127.0.0.1:"+p))
	}
	const connectorRelayPort = "13307"
	args = append(args, "-forward", "0.0.0.0:"+connectorRelayPort+"=host.docker.internal:"+hostForwarder(t, hostIP, connector))
	if b, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("start the relay: %v\n%s", err, b)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", relay).Run() })
	if b, err := exec.CommandContext(ctx, "docker", "network", "connect", "--alias", "relay", network, relay).CombinedOutput(); err != nil {
		t.Fatalf("connect the relay: %v\n%s", err, b)
	}
	return func(t *testing.T, stdin string, extra []string, script ...string) (string, error) {
		t.Helper()
		a := []string{"run", "--pull=never", "--rm", "-i", "--network", network, "-v", dir + ":/egress:ro", "-v", fixture + ":" + fixture + ":ro",
			"--env-file", filepath.Join(dir, "env"), "-e", "SQLCONNECT_PORTS=" + strings.Join(ports, " "),
			"-e", "SQLCONNECT_CONNECTOR_PORT=" + connectorRelayPort}
		a = append(a, extra...)
		a = append(a, image, "/bin/sh", "/egress/run.sh")
		a = append(a, script...)
		c := exec.CommandContext(ctx, "docker", a...)
		c.Stdin = io.NopCloser(strings.NewReader(stdin))
		// Two buffers (#3013): the mysql client, with no terminal, buffers
		// its stdout but not its stderr, so one buffer for both took an
		// error's "ERROR" mid-line ahead of rows still to be flushed.
		var stdout, stderr bytes.Buffer
		c.Stdout, c.Stderr = &stdout, &stderr
		err := c.Run()
		return joinStreams(stdout.String(), stderr.String()), err
	}
}
