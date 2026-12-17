package logging

// Retention-based expiry (#2895). Cloud Logging keeps an entry in a log
// bucket for the bucket's retention, whatever the number of entries
// (docs.cloud.google.com/logging/docs/buckets, read 2026-12-16): _Required
// 400 days, not configurable; _Default and user buckets 30 days unless
// set, 1 to 3650; retention is measured from the entry's timestamp ("used
// to compute the log entry's age and to enforce the logs retention
// period", the LogEntry reference). So the store has no count bound: an
// entry goes once every bucket that holds it (its own _Default or
// _Required, and the buckets sinks routed it to, as a read finds them:
// Store.bucketEntries) has aged it out, and stays while any keeps it.
//
// What Google documents, and how it is kept here:
//   - "If you shorten the retention period of a log bucket, then there is
//     a 7-day grace period in which expired logs aren't deleted. You can't
//     query or view the expired logs but, within those 7 days, you can
//     restore full access by extending the bucket's retention period."
//     A read hides them at once (server.go's source.holds); the store keeps
//     them, under the longer retention, until 7 days after the change, so
//     extending the retention within them shows them again, and after them
//     they are gone ("Logs can't be recovered after the applicable
//     retention period ends").
//   - Extending a retention applies "going forward and not retroactively":
//     an entry already gone stays gone; one still stored is kept longer.
//   - A deleted bucket is DELETE_REQUESTED for 7 days, still routed to and
//     restorable by UndeleteBucket, so its entries are kept under its
//     retention; once it is purged (NOT_FOUND) it holds nothing.
//   - "Retention enforcement is an eventually-consistent process": the
//     store ages entries out at most every expireEvery of the Logging
//     clock, as writes come in, and at each clock:advance (Server.Advance);
//     a read never shows an entry past its bucket's retention meanwhile.
//
// The grace periods are kept in memory, as the entries are: neither
// survives a restart.

import (
	"errors"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

const (
	// expireEvery is how often, at most, writes age entries out, by the
	// Logging clock.
	expireEvery = time.Minute
	// minRetention is the shortest retention a bucket can have: an entry
	// younger than it is in every bucket's retention.
	minRetention = 24 * time.Hour
	// retentionGrace is how long entries a shortened retention expired are
	// kept, restorable by extending it again.
	retentionGrace = 7 * 24 * time.Hour
)

// retentionCut is a bucket's retention shortened from days: entries it
// kept are kept until until.
type retentionCut struct {
	days  int32
	until time.Time
}

// noteRetention records a bucket's retention changed from old to now days
// at the Logging clock's at, for the grace period of a shortening. The
// caller holds a.mu.
func (a *Admin) noteRetention(ref bucketRef, old, now int32, at time.Time) {
	if old <= 0 {
		old = defaultRetention
	}
	if now <= 0 {
		now = defaultRetention
	}
	if now >= old {
		return
	}
	if a.cuts == nil {
		a.cuts = map[string][]retentionCut{}
	}
	a.cuts[ref.name()] = append(a.cuts[ref.name()], retentionCut{days: old, until: at.Add(retentionGrace)})
}

// keepFor is how long ref keeps an entry at now: its retention, or a
// longer one shortened within the grace period. known is false when the
// bucket cannot be read now (a folder without Resource Manager, a
// storage error), and its entries are then kept. A bucket that does not
// exist, or was purged, keeps nothing. The caller holds a.mu.
func (a *Admin) keepFor(ref bucketRef, now time.Time) (d time.Duration, known bool) {
	b, err := a.getBucket(ref)
	if err != nil {
		var ae *apierror.Error
		if errors.As(err, &ae) && ae.Code == codes.NotFound {
			return 0, true
		}
		return 0, false
	}
	days := b.GetRetentionDays()
	if days <= 0 {
		days = defaultRetention
	}
	name := ref.name()
	cuts := a.cuts[name][:0]
	for _, c := range a.cuts[name] {
		if !now.Before(c.until) {
			continue // its grace is over
		}
		cuts = append(cuts, c)
		days = max(days, c.days)
	}
	if len(cuts) == 0 {
		delete(a.cuts, name)
	} else {
		a.cuts[name] = cuts
	}
	return time.Duration(days) * 24 * time.Hour, true
}

// holders calls fn with each bucket that holds e, as a read finds it
// (Store.bucketEntries): its own global _Required or _Default, and those
// sinks routed it to. own caches ownBucket by log name.
func holders(e *loggingpb.LogEntry, r *route, own map[string]bucketRef, fn func(name string, ref bucketRef)) {
	ref, ok := own[e.GetLogName()]
	if !ok {
		ref = ownBucket(e)
		own[e.GetLogName()] = ref
	}
	if holdsOwn(ref, e, r != nil && r.hidden) {
		fn(ref.name(), ref)
	}
	if r != nil {
		for _, b := range r.buckets {
			fn(b, bucketRef{})
		}
	}
}

// expireDue ages entries out at now when expireEvery has passed since it
// last did; a write calls it.
func (s *Server) expireDue(now time.Time) {
	if !s.sweep.TryLock() {
		return // one is running
	}
	defer s.sweep.Unlock()
	if now.Before(s.nextSweep) {
		return
	}
	s.expireLocked(now)
}

// ExpireEntries ages out, at the Logging clock's now, every entry each
// bucket holding it no longer keeps, and reports how many went.
func (s *Server) ExpireEntries() int {
	s.sweep.Lock()
	defer s.sweep.Unlock()
	return s.expireLocked(s.clock())
}

// expireLocked is ExpireEntries at now. The caller holds s.sweep.
func (s *Server) expireLocked(now time.Time) int {
	s.nextSweep = now.Add(expireEvery)
	floor := now.Add(-minRetention)
	st := s.store
	own := map[string]bucketRef{}
	// The buckets the entries old enough to go are in.
	refs := map[string]bucketRef{}
	st.mu.Lock()
	for _, e := range st.entries {
		if !e.GetTimestamp().AsTime().Before(floor) {
			continue
		}
		holders(e, st.routed[e], own, func(name string, ref bucketRef) {
			if _, ok := refs[name]; ok {
				return
			}
			if ref == (bucketRef{}) {
				var err error
				if ref, err = parseBucket("bucket", name); err != nil {
					return // unknown: kept
				}
			}
			refs[name] = ref
		})
	}
	st.mu.Unlock()
	if len(refs) == 0 {
		return 0
	}
	// How long each keeps an entry, read without the store's lock: the
	// Admin's lock is taken before it elsewhere (syncLink).
	keep := make(map[string]time.Duration, len(refs))
	if s.admin != nil {
		s.admin.mu.Lock()
		for name, ref := range refs {
			if d, known := s.admin.keepFor(ref, now); known {
				keep[name] = d
			}
		}
		s.admin.mu.Unlock()
	} else {
		for name, ref := range refs {
			switch {
			case ref.location == "global" && ref.bucket == bucketRequired:
				keep[name] = requiredRetention * 24 * time.Hour
			case ref.location == "global" && ref.bucket == bucketDefault:
				keep[name] = defaultRetention * 24 * time.Hour
			}
		}
	}
	return st.expire(func(e *loggingpb.LogEntry, r *route) bool {
		ts := e.GetTimestamp().AsTime()
		if !ts.Before(floor) {
			return true
		}
		kept := false
		holders(e, r, own, func(name string, _ bucketRef) {
			d, ok := keep[name]
			if !ok || !ts.Before(now.Add(-d)) {
				kept = true // a bucket not read above, or one that keeps it
			}
		})
		return kept
	})
}

// expire drops, in place, each entry keep refuses, and reports how many
// went.
func (s *Store) expire(keep func(*loggingpb.LogEntry, *route) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.entries[:0]
	cold := 0
	for i, e := range s.entries {
		if !keep(e, s.routed[e]) {
			s.forgetLocked(e)
			continue
		}
		if i < s.cold {
			cold++
		}
		kept = append(kept, e)
	}
	gone := len(s.entries) - len(kept)
	if gone == 0 {
		return 0
	}
	clear(s.entries[len(kept):])
	s.entries, s.cold = kept, cold
	s.compactLocked()
	return gone
}
