package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// TestFilterTarDropsCloudBurrowsFolders2418: a PostgreSQL physical copy
// leaves out the point-in-time recovery archive and the restore scratch,
// and keeps every other entry and its content.
func TestFilterTarDropsCloudBurrowsFolders2418(t *testing.T) {
	var in bytes.Buffer
	tw := tar.NewWriter(&in)
	for _, f := range []struct{ name, body string }{
		{"PG_VERSION", "17\n"}, {"base/1/123", "rows"}, {"cloudsql-pitr/wal/0001", "wal"},
		{"./cloudsql-physical/x", "scratch"}, {"pg_wal/0002", "needed"},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := filterTar(&in, &out, pgPhysicalSkip); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	got := map[string]string{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = string(b)
	}
	want := map[string]string{"PG_VERSION": "17\n", "base/1/123": "rows", "pg_wal/0002": "needed"}
	if len(got) != len(want) {
		t.Fatalf("entries: %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
	if err := filterTar(bytes.NewReader(nil), io.Discard, nil); err == nil {
		t.Error("an empty copy was taken")
	}
}

// TestPhysicalUnsupported2418: every created instance's server takes a
// physical copy, MySQL 5.6 and 5.7's through XtraBackup 2.4 since #2667
// (they have no clone plugin), and a MySQL 5.6 or 5.7 server that is not
// a created instance's (there is none) does not.
func TestPhysicalUnsupported2418(t *testing.T) {
	d := &sqlDumper{}
	for v, ok := range map[string]bool{"POSTGRES_9_6": true, "POSTGRES_17": true, "MYSQL_8_0": true, "MYSQL_8_4": true,
		"MYSQL_5_7": true, "MYSQL_5_6": true} {
		why := d.PhysicalUnsupported(sqladmin.DumpTarget{MySQL: v[:5] == "MYSQL", Version: v, Created: true})
		if (why == "") != ok {
			t.Errorf("%s: %q", v, why)
		}
	}
	for _, v := range []string{"MYSQL_5_7", "MYSQL_5_6"} {
		if why := d.PhysicalUnsupported(sqladmin.DumpTarget{MySQL: true, Version: v}); why == "" {
			t.Errorf("%s not a created instance's: supported", v)
		}
	}
}

// TestPhysicalStartWaitsUntilTheCopyAcceptsConnections: the scratch
// servers' start scripts parse, and each waits for its server to accept
// a connection (pg_isready, a query as the administrative account) rather
// than for pg_ctl -w or mysqladmin ping alone, and fails at once when the
// server stopped (main run 47605371460: "the database system is not
// accepting connections" while the copy replayed its WAL).
func TestPhysicalStartWaitsUntilTheCopyAcceptsConnections(t *testing.T) {
	for name, c := range map[string]struct {
		script string
		want   []string
	}{
		"postgres": {pgPhysicalStart, []string{"pg_isready -q -h \"$W\" -p " + pgPhysicalPort, "pg_ctl -D \"$W\" status", "stopped"}},
		"mysql":    {mysqlPhysicalStart, []string{"-e 'SELECT 1'", "kill -0", "stopped"}},
	} {
		if out, err := exec.Command("sh", "-n", "-c", c.script).CombinedOutput(); err != nil {
			t.Errorf("%s: sh -n: %v %s", name, err, out)
		}
		for _, w := range c.want {
			if !strings.Contains(c.script, w) {
				t.Errorf("%s: the start script lacks %q", name, w)
			}
		}
		// The scratch server's part (the prelude waits for the target's own).
		if _, own, _ := strings.Cut(c.script, "W="); strings.Contains(own, "ping >/dev/null") {
			t.Errorf("%s: the start script still waits on mysqladmin ping for its server", name)
		}
	}
}
