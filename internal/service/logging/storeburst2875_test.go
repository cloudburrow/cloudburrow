package logging

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestBurstKeepsEarlierEntries2875 is main run 49172733506 (Landing 213):
// TestAlloyDBExtensions2311 wrote an auto_explain plan marked
// "ae2311-on-…", then postgis_tiger_geocoder's script flooded postgres.log
// with 256 KiB plans, and the plan was gone when the test listed it: the
// store dropped its oldest entries past 1 GiB (#2875). Cloud Logging keeps
// a bucket's entries for its retention (30 days for _Default), whatever
// their size, so the store keeps them: past its memory budget it moves the
// oldest entries' bodies to disk, and every read still finds them.
func TestBurstKeepsEarlierEntries2875(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 1.1 GiB of entries")
	}
	if raceEnabled {
		t.Skip("the race detector makes 1.1 GiB of writes take minutes")
	}
	srv := NewServer(NewStore(DefaultLimit))
	ctx := context.Background()
	const logName = "projects/proj-1/logs/alloydb.googleapis.com%2Fpostgres.log"
	res := &monitoredres.MonitoredResource{Type: "alloydb.googleapis.com/Instance", Labels: map[string]string{"resource_container": "proj-1"}}
	at := time.Now().Add(-time.Minute)
	plan := func(mark string, n int) string {
		head := "2026-12-13 23:48:20.000 UTC [42]: [7-1] db=postgres,user=postgres LOG:  duration: 0.050 ms  plan:\nQuery Text: SELECT /* " +
			mark + " */ count(*) FROM generate_series(1, 3)\nAggregate  (cost=0.04..0.05 rows=1 width=8)\n  Output: count(*)\n" +
			"  ->  Function Scan on pg_catalog.generate_series  (cost=0.00..0.03 rows=3 width=0)\n"
		return head + strings.Repeat("INSERT INTO tiger.state_lookup VALUES (25, 'MA', 'Massachusetts');\n", max(n-len(head), 0)/67)
	}
	write := func(i int, text string) {
		t.Helper()
		e := &loggingpb.LogEntry{LogName: logName, Resource: res, Timestamp: timestamppb.New(at.Add(time.Duration(i))),
			InsertId: fmt.Sprintf("e%07d", i), Payload: &loggingpb.LogEntry_TextPayload{TextPayload: text}}
		if _, err := srv.WriteLogEntries(ctx, &loggingpb.WriteLogEntriesRequest{Entries: []*loggingpb.LogEntry{e}}); err != nil {
			t.Fatal(err)
		}
	}
	mark := "ae2311-on-1797205728184884778"
	write(0, plan(mark, 0))
	// The flood: 4,400 plans just under Cloud Logging's 256 KiB entry, each
	// its own text, 1.1 GiB in all.
	for i := 1; i <= 4400; i++ {
		write(i, plan(fmt.Sprintf("tiger-%d", i), MaxEntryBytes-2<<10))
	}
	// and the store's memory stays bounded (#2875's 1 GiB, kept): the
	// flood's bodies are on disk, past DefaultResidentBytes.
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if ms.HeapAlloc > 512<<20 {
		t.Errorf("the heap holds %d MB after a 1.1 GiB burst, want under 512 MB", ms.HeapAlloc>>20)
	}
	filter := `logName="` + logName + `" AND textPayload:"` + mark + `" AND textPayload:"plan:"`
	resp, err := srv.ListLogEntries(ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/proj-1"}, Filter: filter})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetEntries()) != 1 || !strings.Contains(resp.GetEntries()[0].GetTextPayload(), "Output: count(*)") {
		t.Fatalf("%s's plan: %d entries listed, want it, whole, after a 1.1 GiB burst", mark, len(resp.GetEntries()))
	}
	// Every entry is still there, the flood's last as its first.
	all, err := srv.ListLogEntries(ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/proj-1"},
		Filter: `logName="` + logName + `" AND textPayload:"tiger-4400 "`})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.GetEntries()) != 1 {
		t.Errorf("the flood's last plan: %d entries listed, want 1", len(all.GetEntries()))
	}
	first, err := srv.ListLogEntries(ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/proj-1"},
		Filter: `logName="` + logName + `"`, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if es := first.GetEntries(); len(es) != 2 || es[0].GetInsertId() != "e0000000" || len(es[1].GetTextPayload()) < MaxEntryBytes-3<<10 {
		t.Errorf("the first page: %d entries, want the mark's and the flood's first, whole", len(es))
	}
}

// TestBurstOfManyKeepsEarlierEntries2875: the same flood counted in
// entries. postgis_tiger_geocoder's script wrote about 24,000 plans (9.5
// GB of csvlog, at the synthetic burst's 10,956 entries in 4 GiB), more
// than the 20,000 entries the store kept before main run 49172733506, so
// the plan written before them went by the count bound as well.
func TestBurstOfManyKeepsEarlierEntries2875(t *testing.T) {
	srv := NewServer(NewStore(DefaultLimit))
	ctx := context.Background()
	const logName = "projects/proj-1/logs/alloydb.googleapis.com%2Fpostgres.log"
	res := &monitoredres.MonitoredResource{Type: "alloydb.googleapis.com/Instance", Labels: map[string]string{"resource_container": "proj-1"}}
	at := time.Now().Add(-time.Minute)
	var batch []*loggingpb.LogEntry
	for i := 0; i <= 30000; i++ {
		text := fmt.Sprintf("LOG:  duration: 0.050 ms  plan:\nQuery Text: SELECT /* tiger-%d */ 1", i)
		if i == 0 {
			text = "LOG:  duration: 0.050 ms  plan:\nQuery Text: SELECT /* ae2311-on-1 */ count(*) FROM generate_series(1, 3)"
		}
		batch = append(batch, &loggingpb.LogEntry{LogName: logName, Resource: res, Timestamp: timestamppb.New(at.Add(time.Duration(i))),
			Payload: &loggingpb.LogEntry_TextPayload{TextPayload: text}})
		if len(batch) == 1000 || i == 30000 {
			if _, err := srv.WriteLogEntries(ctx, &loggingpb.WriteLogEntriesRequest{Entries: batch}); err != nil {
				t.Fatal(err)
			}
			batch = nil
		}
	}
	resp, err := srv.ListLogEntries(ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{"projects/proj-1"},
		Filter: `logName="` + logName + `" AND textPayload:"ae2311-on-1" AND textPayload:"plan:"`})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetEntries()) != 1 {
		t.Fatalf("the plan written before 30,000 others: %d entries listed, want 1", len(resp.GetEntries()))
	}
}
