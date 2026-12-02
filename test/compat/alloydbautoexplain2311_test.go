//go:build compat

package compat

// auto_explain on AlloyDB's PostgreSQL engine (#2311 round 5): Google's
// extensions page (docs.cloud.google.com/alloydb/docs/reference/
// extensions, re-read 2026-12-02) says "Before you can use the LOAD
// command to enable this extension, you must first set the database flag
// alloydb.enable_auto_explain to the value on", or a member of
// alloydbsuperuser can "use the command LOAD 'auto_explain' to load this
// extension for one session"; the flags page lists the twelve
// auto_explain.* flags. alloyDBCheck2311 starts every primary with the
// flags below, and each version's test checks, through the official
// Logging client, that the plans auto_explain logs by them reach
// postgres.log.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	vlogging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/jackc/pgx/v5"
	"google.golang.org/api/iterator"
)

// alloyDB2311AutoExplain are the auto_explain flags of alloyDBCheck2311's
// primaries: every plan, as text, with VERBOSE's Output lines.
var alloyDB2311AutoExplain = map[string]string{"auto_explain.log_min_duration": "0", "auto_explain.log_format": "text",
	"auto_explain.log_verbose": "on"}

// alloyDBAutoExplainQuery runs a query marked tag on conn, after LOAD
// 'auto_explain' with load, and returns the mark.
func alloyDBAutoExplainQuery(ctx context.Context, t *testing.T, conn *pgx.Conn, tag string, load bool) string {
	t.Helper()
	if load {
		alloyDBExec(ctx, t, conn, "LOAD 'auto_explain'")
	}
	mark := fmt.Sprintf("ae2311-%s-%d", tag, time.Now().UnixNano())
	alloyDBExec(ctx, t, conn, "SELECT /* "+mark+" */ count(*) FROM generate_series(1, 3)")
	return mark
}

// alloyDBCheckAutoExplain reads the project's postgres.log through the
// official Logging client until each mark of logged has a plan line as
// alloyDB2311AutoExplain's flags write it (text, VERBOSE), then checks
// that no mark of unlogged has one, and that no line is Query insights'
// own ("insights plan:", which the collector reads and never ships).
func alloyDBCheckAutoExplain(t *testing.T, h *Harness, logged, unlogged []string) {
	shardEndpoint(h, envSQLLogging, EnvLogging)
	lc, err := vlogging.NewClient(h.Context(), loggingClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lc.Close() })
	project := h.Project()
	lines := func(filter string) []string {
		it := lc.ListLogEntries(h.Context(), &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project},
			Filter: `logName="projects/` + project + `/logs/alloydb.googleapis.com%2Fpostgres.log" AND ` + filter})
		var out []string
		for {
			e, err := it.Next()
			if errors.Is(err, iterator.Done) {
				return out
			}
			if err != nil {
				t.Fatalf("ListLogEntries %s: %v", filter, err)
			}
			out = append(out, e.GetTextPayload())
		}
	}
	for _, mark := range logged {
		for deadline := time.Now().Add(3 * time.Minute); ; {
			got := lines(`textPayload:"` + mark + `" AND textPayload:"plan:"`)
			if len(got) > 0 {
				p := got[0]
				if !strings.Contains(p, "duration: ") || !strings.Contains(p, " ms  plan:") || !strings.Contains(p, "Query Text: SELECT /* "+mark+" */") ||
					!strings.Contains(p, "Function Scan on pg_catalog.generate_series") || !strings.Contains(p, "Output: count(*)") {
					t.Errorf("%s's plan line is not auto_explain's text with VERBOSE: %q", mark, p)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no auto_explain plan line for %s in postgres.log", mark)
			}
			time.Sleep(5 * time.Second)
		}
	}
	for _, mark := range unlogged {
		if got := lines(`textPayload:"` + mark + `" AND textPayload:"plan:"`); len(got) > 0 {
			t.Errorf("%s, run without auto_explain loaded, has a plan line: %q", mark, got)
		}
	}
	if got := lines(`textPayload:"insights plan:"`); len(got) > 0 {
		t.Errorf("Query insights' own plan lines reached postgres.log: %q", got[0])
	}
}
