package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSpannerCatalogTableKeys (#2342): a table's Indexes and keys from the
// INFORMATION_SCHEMA rows the emulator answers (measured 2026-11-30): its
// primary key (PRIMARY_KEY, a DESC column as DDL writes it), its secondary
// indexes, unique or not, and the foreign keys it declares with the table
// and columns they reference, in the default and a named schema.
func TestSpannerCatalogTableKeys(t *testing.T) {
	cat := spannerCatalogFromRows("GOOGLE_STANDARD_SQL", map[string][][]string{
		"tables": {{"", "Albums", ""}, {"", "Singers", ""}, {"sch1", "Tracks", ""}},
		"indexes": {{"", "Albums", "AlbumsByTitle", "true", "READ_WRITE"}, {"", "Albums", "AlbumsByYear", "false", "READ_WRITE"},
			{"sch1", "Tracks", "TracksByName", "false", "READ_WRITE"}},
		"indexColumns": {
			{"", "Albums", "AlbumsByTitle", "Title", "DESC"},
			{"", "Albums", "AlbumsByYear", "Year", "ASC"}, {"", "Albums", "AlbumsByYear", "Title", "ASC"},
			{"", "Albums", "PRIMARY_KEY", "SingerId", "ASC"}, {"", "Albums", "PRIMARY_KEY", "AlbumId", "DESC"},
			{"", "Singers", "PRIMARY_KEY", "SingerId", "ASC"},
			{"sch1", "Tracks", "PRIMARY_KEY", "TrackId", "ASC"}, {"sch1", "Tracks", "TracksByName", "Name", "ASC"},
		},
		"foreignKeys": {
			{"", "Albums", "", "FK_AlbumsSingers", "", "PK_Singers", "", "Singers", "CASCADE", "YES"},
			{"sch1", "Tracks", "sch1", "FK_TracksAlbums", "", "PK_Albums", "", "Albums", "NO ACTION", "NO"},
		},
		"keyColumns": {
			{"", "FK_AlbumsSingers", "SingerId", "1"},
			{"", "PK_Albums", "SingerId", "0"}, {"", "PK_Albums", "AlbumId", "0"},
			{"", "PK_Singers", "SingerId", "0"},
			// the foreign key's columns in its own order, each naming its
			// place in the primary key it references
			{"sch1", "FK_TracksAlbums", "TrackAlbum", "2"}, {"sch1", "FK_TracksAlbums", "TrackSinger", "1"},
		},
	}, nil)
	got := map[string][]spannerKey{}
	for _, tb := range cat.Tables {
		got[tb.Name] = tb.Keys
	}
	want := map[string][]spannerKey{
		"Albums": {
			{Name: "PRIMARY_KEY", Kind: "Primary key", Columns: "SingerId, AlbumId DESC"},
			{Name: "AlbumsByTitle", Kind: "Unique index", Columns: "Title DESC"},
			{Name: "AlbumsByYear", Kind: "Index", Columns: "Year, Title"},
			{Name: "FK_AlbumsSingers", Kind: "Foreign key", Columns: "SingerId", References: "Singers (SingerId)", Detail: "ON DELETE CASCADE"},
		},
		"Singers": {{Name: "PRIMARY_KEY", Kind: "Primary key", Columns: "SingerId"}},
		"sch1.Tracks": {
			{Name: "PRIMARY_KEY", Kind: "Primary key", Columns: "TrackId"},
			{Name: "sch1.TracksByName", Kind: "Index", Columns: "Name"},
			{Name: "sch1.FK_TracksAlbums", Kind: "Foreign key", Columns: "TrackAlbum, TrackSinger", References: "Albums (AlbumId, SingerId)", Detail: "NOT ENFORCED"},
		},
	}
	for table, keys := range want {
		if fmt.Sprintf("%+v", got[table]) != fmt.Sprintf("%+v", keys) {
			t.Errorf("%s's Indexes and keys are\n  %+v\nwant\n  %+v", table, got[table], keys)
		}
	}
	// PostgreSQL: the public schema is the default one.
	pg := spannerCatalogFromRows("POSTGRESQL", map[string][][]string{
		"tables":       {{"public", "singers", ""}},
		"indexColumns": {{"public", "singers", "PRIMARY_KEY", "singer_id", "ASC"}},
	}, nil)
	if k := pg.Tables[0].Keys; len(k) != 1 || k[0].Name != "PRIMARY_KEY" || k[0].Columns != "singer_id" {
		t.Errorf("a PostgreSQL table's keys are %+v; want PRIMARY_KEY (singer_id)", k)
	}
	// A table with no key read is still listed, with none.
	if b, _ := json.Marshal(spannerCatalogFromRows("GOOGLE_STANDARD_SQL", map[string][][]string{"tables": {{"", "T", ""}}}, nil).Tables[0]); string(b) != `{"name":"T","columns":[],"keys":[]}` {
		t.Errorf("a table without keys marshals as %s", b)
	}
}

// TestSpannerPlacementsFromRows (#2342): the placements part's rows, a row
// per option, as the Spanner front answers them (the default placement and
// those CREATE PLACEMENT made), the default first.
func TestSpannerPlacementsFromRows(t *testing.T) {
	got := spannerPlacementsFromRows([][]string{
		{"default", "true", "", ""},
		{"europeplacement", "false", "instance_partition", "europe-partition"},
		{"nam8placement", "false", "default_leader", "us-west1"},
		{"nam8placement", "false", "instance_partition", "nam8-partition"},
	})
	want := []spannerPlacement{{Name: "default", Default: true},
		{Name: "europeplacement", InstancePartition: "europe-partition"},
		{Name: "nam8placement", InstancePartition: "nam8-partition", DefaultLeader: "us-west1"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("placements = %+v; want %+v", got, want)
	}
	if b, _ := json.Marshal(spannerCatalogFromRows("GOOGLE_STANDARD_SQL", nil, nil).Placements); string(b) != "[]" {
		t.Errorf("a database without placements lists %s; want []", b)
	}
}

// TestSpannerSavedQueries (#2342): Save query keeps a saved query of the
// project in the instance's state directory; a second save of it is a new
// version; a name is unique in the project; a region is one the dialog
// offers; the calls name no database (a saved query outlives it); another
// project lists none; the Saved queries page lists every Studio's (here
// Spanner's and Bigtable's) and deletes one of either.
func TestSpannerSavedQueries(t *testing.T) {
	dir := t.TempDir()
	// The endpoint is never dialled: no call here opens a database.
	p := spannerProvider{endpoint: "127.0.0.1:1", stateDir: dir}
	ctx := context.Background()
	call := func(project, name string, body map[string]any) (any, error) {
		raw, _ := json.Marshal(body)
		return p.StudioCall(ctx, project, name, raw)
	}
	if _, err := call("sq-proj", "savequery", map[string]any{"instance": "i", "database": "gone", "name": " ", "sql": "SELECT 1"}); err == nil {
		t.Error("a saved query without a name was saved")
	}
	if _, err := call("sq-proj", "savequery", map[string]any{"name": "Daily", "sql": "SELECT 1", "region": "mars-north1"}); err == nil {
		t.Error("a saved query in an unknown region was saved")
	}
	out, err := call("sq-proj", "savequery", map[string]any{"instance": "i", "database": "gone", "name": "Daily singers", "sql": "SELECT 1", "region": "europe-west1"})
	sq, _ := out.(bqSavedQuery)
	if err != nil || sq.ID == "" || sq.Version != 1 || sq.Region != "europe-west1" {
		t.Fatalf("savequery = %+v, %v", out, err)
	}
	if _, err := call("sq-proj", "savequery", map[string]any{"name": "daily SINGERS", "sql": "SELECT 2"}); err == nil {
		t.Error("a second saved query of the same name was saved")
	}
	out, err = call("sq-proj", "savequery", map[string]any{"id": sq.ID, "name": "Daily singers", "sql": "SELECT SingerId FROM Singers"})
	if v, _ := out.(bqSavedQuery); err != nil || v.Version != 2 || v.Query != "SELECT SingerId FROM Singers" || v.Region != "europe-west1" {
		t.Errorf("Save of the open saved query = %+v, %v; want version 2 with the new text", out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, databaseSavedQueriesFile)); err != nil {
		t.Errorf("the record is not in the instance directory: %v", err)
	}
	out, err = call("sq-proj", "savedqueries", map[string]any{})
	m, _ := out.(map[string]any)
	if qs, _ := m["queries"].([]bqSavedQuery); err != nil || len(qs) != 1 || qs[0].Name != "Daily singers" {
		t.Fatalf("savedqueries = %+v, %v", out, err)
	}
	if rs, _ := m["regions"].([]map[string]string); len(rs) == 0 {
		t.Error("savedqueries offers no region")
	}
	if out, err := call("other-proj", "savedqueries", map[string]any{}); err != nil || len(out.(map[string]any)["queries"].([]bqSavedQuery)) != 0 {
		t.Errorf("another project's savedqueries = %+v, %v", out, err)
	}

	// Bigtable Studio's, in the project's record, which the Saved queries
	// page (#2347) lists too.
	page := savedQueriesProvider{dir: dir}
	pageCall := func(name string, body map[string]any) (any, error) {
		raw, _ := json.Marshal(body)
		return page.StudioCall(ctx, "sq-proj", name, raw)
	}
	bt, _ := databaseSavedStore(dir, "Bigtable")
	btq, err := bt.save("sq-proj", bqSavedQuery{Name: "Orders by key", Query: "SELECT _key FROM orders"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	out, err = pageCall("projectqueries", map[string]any{})
	rows, _ := out.(map[string]any)["queries"].([]bqSavedQuery)
	if err != nil || len(rows) != 2 || rows[0].Name != "Daily singers" || rows[0].Product != "Spanner" || rows[1].Product != "Bigtable" {
		t.Fatalf("projectqueries = %+v, %v", out, err)
	}
	if _, err := pageCall("deletequery", map[string]any{"id": btq.ID, "product": "Bigtable"}); err != nil {
		t.Fatalf("deleting the Bigtable query from the Saved queries page: %v", err)
	}
	if left, _ := bt.list("sq-proj"); len(left) != 0 {
		t.Errorf("the Bigtable query is still saved: %+v", left)
	}
	if _, err := pageCall("deletequery", map[string]any{"id": sq.ID, "product": "Firestore"}); err == nil {
		t.Error("a saved query of an unknown Studio was deleted")
	}
	// A Studio deletes only its own: Bigtable's id names Spanner's query.
	if _, err := pageCall("deletequery", map[string]any{"id": sq.ID, "product": "Bigtable"}); err == nil {
		t.Error("the Saved queries page deleted Spanner's query as Bigtable's")
	}
	if _, err := call("sq-proj", "deletequery", map[string]any{"id": sq.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := call("sq-proj", "deletequery", map[string]any{"id": sq.ID}); err == nil {
		t.Error("a deleted saved query was deleted again")
	}
	// Without a state directory there is nowhere to keep them, and the
	// call says so.
	if _, err := (spannerProvider{}).StudioCall(ctx, "sq-proj", "savedqueries", json.RawMessage(`{}`)); err == nil {
		t.Error("savedqueries without a state directory succeeded")
	}
}
