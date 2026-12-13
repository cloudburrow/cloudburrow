package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/logging"
)

// TestAlloyDBLogWriterTruncates2659: a server log line over Cloud
// Logging's 256 KiB entry limit (auto_explain's plan of an INSERT in a
// 1 MB extension script) reaches postgres.log truncated to fit, not
// refused with InvalidArgument; a short line is written whole.
func TestAlloyDBLogWriterTruncates2659(t *testing.T) {
	srv := logging.NewServer(logging.NewStore(100))
	write := alloyDBLogWriter(func() *logging.Server { return srv })
	at := time.Now().UTC()
	base := alloydb.LogLine{Instance: "projects/proj-1/locations/us-central1/clusters/c/instances/i", Project: "proj-1",
		Location: "us-central1", Cluster: "c", InstanceID: "i", Severity: "INFO"}
	big := base
	big.At, big.Text = at, "2026-12-07 10:00:00.000 UTC [42]: [7-1] db=shop,user=app LOG:  duration: 0.050 ms  plan:\n"+
		strings.Repeat("INSERT INTO tiger.pagc_lex VALUES (1, 'A');\n", 1<<20/44)
	big.Fields = map[string]string{"process_id": "42", "session_id": "6750a1b2.2a", "session_line_num": "7"}
	small := base
	small.At, small.Text = at.Add(time.Millisecond), "2026-12-07 10:00:00.001 UTC [43]: [1-1] db=shop,user=app LOG:  after"
	small.Fields = map[string]string{"process_id": "43", "session_id": "6750a1b2.2b", "session_line_num": "1"}
	write([]alloydb.LogLine{big})
	write([]alloydb.LogLine{small})
	resp, err := srv.ListLogEntries(context.Background(), &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/proj-1"},
		Filter: `logName="projects/proj-1/logs/alloydb.googleapis.com%2Fpostgres.log"`, OrderBy: "timestamp asc"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Entries) != 2 {
		t.Fatalf("postgres.log has %d entries, want 2", len(resp.Entries))
	}
	got := resp.Entries[0].GetTextPayload()
	if len(got) >= len(big.Text) || len(got) < 250<<10 || !strings.HasPrefix(big.Text, got) {
		t.Errorf("the long line: %d bytes written of %d, want its first ~256 KiB", len(got), len(big.Text))
	}
	if resp.Entries[1].GetTextPayload() != small.Text {
		t.Errorf("the short line: %q", resp.Entries[1].GetTextPayload())
	}
}
