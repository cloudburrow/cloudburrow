package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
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

// TestPhysicalUnsupported2418: MySQL 5.6 and 5.7 have no clone plugin.
func TestPhysicalUnsupported2418(t *testing.T) {
	d := &sqlDumper{}
	for v, ok := range map[string]bool{"POSTGRES_9_6": true, "POSTGRES_17": true, "MYSQL_8_0": true, "MYSQL_8_4": true,
		"MYSQL_5_7": false, "MYSQL_5_6": false} {
		why := d.PhysicalUnsupported(sqladmin.DumpTarget{MySQL: v[:5] == "MYSQL", Version: v})
		if (why == "") != ok {
			t.Errorf("%s: %q", v, why)
		}
	}
}
