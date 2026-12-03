package spannerfront

// Lock statistics (#2388 round 2): SPANNER_SYS.LOCK_STATS_TOP_* and
// LOCK_STATS_TOTAL_*, and READ_STATS' AVG_LOCKING_DELAY_SECONDS, as
// Google's lock-statistics page describes them (re-read 2026-12-02:
// <https://docs.cloud.google.com/spanner/docs/introspection/lock-statistics>).
//
// The patched emulator (third_party/spanner-emulator patch 0008) makes a
// read-write transaction wait for another's lock, as Spanner's wound-wait
// does, and returns each wait whose request conflicted with a lock the
// holder took with the call that waited, in an x-cloudburrow-lock-wait-bin
// trailing metadata entry: the row key (range) of the conflict, the time
// waited and the conflicting requests (column, lock mode, transaction id).
// The front reads the entries off every data call (a client interceptor on
// its connection to the emulator), names each transaction by its tag, and
// adds the wait to the interval it ended in: to the TOP row of its row key
// and to the interval's TOTAL. A read's waits are its locking delay.

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// lockWaitTrailer is the emulator's trailing metadata key for a lock wait
// (patch 0008, frontend/server/handler.h).
const lockWaitTrailer = "x-cloudburrow-lock-wait-bin"

// dmlBytesTrailer is the emulator's trailing metadata key for a DML
// statement's bytes written, one entry a statement of the call, in order
// (patch 0009, frontend/server/handler.h; round 3 of #2388).
const dmlBytesTrailer = "x-cloudburrow-dml-bytes-written-bin"

// lockSamplesKept is SAMPLE_LOCK_REQUESTS' limit: "Maximum of 20 entries".
const lockSamplesKept = 20

// lockWaitWire is one trailer entry, as the emulator writes it.
type lockWaitWire struct {
	WaitSeconds      float64 `json:"wait_seconds"`
	RowRangeStartKey string  `json:"row_range_start_key"`
	Samples          []struct {
		Column        string `json:"column"`
		LockMode      string `json:"lock_mode"`
		TransactionID string `json:"transaction_id"`
	} `json:"samples"`
}

// lockSample is one of SAMPLE_LOCK_REQUESTS' entries.
type lockSample struct {
	Column string `json:"column"`
	Mode   string `json:"mode"`
	Tag    string `json:"tag,omitempty"`
}

// lockAcc is one row key range's (or, for a TOTAL table, every range's)
// lock waits in an interval.
type lockAcc struct {
	Key     string       `json:"key,omitempty"`
	Wait    float64      `json:"wait"`
	Samples []lockSample `json:"samples,omitempty"`
	// Dist is the waits' distribution, in microseconds (scale 1).
	Dist *expDist `json:"dist"`
}

func newLockAcc(key string) *lockAcc { return &lockAcc{Key: key, Dist: newDist(distScaleCount)} }

func (l *lockAcc) add(w lockWait) {
	l.Wait += w.seconds
	if l.Dist == nil {
		l.Dist = newDist(distScaleCount)
	}
	l.Dist.add(w.seconds * 1e6)
	for _, s := range w.samples {
		if len(l.Samples) >= lockSamplesKept {
			break
		}
		dup := false
		for _, x := range l.Samples {
			if x == s {
				dup = true
				break
			}
		}
		if !dup {
			l.Samples = append(l.Samples, s)
		}
	}
}

// lockWait is one wait the emulator reported, its transactions named.
type lockWait struct {
	db      string
	at      time.Time
	key     string
	seconds float64
	samples []lockSample
}

// recordLockWait adds a wait.
func (st *sysStats) recordLockWait(w lockWait) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for g := range statsGrains {
		iv := st.interval(w.db, g, w.at)
		if iv.Locks == nil {
			iv.Locks = map[string]*lockAcc{}
		}
		l := iv.Locks[w.key]
		if l == nil {
			l = newLockAcc(w.key)
			iv.Locks[w.key] = l
		}
		l.add(w)
		if iv.LTotal == nil {
			iv.LTotal = newLockAcc("")
		}
		iv.LTotal.add(lockWait{seconds: w.seconds})
	}
	st.touched(w.at)
}

// topLocks is an interval's TOP rows: "If Spanner is unable to store
// information about all row ranges", the ones with the most lock wait.
func topLocks(iv *statsInterval) []*lockAcc {
	out := make([]*lockAcc, 0, len(iv.Locks))
	for _, l := range iv.Locks {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Wait != out[j].Wait {
			return out[i].Wait > out[j].Wait
		}
		return out[i].Key < out[j].Key
	})
	if len(out) > statsTopN {
		out = out[:statsTopN]
	}
	return out
}

// lockEntry is a SAMPLE_LOCK_REQUESTS entry as the row writes it: a NULL
// transaction_tag for a transaction without one. UNVERIFIED (docs re-read
// 2026-12-02): Google's example shows tagged requests only.
type lockEntry struct {
	Column string  `json:"column"`
	Mode   string  `json:"lock_mode"`
	Tag    *string `json:"transaction_tag"`
}

func lockEntries(ss []lockSample) []lockEntry {
	out := make([]lockEntry, 0, len(ss))
	for _, s := range ss {
		e := lockEntry{Column: s.Column, Mode: s.Mode}
		if s.Tag != "" {
			tag := s.Tag
			e.Tag = &tag
		}
		out = append(out, e)
	}
	return out
}

func lockRow(at time.Time, l *lockAcc, top bool) []any {
	if !top {
		return []any{at, l.Wait, l.Dist, distJSON(l.Dist)}
	}
	entries := lockEntries(l.Samples)
	j, _ := json.Marshal(entries)
	return []any{at, []byte(l.Key), l.Wait, entries, string(j), l.Dist, distJSON(l.Dist)}
}

// --- reading the waits off the emulator's answers ----------------------------

// lockSink collects the lock waits of one call, for its caller (a read's
// locking delay).
type lockSink struct {
	mu   sync.Mutex
	wait time.Duration
	// dmlBytes are the call's statements' bytes written, when the
	// emulator reported them (round 3).
	dmlBytes []int64
	dmlKnown bool
}

// written are the bytes the call's DML statements wrote, a statement each,
// and whether the emulator reported them.
func (k *lockSink) written() ([]int64, bool) {
	if k == nil {
		return nil, false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]int64(nil), k.dmlBytes...), k.dmlKnown
}

type lockSinkKey struct{}

// withLockSink is ctx collecting the lock waits of the calls made with it.
func withLockSink(ctx context.Context) (context.Context, *lockSink) {
	k := &lockSink{}
	return context.WithValue(ctx, lockSinkKey{}, k), k
}

func (k *lockSink) total() time.Duration {
	if k == nil {
		return 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.wait
}

// lockedMethods are the emulator's calls that take locks.
var lockedMethods = map[string]bool{
	"/google.spanner.v1.Spanner/ExecuteSql":          true,
	"/google.spanner.v1.Spanner/ExecuteStreamingSql": true,
	"/google.spanner.v1.Spanner/ExecuteBatchDml":     true,
	"/google.spanner.v1.Spanner/Read":                true,
	"/google.spanner.v1.Spanner/StreamingRead":       true,
	"/google.spanner.v1.Spanner/Commit":              true,
}

// lockUnary is the client interceptor that reads a unary call's waits.
func (s *Instances) lockUnary(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if !lockedMethods[method] {
		return invoker(ctx, method, req, reply, cc, opts...)
	}
	var md metadata.MD
	err := invoker(ctx, method, req, reply, cc, append(opts, grpc.Trailer(&md))...)
	s.noteLockWaits(ctx, req, md)
	return err
}

// lockStream is the client interceptor that reads a stream's waits once it
// ends.
func (s *Instances) lockStream(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	cs, err := streamer(ctx, desc, cc, method, opts...)
	if err != nil || !lockedMethods[method] {
		return cs, err
	}
	return &lockClientStream{ClientStream: cs, s: s, ctx: ctx}, nil
}

type lockClientStream struct {
	grpc.ClientStream
	s    *Instances
	ctx  context.Context
	req  any
	once sync.Once
}

func (c *lockClientStream) SendMsg(m any) error {
	if c.req == nil {
		c.req = m
	}
	return c.ClientStream.SendMsg(m)
}

func (c *lockClientStream) RecvMsg(m any) error {
	err := c.ClientStream.RecvMsg(m)
	if err != nil {
		// the trailer is there once the stream has ended (io.EOF or an
		// error)
		c.once.Do(func() { c.s.noteLockWaits(c.ctx, c.req, c.ClientStream.Trailer()) })
	}
	return err
}

// noteLockWaits records the waits an answer to req carried.
func (s *Instances) noteLockWaits(ctx context.Context, req any, md metadata.MD) {
	sink, _ := ctx.Value(lockSinkKey{}).(*lockSink)
	if dml := md.Get(dmlBytesTrailer); len(dml) > 0 && sink != nil {
		sink.mu.Lock()
		sink.dmlKnown = true
		for _, v := range dml {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				sink.dmlKnown = false
				break
			}
			sink.dmlBytes = append(sink.dmlBytes, n)
		}
		sink.mu.Unlock()
	}
	vals := md.Get(lockWaitTrailer)
	if len(vals) == 0 {
		return
	}
	r, _ := req.(interface {
		GetSession() string
		GetRequestOptions() *spannerpb.RequestOptions
	})
	if r == nil {
		return
	}
	db := databaseOfSession(r.GetSession())
	ownTag := r.GetRequestOptions().GetTransactionTag()
	for _, v := range vals {
		var w lockWaitWire
		if err := json.Unmarshal([]byte(v), &w); err != nil || w.WaitSeconds <= 0 {
			continue
		}
		lw := lockWait{db: db, at: s.now(), key: w.RowRangeStartKey, seconds: w.WaitSeconds}
		for i, x := range w.Samples {
			tag := s.txns.tagOf(x.TransactionID)
			// the waiter is the first: its transaction may be one this
			// very call began, which the front learns of only as it ends
			if tag == "" && i == 0 {
				tag = ownTag
			}
			lw.samples = append(lw.samples, lockSample{Column: x.Column, Mode: x.LockMode, Tag: tag})
		}
		s.stats.recordLockWait(lw)
		if sink != nil {
			sink.mu.Lock()
			sink.wait += time.Duration(w.WaitSeconds * float64(time.Second))
			sink.mu.Unlock()
		}
	}
}

// tagOf is the tag of the read-write transaction the emulator calls id
// (the decimal id its Transaction carries), open or recently ended.
func (tt *txnTracker) tagOf(id string) string {
	if id == "" || strings.HasPrefix(id, "single-use/") {
		return ""
	}
	tt.mu.Lock()
	defer tt.mu.Unlock()
	if t := tt.open[id]; t != nil {
		return t.tag
	}
	return tt.endedTags[id].tag
}
