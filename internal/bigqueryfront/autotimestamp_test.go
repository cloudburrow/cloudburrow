package bigqueryfront

import (
	"testing"
	"time"
)

// TestInsertAutoTimestamp (#2256): a TIMESTAMP value "AUTO", which Google's
// Spanner change streams to BigQuery template streams as each row's
// _metadata_big_query_commit_timestamp, is stored as the time the row is
// inserted; other text is still checked.
func TestInsertAutoTimestamp(t *testing.T) {
	fields := []field{{Name: "ts", Type: "TIMESTAMP", Mode: "NULLABLE"}}
	before := time.Now().UTC().Add(-time.Second)
	out, errs := checkRow(fields, map[string]any{"ts": "AUTO"}, false)
	if len(errs) != 0 {
		t.Fatalf("AUTO: %v", errs)
	}
	s, _ := out["ts"].(string)
	if !validTimestamp(s) {
		t.Fatalf("AUTO is stored as %q, not a timestamp", s)
	}
	got, err := time.Parse("2006-01-02 15:04:05.999999 MST", s)
	if err != nil || got.Before(before) || got.After(time.Now().UTC().Add(time.Second)) {
		t.Errorf("AUTO is stored as %q (%v); want the insert's time", s, err)
	}
	if _, errs := checkRow(fields, map[string]any{"ts": "now"}, false); len(errs) != 1 {
		t.Errorf("now: %v; want it refused, not a timestamp", errs)
	}
}
