package logging

import (
	"strings"
	"testing"
	"unicode/utf8"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	mrpb "google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/proto"
)

// TestFitEntry2659: a text entry over 256 KiB is truncated to fit, at a
// character's boundary, and accepted; one within is left alone.
func TestFitEntry2659(t *testing.T) {
	text := "LOG:  duration: 1.0 ms  plan:\n" + strings.Repeat("é", 600<<10)
	e := &loggingpb.LogEntry{LogName: "projects/proj-1/logs/alloydb.googleapis.com%2Fpostgres.log",
		Labels:  map[string]string{"process_id": "42"},
		Payload: &loggingpb.LogEntry_TextPayload{TextPayload: text}}
	if !FitEntry(e) {
		t.Fatal("not truncated")
	}
	got := e.GetTextPayload()
	if n := proto.Size(e); n > MaxEntryBytes || n < MaxEntryBytes-8 {
		t.Errorf("entry is %d bytes, want just within %d", n, MaxEntryBytes)
	}
	if !utf8.ValidString(got) || !strings.HasPrefix(text, got) {
		t.Errorf("truncated text is not a valid prefix of the line")
	}
	srv := NewServer(NewStore(100))
	if _, err := srv.WriteLogEntries(t.Context(), &loggingpb.WriteLogEntriesRequest{
		Resource: &mrpb.MonitoredResource{Type: "global"}, Entries: []*loggingpb.LogEntry{e}}); err != nil {
		t.Errorf("write of the truncated entry: %v", err)
	}
	small := &loggingpb.LogEntry{Payload: &loggingpb.LogEntry_TextPayload{TextPayload: "short"}}
	if FitEntry(small) || small.GetTextPayload() != "short" {
		t.Errorf("an entry within the limit was changed")
	}
	js := &loggingpb.LogEntry{Payload: &loggingpb.LogEntry_JsonPayload{}}
	if FitEntry(js) {
		t.Errorf("a jsonPayload entry was truncated")
	}
}
