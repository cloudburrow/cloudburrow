package bigqueryfront

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// A CREATE OR REPLACE that no other request sees half done (#3122).
//
// BigQuery replaces a table or view in one step: a query that runs while
// a CREATE OR REPLACE TABLE runs reads the old table or the new one, and
// never finds it missing. The front carries out a lone CREATE OR REPLACE
// of an existing table or view itself (replace, script.go, #918), because
// the emulator fails it: it deletes the old one and then sends the
// statement, so between the two the table is not there. A query or a
// tables.get in that gap was answered 404 "Not found: Table p:ds.t was
// not found in location US" (main run 50117738506, crossservice 28/38: a
// data canvas's Destination node, which follows its SQL node with CREATE
// OR REPLACE TABLE, read back by the test while the SQL node's run
// rewrote it).
//
// So the front's requests to the engine pass a gate (replaceGate.engine).
// A replacement holds it from the deletion until its statement is
// answered (replaceGate.hold): it waits for the engine requests already
// in flight to end, no other request reaches the engine meanwhile, and
// those that came wait until the table is there again, so each reads the
// old table or the new one, as in BigQuery. The replacement's own requests
// pass (they carry the hold in their context). The waits are bounded, so
// a request the gate does not know to be the replacement's can only slow
// down, never hang: a reader waits at most replaceReaderWait for a
// replacement, and a replacement at most replaceDrainWait for the
// requests in flight.
//
// The front makes a table again in two steps in other places too (#3130),
// and each holds the gate from the deletion until the table is whole
// again: an ALTER TABLE it carries out (alterremake.go: remakeTable, and
// renameTable from making the new table to deleting the old), tables.patch
// and tables.update that add columns (schemaupdate.go addColumns), a copy
// job's WRITE_TRUNCATE (copyjob.go), a query job's WRITE_TRUNCATE with the
// result's schema or ALLOW_FIELD_ADDITION (querywrite.go), a Parquet, Avro
// or ORC load's WRITE_TRUNCATE or schema change (parquetload.go
// carryOutParquet, whose WRITE_TRUNCATE empties the table before it copies
// the rows in), CREATE OR REPLACE MATERIALIZED VIEW (materializedviews.go),
// CREATE OR REPLACE EXTERNAL TABLE of an object table (objecttables.go),
// and a load with autodetect whose new table is made again with FLOAT64
// columns, its properties or mapped column names (floattype.go
// remakeTable, charmap.go renameLoadedColumns). Two refreshes that
// rewrite a table's rows in place, DELETE FROM and then INSERT, hold it
// from the one to the other (#3136): a materialized view's (mvRewrite,
// materializedviews.go) and an object table's cache
// (refreshObjectTableLocked, objecttables.go, which takes the gate after
// the object tables' refresh lock).

// replaceReaderWait bounds how long a request waits for a replacement's
// window, after which it is sent anyway.
var replaceReaderWait = 2 * time.Minute

// replaceDrainWait bounds how long a replacement waits for the engine
// requests in flight before it deletes the old table.
var replaceDrainWait = 10 * time.Second

// replaceGate is the gate above, one per front (Wrap). The zero value is
// ready; a nil *replaceGate lets everything through.
type replaceGate struct {
	mu sync.Mutex
	// inFlight counts the engine requests passed and not yet answered.
	inFlight int
	// window is closed when the replacement in progress has made its
	// table, and is nil when none is in progress.
	window chan struct{}
	// drained is closed when inFlight reaches zero while a replacement
	// waits for it, and is nil otherwise.
	drained chan struct{}
}

// replaceGateKey is the context key of the request's gate (client), and
// replaceHoldKey that of a replacement's hold (hold).
type (
	replaceGateKey  struct{}
	replaceHoldKey  struct{}
	replaceHoldMark struct{ g *replaceGate }
)

// client gives each request to the front its gate, which replace finds in
// the request's context.
func (g *replaceGate) client(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), replaceGateKey{}, g)))
	})
}

// gateOf returns r's gate, or nil.
func gateOf(r *http.Request) *replaceGate {
	g, _ := r.Context().Value(replaceGateKey{}).(*replaceGate)
	return g
}

// engine passes each request to the engine through the gate.
func (g *replaceGate) engine(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer g.pass(r.Context())()
		next.ServeHTTP(w, r)
	})
}

// pass waits while a replacement holds the gate, unless ctx is that
// replacement's, and counts the request in flight until the func it
// returns is called.
func (g *replaceGate) pass(ctx context.Context) func() {
	if g == nil {
		return func() {}
	}
	if m, ok := ctx.Value(replaceHoldKey{}).(replaceHoldMark); ok && m.g == g {
		return func() {}
	}
	timeout := time.NewTimer(replaceReaderWait)
	defer timeout.Stop()
	g.mu.Lock()
wait:
	for g.window != nil {
		window := g.window
		g.mu.Unlock()
		select {
		case <-window:
			g.mu.Lock()
		case <-ctx.Done():
			g.mu.Lock()
			break wait
		case <-timeout.C:
			g.mu.Lock()
			break wait
		}
	}
	g.inFlight++
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		g.inFlight--
		if g.inFlight == 0 && g.drained != nil {
			close(g.drained)
			g.drained = nil
		}
		g.mu.Unlock()
	}
}

// hold takes the gate for a replacement of r's: it waits for another
// replacement to end and for the engine requests in flight to end
// (bounded), and returns r with the hold in its context, whose requests
// pass, and the func that releases the gate. A request that already holds
// the gate keeps it: the release returned does nothing, and the outer
// hold's ends the window (a path that makes a table again inside another's
// window, #3130).
func (g *replaceGate) hold(r *http.Request) (*http.Request, func()) {
	if g == nil {
		return r, func() {}
	}
	if m, ok := r.Context().Value(replaceHoldKey{}).(replaceHoldMark); ok && m.g == g {
		return r, func() {}
	}
	g.mu.Lock()
	for g.window != nil {
		window := g.window
		g.mu.Unlock()
		select {
		case <-window:
		case <-r.Context().Done():
			return r, func() {}
		}
		g.mu.Lock()
	}
	window := make(chan struct{})
	g.window = window
	var drained chan struct{}
	if g.inFlight > 0 {
		drained = make(chan struct{})
		g.drained = drained
	}
	g.mu.Unlock()
	if drained != nil {
		select {
		case <-drained:
		case <-r.Context().Done():
		case <-time.After(replaceDrainWait):
		}
	}
	release := func() {
		g.mu.Lock()
		if g.window == window {
			g.window = nil
		}
		g.drained = nil
		g.mu.Unlock()
		close(window)
	}
	return r.WithContext(context.WithValue(r.Context(), replaceHoldKey{}, replaceHoldMark{g})), release
}
