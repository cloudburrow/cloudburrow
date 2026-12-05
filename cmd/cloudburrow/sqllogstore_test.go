package main

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

// TestPruneLogStore (#2422): a switched instance's store drops the log
// files only older bases needed: WAL segments and their .backup labels
// before the kept base's first segment (timeline history kept), or binary
// logs before its file.
func TestPruneLogStore(t *testing.T) {
	for _, c := range []struct {
		mysql  bool
		files  []string
		before string
		want   []string
	}{
		{false, []string{"000000010000000000000001", "000000010000000000000002", "000000010000000000000002.00000028.backup",
			"000000010000000000000003", "00000002.history"}, "000000010000000000000003",
			[]string{"000000010000000000000003", "00000002.history"}},
		{true, []string{"binlog.000001", "binlog.000002", "binlog.000003"}, "binlog.000002",
			[]string{"binlog.000002", "binlog.000003"}},
	} {
		dir := t.TempDir()
		for _, f := range c.files {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := pruneStore(dir, c.before, c.mysql); err != nil {
			t.Fatal(err)
		}
		ents, _ := os.ReadDir(dir)
		var got []string
		for _, e := range ents {
			got = append(got, e.Name())
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("mysql=%v: kept %v, want %v", c.mysql, got, c.want)
		}
	}
	if err := pruneStore(filepath.Join(t.TempDir(), "none"), "x", false); err != nil {
		t.Errorf("a store not made yet: %v", err)
	}
}
