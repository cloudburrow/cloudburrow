package main

// Spanner Studio's saved queries (#2342), as Google's console has them
// (<https://docs.cloud.google.com/spanner/docs/create-manage-saved-queries>
// and <https://docs.cloud.google.com/spanner/docs/saved-queries>, read
// 2026-11-30): the editor's Save (the Save query dialog's name, and under
// Show advanced options a Region); the Explorer's Queries section, each
// query opening in a new editor tab, with View actions Open query, Manage
// queries and Delete query; and the Saved queries page that Manage queries
// opens, which lists "all saved queries in the project, including those
// for other Google Cloud products", to search, filter, view and delete
// ("You can't edit an existing query on the Saved queries page").
//
// "A saved query is a child of a project", kept after its instance or
// database is deleted, and "Saved queries aren't accessible through the
// API". CloudBurrow keeps them as it keeps Bigtable, Cloud SQL and AlloyDB
// Studio's: a record of the project's in the instance's state directory,
// so they last as long as the instance's state, reachable by no API.

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// spannerSavedQueriesFile is Spanner Studio's saved queries record in the
// instance directory.
const spannerSavedQueriesFile = "spanner-saved-queries.json"

// savedQueryProducts are the Studios whose saved queries the Saved queries
// page lists, each with its record in the instance directory and the
// regions its Save query dialog offers (nil: none).
var savedQueryProducts = []struct {
	product, file string
	region        func(string) bool
}{
	{"Spanner", spannerSavedQueriesFile, bigtableRegion},
	{"Bigtable", bigtableSavedQueriesFile, bigtableRegion},
	{"Cloud SQL", cloudSQLSavedQueriesFile, nil},
	{"AlloyDB", alloyDBSavedQueriesFile, nil},
}

// spannerSavedStore is product's saved queries record under dir.
func spannerSavedStore(dir, product string) (bqSavedQueryStore, bool) {
	for _, p := range savedQueryProducts {
		if p.product != product {
			continue
		}
		path := ""
		if dir != "" {
			path = filepath.Join(dir, p.file)
		}
		region := p.region
		if region == nil {
			region = func(string) bool { return false }
		}
		return bqSavedQueryStore{path: path, region: region, product: p.product}, true
	}
	return bqSavedQueryStore{}, false
}

// projectSavedQuery is a row of the Saved queries page.
type projectSavedQuery struct {
	Product string `json:"product"`
	bqSavedQuery
}

// spannerSavedCall answers the saved queries calls, which name no
// database: a saved query is the project's, not a database's. handled is
// false for any other call.
func (p spannerProvider) spannerSavedCall(project, call string, req spannerStudioRequest, now time.Time) (out any, handled bool, err error) {
	store, _ := spannerSavedStore(p.stateDir, "Spanner")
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
	case "deletequery", "deleteprojectquery":
		product := "Spanner"
		if call == "deleteprojectquery" {
			product = req.Product
		}
		s, ok := spannerSavedStore(p.stateDir, product)
		if !ok {
			return nil, true, errors.New("no saved queries of " + product)
		}
		if err := s.remove(project, req.ID); err != nil {
			return nil, true, err
		}
		return map[string]string{"deleted": req.ID}, true, nil
	case "projectqueries":
		// The Saved queries page: every Studio's, by name.
		rows := []projectSavedQuery{}
		for _, pr := range savedQueryProducts {
			s, _ := spannerSavedStore(p.stateDir, pr.product)
			all, err := s.list(project)
			if err != nil {
				return nil, true, err
			}
			for _, q := range all {
				rows = append(rows, projectSavedQuery{Product: pr.product, bqSavedQuery: q})
			}
		}
		slices.SortStableFunc(rows, func(a, b projectSavedQuery) int {
			return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		})
		products := []string{}
		for _, pr := range savedQueryProducts {
			products = append(products, pr.product)
		}
		return map[string]any{"queries": rows, "products": products}, true, nil
	}
	return nil, false, nil
}
