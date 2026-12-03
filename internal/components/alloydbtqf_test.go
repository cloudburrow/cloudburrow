package components

import (
	"encoding/base64"
	"strings"
	"testing"
)

// TestAlloyDBTQF2354: the extensions images of 17 and 18 build
// alloydb_tqf (linked to libpq) in a layer of their own and their servers
// preload it; 14 to 16 have neither; the library defines Google's setting
// and EXPLAIN line.
func TestAlloyDBTQF2354(t *testing.T) {
	if !strings.Contains(AlloyDBExtDockerfile, "ARG ALLOYDB_TQF=") || !strings.Contains(AlloyDBExtDockerfile, "-lpq") ||
		!strings.HasSuffix(strings.TrimSuffix(AlloyDBExtDockerfile, alloyDBPageOnlyRun), alloyDBTQFRun) {
		t.Error("the Dockerfile's RUN before the page-only layer (#2311) builds alloydb_tqf against libpq")
	}
	for v, want := range map[string]bool{"POSTGRES_14": false, "POSTGRES_15": false, "POSTGRES_16": false, "POSTGRES_17": true, "POSTGRES_18": true} {
		_, args, ok := AlloyDBExtBuild(v)
		if !ok {
			t.Fatalf("%s has no extensions image", v)
		}
		var src string
		for _, a := range args {
			if s, ok := strings.CutPrefix(a, "ALLOYDB_TQF="); ok {
				b, err := base64.StdEncoding.DecodeString(s)
				if err != nil {
					t.Fatal(err)
				}
				src = string(b)
			}
		}
		if (src != "") != want || want && src != alloyDBTQFSource {
			t.Errorf("%s builds alloydb_tqf: %v, want %v", v, src != "", want)
		}
		libs, _ := AlloyDBExtPreloads(v, nil)
		if got := strings.Contains(strings.Join(libs, ","), "alloydb_tqf"); got != want || AlloyDBTQFVersion(v) != want {
			t.Errorf("%s preloads alloydb_tqf: %v, want %v", v, got, want)
		}
	}
	for _, s := range []string{`"alloydb.enable_query_forwarding"`, "PGC_USERSET", `"Query Forwarding: Eligible. (overhead=%.2f)\n"`,
		`"cloudburrow.query_forwarding_nodes"`, `"cloudburrow.query_forwarding_counts"`, `"cloudburrow.iam_authenticated"`,
		"PGC_SUSET, GUC_NO_SHOW_ALL", "completed=", "fallback=", "disqualified=", "SQLValueFunction", "RELPERSISTENCE_PERMANENT", "rowMarks", "typsend", "typreceive",
		"XACT_READ_COMMITTED", "cplan == NULL", "RecoveryInProgress", "pg_last_wal_replay_lsn"} {
		if !strings.Contains(alloyDBTQFSource, s) {
			t.Errorf("alloydbtqf.c.in lacks %s", s)
		}
	}
}
