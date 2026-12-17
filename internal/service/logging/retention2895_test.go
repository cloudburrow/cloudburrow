package logging

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

// retentionFixture is a Server and Admin on clocks the test moves: the
// Logging clock (Advance) and the Admin's, which purges deleted buckets.
type retentionFixture struct {
	t     *testing.T
	ctx   context.Context
	srv   *Server
	a     *Admin
	cs    loggingpb.ConfigServiceV2Server
	base  time.Time
	mu    sync.Mutex
	admin time.Time
}

const g2895 = "projects/proj-1/locations/global"

func newRetentionFixture(t *testing.T) *retentionFixture {
	f := &retentionFixture{t: t, ctx: context.Background(), base: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	f.admin = f.base
	f.srv = NewServer(NewStore())
	f.srv.now = func() time.Time { return f.base }
	f.a = NewAdmin(store.NewMemory())
	f.a.now = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.admin }
	f.srv.UseAdmin(f.a)
	f.cs = f.a.ConfigServer()
	return f
}

func (f *retentionFixture) bucket(id string, days int32) {
	f.t.Helper()
	if _, err := f.cs.CreateBucket(f.ctx, &loggingpb.CreateBucketRequest{Parent: g2895, BucketId: id,
		Bucket: &loggingpb.LogBucket{RetentionDays: days}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *retentionFixture) sink(id, logID, bucket string) {
	f.t.Helper()
	if _, err := f.cs.CreateSink(f.ctx, &loggingpb.CreateSinkRequest{Parent: "projects/proj-1", Sink: &loggingpb.LogSink{Name: id,
		Destination: "logging.googleapis.com/" + g2895 + "/buckets/" + bucket, Filter: `LOG_ID("` + logID + `")`}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *retentionFixture) retention(bucket string, days int32) {
	f.t.Helper()
	if _, err := f.cs.UpdateBucket(f.ctx, &loggingpb.UpdateBucketRequest{Name: g2895 + "/buckets/" + bucket,
		Bucket: &loggingpb.LogBucket{RetentionDays: days}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"retention_days"}}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *retentionFixture) write(logID string, ts time.Time) {
	f.t.Helper()
	if _, err := f.srv.WriteLogEntries(f.ctx, &loggingpb.WriteLogEntriesRequest{Entries: []*loggingpb.LogEntry{{
		LogName: "projects/proj-1/logs/" + logID, Resource: &monitoredres.MonitoredResource{Type: "global"},
		Timestamp: timestamppb.New(ts), InsertId: logID, Payload: &loggingpb.LogEntry_TextPayload{TextPayload: logID}}}}); err != nil {
		f.t.Fatal(err)
	}
}

// stored are the insert IDs of the entries the store holds, in order.
func (f *retentionFixture) stored() []string {
	var out []string
	f.srv.store.mu.Lock()
	for _, e := range f.srv.store.entries {
		out = append(out, e.GetInsertId())
	}
	f.srv.store.mu.Unlock()
	sort.Strings(out)
	return out
}

// listed are the insert IDs a read of name lists.
func (f *retentionFixture) listed(name string) []string {
	f.t.Helper()
	resp, err := f.srv.ListLogEntries(f.ctx, &loggingpb.ListLogEntriesRequest{ResourceNames: []string{name}})
	if err != nil {
		f.t.Fatalf("ListLogEntries %s: %v", name, err)
	}
	var out []string
	for _, e := range resp.GetEntries() {
		out = append(out, e.GetInsertId())
	}
	sort.Strings(out)
	return out
}

func (f *retentionFixture) advance(d time.Duration) { f.srv.Advance(f.ctx, d) }

func same(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestRetentionAgesEntriesOut2895: the store keeps an entry while any
// bucket holding it keeps it, by the bucket's retention_days from the
// entry's timestamp, and lets it go once none does: _Default's 30 days,
// _Required's 400, a user bucket's own (5 and 100 here), and no count
// bound (#2895).
func TestRetentionAgesEntriesOut2895(t *testing.T) {
	f := newRetentionFixture(t)
	f.bucket("brief", 5)
	f.bucket("long", 100)
	f.sink("to-brief", "brief", "brief")
	f.sink("to-long", "keep", "long")
	audit := "cloudaudit.googleapis.com%2Factivity"
	f.write("app", f.base)
	f.write("brief", f.base)
	f.write("keep", f.base)
	f.write(audit, f.base)
	all := []string{"app", "brief", audit, "keep"}
	sort.Strings(all)
	if got := f.stored(); !same(got, all...) {
		t.Fatalf("stored %v, want %v", got, all)
	}

	// Day 6: brief's bucket no longer shows it, but _Default does.
	f.advance(6 * 24 * time.Hour)
	if got := f.stored(); !same(got, all...) {
		t.Errorf("day 6: stored %v, want %v", got, all)
	}
	if got := f.listed(g2895 + "/buckets/brief/views/_AllLogs"); len(got) != 0 {
		t.Errorf("day 6: the brief bucket lists %v, want nothing", got)
	}
	if got := f.listed("projects/proj-1"); !same(got, all...) {
		t.Errorf("day 6: the project lists %v, want %v", got, all)
	}

	// Day 31: _Default has aged everything out; long keeps keep, and
	// _Required the audit entry.
	f.advance(25 * 24 * time.Hour)
	if got := f.stored(); !same(got, audit, "keep") {
		t.Errorf("day 31: stored %v, want [%s keep]", got, audit)
	}
	if got := f.listed("projects/proj-1"); !same(got, audit) {
		t.Errorf("day 31: the project lists %v, want the audit entry", got)
	}
	if got := f.listed(g2895 + "/buckets/long/views/_AllLogs"); !same(got, "keep") {
		t.Errorf("day 31: the long bucket lists %v, want [keep]", got)
	}

	// Day 101 and day 401.
	f.advance(70 * 24 * time.Hour)
	if got := f.stored(); !same(got, audit) {
		t.Errorf("day 101: stored %v, want [%s]", got, audit)
	}
	f.advance(299 * 24 * time.Hour)
	if got := f.stored(); !same(got, audit) {
		t.Errorf("day 400: stored %v, want [%s]", got, audit)
	}
	f.advance(24*time.Hour + time.Second)
	if got := f.stored(); len(got) != 0 {
		t.Errorf("day 401: stored %v, want nothing", got)
	}
}

// TestRetentionGracePeriod2895: "If you shorten the retention period of a
// log bucket, then there is a 7-day grace period in which expired logs
// aren't deleted. You can't query or view the expired logs but, within
// those 7 days, you can restore full access by extending the bucket's
// retention period" (docs.cloud.google.com/logging/docs/buckets); after
// them, "Logs can't be recovered".
func TestRetentionGracePeriod2895(t *testing.T) {
	f := newRetentionFixture(t)
	f.write("old", f.base.Add(-10*24*time.Hour))
	f.write("new", f.base)
	f.retention("_Default", 1)
	if got := f.listed("projects/proj-1"); !same(got, "new") {
		t.Errorf("at a 1-day retention the project lists %v, want [new]", got)
	}
	f.advance(2 * 24 * time.Hour)
	if got := f.listed("projects/proj-1"); len(got) != 0 {
		t.Errorf("two days on, the project lists %v, want nothing", got)
	}
	if got := f.stored(); !same(got, "new", "old") {
		t.Errorf("in the grace period, stored %v, want both", got)
	}
	// Extended within the 7 days: both are back.
	f.retention("_Default", 30)
	if got := f.listed("projects/proj-1"); !same(got, "new", "old") {
		t.Errorf("extended in the grace period, the project lists %v, want both", got)
	}

	// Shortened again, and past the 7 days: gone for good.
	f.retention("_Default", 1)
	f.advance(7*24*time.Hour - time.Second)
	if got := f.stored(); !same(got, "new", "old") {
		t.Errorf("at the grace period's end, stored %v, want both", got)
	}
	f.advance(time.Second)
	if got := f.stored(); len(got) != 0 {
		t.Errorf("after the grace period, stored %v, want nothing", got)
	}
	f.retention("_Default", 30)
	if got := f.listed("projects/proj-1"); len(got) != 0 {
		t.Errorf("extended after the grace period, the project lists %v, want nothing", got)
	}

	// Extending applies going forward: an entry is kept by the longer
	// retention.
	f.write("later", f.srv.clock())
	f.retention("_Default", 60)
	f.advance(45 * 24 * time.Hour)
	if got := f.listed("projects/proj-1"); !same(got, "later") {
		t.Errorf("45 days on at 60 days' retention, the project lists %v, want [later]", got)
	}
}

// TestRetentionDeletedBucket2895: a deleted bucket is DELETE_REQUESTED for
// 7 days, still routed to and restorable, so it keeps its entries by its
// retention; once purged it holds nothing.
func TestRetentionDeletedBucket2895(t *testing.T) {
	f := newRetentionFixture(t)
	f.bucket("b", 100)
	f.sink("to-b", "x", "b")
	f.write("x", f.base)
	f.advance(31 * 24 * time.Hour) // past _Default's retention: only b holds it
	if got := f.stored(); !same(got, "x") {
		t.Fatalf("stored %v, want [x]", got)
	}
	if _, err := f.cs.DeleteBucket(f.ctx, &loggingpb.DeleteBucketRequest{Name: g2895 + "/buckets/b"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.admin = f.admin.Add(6 * 24 * time.Hour)
	f.mu.Unlock()
	f.srv.ExpireEntries()
	if got := f.stored(); !same(got, "x") {
		t.Errorf("bucket pending deletion: stored %v, want [x]", got)
	}
	if _, err := f.cs.UndeleteBucket(f.ctx, &loggingpb.UndeleteBucketRequest{Name: g2895 + "/buckets/b"}); err != nil {
		t.Fatal(err)
	}
	if got := f.listed(g2895 + "/buckets/b/views/_AllLogs"); !same(got, "x") {
		t.Errorf("undeleted, the bucket lists %v, want [x]", got)
	}
	if _, err := f.cs.DeleteBucket(f.ctx, &loggingpb.DeleteBucketRequest{Name: g2895 + "/buckets/b"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.admin = f.admin.Add(7*24*time.Hour + time.Second)
	f.mu.Unlock()
	f.srv.ExpireEntries()
	if got := f.stored(); len(got) != 0 {
		t.Errorf("bucket purged: stored %v, want nothing", got)
	}
}

// TestRetentionOnWrites2895: writes age entries out, at most every
// expireEvery of the Logging clock ("Retention enforcement is an
// eventually-consistent process"). An entry written older than its
// bucket's retention is accepted, never listed, and "stored and then
// eventually purged" (docs.cloud.google.com/logging/docs/buckets).
func TestRetentionOnWrites2895(t *testing.T) {
	f := newRetentionFixture(t)
	now := f.base
	f.srv.now = func() time.Time { return now }
	f.write("first", now)
	f.write("stale", now.Add(-40*24*time.Hour))
	if got := f.stored(); !same(got, "first", "stale") {
		t.Errorf("within a minute of the last sweep, stored %v, want both", got)
	}
	if got := f.listed("projects/proj-1"); !same(got, "first") {
		t.Errorf("the project lists %v, want [first]", got)
	}
	now = now.Add(expireEvery)
	f.write("next", now)
	if got := f.stored(); !same(got, "first", "next") {
		t.Errorf("a minute on, stored %v, want the stale entry gone", got)
	}
}
