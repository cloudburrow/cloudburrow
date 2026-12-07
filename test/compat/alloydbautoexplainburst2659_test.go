//go:build compat

package compat

// A log burst on AlloyDB (#2659): with alloydb.enable_auto_explain on and
// auto_explain.log_min_duration 0, CREATE EXTENSION postgis_tiger_geocoder
// logs a plan for each INSERT of its script, each carrying the whole
// script as its query text, far over Cloud Logging's 256 KiB entry
// ("256 KiB", docs.cloud.google.com/logging/quotas, read 2026-12-07).
// Google's agents truncate an over-limit text entry ("Any LogEntry
// exceeding the size limit is dropped for jsonPayload logs and truncated
// for textPayload logs", docs.cloud.google.com/kubernetes-engine/docs/
// concepts/about-logs, read 2026-12-07): the plans reach postgres.log
// truncated, and a statement run after the burst has its plan line there
// within a bounded time.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	vlogging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/api/iterator"
)

// TestAlloyDBAutoExplainBurst2659 (#2659): through the official AlloyDB
// and Logging clients, the plans auto_explain logs for CREATE EXTENSION
// postgis_tiger_geocoder's INSERTs reach postgres.log truncated to Cloud
// Logging's entry limit, and a query run after them has its plan line
// there within 90 seconds.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestAlloyDBAutoExplainBurst2659(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	shardEndpoint(h, envSQLLogging, EnvLogging)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cl := alloyDBNewCluster(ctx, t, h, c, fmt.Sprintf("burst-%d", time.Now().UnixNano()%1e6), alloydbpb.DatabaseVersion_POSTGRES_16)
	primary := alloyDBNewPrimary(ctx, t, c, cl.GetName(), map[string]string{"alloydb.enable_auto_explain": "on",
		"auto_explain.log_min_duration": "0", "auto_explain.log_format": "text"})
	d := alloyDBDialer(t, h)
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	alloyDBExec(ctx, t, pg, "CREATE EXTENSION postgis_tiger_geocoder CASCADE")
	written := time.Now()
	mark := alloyDBAutoExplainQuery(ctx, t, pg, "after-burst", false)

	lc, err := vlogging.NewClient(h.Context(), loggingClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lc.Close() })
	project := h.Project()
	first := func(filter string) (string, bool) {
		it := lc.ListLogEntries(ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/" + project}, PageSize: 1,
			Filter: `logName="projects/` + project + `/logs/alloydb.googleapis.com%2Fpostgres.log" AND resource.labels.cluster_id="` +
				cl.GetName()[strings.LastIndex(cl.GetName(), "/")+1:] + `" AND ` + filter})
		e, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return "", false
		}
		if err != nil {
			t.Fatalf("ListLogEntries %s: %v", filter, err)
		}
		return e.GetTextPayload(), true
	}
	for deadline := written.Add(90 * time.Second); ; {
		if p, ok := first(`textPayload:"` + mark + `" AND textPayload:"plan:"`); ok {
			if !strings.Contains(p, "Query Text: SELECT /* "+mark+" */") {
				t.Errorf("%s's plan line: %q", mark, p)
			}
			t.Logf("the plan line after the burst reached postgres.log %s after its query", time.Since(written).Round(time.Second))
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no plan line for %s, run after the burst, in postgres.log within 90 s", mark)
		}
		time.Sleep(5 * time.Second)
	}
	// One of the extension script's plans: the script is its query text,
	// so the line is over the limit and reaches postgres.log truncated.
	p, ok := first(`textPayload:"plan:" AND textPayload:"tiger.pagc_"`)
	if !ok {
		t.Fatal("no plan line of postgis_tiger_geocoder's script in postgres.log")
	}
	if len(p) > 256<<10 || len(p) < 200<<10 || !strings.Contains(p, " ms  plan:\nQuery Text: ") {
		t.Errorf("the script's plan line is %d bytes, want it truncated to just within 256 KiB", len(p))
	}
}
