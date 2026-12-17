package bigqueryfront

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// mvEngine is an emulator for TestMaterializedViewRefreshIsNotSeenEmpty:
// ds.mv is a materialized view of query, whose backing table's results
// differ from its query's, and every other request is answered 200.
type mvEngine struct{ query string }

func (e mvEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == tablesBase+"mv":
		writeJSON(w, http.StatusOK, map[string]any{"type": "MATERIALIZED_VIEW", "creationTime": "1",
			"tableReference":   map[string]any{"projectId": "p", "datasetId": "ds", "tableId": "mv"},
			"materializedView": map[string]any{"query": e.query}})
	case strings.HasSuffix(r.URL.Path, "/queries"):
		var q queryOptions
		_ = json.Unmarshal(body, &q)
		if strings.HasPrefix(q.Query, "SELECT CAST(") { // mvCurrent: the backing table is not current
			writeJSON(w, http.StatusOK, map[string]any{"rows": []map[string]any{{"f": []map[string]any{{"v": "false"}}}}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	default:
		writeJSON(w, http.StatusOK, map[string]any{})
	}
}

// gateRequest is a request to the front that carries gate, as Wrap's
// client gives it.
func gateRequest(gate *replaceGate) *http.Request {
	r := httptest.NewRequest("POST", base+"/queries", nil)
	return r.WithContext(context.WithValue(r.Context(), replaceGateKey{}, gate))
}

// TestMaterializedViewRefreshIsNotSeenEmpty (#3136): a materialized
// view's refresh writes its backing table again with DELETE FROM and then
// INSERT, two requests to the engine. A query of the view between them
// read no rows; in BigQuery a refresh is one step, and a query reads the
// rows before it or after it. Each way the front refreshes (refreshMV:
// BQ.REFRESH_MATERIALIZED_VIEW and the automatic refresh; syncMV: a read
// that brings the backing table up to date) holds the replace gate from
// the one to the other.
func TestMaterializedViewRefreshIsNotSeenEmpty(t *testing.T) {
	const query = "SELECT a, COUNT(*) AS n FROM ds.t GROUP BY a"
	backing := quotePath([]string{resultsDataset, mvBacking("ds", "mv")})
	for _, c := range []struct {
		name    string
		refresh func(f front, r *http.Request) int
	}{
		{"refreshMV", func(f front, r *http.Request) int {
			if code, msg := f.refreshMV(r, "ds", "mv"); code != 0 {
				t.Errorf("refreshMV: %d %s", code, msg)
			}
			return http.StatusOK
		}},
		{"syncMV on a read", func(f front, r *http.Request) int {
			meta := map[string]any{"creationTime": "1", "materializedView": map[string]any{"query": query}}
			f.syncMV(r, "ds", "mv", meta, true)
			return http.StatusOK
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGapHold(mvEngine{query: query}, runs("INSERT INTO "+backing))
			gate := &replaceGate{}
			f := front{next: gate.engine(g), base: base, buffers: &streamBuffers{}, tables: &tableSettings{}}
			r := gateRequest(gate)
			checkSeenWhole(t, c.name, gate.engine(g), g, func() <-chan int {
				done := make(chan int, 1)
				go func() { done <- c.refresh(f, r) }()
				return done
			}, "SQL DELETE FROM "+backing+" WHERE TRUE", tablesBase+"mv", http.StatusOK)
		})
	}
}

// objectTableFront is a front with the object table ds.ot of the
// connection p.us.c over gs://b/*, whose bucket holds one object, behind
// engine through gate; stop closes its servers.
func objectTableFront(t *testing.T, engine http.Handler, gate *replaceGate) (f front, stop func()) {
	t.Helper()
	everyone := map[string]any{"bindings": []map[string]any{{"role": "roles/owner", "members": []string{"allUsers"}}}}
	rm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
			writeJSON(w, http.StatusOK, everyone)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	}))
	gcs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/iam"):
			writeJSON(w, http.StatusOK, everyone)
		case strings.HasSuffix(r.URL.Path, "/o"):
			writeJSON(w, http.StatusOK, map[string]any{"items": []map[string]any{{"bucket": "b", "name": "x.png", "generation": "1",
				"size": "3", "contentType": "image/png", "updated": "2026-12-01T00:00:00Z"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	storage := newStorageReader(gcs.URL)
	objects := &objectTables{storage: storage, m: map[string]objectTable{}}
	for _, table := range []string{"ot", "ot2"} {
		objects.m[streamKey("p", "ds", table)] = objectTable{Base: base, Dataset: "ds", Table: table, Created: "1",
			Connection: "p.us.c", Number: 42, URIs: []string{"gs://b/*"}}
	}
	f = front{next: gate.engine(engine), base: base, storage: storage, resourceManager: rm.URL,
		numbers: &projectNumbers{byID: map[string]int64{"p": 42}}, objects: objects,
		connections: &bqConnections{conns: map[string]*bqConnection{connKey("42", "us", "c"): {Project: "42", Location: "us", ID: "c",
			Fields: map[string]json.RawMessage{"cloudResource": json.RawMessage(`{"serviceAccountId":"sa@example.com"}`)}}}},
		settings: &projectOptions{}, buffers: &streamBuffers{}, tables: &tableSettings{}}
	return f, func() { rm.Close(); gcs.Close() }
}

// TestObjectTableRefreshIsNotSeenEmpty (#3136): an object table's cache
// refresh (refreshObjectTable: a query of one whose cache is stale,
// BQ.REFRESH_EXTERNAL_METADATA_CACHE, ML functions that read it) clears
// the engine's rows with DELETE FROM and then writes them with INSERT. A
// query of the table between them read no rows, where BigQuery reads the
// cache before the refresh or after it. The refresh holds the replace
// gate from the one to the other, taken after the refresh lock.
func TestObjectTableRefreshIsNotSeenEmpty(t *testing.T) {
	t.Run("a refresh", func(t *testing.T) {
		tables := abcTable("")
		tables["ot"] = map[string]any{"type": "EXTERNAL", "tableReference": map[string]any{"projectId": "p", "datasetId": "ds", "tableId": "ot"}}
		g := newGapHold(&tablesEmulator{tables: tables}, runs("INSERT INTO `ds.ot`"))
		gate := &replaceGate{}
		f, stop := objectTableFront(t, g, gate)
		defer stop()
		r := gateRequest(gate)
		checkSeenWhole(t, "refreshObjectTable", gate.engine(g), g, func() <-chan int {
			done := make(chan int, 1)
			go func() {
				if code, msg := f.refreshObjectTable(r, streamKey("p", "ds", "ot")); code != 0 {
					t.Errorf("refreshObjectTable: %d %s", code, msg)
				}
				done <- http.StatusOK
			}()
			return done
		}, "SQL DELETE FROM `ds.ot` WHERE TRUE", tablesBase+"ot", http.StatusOK)
	})

	// A refresh of one object table while another is replaced (which
	// takes the refresh lock, then the gate, and refreshes inside both):
	// both take the refresh lock before the gate, so neither waits for
	// the other forever.
	t.Run("beside a replace", func(t *testing.T) {
		tables := abcTable("")
		tables["ot"] = map[string]any{"type": "EXTERNAL", "tableReference": map[string]any{"projectId": "p", "datasetId": "ds", "tableId": "ot"}}
		gate := &replaceGate{}
		f, stop := objectTableFront(t, &tablesEmulator{tables: tables}, gate)
		defer stop()
		spec, ok := parseObjectTableDDL("CREATE OR REPLACE EXTERNAL TABLE `ds.ot` WITH CONNECTION `p.us.c` OPTIONS(" +
			"object_metadata = 'SIMPLE', uris = ['gs://b/*'])")
		if !ok {
			t.Fatal("the statement was not read as an object table's")
		}
		done := make(chan string, 2*20)
		for i := 0; i < 20; i++ {
			go func() {
				op, _, code, msg := f.createObjectTable(gateRequest(gate), "ds", "ot", spec)
				if op != "REPLACE" || code != 0 {
					done <- "replace: " + op + " " + msg
					return
				}
				done <- ""
			}()
			go func() {
				if code, msg := f.refreshObjectTable(gateRequest(gate), streamKey("p", "ds", "ot2")); code != 0 {
					done <- "refresh: " + msg
					return
				}
				done <- ""
			}()
		}
		timeout := time.After(30 * time.Second)
		for i := 0; i < 2*20; i++ {
			select {
			case msg := <-done:
				if msg != "" {
					t.Error(msg)
				}
			case <-timeout:
				t.Fatalf("%d of %d replaces and refreshes still wait after 30 s", 2*20-i, 2*20)
			}
		}
	})
}
