package logging

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unsafe"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestStoreSpillsBytes2875: the store holds no more than its resident
// limit of entries in memory, and keeps every entry past it: the oldest
// go to the spill file, and read back whole (main run 49172733506: a byte
// bound that dropped them lost TestAlloyDBExtensions2311's plans). A
// reset, a project's purge and DeleteLog give their bytes back, on disk
// too.
func TestStoreSpillsBytes2875(t *testing.T) {
	s := NewStore()
	if s.residentLimit != DefaultResidentBytes {
		t.Fatalf("resident limit %d, want %d", s.residentLimit, DefaultResidentBytes)
	}
	s.SetSpillDir(t.TempDir())
	s.SetResidentLimit(1 << 20)
	entry := func(project string, i int) *loggingpb.LogEntry {
		return &loggingpb.LogEntry{LogName: "projects/" + project + "/logs/big", InsertId: fmt.Sprint(i),
			Payload: &loggingpb.LogEntry_TextPayload{TextPayload: fmt.Sprintf("%d:", i) + strings.Repeat("x", 100<<10)}}
	}
	for i := 0; i < 30; i++ {
		s.append([]*loggingpb.LogEntry{entry("proj-a", i)}, nil)
	}
	got := s.snapshot()
	resident := int64(0)
	for _, e := range got {
		resident += int64(proto.Size(e))
	}
	if resident > 1<<20 || resident != s.bytes {
		t.Errorf("store holds %d bytes in memory (counted %d), want at most %d", resident, s.bytes, 1<<20)
	}
	if len(got) != 30 || len(s.spilled) < 20 {
		t.Fatalf("store holds %d entries, %d spilled: want all 30, 20 or more spilled", len(got), len(s.spilled))
	}
	for i, e := range got {
		whole, err := s.full(e)
		if err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(whole, entry("proj-a", i)) {
			t.Fatalf("entry %d read back is not the one written", i)
		}
		if n := s.size(e); n != proto.Size(whole) {
			t.Errorf("entry %d: size %d, want %d", i, n, proto.Size(whole))
		}
	}
	if _, spilled := s.spilled[got[0]]; !spilled || got[0].GetPayload() != nil || got[0].GetInsertId() != "0" {
		t.Errorf("the oldest entry is not a spilled stub: %v", got[0])
	}
	s.append([]*loggingpb.LogEntry{entry("proj-b", 30)}, nil)
	s.ResetProject("proj-a")
	if want := int64(proto.Size(entry("proj-b", 30))); s.bytes != want || len(s.spilled) != 0 || s.spill != nil {
		t.Errorf("after proj-a's purge, %d bytes counted (want %d), %d spilled, spill file %v", s.bytes, want, len(s.spilled), s.spill != nil)
	}
	srv := NewServer(s)
	if _, err := srv.DeleteLog(context.Background(), &loggingpb.DeleteLogRequest{LogName: "projects/proj-b/logs/big"}); err != nil {
		t.Fatal(err)
	}
	if s.bytes != 0 || len(s.snapshot()) != 0 {
		t.Errorf("after DeleteLog, %d bytes counted, %d entries", s.bytes, len(s.snapshot()))
	}
	for i := 0; i < 30; i++ {
		s.append([]*loggingpb.LogEntry{entry("proj-a", i)}, nil)
	}
	s.Reset()
	if s.bytes != 0 || len(s.spilled) != 0 || s.spill != nil {
		t.Errorf("after Reset, %d bytes counted, %d spilled", s.bytes, len(s.spilled))
	}
}

// TestStoreSpillCompacts2875: entries aged out (retention.go, #2895)
// leave dead records in the spill file, which is rewritten without them
// once they are most of it, and every entry still held reads back whole.
func TestStoreSpillCompacts2875(t *testing.T) {
	s := NewStore()
	s.SetSpillDir(t.TempDir())
	s.SetResidentLimit(1 << 20)
	// Random-ish text, so zstd keeps most of each 256 KiB: 400 entries
	// write 100 MB to the spill file, of which 40 entries live.
	text := func(i int) string {
		var b strings.Builder
		x := uint64(i)*0x9e3779b97f4a7c15 + 1
		for b.Len() < 250<<10 {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			fmt.Fprintf(&b, "%016x", x)
		}
		return b.String()
	}
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 400; i++ {
		s.append([]*loggingpb.LogEntry{{LogName: "projects/p/logs/l", InsertId: fmt.Sprint(i),
			Timestamp: timestamppb.New(base.Add(time.Duration(i) * time.Second)),
			Payload:   &loggingpb.LogEntry_TextPayload{TextPayload: text(i)}}}, nil)
		// The newest 40 are inside the retention.
		cutoff := base.Add(time.Duration(i-39) * time.Second)
		s.expire(func(e *loggingpb.LogEntry, _ *route) bool { return !e.GetTimestamp().AsTime().Before(cutoff) })
	}
	if s.spill == nil || s.spill.end > max(spillCompactMin, 2*s.spill.live) {
		t.Fatalf("spill file not compacted: %+v", s.spill)
	}
	got := s.snapshot()
	if len(got) != 40 {
		t.Fatalf("%d entries held, want 40", len(got))
	}
	for i, e := range got {
		whole, err := s.full(e)
		if err != nil {
			t.Fatal(err)
		}
		if whole.GetInsertId() != fmt.Sprint(360+i) || whole.GetTextPayload() != text(360+i) {
			t.Fatalf("entry %d read back as %s, not whole", 360+i, whole.GetInsertId())
		}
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
