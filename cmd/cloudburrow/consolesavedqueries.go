package main

// The database Studios' saved queries (#2342, #2347), as Google's console
// has them (<https://docs.cloud.google.com/spanner/docs/create-manage-saved-queries>,
// <https://docs.cloud.google.com/bigtable/docs/create-manage-saved-queries>,
// <https://docs.cloud.google.com/sql/docs/postgres/create-manage-saved-queries>,
// <https://docs.cloud.google.com/alloydb/docs/create-manage-saved-queries>,
// read 2026-11-30): each Studio's editor Save, its Explorer's Queries
// section, each query opening in a new editor tab, with View actions Open
// query, Manage queries and Delete query; and the Saved queries page that
// Manage queries opens, which lists "all the saved queries in this
// project, including saved queries for other Google Cloud products", to
// search, filter, view and delete ("You can't edit an existing query on
// the Saved queries page").
//
// Who owns them: all four pages say "a saved query is a child of a
// project", viewable "from any instance or database", and all four grant
// them with the same roles of one service, Studio Query User and Studio
// Query Admin (roles/databasesconsole.studioQueryUser): they are the
// project's, not a product's. So CloudBurrow keeps one record of them
// (databaseSavedQueriesFile), each query a child of its project carrying
// the Studio it was saved in, which its Studio's Queries section lists and
// the Saved queries page filters by. "Saved queries aren't accessible
// through the API": no API reaches the record. It lasts as long as the
// instance's state, across a stop and a start, and outlives the instance
// or database a query was written for, as Google's do.
//
// BigQuery Studio's saved queries are Dataform code assets of BigQuery's
// own (consolebigquerysavedqueries.go), not this service's, and keep their
// record.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// databaseSavedQueriesFile is the project's saved queries of every
// database Studio, in the instance directory (#2347).
const databaseSavedQueriesFile = "saved-queries.json"

// spannerSavedQueriesFile is where #2342 kept Spanner Studio's, before
// the record was the project's.
const spannerSavedQueriesFile = "spanner-saved-queries.json"

// savedQueryProducts are the Studios whose saved queries the record holds,
// each with the file it kept them in before #2347 and the regions its Save
// query dialog offers (nil: none).
var savedQueryProducts = []struct {
	product, legacy string
	region          func(string) bool
}{
	{"Spanner", spannerSavedQueriesFile, bigtableRegion},
	{"Bigtable", bigtableSavedQueriesFile, bigtableRegion},
	{"Cloud SQL", cloudSQLSavedQueriesFile, nil},
	{"AlloyDB", alloyDBSavedQueriesFile, nil},
}

// databaseSavedStore is product's view of the project's saved queries
// record in dir.
func databaseSavedStore(dir, product string) (bqSavedQueryStore, bool) {
	path := ""
	if dir != "" {
		path = filepath.Join(dir, databaseSavedQueriesFile)
	}
	return savedStoreAt(path, product)
}

// savedStoreAt is product's view of the saved queries record at path.
func savedStoreAt(path, product string) (bqSavedQueryStore, bool) {
	for _, p := range savedQueryProducts {
		if p.product != product {
			continue
		}
		region := p.region
		if region == nil {
			region = func(string) bool { return false }
		}
		return bqSavedQueryStore{path: path, region: region, product: p.product, shared: true}, true
	}
	return bqSavedQueryStore{}, false
}

// migrateSavedQueries moves the queries an instance kept in a record per
// Studio (#1858, #2208, #2342) into the project's record at path, each
// marked with its Studio, and removes the old records. The caller holds
// bqSavedMu.
func migrateSavedQueries(path string) error {
	dir := filepath.Dir(path)
	var moved []string
	var all []bqSavedQuery
	read := false
	for _, p := range savedQueryProducts {
		legacy := filepath.Join(dir, p.legacy)
		if legacy == filepath.Clean(path) {
			continue // the record itself
		}
		b, err := os.ReadFile(legacy)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		var old []bqSavedQuery
		if err := json.Unmarshal(b, &old); err != nil {
			return fmt.Errorf("the saved queries record %s: %w", legacy, err)
		}
		if !read {
			if b, err := os.ReadFile(path); err == nil {
				if err := json.Unmarshal(b, &all); err != nil {
					return fmt.Errorf("the saved queries record %s: %w", path, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			read = true
		}
		for _, q := range old {
			if !slices.ContainsFunc(all, func(x bqSavedQuery) bool { return x.ID == q.ID }) {
				q.Product = p.product
				all = append(all, q)
			}
		}
		moved = append(moved, legacy)
	}
	if len(moved) == 0 {
		return nil
	}
	if err := (bqSavedQueryStore{path: path}).write(all); err != nil {
		return err
	}
	for _, m := range moved {
		if err := os.Remove(m); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// spannerSavedCall answers Spanner Studio's saved queries calls, which
// name no database: a saved query is the project's, not a database's.
// handled is false for any other call.
func (p spannerProvider) spannerSavedCall(project, call string, req spannerStudioRequest, now time.Time) (out any, handled bool, err error) {
	store, _ := databaseSavedStore(p.stateDir, "Spanner")
	switch call {
	case "savedqueries":
		all, err := store.list(project)
		if err != nil {
			return nil, true, err
		}
		// The Region list of the Save query dialog's advanced options.
		ids, labels := bigtableRegions()
		regions := make([]map[string]string, 0, len(ids))
		for _, id := range ids {
			regions = append(regions, map[string]string{"id": id, "label": labels[id]})
		}
		return map[string]any{"queries": all, "regions": regions}, true, nil
	case "savequery":
		q, err := store.save(project, bqSavedQuery{ID: req.ID, Name: req.Name, Region: req.Region, Query: req.SQL}, now)
		return q, true, err
	case "deletequery":
		if err := store.remove(project, req.ID); err != nil {
			return nil, true, err
		}
		return map[string]string{"deleted": req.ID}, true, nil
	}
	return nil, false, nil
}

// savedQueriesProvider is the Saved queries page (#2347): the project's
// saved queries of every database Studio. It is served on every instance,
// whichever services it runs, as Google's page is the project's.
type savedQueriesProvider struct {
	// dir is the instance's state directory.
	dir string
}

func (savedQueriesProvider) ID() string    { return "saved-queries" }
func (savedQueriesProvider) Title() string { return "Saved queries" }

// projectQueries are the project's saved queries of every Studio, by
// name.
func (p savedQueriesProvider) projectQueries(project string) ([]bqSavedQuery, error) {
	rows := []bqSavedQuery{}
	for _, pr := range savedQueryProducts {
		s, _ := databaseSavedStore(p.dir, pr.product)
		all, err := s.list(project)
		if err != nil {
			return nil, err
		}
		rows = append(rows, all...)
	}
	slices.SortStableFunc(rows, func(a, b bqSavedQuery) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return rows, nil
}

// List is the page's rows, which the console's search reads too.
func (p savedQueriesProvider) List(_ context.Context, project string) (console.Listing, error) {
	rows, err := p.projectQueries(project)
	if err != nil {
		return console.Listing{}, err
	}
	out := console.Listing{Columns: []string{"Product", "Region", "Last modified"}}
	for _, q := range rows {
		region := q.Region
		if region == "" {
			region = "Default"
		}
		out.Items = append(out.Items, console.Resource{Name: q.Name,
			Fields: map[string]string{"Product": q.Product, "Region": region, "Last modified": q.Updated}})
	}
	return out, nil
}

// savedQueriesRequest is a Saved queries page call's body.
type savedQueriesRequest struct {
	ID      string `json:"id"`
	Product string `json:"product"`
}

// StudioCall answers the Saved queries page: projectqueries lists every
// Studio's, deletequery deletes one of product's.
func (p savedQueriesProvider) StudioCall(_ context.Context, project, call string, body json.RawMessage) (any, error) {
	if project == "" {
		return nil, errors.New("choose a project first")
	}
	var req savedQueriesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("malformed request: %w", err)
	}
	switch call {
	case "projectqueries":
		rows, err := p.projectQueries(project)
		if err != nil {
			return nil, err
		}
		products := []string{}
		for _, pr := range savedQueryProducts {
			products = append(products, pr.product)
		}
		return map[string]any{"queries": rows, "products": products}, nil
	case "deletequery":
		s, ok := databaseSavedStore(p.dir, req.Product)
		if !ok {
			return nil, fmt.Errorf("no saved queries of %q", req.Product)
		}
		if err := s.remove(project, req.ID); err != nil {
			return nil, err
		}
		return map[string]string{"deleted": req.ID}, nil
	}
	return nil, fmt.Errorf("unknown Saved queries call %q", call)
}
