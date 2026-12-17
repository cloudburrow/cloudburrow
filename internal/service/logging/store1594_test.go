package logging

import (
	"fmt"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A store whose oldest entries age out as new ones come in (retention.go,
// #2895; a count bound before it) drops them without allocating the whole
// slice again at each write (#1594), and keeps the entries inside the
// retention. A write between sweeps allocates nothing for the sweep.
func TestStoreAtRetentionWritesInPlace(t *testing.T) {
	const held = 1000
	s := NewStore()
	srv := NewServer(s)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// AllocsPerRun writes once more than it measures: 1,010 + 101 writes.
	entries := make([]*loggingpb.LogEntry, held+10+101)
	for i := range entries {
		entries[i] = &loggingpb.LogEntry{LogName: "projects/p/logs/l", InsertId: fmt.Sprint(i),
			Timestamp: timestamppb.New(base.Add(time.Duration(i) * time.Second))}
	}
	for i := 0; i < held+10; i++ {
		s.append(entries[i:i+1], nil)
	}
	cutoff := base.Add(10 * time.Second)
	keep := func(e *loggingpb.LogEntry, _ *route) bool { return !e.GetTimestamp().AsTime().Before(cutoff) }
	if gone := s.expire(keep); gone != 10 {
		t.Fatalf("%d entries aged out, want 10", gone)
	}
	srv.nextSweep = base.Add(time.Hour)
	next := held + 10
	if allocs := testing.AllocsPerRun(100, func() {
		s.append(entries[next:next+1], nil)
		next++
		cutoff = cutoff.Add(time.Second)
		s.expire(keep)
		srv.expireDue(base)
	}); allocs > 0 {
		t.Errorf("a write to a store at its retention made %.0f allocations, want none", allocs)
	}
	got := s.snapshot()
	if len(got) != held {
		t.Fatalf("store holds %d entries, want %d", len(got), held)
	}
	if got[0].GetInsertId() != "111" || got[held-1].GetInsertId() != "1110" {
		t.Errorf("store runs %s..%s, want 111..1110", got[0].GetInsertId(), got[held-1].GetInsertId())
	}
}
