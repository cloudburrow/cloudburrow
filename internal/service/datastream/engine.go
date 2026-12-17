package datastream

import (
	"context"
	"crypto/sha1" //nolint:gosec // a file name's hash
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
)

// The change data capture engine. A running stream has one runner: it
// reads the stream's objects (the tables its include and exclude lists
// select), backfills each object whose backfill is automatic, and reads
// the source's changes from its CDC position, writing every event to the
// destination. A position is kept (and, for PostgreSQL, the slot
// advanced) only once everything before it is written, so a restart
// reads again what was not: delivery is at least once, as Google's is.

const (
	// defaultRotationMB and defaultRotationInterval are a Cloud Storage
	// stream's file rotation when the config sets none (UNVERIFIED: the
	// reference gives no defaults; the interval's allowed range is 15 to
	// 60 seconds).
	// Docs re-read 2026-12-16 (#3040), still unanswered.
	defaultRotationMB       = 50
	defaultRotationInterval = 60 * time.Second
)

type runner struct {
	s      *Server
	name   string
	cancel context.CancelFunc
	done   chan struct{}
	// backfills asks the runner to backfill an object (StartBackfillJob).
	backfills chan string
	mu        sync.Mutex
	// stopBackfill cancels each running backfill, by object name.
	stopBackfill map[string]context.CancelFunc
}

func (r *runner) stop() {
	r.cancel()
	<-r.done
}

// startRunner starts st's engine; strategy is RunStream's CDC strategy;
// the caller holds mu.
func (s *Server) startRunner(st *pb.Stream, strategy *pb.CdcStrategy) {
	if _, ok := s.runners[st.GetName()]; ok {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{s: s, name: st.GetName(), cancel: cancel, done: make(chan struct{}), backfills: make(chan string, 64),
		stopBackfill: map[string]context.CancelFunc{}}
	s.runners[st.GetName()] = r
	s.background(func() {
		defer close(r.done)
		r.run(ctx, strategy)
	})
}

// stopRunner stops a stream's engine and waits for it to flush.
func (s *Server) stopRunner(name string) {
	s.mu.Lock()
	r := s.runners[name]
	delete(s.runners, name)
	s.mu.Unlock()
	if r != nil {
		r.stop()
	}
}

// setState sets the stream's state and errors.
func (r *runner) setState(state pb.Stream_State, err error) {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.streams[r.name]
	if st == nil {
		return
	}
	st.State = state
	if err != nil {
		st.Errors = append(st.Errors, &pb.Error{Reason: "STREAM_FAILED", ErrorUuid: uuid(), Message: err.Error(), ErrorTime: ts(s.now())})
		if n := len(st.Errors); n > 10 {
			st.Errors = st.Errors[n-10:]
		}
	} else if state == pb.Stream_RUNNING {
		st.Errors = nil
	}
	st.UpdateTime = ts(s.now())
	_ = s.save()
}

func (r *runner) run(ctx context.Context, strategy *pb.CdcStrategy) {
	backoff := 5 * time.Second
	for {
		err := r.runOnce(ctx, strategy)
		strategy = nil
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Warn("datastream: stream failed", "stream", r.name, "err", err)
			// A FAILED stream resumes on its own once the cause is fixed.
			r.setState(pb.Stream_FAILED, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < time.Minute {
			backoff *= 2
		}
	}
}

// streamConfig is what a runner reads of its stream.
type streamConfig struct {
	stream  *pb.Stream
	source  *pb.ConnectionProfile
	dest    *pb.ConnectionProfile
	project string
}

func (r *runner) config() (streamConfig, error) {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.streams[r.name]
	if st == nil {
		return streamConfig{}, errors.New("the stream was deleted")
	}
	src := s.profiles[st.GetSourceConfig().GetSourceConnectionProfile()]
	dst := s.profiles[st.GetDestinationConfig().GetDestinationConnectionProfile()]
	if src == nil || dst == nil {
		return streamConfig{}, errors.New("the stream's connection profiles were deleted")
	}
	m := streamRE.FindStringSubmatch(r.name)
	return streamConfig{stream: clone(st), source: clone(src), dest: clone(dst), project: m[1]}, nil
}

func (r *runner) runOnce(ctx context.Context, strategy *pb.CdcStrategy) error {
	cfg, err := r.config()
	if err != nil {
		return err
	}
	s := r.s
	src, err := s.openSource(ctx, cfg.source)
	if err != nil {
		return err
	}
	defer src.close()
	if pg, ok := src.(*pgSource); ok {
		pc := cfg.stream.GetSourceConfig().GetPostgresqlSourceConfig()
		pg.slot, pg.publication = pc.GetReplicationSlot(), pc.GetPublication()
	}
	cdc, err := s.openSource(ctx, cfg.source)
	if err != nil {
		return err
	}
	defer cdc.close()
	if pg, ok := cdc.(*pgSource); ok {
		pc := cfg.stream.GetSourceConfig().GetPostgresqlSourceConfig()
		pg.slot, pg.publication = pc.GetReplicationSlot(), pc.GetPublication()
	}
	sc := newScope(cfg.stream)
	tables, err := src.tables(ctx, nil)
	if err != nil {
		return fmt.Errorf("read the source's tables: %w", err)
	}
	var inScope []*table
	for _, t := range tables {
		if sc.includes(t) {
			inScope = append(inScope, sc.columns(t))
		}
	}
	w, err := r.writer(ctx, cfg)
	if err != nil {
		return err
	}
	defer w.close()

	// The CDC position: the saved one, or the source's current one for a
	// new stream; RunStream's strategy chooses another.
	s.mu.Lock()
	pos := s.positions[r.name]
	s.mu.Unlock()
	switch {
	case strategy.GetMostRecentStartPosition() != nil:
		pos = ""
	case strategy.GetSpecificStartPosition().GetMysqlLogPosition() != nil:
		lp := strategy.GetSpecificStartPosition().GetMysqlLogPosition()
		pos = fmt.Sprintf("%s:%d", lp.GetLogFile(), max(lp.GetLogPosition(), 4))
	}
	if pos == "" {
		if pos, err = cdc.position(ctx); err != nil {
			return err
		}
	}
	r.savePosition(pos)
	r.ensureObjects(inScope, cfg.stream)
	// The objects whose backfill waits: new ones of a backfill_all
	// stream, and those a pause interrupted.
	pendingKeys := r.pendingBackfills()
	r.setState(pb.Stream_RUNNING, nil)

	cache := &tableCache{tables: map[string]*table{}}
	for _, t := range inScope {
		cache.tables[t.key()] = t
	}
	cache.refresh = func(ctx context.Context) {
		ts, err := src.tables(ctx, nil)
		if err != nil {
			return
		}
		var added []*table
		cache.mu.Lock()
		for _, t := range ts {
			if !sc.includes(t) {
				continue
			}
			if _, ok := cache.tables[t.key()]; !ok {
				added = append(added, sc.columns(t))
			}
			cache.tables[t.key()] = sc.columns(t)
		}
		cache.mu.Unlock()
		// A table created after the stream started is a new object, whose
		// backfill is not started (Google: "Future tables get no automatic
		// backfill"; UNVERIFIED for automatic backfill mode).
		// Docs re-read 2026-12-16 (#3040), still unanswered.
		r.ensureObjects(added, nil)
	}

	var wg sync.WaitGroup
	errc := make(chan error, 2)
	cctx, ccancel := context.WithCancel(ctx)
	defer ccancel()
	// Backfills: the new objects of a backfill_all stream, then those
	// StartBackfillJob asks for.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, key := range pendingKeys {
			if cctx.Err() != nil {
				return
			}
			r.backfill(cctx, src, w, cache, key)
		}
		for {
			select {
			case <-cctx.Done():
				return
			case key := <-r.backfills:
				r.backfill(cctx, src, w, cache, key)
			}
		}
	}()
	// CDC.
	wg.Add(1)
	go func() {
		defer wg.Done()
		lookup := func(schema, name string, refresh bool) *table {
			if refresh {
				cache.invalidate(cctx)
			}
			return cache.get(cctx, schema+"."+name)
		}
		err := cdc.stream(context.WithValue(cctx, pollKey{}, s.poll()), pos, lookup, func(c change) error {
			if c.table != nil {
				if err := w.write(cctx, c); err != nil {
					return err
				}
			}
			if c.position != "" {
				w.advance(c.position)
			}
			return nil
		})
		if err != nil {
			errc <- fmt.Errorf("read the source's changes: %w", err)
			ccancel()
		}
	}()
	// Flushes: rotation, and the positions they make safe.
	tick := time.NewTicker(s.poll())
	defer tick.Stop()
	var ferr error
loop:
	for {
		select {
		case <-cctx.Done():
			break loop
		case <-tick.C:
			if p, err := w.flush(cctx, false); err != nil {
				ferr = err
				ccancel()
				break loop
			} else if p != "" {
				if err := cdc.ack(cctx, p); err != nil {
					ferr = fmt.Errorf("advance the replication slot: %w", err)
					ccancel()
					break loop
				}
				r.savePosition(p)
			}
		}
	}
	ccancel()
	wg.Wait()
	// What was read is written before the runner ends (a pause drains).
	fctx, fcancel := context.WithTimeout(context.Background(), time.Minute)
	defer fcancel()
	if p, err := w.flush(fctx, true); err == nil && p != "" {
		if cdc.ack(fctx, p) == nil {
			r.savePosition(p)
		}
	} else if err != nil && ferr == nil {
		ferr = err
	}
	select {
	case err := <-errc:
		return err
	default:
	}
	if ctx.Err() != nil {
		return nil
	}
	return ferr
}

func (r *runner) savePosition(p string) {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.streams[r.name]; ok && s.positions[r.name] != p {
		s.positions[r.name] = p
		_ = s.save()
	}
}

// tableCache is the stream's tables, refreshed (at most every 10
// seconds) when a change names one it does not know.
type tableCache struct {
	mu      sync.Mutex
	tables  map[string]*table
	last    time.Time
	refresh func(context.Context)
}

func (c *tableCache) get(ctx context.Context, key string) *table {
	c.mu.Lock()
	t, ok := c.tables[key]
	stale := time.Since(c.last) > 10*time.Second
	c.mu.Unlock()
	if ok {
		return t
	}
	if !stale || c.refresh == nil {
		return nil
	}
	c.mu.Lock()
	c.last = time.Now()
	c.mu.Unlock()
	c.refresh(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tables[key]
}

// invalidate reads the tables' columns again (a schema change), at most
// every second.
func (c *tableCache) invalidate(ctx context.Context) {
	c.mu.Lock()
	if time.Since(c.last) < time.Second {
		c.mu.Unlock()
		return
	}
	c.last = time.Now()
	c.mu.Unlock()
	if c.refresh != nil {
		c.refresh(ctx)
	}
}

// objectID is a stream object's ID: a hash of its source object
// (UNVERIFIED: Google's IDs are opaque).
// Docs re-read 2026-12-16 (#3040), still unanswered.
func objectID(t *table) string {
	h := sha1.Sum([]byte(t.key())) //nolint:gosec
	return hex.EncodeToString(h[:])[:16]
}

// ensureObjects creates the stream objects of tables that have none,
// returning the tables that were new. Their backfill is NOT_STARTED, or
// PENDING when st (a starting backfill_all stream) backfills them.
func (r *runner) ensureObjects(tables []*table, st *pb.Stream) []*table {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	stream := s.streams[r.name]
	if stream == nil {
		return nil
	}
	mysql := stream.GetSourceConfig().GetMysqlSourceConfig() != nil
	var out []*table
	now := ts(s.now())
	for _, t := range tables {
		name := r.name + "/objects/" + objectID(t)
		if _, ok := s.objects[name]; ok {
			continue
		}
		o := &pb.StreamObject{Name: name, CreateTime: now, UpdateTime: now, DisplayName: objectName(t),
			BackfillJob: &pb.BackfillJob{State: pb.BackfillJob_NOT_STARTED, Trigger: pb.BackfillJob_AUTOMATIC}}
		if mysql {
			o.SourceObject = &pb.SourceObjectIdentifier{SourceIdentifier: &pb.SourceObjectIdentifier_MysqlIdentifier{
				MysqlIdentifier: &pb.SourceObjectIdentifier_MysqlObjectIdentifier{Database: t.Schema, Table: t.Name}}}
		} else {
			o.SourceObject = &pb.SourceObjectIdentifier{SourceIdentifier: &pb.SourceObjectIdentifier_PostgresqlIdentifier{
				PostgresqlIdentifier: &pb.SourceObjectIdentifier_PostgresqlObjectIdentifier{Schema: t.Schema, Table: t.Name}}}
		}
		if st != nil && st.GetBackfillAll() != nil && !newScope(st).backfillExcluded(t) {
			o.BackfillJob.State = pb.BackfillJob_PENDING
		}
		s.objects[name] = o
		out = append(out, t)
	}
	_ = s.save()
	return out
}

func (r *runner) setBackfill(key string, state pb.BackfillJob_State, trigger pb.BackfillJob_Trigger, err error) {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range sortedKeys(s.objects, r.name+"/objects/") {
		o := s.objects[k]
		if o.GetDisplayName() != key {
			continue
		}
		bj := o.GetBackfillJob()
		if bj == nil {
			bj = &pb.BackfillJob{}
			o.BackfillJob = bj
		}
		bj.State = state
		if trigger != pb.BackfillJob_TRIGGER_UNSPECIFIED {
			bj.Trigger = trigger
		}
		switch state {
		case pb.BackfillJob_ACTIVE:
			bj.LastStartTime, bj.LastEndTime, bj.Errors = ts(s.now()), nil, nil
		case pb.BackfillJob_COMPLETED, pb.BackfillJob_STOPPED, pb.BackfillJob_FAILED:
			bj.LastEndTime = ts(s.now())
		}
		if err != nil {
			bj.Errors = append(bj.Errors, &pb.Error{Reason: "BACKFILL_FAILED", ErrorUuid: uuid(), Message: err.Error(), ErrorTime: ts(s.now())})
		}
		o.UpdateTime = ts(s.now())
	}
	_ = s.save()
}

// pendingBackfills are the stream's objects whose backfill is PENDING.
func (r *runner) pendingBackfills() []string {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, k := range sortedKeys(s.objects, r.name+"/objects/") {
		if o := s.objects[k]; o.GetBackfillJob().GetState() == pb.BackfillJob_PENDING {
			out = append(out, o.GetDisplayName())
		}
	}
	return out
}

func (r *runner) backfillState(key string) pb.BackfillJob_State {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range sortedKeys(s.objects, r.name+"/objects/") {
		if o := s.objects[k]; o.GetDisplayName() == key {
			return o.GetBackfillJob().GetState()
		}
	}
	return pb.BackfillJob_STATE_UNSPECIFIED
}

// backfill reads one object's rows into the destination, unless its
// backfill was stopped while it waited.
func (r *runner) backfill(ctx context.Context, src source, w *writer, cache *tableCache, key string) {
	if r.backfillState(key) != pb.BackfillJob_PENDING {
		return
	}
	t := cache.get(ctx, key)
	if t == nil {
		r.setBackfill(key, pb.BackfillJob_FAILED, pb.BackfillJob_TRIGGER_UNSPECIFIED, fmt.Errorf("the table %s is not in the source", key))
		return
	}
	bctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.stopBackfill[key] = cancel
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.stopBackfill, key)
		r.mu.Unlock()
		cancel()
	}()
	r.setBackfill(key, pb.BackfillJob_ACTIVE, pb.BackfillJob_TRIGGER_UNSPECIFIED, nil)
	err := src.snapshot(bctx, t, r.eventFilter(key), func(c change) error { return w.write(bctx, c) })
	switch {
	case bctx.Err() != nil && ctx.Err() == nil:
		r.setBackfill(key, pb.BackfillJob_STOPPED, pb.BackfillJob_TRIGGER_UNSPECIFIED, nil)
	case ctx.Err() != nil:
		// The stream paused: the backfill starts again with it.
		r.setBackfill(key, pb.BackfillJob_PENDING, pb.BackfillJob_TRIGGER_UNSPECIFIED, nil)
	case err != nil:
		r.setBackfill(key, pb.BackfillJob_FAILED, pb.BackfillJob_TRIGGER_UNSPECIFIED, err)
	default:
		r.setBackfill(key, pb.BackfillJob_COMPLETED, pb.BackfillJob_TRIGGER_UNSPECIFIED, nil)
	}
}

// eventFilter is the object's backfill's event filter, its SQL WHERE
// clause, which the backfill's query applies; "" is none.
func (r *runner) eventFilter(key string) string {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range sortedKeys(s.objects, r.name+"/objects/") {
		if o := s.objects[k]; o.GetDisplayName() == key {
			return o.GetBackfillJob().GetEventFilter().GetSqlWhereClause()
		}
	}
	return ""
}

// ---- scope ----

// scope is a stream's include and exclude lists.
type scope struct {
	mysql            bool
	include, exclude map[string]map[string][]string // schema -> table -> columns; an empty map is all
	backfillExclude  map[string]map[string][]string
}

func rdbmsMap(st *pb.Stream, which string) map[string]map[string][]string {
	out := map[string]map[string][]string{}
	sc := st.GetSourceConfig()
	switch which {
	case "include", "exclude", "backfill":
		if m := sc.GetMysqlSourceConfig(); m != nil {
			r := m.GetIncludeObjects()
			if which == "exclude" {
				r = m.GetExcludeObjects()
			}
			if which == "backfill" {
				r = st.GetBackfillAll().GetMysqlExcludedObjects()
			}
			for _, d := range r.GetMysqlDatabases() {
				tm := map[string][]string{}
				for _, t := range d.GetMysqlTables() {
					var cols []string
					for _, c := range t.GetMysqlColumns() {
						cols = append(cols, c.GetColumn())
					}
					tm[t.GetTable()] = cols
				}
				out[d.GetDatabase()] = tm
			}
			return out
		}
		p := sc.GetPostgresqlSourceConfig()
		r := p.GetIncludeObjects()
		if which == "exclude" {
			r = p.GetExcludeObjects()
		}
		if which == "backfill" {
			r = st.GetBackfillAll().GetPostgresqlExcludedObjects()
		}
		for _, d := range r.GetPostgresqlSchemas() {
			tm := map[string][]string{}
			for _, t := range d.GetPostgresqlTables() {
				var cols []string
				for _, c := range t.GetPostgresqlColumns() {
					cols = append(cols, c.GetColumn())
				}
				tm[t.GetTable()] = cols
			}
			out[d.GetSchema()] = tm
		}
	}
	return out
}

func newScope(st *pb.Stream) *scope {
	return &scope{mysql: st.GetSourceConfig().GetMysqlSourceConfig() != nil, include: rdbmsMap(st, "include"),
		exclude: rdbmsMap(st, "exclude"), backfillExclude: rdbmsMap(st, "backfill")}
}

// matches is whether m names t (a schema with no tables names all of
// them; a table with columns names the table only when whole is false).
func matches(m map[string]map[string][]string, t *table, whole bool) bool {
	tm, ok := m[t.Schema]
	if !ok {
		return false
	}
	if len(tm) == 0 {
		return true
	}
	cols, ok := tm[t.Name]
	if !ok {
		return false
	}
	return !whole || len(cols) == 0
}

func (sc *scope) includes(t *table) bool {
	if isSystemSchema(t.Schema) {
		return false
	}
	if len(sc.include) > 0 && !matches(sc.include, t, false) {
		return false
	}
	return !matches(sc.exclude, t, true)
}

func (sc *scope) backfillExcluded(t *table) bool { return matches(sc.backfillExclude, t, true) }

// columns is t with only the columns the lists keep.
func (sc *scope) columns(t *table) *table {
	keep := func(c string) bool { return true }
	if cols := sc.include[t.Schema][t.Name]; len(cols) > 0 {
		set := map[string]bool{}
		for _, c := range cols {
			set[c] = true
		}
		keep = func(c string) bool { return set[c] }
	}
	drop := map[string]bool{}
	for _, c := range sc.exclude[t.Schema][t.Name] {
		drop[c] = true
	}
	out := &table{Schema: t.Schema, Name: t.Name, All: t.Columns}
	for _, c := range t.Columns {
		if keep(c.Name) && !drop[c.Name] {
			out.Columns = append(out.Columns, c)
		}
	}
	return out
}

// ---- the destination writer ----

// writer buffers events and writes them to the stream's destination.
type writer struct {
	r      *runner
	cfg    streamConfig
	mysql  bool
	gtid   bool
	mu     sync.Mutex
	files  map[string]*fileBuf // Cloud Storage: by object and read method
	batch  map[string]*bqBatch // BigQuery: by table
	seq    int64
	pos    string // the newest position whose changes are buffered
	rotMB  int
	rotDur time.Duration
	format fileFormat
	prefix string
	ready  map[string]bool // BigQuery tables made
}

type fileBuf struct {
	t          *table
	readMethod string
	events     []event
	bytes      int
	opened     time.Time
	first      time.Time
	seq        int
}

type bqBatch struct {
	t    *table
	rows []map[string]any
}

func (r *runner) writer(ctx context.Context, cfg streamConfig) (*writer, error) {
	s := r.s
	w := &writer{r: r, cfg: cfg, files: map[string]*fileBuf{}, batch: map[string]*bqBatch{}, ready: map[string]bool{},
		mysql: cfg.source.GetMysqlProfile() != nil, gtid: cfg.stream.GetSourceConfig().GetMysqlSourceConfig().GetGtid() != nil}
	dc := cfg.stream.GetDestinationConfig()
	switch {
	case dc.GetGcsDestinationConfig() != nil:
		if s.opts.Storage == nil {
			return nil, failedPrecondition("Cloud Storage is not served by this instance")
		}
		g := dc.GetGcsDestinationConfig()
		w.rotMB, w.rotDur = int(g.GetFileRotationMb()), g.GetFileRotationInterval().AsDuration()
		if w.rotMB <= 0 {
			w.rotMB = defaultRotationMB
		}
		if g.GetFileRotationInterval() == nil || w.rotDur <= 0 {
			w.rotDur = defaultRotationInterval
		}
		w.format = formatOf(g)
		gp := cfg.dest.GetGcsProfile()
		w.prefix = strings.Trim(strings.Trim(gp.GetRootPath(), "/")+"/"+strings.Trim(g.GetPath(), "/"), "/")
		if err := s.opts.Storage.Bucket(ctx, gp.GetBucket()); err != nil {
			return nil, fmt.Errorf("the destination bucket %s: %w", gp.GetBucket(), err)
		}
	case dc.GetBigqueryDestinationConfig() != nil:
		if s.opts.BigQuery == nil {
			return nil, failedPrecondition("BigQuery is not served by this instance")
		}
	default:
		return nil, failedPrecondition("the stream has no destination configuration")
	}
	return w, nil
}

func (w *writer) close() {}

func (w *writer) advance(pos string) {
	w.mu.Lock()
	w.pos = pos
	w.mu.Unlock()
}

func (w *writer) write(ctx context.Context, c change) error {
	e := event{c: c, stream: w.r.name, uuid: uuid(), readTime: w.r.s.now(), mysql: w.mysql, gtid: w.gtid, schemaKey: schemaKey(c.table)}
	w.mu.Lock()
	w.seq++
	seq := w.seq
	var full *fileBuf
	if w.cfg.stream.GetDestinationConfig().GetGcsDestinationConfig() != nil {
		key := c.table.key() + "\x00" + c.readMethod
		f := w.files[key]
		if f != nil && schemaKey(f.t) != e.schemaKey {
			// A schema change rotates the file.
			full = f
			delete(w.files, key)
			f = nil
		}
		if f == nil {
			f = &fileBuf{t: c.table, readMethod: c.readMethod, opened: time.Now(), first: c.sourceTime}
			w.files[key] = f
		}
		f.events = append(f.events, e)
		f.bytes += approxSize(c)
		if f.bytes >= w.rotMB<<20 {
			full = f
			delete(w.files, key)
		}
	} else {
		b := w.batch[c.table.key()]
		if b == nil {
			b = &bqBatch{t: c.table}
			w.batch[c.table.key()] = b
		}
		b.t = c.table
		b.rows = append(b.rows, e.bqRow(w.merge(), seq))
	}
	w.mu.Unlock()
	if full != nil {
		return w.writeFile(ctx, full)
	}
	return nil
}

func approxSize(c change) int {
	n := 400
	for k, v := range c.values {
		n += len(k) + len(fmt.Sprint(v)) + 6
	}
	return n
}

func (w *writer) merge() bool {
	bq := w.cfg.stream.GetDestinationConfig().GetBigqueryDestinationConfig()
	return bq.GetAppendOnly() == nil
}

var fileSeq sync.Map

func (w *writer) writeFile(ctx context.Context, f *fileBuf) error {
	if len(f.events) == 0 {
		return nil
	}
	sort.SliceStable(f.events, func(i, j int) bool { return f.events[i].c.sourceTime.Before(f.events[j].c.sourceTime) })
	data, ctype, err := w.format.encode(f.t, w.mysql, w.gtid, f.events)
	if err != nil {
		return err
	}
	h := sha1.Sum([]byte(w.r.name + "/" + f.t.key() + "/" + f.readMethod)) //nolint:gosec
	n, _ := fileSeq.LoadOrStore(w.r.name+"/"+f.t.key(), new(int))
	w.mu.Lock()
	*(n.(*int))++
	seq := *(n.(*int))
	w.mu.Unlock()
	name := filePath(w.prefix, f.t, f.first, hex.EncodeToString(h[:]), f.readMethod, seq, len(f.events), w.format)
	bucket := w.cfg.dest.GetGcsProfile().GetBucket()
	if err := w.r.s.opts.Storage.Write(ctx, bucket, name, ctype, data); err != nil {
		return fmt.Errorf("write gs://%s/%s: %w", bucket, name, err)
	}
	if w.format.schema && !w.format.avro {
		schema := avroSchema(f.t, w.mysql, w.gtid)
		if err := w.r.s.opts.Storage.Write(ctx, bucket, name+".schema", "application/json", []byte(schema)); err != nil {
			return fmt.Errorf("write gs://%s/%s.schema: %w", bucket, name, err)
		}
	}
	return nil
}

// flush writes the files whose rotation interval passed (all of them
// with all set) and the BigQuery batches, returning the position that is
// now safe to keep, or "" while buffered changes remain.
func (w *writer) flush(ctx context.Context, all bool) (string, error) {
	w.mu.Lock()
	var due []*fileBuf
	for k, f := range w.files {
		if all || time.Since(f.opened) >= w.rotDur {
			due = append(due, f)
			delete(w.files, k)
		}
	}
	batches := w.batch
	w.batch = map[string]*bqBatch{}
	pos := w.pos
	w.mu.Unlock()
	sort.Slice(due, func(i, j int) bool { return due[i].t.key() < due[j].t.key() })
	for _, f := range due {
		if err := w.writeFile(ctx, f); err != nil {
			return "", err
		}
	}
	keys := make([]string, 0, len(batches))
	for k := range batches {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := w.applyBQ(ctx, batches[k]); err != nil {
			return "", err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.files) > 0 {
		return "", nil
	}
	return pos, nil
}

// datasetOf is the BigQuery project, dataset and table a source table
// goes to: one dataset (tables SCHEMA_TABLE) or a dataset per schema
// (named PREFIX_SCHEMA, tables TABLE).
func (w *writer) datasetOf(t *table) (project, dataset, tbl, location, kms string) {
	bq := w.cfg.stream.GetDestinationConfig().GetBigqueryDestinationConfig()
	project = w.cfg.project
	if one := bq.GetSingleTargetDataset(); one != nil {
		id := one.GetDatasetId()
		if p, d, ok := strings.Cut(id, ":"); ok {
			project, id = p, d
		} else if p, d, ok := strings.Cut(id, "."); ok {
			project, id = p, d
		}
		return project, id, bqName(t.Schema + "_" + t.Name), "", ""
	}
	h := bq.GetSourceHierarchyDatasets()
	if h.ProjectId != nil && h.GetProjectId() != "" {
		project = h.GetProjectId()
	}
	tpl := h.GetDatasetTemplate()
	dataset = bqName(t.Schema)
	if p := tpl.GetDatasetIdPrefix(); p != "" {
		dataset = p + "_" + dataset
	}
	return project, dataset, bqName(t.Name), tpl.GetLocation(), tpl.GetKmsKeyName()
}

func (w *writer) applyBQ(ctx context.Context, b *bqBatch) error {
	bq := w.r.s.opts.BigQuery
	project, dataset, tbl, location, kms := w.datasetOf(b.t)
	merge := w.merge() && len(b.t.primaryKeys()) > 0
	schema := bqSchema(b.t, w.mysql, w.merge())
	var pks []string
	for _, k := range b.t.primaryKeys() {
		pks = append(pks, fieldName(k))
	}
	key := project + "." + dataset + "." + tbl + "#" + schemaKey(b.t)
	if !w.ready[key] {
		if err := bq.EnsureDataset(ctx, project, dataset, location, kms); err != nil {
			return fmt.Errorf("the BigQuery dataset %s:%s: %w", project, dataset, err)
		}
		if err := bq.EnsureTable(ctx, project, dataset, tbl, schema, pks); err != nil {
			return fmt.Errorf("the BigQuery table %s:%s.%s: %w", project, dataset, tbl, err)
		}
		w.ready[key] = true
	}
	if err := bq.Apply(ctx, project, dataset, tbl, schema, pks, merge, b.rows); err != nil {
		return fmt.Errorf("write to %s:%s.%s: %w", project, dataset, tbl, err)
	}
	return nil
}
