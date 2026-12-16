package logging

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

// liveHeapPeak2895 samples the live heap (as of each collection) until
// stop is called, which returns the highest (as
// TestTelemetryBurstMemoryBound2875 measures the collector's).
func liveHeapPeak2895() (stop func() uint64) {
	var peak atomic.Uint64
	done, quit := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			metrics.Read(sample)
			if v := sample[0].Value.Uint64(); v > peak.Load() {
				peak.Store(v)
			}
			select {
			case <-quit:
				return
			case <-tick.C:
			}
		}
	}()
	return func() uint64 { close(quit); <-done; return peak.Load() }
}

// burst2895 writes n entries of about 250 KiB each, every one its own
// text, to proj-1's log, into a store that holds 16 MiB in memory and
// spills the rest: n*250 KiB in all, almost all of it on disk.
func burst2895(t *testing.T, n int) (*Server, *Admin) {
	t.Helper()
	st := NewStore()
	st.SetSpillDir(t.TempDir())
	st.SetResidentLimit(16 << 20)
	srv := NewServer(st)
	a := NewAdmin(store.NewMemory())
	srv.UseAdmin(a)
	ctx := context.Background()
	at := time.Now().Add(-time.Minute)
	body := strings.Repeat("INSERT INTO tiger.state_lookup VALUES (25, 'MA', 'Massachusetts');\n", 250<<10/67)
	for i := 0; i < n; i++ {
		e := &loggingpb.LogEntry{LogName: "projects/proj-1/logs/postgres.log", Resource: &monitoredres.MonitoredResource{Type: "global"},
			Timestamp: timestamppb.New(at.Add(time.Duration(i))), InsertId: fmt.Sprintf("e%06d", i),
			Payload: &loggingpb.LogEntry_TextPayload{TextPayload: fmt.Sprintf("tiger-%d\n", i) + body}}
		if _, err := srv.WriteLogEntries(ctx, &loggingpb.WriteLogEntriesRequest{Entries: []*loggingpb.LogEntry{e}}); err != nil {
			t.Fatal(err)
		}
	}
	return srv, a
}

// streamObjects is a Cloud Storage that takes objects streamed, keeping
// only their sizes and line counts.
type streamObjects struct {
	mu           sync.Mutex
	bytes, lines int64
	whole        int // objects written through WriteObject
}

func (s *streamObjects) WriteObject(_ context.Context, _, _, _ string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.whole++
	s.bytes += int64(len(data))
	s.lines += int64(strings.Count(string(data), "\n"))
	return nil
}

func (s *streamObjects) WriteObjectFrom(_ context.Context, _, _, _ string, body io.Reader, size int64) error {
	r := bufio.NewReaderSize(body, 1<<20)
	var n, lines int64
	for {
		line, err := r.ReadSlice('\n')
		n += int64(len(line))
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		lines++
	}
	if n != size {
		return fmt.Errorf("read %d bytes, told %d", n, size)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bytes += n
	s.lines += lines
	return nil
}

// TestCopyStreamsFromSpill2895: CopyLogEntries of a bucket whose entries
// are 600 MB, spilled to disk, holds one entry's body at a time, not the
// bucket's (#2895): the live heap stays under 160 MB while it copies all
// of them. Before #2895 a copy read every spilled body back at once.
func TestCopyStreamsFromSpill2895(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 600 MB of entries")
	}
	if raceEnabled {
		t.Skip("the race detector makes 600 MB of writes take minutes")
	}
	const n = 2400
	srv, a := burst2895(t, n)
	objs := &streamObjects{}
	a.UseStorage(objs)
	a.copies.delay = time.Millisecond
	cs := a.ConfigServer()
	ctx := context.Background()
	runtime.GC()
	stop := liveHeapPeak2895()
	op, err := cs.CopyLogEntries(ctx, &loggingpb.CopyLogEntriesRequest{Name: g2895 + "/buckets/_Default",
		Filter: `logName="projects/proj-1/logs/postgres.log"`, Destination: "storage.googleapis.com/copies"})
	if err != nil {
		stop()
		t.Fatal(err)
	}
	ops := a.OperationsServer()
	deadline := time.Now().Add(2 * time.Minute)
	for !op.GetDone() {
		if time.Now().After(deadline) {
			stop()
			t.Fatalf("the copy did not finish: %v", op)
		}
		runtime.Gosched()
		if op, err = ops.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: op.GetName()}); err != nil {
			stop()
			t.Fatal(err)
		}
	}
	peak := stop()
	if op.GetError() != nil {
		t.Fatalf("copy failed: %v", op.GetError())
	}
	t.Logf("%d entries, %d MB copied; live heap peak %d MB", objs.lines, objs.bytes>>20, peak>>20)
	if objs.lines != n || objs.whole != 0 {
		t.Errorf("copied %d entries (%d objects whole), want %d, streamed", objs.lines, objs.whole, n)
	}
	if peak > 160<<20 {
		t.Errorf("the copy's live heap reached %d MB over a 600 MB bucket: want under 160 MB", peak>>20)
	}
	_ = srv
}

// countLinked is a LinkedDatasets that counts the rows streamed into it,
// and the largest batch.
type countLinked struct {
	mu        sync.Mutex
	rows, max int
}

func (c *countLinked) Create(context.Context, string, string, string, []Field, []LinkedView) error {
	return nil
}
func (c *countLinked) Append(_ context.Context, _, _ string, rows []map[string]any, _ []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rows += len(rows)
	c.max = max(c.max, len(rows))
	return nil
}
func (c *countLinked) Delete(context.Context, string, string) error         { return nil }
func (c *countLinked) Exists(context.Context, string, string) (bool, error) { return true, nil }

// TestAnalyticsStreamsFromSpill2895: a Log Analytics query's dataset, and
// a link's, is filled from a 600 MB bucket, spilled to disk, a batch of at
// most 500 rows and 10 MB at a time (#2895): the live heap stays under
// 160 MB, where before every spilled body was read back at once.
func TestAnalyticsStreamsFromSpill2895(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 600 MB of entries")
	}
	if raceEnabled {
		t.Skip("the race detector makes 600 MB of writes take minutes")
	}
	const n = 2400
	_, a := burst2895(t, n)
	linked := &countLinked{}
	a.UseLinkedDatasets(linked)
	cs := a.ConfigServer()
	ctx := context.Background()
	if _, err := cs.UpdateBucket(ctx, &loggingpb.UpdateBucketRequest{Name: g2895 + "/buckets/_Default",
		Bucket: &loggingpb.LogBucket{AnalyticsEnabled: true}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"analytics_enabled"}}}); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	stop := liveHeapPeak2895()
	_, _, drop, err := a.AnalyticsDataset(ctx, g2895+"/buckets/_Default", "")
	peak := stop()
	if err != nil {
		t.Fatal(err)
	}
	drop()
	t.Logf("%d rows, batches of at most %d; live heap peak %d MB", linked.rows, linked.max, peak>>20)
	if linked.rows != n || linked.max > 500 {
		t.Errorf("filled %d rows in batches of up to %d, want %d in batches of at most 500", linked.rows, linked.max, n)
	}
	if peak > 160<<20 {
		t.Errorf("filling the dataset, the live heap reached %d MB over a 600 MB bucket: want under 160 MB", peak>>20)
	}

	// A link's dataset is filled the same way.
	linked.rows, linked.max = 0, 0
	runtime.GC()
	stop = liveHeapPeak2895()
	_, err = cs.CreateLink(ctx, &loggingpb.CreateLinkRequest{Parent: g2895 + "/buckets/_Default", LinkId: "l2895",
		Link: &loggingpb.Link{}})
	peak = stop()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("link: %d rows; live heap peak %d MB", linked.rows, peak>>20)
	if linked.rows != n {
		t.Errorf("the link's dataset has %d rows, want %d", linked.rows, n)
	}
	if peak > 160<<20 {
		t.Errorf("filling the link's dataset, the live heap reached %d MB: want under 160 MB", peak>>20)
	}
}

// TestStreamSkipsEntriesGoneSinceItsSnapshot2895: a stream of a bucket
// reads each spilled body back as it reaches it, so an entry deleted (or
// aged out) after the snapshot is skipped, never handed out as its
// body-less stub; the others come whole. A copy spools its entries when it
// starts, so it copies them all whatever is deleted before it runs.
func TestStreamSkipsEntriesGoneSinceItsSnapshot2895(t *testing.T) {
	srv, a := burst2895(t, 8)
	srv.store.SetResidentLimit(1 << 20)
	ctx := context.Background()
	if len(srv.store.spilled) < 4 {
		t.Fatal("nothing spilled")
	}
	if _, err := srv.WriteLogEntries(ctx, &loggingpb.WriteLogEntriesRequest{Entries: []*loggingpb.LogEntry{{
		LogName: "projects/proj-1/logs/other", Resource: &monitoredres.MonitoredResource{Type: "global"},
		InsertId: "other", Payload: &loggingpb.LogEntry_TextPayload{TextPayload: strings.Repeat("o", 250<<10)}}}}); err != nil {
		t.Fatal(err)
	}
	ref := bucketRef{parent: projectParent("proj-1"), location: "global", bucket: bucketDefault}
	each, release, err := srv.streamBucket(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	objs := &streamObjects{}
	a.UseStorage(objs)
	a.copies.delay = time.Millisecond
	op, err := a.ConfigServer().CopyLogEntries(ctx, &loggingpb.CopyLogEntriesRequest{Name: g2895 + "/buckets/_Default",
		Destination: "storage.googleapis.com/copies"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.DeleteLog(ctx, &loggingpb.DeleteLogRequest{LogName: "projects/proj-1/logs/postgres.log"}); err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := each(func(e *loggingpb.LogEntry) error {
		if e.GetPayload() == nil {
			t.Errorf("entry %s streamed without its payload", e.GetInsertId())
		}
		got = append(got, e.GetInsertId())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	release()
	if len(got) != 1 || got[0] != "other" {
		t.Errorf("streamed %v after the log's deletion, want [other]", got)
	}
	if srv.store.pins != 0 || srv.store.dead != nil {
		t.Errorf("released, the store still has %d pins, %d dead", srv.store.pins, len(srv.store.dead))
	}
	// The copy has its 9 entries, spooled before the deletion.
	deadline := time.Now().Add(time.Minute)
	for !op.GetDone() {
		if time.Now().After(deadline) {
			t.Fatalf("the copy did not finish: %v", op)
		}
		runtime.Gosched()
		if op, err = a.OperationsServer().GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: op.GetName()}); err != nil {
			t.Fatal(err)
		}
	}
	if op.GetError() != nil || objs.lines != 9 {
		t.Errorf("the copy wrote %d entries (error %v), want the 9 stored when it started", objs.lines, op.GetError())
	}
}
