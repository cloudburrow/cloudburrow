// Package logging implements the Cloud Logging write and read API
// (google.logging.v2.LoggingServiceV2) for local development (#304).
//
// Google publishes no Logging emulator. This keeps entries in a store that
// ages them out by each bucket's retention (retention.go), their bodies
// spilled to disk past a memory budget (spill.go): WriteLogEntries,
// ListLogEntries with a documented filter subset (see filter.go), ListLogs,
// DeleteLog, TailLogEntries (tail.go) and ListMonitoredResourceDescriptors
// (descriptors.go). Log-based metrics, sinks, exclusions, buckets, views,
// links and settings are stored by Admin (admin.go, buckets.go, links.go).
// Entries may belong to any of the four parents (parent.go, #1395).
// Entries do not survive a restart, in any mode.
package logging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cmek"
	"github.com/cloudburrow/cloudburrow/internal/paging"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// Store is an ordered log store. Cloud Logging keeps a bucket's entries
// for the bucket's retention, however many there are, so the store has no
// count bound: an entry goes when every bucket holding it has aged it out
// (retention.go, #2895), or by DeleteLog, a project's purge or a reset.
// It holds DefaultResidentBytes of entries in memory and spills the oldest
// entries' bodies to disk past that (spill.go), keeping a small stub of
// each in memory.
type Store struct {
	mu sync.Mutex
	// residentLimit is how many bytes of entries stay in memory.
	residentLimit int64
	// bytes is the in-memory entries' wire size, proto.Size's sum (a
	// spilled entry's stub's).
	bytes   int64
	entries []*loggingpb.LogEntry
	// spilled are the entries whose bodies are in the spill file, by
	// their stubs; cold is how many of the oldest entries were looked at
	// for spilling.
	spilled     map[*loggingpb.LogEntry]spillRef
	spill       *spillFile
	spillDir    string
	spillFailed bool
	cold        int
	// pins are the reads that read spilled bodies back after they let go
	// of mu (pin); dead are the spilled entries the store forgot while
	// one was open, so such a read skips them rather than taking a stub
	// for the entry (spill.go).
	pins int
	dead map[*loggingpb.LogEntry]struct{}
	// routed is where sinks sent an entry beyond its own parent's _Default
	// bucket (#1395), for the entries that went anywhere else.
	routed map[*loggingpb.LogEntry]*route
	seq    uint64
	// observe is told about every written entry, for the console.
	observe func(*loggingpb.LogEntry)
	// tails are the open TailLogEntries streams, each told about every
	// written entry (#1215).
	tails  map[uint64]func(*loggingpb.LogEntry)
	tailID uint64
}

// nextInsertID is the insertId of an entry written without one; the
// caller holds mu. Entries of one write share a timestamp, so they list in
// insertId order: the sequence is zero-padded to a fixed width (13 base-36
// digits hold any uint64), so the order of the IDs as strings is the order
// they were written in. Unpadded, "cbzz" sorted after "cb100", and a page
// walk listed the first entry of a write last.
func (st *Store) nextInsertID() string {
	st.seq++
	id := strconv.FormatUint(st.seq, 36)
	return "cb" + strings.Repeat("0", 13-len(id)) + id
}

// subscribe adds fn to the writers' notifications and returns its removal.
func (s *Store) subscribe(fn func(*loggingpb.LogEntry)) (cancel func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tails == nil {
		s.tails = map[uint64]func(*loggingpb.LogEntry){}
	}
	s.tailID++
	id := s.tailID
	s.tails[id] = fn
	return func() { s.mu.Lock(); delete(s.tails, id); s.mu.Unlock() }
}

// NewStore returns an empty store.
func NewStore() *Store {
	return &Store{residentLimit: DefaultResidentBytes}
}

// Observe sets who is told about each written entry.
func (s *Store) Observe(fn func(*loggingpb.LogEntry)) { s.mu.Lock(); s.observe = fn; s.mu.Unlock() }

// route is where one entry went: the log buckets sinks sent it to, and
// whether an exclusion kept it out of its own parent's _Default bucket.
type route struct {
	buckets []string // projects/{p}/locations/{l}/buckets/{b}
	hidden  bool
	// sealed are the entry's copies in the buckets with a customer-managed
	// key, by bucket name (cmek.go, #1950).
	sealed map[string]cmek.Sealed
}

// Reset removes every entry.
func (s *Store) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pins > 0 {
		for _, e := range s.entries {
			if s.dead == nil {
				s.dead = map[*loggingpb.LogEntry]struct{}{}
			}
			s.dead[e] = struct{}{}
		}
	}
	s.entries, s.routed, s.bytes = nil, nil, 0
	s.spilled, s.cold, s.spillFailed = nil, 0, false
	s.compactLocked()
}

// ResetProject removes the entries written to a project's logs, the
// project named by any of names (its ID and its number), for a reset or a
// purge of that project (#1537).
func (s *Store) ResetProject(names ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.entries[:0]
	for _, e := range s.entries {
		mine := false
		for _, n := range names {
			if n != "" && strings.HasPrefix(e.GetLogName(), "projects/"+n+"/") {
				mine = true
				break
			}
		}
		if mine {
			s.forgetLocked(e)
			continue
		}
		kept = append(kept, e)
	}
	for i := len(kept); i < len(s.entries); i++ {
		s.entries[i] = nil
	}
	s.entries, s.cold = kept, 0
	s.compactLocked()
}

func (s *Store) append(es []*loggingpb.LogEntry, routes map[*loggingpb.LogEntry]*route) {
	s.appendAs(es, routes, es)
}

// appendAs stores es with their routes, and tells the observer and the
// tails about notify: the entries as written, where es may hold sealed
// entries' stubs (atRest, cmek.go).
func (s *Store) appendAs(es []*loggingpb.LogEntry, routes map[*loggingpb.LogEntry]*route, notify []*loggingpb.LogEntry) {
	s.mu.Lock()
	s.entries = append(s.entries, es...)
	for _, e := range es {
		s.bytes += int64(proto.Size(e))
	}
	if len(routes) > 0 && s.routed == nil {
		s.routed = map[*loggingpb.LogEntry]*route{}
	}
	for e, r := range routes {
		s.routed[e] = r
	}
	s.spillLocked(len(es))
	obs := s.observe
	tails := make([]func(*loggingpb.LogEntry), 0, len(s.tails))
	for _, fn := range s.tails {
		tails = append(tails, fn)
	}
	s.mu.Unlock()
	for _, e := range notify {
		if obs != nil {
			obs(e)
		}
		for _, fn := range tails {
			fn(e)
		}
	}
}

func (s *Store) snapshot() []*loggingpb.LogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*loggingpb.LogEntry, 0, len(s.entries))
	for _, e := range s.entries {
		if r := s.routed[e]; r == nil || !r.hidden {
			out = append(out, e)
		}
	}
	return out
}

// inBucket is whether bucket holds e, as bucketEntries reads it.
func (s *Store) inBucket(ref bucketRef, e *loggingpb.LogEntry) bool {
	s.mu.Lock()
	r := s.routed[e]
	s.mu.Unlock()
	if holdsOwn(ref, e, r != nil && r.hidden) {
		return true
	}
	return r != nil && slices.Contains(r.buckets, ref.name())
}

// bucketEntries snapshots what a log bucket holds: for a parent's global
// _Default bucket, the parent's own entries an exclusion did not keep out,
// and, in any bucket, the entries sinks routed to it (#1395, #1404).
func (s *Store) bucketEntries(ref bucketRef) []*loggingpb.LogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bucketEntriesLocked(ref)
}

// pinnedBucketEntries is bucketEntries, pinned (spill.go's pin) for a read
// that reads the entries' bodies back one at a time.
func (s *Store) pinnedBucketEntries(ref bucketRef) ([]*loggingpb.LogEntry, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bucketEntriesLocked(ref), s.pin()
}

func (s *Store) bucketEntriesLocked(ref bucketRef) []*loggingpb.LogEntry {
	name := ref.name()
	own := ref.location == "global" && builtinBucket(ref.bucket)
	var out []*loggingpb.LogEntry
	for _, e := range s.entries {
		r := s.routed[e]
		if own && holdsOwn(ref, e, r != nil && r.hidden) {
			out = append(out, e)
			continue
		}
		if r != nil && slices.Contains(r.buckets, name) {
			out = append(out, e)
		}
	}
	return out
}

// ownBuiltins is what a write needs of an entry's parent: whether its
// _Default sink is stored, and where its built-in buckets are.
type ownBuiltins struct {
	explicit bool
	loc      string
}

// Server serves google.logging.v2.LoggingServiceV2.
type Server struct {
	loggingpb.UnimplementedLoggingServiceV2Server
	store *Store
	now   func() time.Time
	// admin holds the project exclusions WriteLogEntries applies (#1226).
	admin *Admin
	// d delivers to sink destinations other than log buckets (deliver.go,
	// #1404).
	d deliverer
	// vol counts what sinks route and log buckets take (volume.go, #2021).
	vol volumes
	// sweep is held while entries are aged out (retention.go, #2895);
	// nextSweep is when writes next do it, by the Logging clock.
	sweep     sync.Mutex
	nextSweep time.Time
}

// UseAdmin makes the project exclusions admin stores apply to writes: an
// entry an enabled exclusion matches is accepted and not stored, as Google's
// _Default sink drops it.
// It also gives CopyLogEntries (copy.go) the entries it copies.
// And it gives the admin the Logging clock, which retention is measured
// by in a linked dataset (#1602).
func (s *Server) UseAdmin(a *Admin) {
	s.admin = a
	a.useEntries(func(ref bucketRef) (entryStream, func(), error) {
		return s.streamBucket(context.Background(), ref)
	})
	a.copies.mu.Lock()
	a.clock = s.clock
	a.copies.spoolDir = func() string { s.store.mu.Lock(); defer s.store.mu.Unlock(); return s.store.spillDir }
	a.copies.mu.Unlock()
}

// CountMatching counts project's stored entries that filter matches with a
// timestamp at or after since, for a log-based metric's console page. The
// filter is compiled as ListLogEntries compiles it.
func (s *Server) CountMatching(project, filter string, since time.Time) (int, error) {
	match, err := compile(filter)
	if err != nil {
		return 0, err
	}
	n := 0
	release := s.store.hold()
	defer release()
	for _, e := range s.store.snapshot() {
		p, _, err := resource.ParseLogName(e.GetLogName())
		if err != nil || p != project || e.GetTimestamp().AsTime().Before(since) {
			continue
		}
		whole, err := s.store.full(e)
		if errors.Is(err, errEntryGone) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if match(whole) {
			n++
		}
	}
	return n, nil
}

// NewServer returns the API over a store.
func NewServer(st *Store) *Server { return &Server{store: st, now: time.Now} }

// Register adds the service to a gRPC server, or to the JSON transcoder.
// MetricsServiceV2 and ConfigServiceV2 are Admin's (admin.go).
func (s *Server) Register(g grpc.ServiceRegistrar) { loggingpb.RegisterLoggingServiceV2Server(g, s) }

// Limits Google documents for entries.write
// (https://cloud.google.com/logging/quotas). Documented, not measured
// against Google.
const (
	// MaxEntryBytes is the largest LogEntry accepted: 256 KiB. Google says
	// its limit is approximate and based on internal data sizes; this
	// measures the entry's wire size as sent.
	MaxEntryBytes = 256 << 10
	// MaxRequestBytes is the largest entries.write request: 10 MB.
	MaxRequestBytes = 10_000_000
	// MaxFutureSkew is how far ahead of now a timestamp may be. Google
	// rejects entries more than a day in the future with INVALID_ARGUMENT.
	MaxFutureSkew = 24 * time.Hour
	// Retention is the _Default bucket's default retention. The oldest
	// timestamp a bucket stores is "Determined by the retention period of
	// the log bucket", and older entries are still routed to sinks
	// (logging/quotas, #1595): so an entry is stored whatever its age, a read
	// shows it only inside each bucket's own retention_days (#1410), and
	// only one older than the longest retention any bucket can have
	// (MaxRetention) is not stored at all; every entry is routed to sinks.
	Retention = defaultRetention * 24 * time.Hour
	// MaxRetention is the longest retention_days a bucket can have.
	MaxRetention = maxRetention * 24 * time.Hour
)

// logIDRe is a decoded log ID's documented alphabet and length.
var logIDRe = regexp.MustCompile(`^[A-Za-z0-9/_.-]{1,511}$`)

// parseLogName checks a log name, {parent}/logs/{log_id} with the log ID
// URL-encoded, returning its parent, as an API error. The parent's existence
// is not checked.
func parseLogName(name string) (parent, error) {
	p, rest, err := cutParent("log name", name)
	if err != nil {
		return parent{}, err
	}
	raw, ok := strings.CutPrefix(rest, "logs/")
	if !ok || raw == "" || strings.Contains(raw, "/") {
		return parent{}, apierror.InvalidArgument("log name %q is not {parent}/logs/{log_id} with a URL-encoded log_id", name)
	}
	if id, uerr := url.PathUnescape(raw); uerr != nil || !logIDRe.MatchString(id) {
		return parent{}, apierror.InvalidArgument("log name %q: the log ID must be fewer than 512 characters of letters, digits, '/', '_', '-' and '.'", name)
	}
	return p, nil
}

// entryParent is the parent of a stored entry's log.
func entryParent(e *loggingpb.LogEntry) parent {
	p, _ := parseLogName(e.GetLogName())
	return p
}

// parseProjectParent checks a "projects/{project}" parent or resource name.
func parseProjectParent(field, name string) (string, error) {
	project, err := resource.ParseProject(name)
	if err != nil {
		return "", apierror.InvalidArgument("%s %q: only projects/{project} is supported: %v", field, name, err)
	}
	return project, nil
}

// prepare validates one entry and fills what the request supplies, the way
// the API documents request-level defaults. keep is false for an entry that
// is accepted but, being older than any bucket's retention, is not stored.
func (s *Server) prepare(req *loggingpb.WriteLogEntriesRequest, in *loggingpb.LogEntry, now time.Time) (e *loggingpb.LogEntry, keep bool, err error) {
	if n := proto.Size(in); n > MaxEntryBytes {
		return nil, false, apierror.InvalidArgument("the entry is %d bytes, over the %d-byte (256 KiB) limit", n, MaxEntryBytes)
	}
	e = proto.Clone(in).(*loggingpb.LogEntry)
	if e.GetLogName() == "" {
		e.LogName = req.GetLogName()
	}
	if e.GetResource() == nil {
		e.Resource = req.GetResource()
	}
	if e.GetResource() == nil {
		return nil, false, apierror.InvalidArgument("a monitored resource is required")
	}
	if len(req.GetLabels()) > 0 {
		labels := map[string]string{}
		for k, v := range req.GetLabels() {
			labels[k] = v
		}
		for k, v := range e.GetLabels() {
			labels[k] = v
		}
		e.Labels = labels
	}
	p, err := parseLogName(e.GetLogName())
	if err != nil {
		return nil, false, err
	}
	if err := s.admin.check(p); err != nil {
		return nil, false, err
	}
	// Listing never shows the leading slash Google tolerates.
	e.LogName = strings.TrimPrefix(e.GetLogName(), "/")
	if e.GetTimestamp() == nil {
		e.Timestamp = timestamppb.New(now)
	} else if err := e.GetTimestamp().CheckValid(); err != nil {
		return nil, false, apierror.InvalidArgument("timestamp: %v", err)
	}
	ts := e.GetTimestamp().AsTime()
	if ts.After(now.Add(MaxFutureSkew)) {
		return nil, false, apierror.InvalidArgument("timestamp %s is more than 24 hours in the future", ts.Format(time.RFC3339Nano))
	}
	e.ReceiveTimestamp = timestamppb.New(now)
	return e, !ts.Before(now.Add(-MaxRetention)), nil
}

// WriteLogEntries writes a batch.
//
// Without partial_success the batch is all or nothing: the first invalid
// entry fails the call and nothing is written. With it, the valid entries are
// written and the call fails with the first failed entry's status, carrying
// WriteLogEntriesPartialErrors keyed by index; when every entry failed nothing
// is written and no per-entry errors are attached, as the proto documents.
func (s *Server) WriteLogEntries(ctx context.Context, req *loggingpb.WriteLogEntriesRequest) (*loggingpb.WriteLogEntriesResponse, error) {
	if len(req.GetEntries()) == 0 {
		return nil, apierror.Wrap(apierror.InvalidArgument("entries is required"))
	}
	if n := proto.Size(req); n > MaxRequestBytes {
		return nil, apierror.Wrap(apierror.InvalidArgument("the request is %d bytes, over the %d-byte (10 MB) limit", n, MaxRequestBytes))
	}
	now := s.clock()
	exclusions := map[parent]pred{}
	sinks := map[parent][]sinkRoute{}
	routes := map[*loggingpb.LogEntry]*route{}
	owns := map[parent]ownBuiltins{}
	var deliveries []delivery
	var hits []sinkHit
	out := make([]*loggingpb.LogEntry, 0, len(req.GetEntries()))
	failed := map[int32]*spb.Status{}
	var first *apierror.Error
	for i, in := range req.GetEntries() {
		e, keep, err := s.prepare(req, in, now)
		if err != nil {
			ae := apierror.From(fmt.Errorf("entries[%d]: %w", i, err))
			if !req.GetPartialSuccess() {
				return nil, ae
			}
			if first == nil {
				first = ae
			}
			failed[int32(i)] = status.New(ae.Code, ae.Message).Proto()
			continue
		}
		rt := s.routeOf(e, sinks, exclusions)
		deliveries = append(deliveries, rt.out...)
		if !keep {
			continue
		}
		hits = append(hits, rt.hits...)
		own := entryParent(e)
		ownState, ok := owns[own]
		if !ok {
			ownState = ownBuiltins{explicit: s.admin.explicitDefault(own), loc: "global"}
			if s.admin != nil {
				ownState.loc = s.admin.builtinLoc(own)
			}
			owns[own] = ownState
		}
		// A stored _Default sink routed the entry among the sinks
		// (defaults.go): nothing is in the parent's _Default implicitly.
		hidden := s.excluded(e, exclusions) || rt.intercepted || ownState.explicit
		buckets := rt.buckets
		// A parent whose built-in buckets are not global holds its audit
		// entries in its own _Required by name.
		if ownState.loc != "global" && isRequiredLog(e) {
			buckets = append(slices.Clip(buckets), (bucketRef{own, ownState.loc, bucketRequired}).name())
		}
		// Its own _Required bucket keeps an audit entry whatever hides it
		// from _Default (required.go).
		if hidden && len(buckets) == 0 && !isRequiredLog(e) {
			continue
		}
		if hidden || len(buckets) > 0 {
			routes[e] = &route{buckets: buckets, hidden: hidden}
		}
		out = append(out, e)
	}
	if first != nil && len(failed) == len(req.GetEntries()) {
		return nil, first
	}
	if !req.GetDryRun() && len(out) > 0 {
		s.store.mu.Lock()
		for _, e := range out {
			if e.GetInsertId() == "" {
				e.InsertId = s.store.nextInsertID()
			}
		}
		s.store.mu.Unlock()
		s.sealRoutes(ctx, routes)
		// Stored under the links' snapshot lock, so a linked dataset made
		// again meanwhile has them once (analytics.go, #1435).
		var gens map[string]uint64
		release := func() {}
		if s.admin != nil {
			gens, release = s.admin.linkSync.hold()
		}
		stored, storedRoutes := atRest(out, routes)
		s.store.appendAs(stored, storedRoutes, out)
		release()
		s.deliver(deliveries)
		s.linkWrites(out, routes, gens) // #1423, analytics.go
		s.countIngestion(out, routes)
		s.expireDue(now) // retention.go, #2895
	}
	if !req.GetDryRun() {
		s.countHits(hits)
	}
	if first != nil {
		st, err := status.New(first.Code, fmt.Sprintf("%s (%d of %d entries not written)", first.Message, len(failed), len(req.GetEntries()))).
			WithDetails(&loggingpb.WriteLogEntriesPartialErrors{LogEntryErrors: failed})
		if err != nil {
			return nil, apierror.Internal(err, "attaching per-entry errors")
		}
		return nil, st.Err()
	}
	return &loggingpb.WriteLogEntriesResponse{}, nil
}

// excluded reports whether an enabled exclusion of the entry's own parent
// matches it. Exclusions keep an entry out of that parent's _Default bucket
// only, as Google documents: sinks of the folders and organization above it
// still see it. Each parent's exclusions are read once per request.
func (s *Server) excluded(e *loggingpb.LogEntry, cache map[parent]pred) bool {
	if s.admin == nil || isRequiredLog(e) {
		return false
	}
	project := entryParent(e)
	p, ok := cache[project]
	if !ok {
		p = s.admin.excluder(project)
		cache[project] = p
	}
	return p != nil && p(e)
}

// cursor is where a ListLogEntries page ended: the last entry's position in
// the (timestamp, logName, insertId) order. Resuming strictly after a
// position rather than at an offset means entries written or evicted between
// pages cannot shift the walk into a duplicate or a skip.
type cursor struct {
	Seconds int64  `json:"t"`
	Nanos   int32  `json:"n"`
	Log     string `json:"l"`
	Insert  string `json:"i"`
}

func cursorOf(e *loggingpb.LogEntry) cursor {
	return cursor{Seconds: e.GetTimestamp().GetSeconds(), Nanos: e.GetTimestamp().GetNanos(), Log: e.GetLogName(), Insert: e.GetInsertId()}
}

// compare orders cursors by timestamp, then log name, then insert ID.
func (a cursor) compare(b cursor) int {
	switch {
	case a.Seconds != b.Seconds:
		return cmpInt(a.Seconds, b.Seconds)
	case a.Nanos != b.Nanos:
		return cmpInt(int64(a.Nanos), int64(b.Nanos))
	case a.Log != b.Log:
		return strings.Compare(a.Log, b.Log)
	default:
		return strings.Compare(a.Insert, b.Insert)
	}
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// ListLogEntries lists entries in timestamp order.
//
// The page token is a paging token scoped to the resource names, filter and
// order, so a token from one listing is INVALID_ARGUMENT on another.
func (s *Server) ListLogEntries(ctx context.Context, req *loggingpb.ListLogEntriesRequest) (*loggingpb.ListLogEntriesResponse, error) {
	if len(req.GetResourceNames()) == 0 {
		return nil, apierror.Wrap(apierror.InvalidArgument("resource_names is required"))
	}
	if len(req.GetResourceNames()) > 100 {
		return nil, apierror.Wrap(apierror.InvalidArgument("resource_names: at most 100 resources, not %d", len(req.GetResourceNames())))
	}
	sources, err := s.sources(req.GetResourceNames())
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	match, err := compile(req.GetFilter())
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	var desc bool
	order := strings.ToLower(strings.TrimSpace(req.GetOrderBy()))
	switch order {
	case "", "timestamp asc":
		order = "timestamp asc"
	case "timestamp desc":
		desc = true
	default:
		return nil, apierror.Wrap(apierror.InvalidArgument(`order_by must be "timestamp asc" or "timestamp desc"`))
	}
	names := append([]string(nil), req.GetResourceNames()...)
	sort.Strings(names)
	scope := "logging|" + strings.Join(names, ",") + "|filter=" + req.GetFilter() + "|order=" + order
	after, err := paging.DecodeToken(scope, req.GetPageToken())
	if err != nil {
		return nil, apierror.Wrap(apierror.InvalidArgument("page_token: %v", err))
	}
	var from *cursor
	if after != "" {
		var c cursor
		if err := json.Unmarshal([]byte(after), &c); err != nil {
			return nil, apierror.Wrap(apierror.InvalidArgument("page_token: %v", paging.ErrInvalidToken))
		}
		from = &c
	}

	var found []*loggingpb.LogEntry
	seen := map[cursor]bool{}
	now := s.clock()
	for _, src := range sources {
		es, release, err := s.readBucket(ctx, src.bucket)
		if err != nil {
			return nil, apierror.Wrap(err)
		}
		defer release()
		m, err := src.matcher(req.GetFilter(), match, now)
		if err != nil {
			return nil, apierror.Wrap(err)
		}
		for _, e := range es {
			c := cursorOf(e)
			if seen[c] {
				continue
			}
			// A spilled entry is read back to be matched, and only its
			// stub kept until its page is cut (spill.go). One aged out or
			// deleted since the snapshot is not listed.
			whole, err := s.store.full(e)
			if errors.Is(err, errEntryGone) {
				continue
			}
			if err != nil {
				return nil, apierror.Internal(err, "listing entries")
			}
			if src.holds(whole, now) && m(whole) {
				seen[c] = true
				found = append(found, e)
			}
		}
	}
	less := func(a, b cursor) bool {
		if desc {
			return a.compare(b) > 0
		}
		return a.compare(b) < 0
	}
	sort.SliceStable(found, func(i, j int) bool { return less(cursorOf(found[i]), cursorOf(found[j])) })
	start := 0
	if from != nil {
		start = sort.Search(len(found), func(i int) bool { return less(*from, cursorOf(found[i])) })
	}
	size := int(req.GetPageSize())
	if size <= 0 || size > 1000 {
		size = 1000
	}
	end := start + size
	if end > len(found) {
		end = len(found)
	}
	page := make([]*loggingpb.LogEntry, 0, end-start)
	for _, e := range found[start:end] {
		whole, err := s.store.full(e)
		if errors.Is(err, errEntryGone) {
			continue
		}
		if err != nil {
			return nil, apierror.Internal(err, "listing entries")
		}
		page = append(page, whole)
	}
	resp := &loggingpb.ListLogEntriesResponse{Entries: page}
	if end < len(found) {
		b, err := json.Marshal(cursorOf(found[end-1]))
		if err != nil {
			return nil, apierror.Internal(err, "encoding the page token")
		}
		resp.NextPageToken = paging.EncodeToken(scope, string(b))
	}
	return resp, nil
}

func (s *Server) ListLogs(_ context.Context, req *loggingpb.ListLogsRequest) (*loggingpb.ListLogsResponse, error) {
	project, err := s.admin.resolve("parent", req.GetParent())
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	seen := map[string]bool{}
	var names []string
	for _, e := range s.store.snapshot() {
		if entryParent(e) == project && !seen[e.GetLogName()] {
			seen[e.GetLogName()] = true
			names = append(names, e.GetLogName())
		}
	}
	sort.Strings(names)
	return &loggingpb.ListLogsResponse{LogNames: names}, nil
}

// DeleteLog removes every entry of one log.
func (s *Server) DeleteLog(ctx context.Context, req *loggingpb.DeleteLogRequest) (*emptypb.Empty, error) {
	p, err := parseLogName(req.GetLogName())
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	if err := s.admin.check(p); err != nil {
		return nil, apierror.Wrap(err)
	}
	logName := strings.TrimPrefix(req.GetLogName(), "/")
	s.store.mu.Lock()
	kept := s.store.entries[:0]
	removed := false
	var gone []*loggingpb.LogEntry
	goneRoutes := map[*loggingpb.LogEntry]*route{}
	for _, e := range s.store.entries {
		if e.GetLogName() == logName {
			removed = true
			gone = append(gone, e)
			if r := s.store.routed[e]; r != nil {
				goneRoutes[e] = r
			}
			s.store.forgetLocked(e)
			continue
		}
		kept = append(kept, e)
	}
	clear(s.store.entries[len(kept):])
	s.store.entries, s.store.cold = kept, 0
	s.store.compactLocked()
	s.store.mu.Unlock()
	if !removed {
		return nil, apierror.Wrap(apierror.NotFound("log %s not found", req.GetLogName()))
	}
	// The linked datasets of the buckets the log was in lose its rows
	// (analytics.go, #1435).
	s.resyncAfterDelete(ctx, gone, goneRoutes)
	return &emptypb.Empty{}, nil
}

// source is one log view a read covers (#1410): a bucket, the view's
// filter, and the bucket's retention.
type source struct {
	bucket    bucketRef
	view      pred // nil for _AllLogs or an unfiltered view
	retention time.Duration
	// indexes are the bucket's custom indexes, which type a query's
	// comparisons on their fields (index.go, #2108).
	indexes []*loggingpb.IndexConfig
	// query is a tail's filter, which a bucket with indexes compiles
	// against them.
	query string
}

// holds is whether e, one of the source bucket's entries, is in the view at
// now: inside the bucket's retention and matched by the view's filter.
// Google ages entries out of a bucket after its retention_days
// (docs.cloud.google.com/logging/docs/buckets#retention).
func (src source) holds(e *loggingpb.LogEntry, now time.Time) bool {
	if src.retention > 0 && e.GetTimestamp().AsTime().Before(now.Add(-src.retention)) {
		return false
	}
	return src.view == nil || src.view(e)
}

// sources resolves resource_names: a parent reads its global _Default
// bucket (its own entries and what sinks routed there) through _AllLogs, and
// {bucket}/views/{view} reads that bucket through the view. Each applies
// the bucket's retention, and a view its filter (#1410); a view filter
// outside what CloudBurrow evaluates (filter.go) is UNIMPLEMENTED, since
// reading past it would show entries the view hides.
func (s *Server) sources(names []string) ([]source, error) {
	var out []source
	for _, r := range names {
		p, rest, err := cutParent("resource name", r)
		if err != nil {
			return nil, err
		}
		if err := s.admin.check(p); err != nil {
			return nil, err
		}
		// A parent reads its own two buckets, _Default and _Required
		// (required.go, #2108).
		loc := "global"
		if s.admin != nil {
			loc = s.admin.builtinLoc(p)
		}
		refs, view := []bucketRef{{parent: p, location: loc, bucket: bucketDefault}, {parent: p, location: loc, bucket: bucketRequired}}, viewAllLogs
		if rest != "" {
			ref, v, err := parseView("resource name", r)
			if err != nil {
				return nil, apierror.InvalidArgument("resource name %q is neither a parent nor {parent}/locations/{location}/buckets/{bucket}/views/{view}", r)
			}
			refs, view = []bucketRef{ref}, v
		}
		for _, ref := range refs {
			src, err := s.source(ref, view)
			if err != nil {
				return nil, err
			}
			out = append(out, src)
		}
	}
	return out, nil
}

// source reads one view of a bucket: its retention, its filter, and its
// custom indexes (index.go).
func (s *Server) source(ref bucketRef, view string) (source, error) {
	src := source{bucket: ref, retention: defaultRetention * 24 * time.Hour}
	if s.admin == nil {
		return src, nil
	}
	s.admin.mu.Lock()
	b, err := s.admin.getBucket(ref)
	var v *loggingpb.LogView
	if err == nil {
		v, err = s.admin.getView(ref, view)
	}
	s.admin.mu.Unlock()
	if err != nil {
		return source{}, err
	}
	if d := b.GetRetentionDays(); d > 0 {
		src.retention = time.Duration(d) * 24 * time.Hour
	}
	src.indexes = b.GetIndexConfigs()
	if f := strings.TrimSpace(v.GetFilter()); f != "" {
		src.view, err = compileWith(f, s.admin.ancestors)
		if err != nil {
			return source{}, apierror.Unimplemented("view %s: its filter %q is not one CloudBurrow evaluates: %s", v.GetName(), f, apierror.From(err).Message)
		}
	}
	return src, nil
}

// sinkRoute is one sink and where it sends what it matches.
type sinkRoute struct {
	match, excluded pred
	sink            string // the sink's resource name
	parent          parent
	// dest is the sink's destination without logging.googleapis.com/ for a
	// log bucket or a project, else as stored.
	dest        string
	partitioned bool
	// intercept is an ancestor's intercept_children sink (intercept.go).
	intercept bool
}

func (r sinkRoute) isBucket() bool {
	return strings.Contains(r.dest, "/buckets/") && !strings.Contains(r.dest, ".googleapis.com/")
}
func (r sinkRoute) project() string { p, _ := strings.CutPrefix(r.dest, "projects/"); return p }
func (r sinkRoute) isProject() bool {
	return strings.HasPrefix(r.dest, "projects/") && !strings.Contains(r.project(), "/")
}

// routing is where one entry goes: log buckets, and other destinations.
type routing struct {
	buckets []string
	out     []delivery
	// intercepted is set when an intercepting sink above the entry's
	// parent matched it: its own _Default bucket does not hold it.
	intercepted bool
	// hits are the sinks to a log bucket or a project that routed the
	// entry, for their volume (volume.go).
	hits []sinkHit
}

// routeOf is where the sinks of the entry's own parent, and the
// include_children sinks of the folders and organization above it, send
// it: log buckets, which store it, and the other destinations deliver.go
// delivers to. A project destination's own _Default bucket and sinks take
// it, once (rerouted). An intercepting sink above the entry that matches it
// leaves out every sink below its owner, and the entry's own _Default
// bucket (intercept.go); the farthest one that matches does.
func (s *Server) routeOf(e *loggingpb.LogEntry, cache map[parent][]sinkRoute, exclusions map[parent]pred) routing {
	var out routing
	if s.admin == nil {
		return out
	}
	own := entryParent(e)
	var levels [][]sinkRoute
	for i, p := range append([]parent{own}, s.admin.ancestors(own)...) {
		key := p
		if i > 0 {
			key.id += "/children" // an ancestor's routes: include_children sinks only
		}
		rs, ok := cache[key]
		if !ok {
			rs = s.admin.sinkRoutes(p, i > 0)
			cache[key] = rs
		}
		levels = append(levels, rs)
	}
	from := 0
top:
	for i := len(levels) - 1; i > 0; i-- {
		for _, r := range levels[i] {
			if r.intercept && r.match(e) && (r.excluded == nil || !r.excluded(e)) {
				from = i
				break top
			}
		}
	}
	out.intercepted = from > 0
	var routes []sinkRoute
	for _, rs := range levels[from:] {
		routes = append(routes, rs...)
	}
	seen := map[string]bool{}
	s.follow(e, routes, cache, exclusions, &out, seen, true)
	return out
}

func (s *Server) follow(e *loggingpb.LogEntry, routes []sinkRoute, cache map[parent][]sinkRoute, exclusions map[parent]pred,
	out *routing, seen map[string]bool, reroute bool) {
	for _, r := range routes {
		if !r.match(e) || (r.excluded != nil && r.excluded(e)) {
			continue
		}
		switch {
		case r.isBucket():
			out.hits = append(out.hits, sinkHit{sink: r.sink, dest: r.dest, e: e})
			if !seen[r.dest] {
				seen[r.dest] = true
				out.buckets = append(out.buckets, r.dest)
			}
		case r.isProject():
			if !reroute {
				continue // routed to a project once already
			}
			out.hits = append(out.hits, sinkHit{sink: r.sink, dest: r.dest, e: e})
			dp := projectParent(r.project())
			if seen["project|"+dp.id] {
				continue
			}
			seen["project|"+dp.id] = true
			ex, ok := exclusions[dp]
			if !ok {
				ex = s.admin.excluder(dp)
				exclusions[dp] = ex
			}
			// A project whose _Default sink is stored routes through it,
			// among its sinks below (defaults.go).
			if def := (bucketRef{parent: dp, location: "global", bucket: bucketDefault}).name(); !s.admin.explicitDefault(dp) && (ex == nil || !ex(e)) && !seen[def] && (dp != entryParent(e) || out.intercepted) {
				seen[def] = true
				out.buckets = append(out.buckets, def)
			}
			rs, ok := cache[dp]
			if !ok {
				rs = s.admin.sinkRoutes(dp, false)
				cache[dp] = rs
			}
			s.follow(e, rs, cache, exclusions, out, seen, false)
		default:
			out.out = append(out.out, delivery{sink: r.sink, parent: r.parent, dest: r.dest, partitioned: r.partitioned, e: e})
		}
	}
}
