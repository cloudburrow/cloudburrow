package logging

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/proto"
)

// TestStoreBoundsBytes2875: the store keeps no more than its byte limit of
// entries, the newest, as it keeps no more than its count; a reset, a
// project's purge and DeleteLog give their bytes back.
func TestStoreBoundsBytes2875(t *testing.T) {
	s := NewStore(DefaultLimit)
	if s.byteLimit != DefaultByteLimit {
		t.Fatalf("byte limit %d, want %d", s.byteLimit, DefaultByteLimit)
	}
	s.SetByteLimit(1 << 20)
	entry := func(project string, i int) *loggingpb.LogEntry {
		return &loggingpb.LogEntry{LogName: "projects/" + project + "/logs/big", InsertId: fmt.Sprint(i),
			Payload: &loggingpb.LogEntry_TextPayload{TextPayload: strings.Repeat("x", 100<<10)}}
	}
	for i := 0; i < 30; i++ {
		s.append([]*loggingpb.LogEntry{entry("proj-a", i)}, nil)
	}
	got := s.snapshot()
	total := int64(0)
	for _, e := range got {
		total += int64(proto.Size(e))
	}
	if total > 1<<20 || total != s.bytes {
		t.Errorf("store holds %d bytes (counted %d), want at most %d", total, s.bytes, 1<<20)
	}
	if len(got) < 9 || got[len(got)-1].GetInsertId() != "29" || got[0].GetInsertId() != fmt.Sprint(30-len(got)) {
		t.Errorf("store holds %d entries, %s..%s: want the newest", len(got), got[0].GetInsertId(), got[len(got)-1].GetInsertId())
	}
	s.append([]*loggingpb.LogEntry{entry("proj-b", 30)}, nil)
	s.ResetProject("proj-a")
	if want := int64(proto.Size(entry("proj-b", 30))); s.bytes != want {
		t.Errorf("after proj-a's purge, %d bytes counted, want %d", s.bytes, want)
	}
	srv := NewServer(s)
	if _, err := srv.DeleteLog(context.Background(), &loggingpb.DeleteLogRequest{LogName: "projects/proj-b/logs/big"}); err != nil {
		t.Fatal(err)
	}
	if s.bytes != 0 || len(s.snapshot()) != 0 {
		t.Errorf("after DeleteLog, %d bytes counted, %d entries", s.bytes, len(s.snapshot()))
	}
	s.append([]*loggingpb.LogEntry{entry("proj-a", 31)}, nil)
	s.Reset()
	if s.bytes != 0 {
		t.Errorf("after Reset, %d bytes counted", s.bytes)
	}
}

// TestFitEntryCopiesWhatItKeeps2875: a truncated entry's text is a copy,
// not a cut of the line, which would keep the whole line alive with it.
func TestFitEntryCopiesWhatItKeeps2875(t *testing.T) {
	line := strings.Repeat("y", 1<<20)
	e := &loggingpb.LogEntry{LogName: "projects/proj-1/logs/x", Payload: &loggingpb.LogEntry_TextPayload{TextPayload: line}}
	if !FitEntry(e) {
		t.Fatal("not truncated")
	}
	kept := e.GetTextPayload()
	start, end := uintptr(unsafe.Pointer(unsafe.StringData(line))), uintptr(unsafe.Pointer(unsafe.StringData(line)))+uintptr(len(line))
	if p := uintptr(unsafe.Pointer(unsafe.StringData(kept))); p >= start && p < end {
		t.Error("the truncated text is a cut of the line")
	}
	if !strings.HasPrefix(line, kept) || len(kept) >= len(line) {
		t.Errorf("kept %d bytes, not a prefix of the line", len(kept))
	}
}
