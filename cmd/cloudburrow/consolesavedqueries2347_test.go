package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

var _ console.Studio = savedQueriesProvider{}

// TestSavedQueriesAreTheProjects (#2347): "a saved query is a child of a
// project" in Spanner, Bigtable, Cloud SQL and AlloyDB Studio alike
// (create-manage-saved-queries, each product's, read 2026-11-30), so the
// four keep one record of the project's. Each Studio's Queries section
// lists its own; the Saved queries page lists every Studio's, by name,
// and not another project's; a delete from the page removes the one of
// the product it names.
func TestSavedQueriesAreTheProjects(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	ids := map[string]string{}
	for _, s := range []struct{ product, name string }{
		{"Spanner", "Singers"}, {"Bigtable", "Orders"}, {"Cloud SQL", "Invoices"}, {"AlloyDB", "Accounts"},
	} {
		st, ok := databaseSavedStore(dir, s.product)
		if !ok {
			t.Fatalf("no store for %s", s.product)
		}
		q, err := st.save("sq-proj", bqSavedQuery{Name: s.name, Query: "SELECT 1"}, now)
		if err != nil {
			t.Fatalf("%s save: %v", s.product, err)
		}
		if q.Product != s.product {
			t.Errorf("%s's query is marked %q", s.product, q.Product)
		}
		ids[s.product] = q.ID
		if _, err := st.save("other-proj", bqSavedQuery{Name: s.name + " elsewhere", Query: "SELECT 2"}, now); err != nil {
			t.Fatal(err)
		}
	}
	// One record, no per-Studio files.
	entries, _ := os.ReadDir(dir)
	var files []string
	for _, e := range entries {
		files = append(files, e.Name())
	}
	if !slices.Equal(files, []string{databaseSavedQueriesFile}) {
		t.Errorf("the state directory holds %v; want the one record %s", files, databaseSavedQueriesFile)
	}
	for product, id := range ids {
		st, _ := databaseSavedStore(dir, product)
		got, err := st.list("sq-proj")
		if err != nil || len(got) != 1 || got[0].ID != id {
			t.Errorf("%s Studio's Queries = %+v, %v; want its one query", product, got, err)
		}
	}
	// Cloud SQL Studio's backend reads the same record.
	ran := []string{}
	b := fakeDBStudio(t, "POSTGRES", &ran)
	b.savedQueries = filepath.Join(dir, databaseSavedQueriesFile)
	m, err := studioCall(t, b, "savedqueries", map[string]any{"instance": "i"})
	if err != nil {
		t.Fatal(err)
	}
	if qs, _ := m["queries"].([]any); len(qs) != 0 {
		t.Errorf("Cloud SQL Studio in project p lists %v; want none of sq-proj's", qs)
	}

	page := savedQueriesProvider{dir: dir}
	out, err := page.StudioCall(context.Background(), "sq-proj", "projectqueries", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	rows := out.(map[string]any)["queries"].([]bqSavedQuery)
	var got []string
	for _, r := range rows {
		got = append(got, r.Name+"/"+r.Product)
	}
	if want := []string{"Accounts/AlloyDB", "Invoices/Cloud SQL", "Orders/Bigtable", "Singers/Spanner"}; !slices.Equal(got, want) {
		t.Errorf("the Saved queries page lists %v; want %v", got, want)
	}
	if ps := out.(map[string]any)["products"].([]string); !slices.Equal(ps, []string{"Spanner", "Bigtable", "Cloud SQL", "AlloyDB"}) {
		t.Errorf("the page's product filter offers %v", ps)
	}
	// The page's listing, which the console's search reads.
	l, err := page.List(context.Background(), "sq-proj")
	if err != nil || len(l.Items) != 4 || l.Items[1].Name != "Invoices" || l.Items[1].Fields["Product"] != "Cloud SQL" || l.Items[1].Fields["Region"] != "Default" {
		t.Errorf("List = %+v, %v", l, err)
	}
	// A delete names its product.
	body, _ := json.Marshal(map[string]string{"id": ids["AlloyDB"], "product": "Cloud SQL"})
	if _, err := page.StudioCall(context.Background(), "sq-proj", "deletequery", body); err == nil {
		t.Error("AlloyDB's query was deleted as Cloud SQL's")
	}
	body, _ = json.Marshal(map[string]string{"id": ids["AlloyDB"], "product": "AlloyDB"})
	if _, err := page.StudioCall(context.Background(), "sq-proj", "deletequery", body); err != nil {
		t.Fatalf("deleting AlloyDB's query from the page: %v", err)
	}
	if l, _ := page.List(context.Background(), "sq-proj"); len(l.Items) != 3 {
		t.Errorf("after the delete the page lists %d queries; want 3", len(l.Items))
	}
	if l, _ := page.List(context.Background(), "other-proj"); len(l.Items) != 4 {
		t.Errorf("another project's page lists %d queries; want its 4", len(l.Items))
	}
	if _, err := page.StudioCall(context.Background(), "", "projectqueries", json.RawMessage(`{}`)); err == nil {
		t.Error("projectqueries without a project succeeded")
	}
	if _, err := page.StudioCall(context.Background(), "sq-proj", "nosuch", json.RawMessage(`{}`)); err == nil {
		t.Error("an unknown call succeeded")
	}
	// Without a state directory there is nowhere to keep them.
	if _, err := (savedQueriesProvider{}).StudioCall(context.Background(), "sq-proj", "projectqueries", json.RawMessage(`{}`)); err == nil {
		t.Error("projectqueries without a state directory succeeded")
	}
}

// TestSavedQueriesOutliveARestart (#2347): the record is in the instance's
// state directory, so a provider built again over the same directory, as
// `up` builds the console after a stop, lists the same queries.
func TestSavedQueriesOutliveARestart(t *testing.T) {
	dir := t.TempDir()
	sp := spannerProvider{endpoint: "127.0.0.1:1", stateDir: dir}
	raw, _ := json.Marshal(map[string]any{"name": "Kept", "sql": "SELECT 1", "region": "us-east1"})
	if _, err := sp.StudioCall(context.Background(), "sq-proj", "savequery", raw); err != nil {
		t.Fatal(err)
	}
	bt := bigtableInstancesProvider{endpoint: "127.0.0.1:1", savedQueries: filepath.Join(dir, databaseSavedQueriesFile)}
	raw, _ = json.Marshal(map[string]any{"instance": "i", "name": "Kept too", "sql": "SELECT _key FROM t"})
	if _, err := bt.StudioCall(context.Background(), "sq-proj", "savequery", raw); err != nil {
		t.Fatal(err)
	}
	// A new process: new providers, the same directory.
	l, err := (savedQueriesProvider{dir: dir}).List(context.Background(), "sq-proj")
	if err != nil || len(l.Items) != 2 || l.Items[0].Name != "Kept" || l.Items[0].Fields["Region"] != "us-east1" || l.Items[1].Fields["Product"] != "Bigtable" {
		t.Errorf("after a restart the page lists %+v, %v", l, err)
	}
}

// TestSavedQueriesMigrateFromPerStudioRecords (#2347): an instance that
// kept a record per Studio (#1858, #2208, #2342) has them moved into the
// project's record, each marked with its Studio, on first read, and the old
// records removed; a query already moved is not moved twice.
func TestSavedQueriesMigrateFromPerStudioRecords(t *testing.T) {
	dir := t.TempDir()
	write := func(file string, qs []bqSavedQuery) {
		b, _ := json.Marshal(qs)
		if err := os.WriteFile(filepath.Join(dir, file), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(bigtableSavedQueriesFile, []bqSavedQuery{{ID: "b1", Project: "p", Name: "Old orders", Region: "us-east1", Query: "SELECT _key FROM orders", Version: 3}})
	write(cloudSQLSavedQueriesFile, []bqSavedQuery{{ID: "c1", Project: "p", Name: "Old invoices", Query: "SELECT 1", Version: 1}})
	write(alloyDBSavedQueriesFile, []bqSavedQuery{{ID: "a1", Project: "p", Name: "Old accounts", Query: "SELECT 2", Version: 1}})
	write(spannerSavedQueriesFile, []bqSavedQuery{{ID: "s1", Project: "p", Name: "Old singers", Query: "SELECT 3", Version: 2}})
	// s1 was moved before; its copy in the old record is not moved again.
	write(databaseSavedQueriesFile, []bqSavedQuery{{ID: "s1", Project: "p", Product: "Spanner", Name: "Old singers", Query: "SELECT 3", Version: 2}})

	l, err := (savedQueriesProvider{dir: dir}).List(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range l.Items {
		got = append(got, it.Name+"/"+it.Fields["Product"])
	}
	if want := []string{"Old accounts/AlloyDB", "Old invoices/Cloud SQL", "Old orders/Bigtable", "Old singers/Spanner"}; !slices.Equal(got, want) {
		t.Errorf("after the move the page lists %v; want %v", got, want)
	}
	for _, f := range []string{bigtableSavedQueriesFile, cloudSQLSavedQueriesFile, alloyDBSavedQueriesFile, spannerSavedQueriesFile} {
		if _, err := os.Stat(filepath.Join(dir, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the old record %s is still there (%v)", f, err)
		}
	}
	bt, _ := databaseSavedStore(dir, "Bigtable")
	qs, err := bt.list("p")
	if err != nil || len(qs) != 1 || qs[0].Version != 3 || qs[0].Region != "us-east1" {
		t.Errorf("Bigtable Studio's moved query = %+v, %v; want its version and region kept", qs, err)
	}
	// It saves a new version in place.
	if q, err := bt.save("p", bqSavedQuery{ID: "b1", Name: "Old orders", Query: "SELECT _key FROM orders LIMIT 1"}, time.Now()); err != nil || q.Version != 4 {
		t.Errorf("a new version of the moved query = %+v, %v", q, err)
	}
	// A broken old record is reported, not dropped.
	if err := os.WriteFile(filepath.Join(dir, cloudSQLSavedQueriesFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := bt.list("p"); err == nil {
		t.Error("a malformed old record was read as empty")
	}
}
