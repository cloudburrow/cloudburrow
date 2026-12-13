package main

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/logging"
)

// BenchmarkAlloyDBLogWriter2810 is the cost of writing the collector's
// lines into Cloud Logging (#2810): bytes of server log line written a
// second, for an auto_explain flood's plans (a 300 KB extension script as
// the query text, truncated to Cloud Logging's 256 KiB entry) and for
// short lines (a statement flood's per-entry cost).
func BenchmarkAlloyDBLogWriter2810(b *testing.B) {
	for _, kind := range []struct {
		name string
		text int
	}{{"plans", 300 << 10}, {"lines", 200}} {
		b.Run(kind.name, func(b *testing.B) {
			srv := logging.NewServer(logging.NewStore(20000))
			write := alloyDBLogWriter(func() *logging.Server { return srv })
			at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
			text := "2026-12-13 10:00:00.000 UTC [42]: [7-1] db=shop,user=app LOG:  duration: 0.050 ms  plan:\nQuery Text: " +
				strings.Repeat("INSERT INTO spatial_ref_sys VALUES (2000, 'EPSG');\n", kind.text/52+1)
			b.SetBytes(int64(len(text)))
			b.ResetTimer()
			// The lines go as the collector hands them over: a batch of
			// those one read of the log held.
			batch := make([]alloydb.LogLine, 0, 256)
			for i := 0; i < b.N; i++ {
				batch = append(batch, alloydb.LogLine{Instance: "projects/proj-1/locations/us-central1/clusters/c/instances/i", Project: "proj-1",
					Location: "us-central1", Cluster: "c", InstanceID: "i", Severity: "INFO", At: at.Add(time.Duration(i)), Text: text,
					Fields: map[string]string{"process_id": "42", "session_id": "6750a1b2.2a", "session_line_num": strconv.Itoa(i),
						"command_tag": "CREATE EXTENSION", "application_name": "psql", "backend_type": "client backend"}})
				if len(batch) == cap(batch) || i == b.N-1 {
					write(batch)
					batch = batch[:0]
				}
			}
		})
	}
}
