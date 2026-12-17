package main

import (
	"context"
	"strings"
	"testing"

	lpb "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/datalineage"
)

// The table page's Lineage tab (#2783): its Graph joins the entities
// through their processes, three levels each way, and its List is
// Google's simplified table-level list view.
func TestBigQueryTableLineageTab2783(t *testing.T) {
	ctx := context.Background()
	api, err := datalineage.NewServer("", datalineage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if s := lineageSections(ctx, api, "proj-p", "US", "bigquery:proj-p.d.mid"); s[0].Unavailable == "" || s[0].Group != "Lineage" || s[1].Label != "List" {
		t.Fatalf("no lineage: %+v", s)
	}
	for i, pair := range [][2]string{{"src", "mid"}, {"mid", "out"}, {"out", "far1"}, {"far1", "far2"}, {"far2", "far3"}} {
		ev, _ := structpb.NewStruct(map[string]any{"eventType": "COMPLETE", "eventTime": "2026-12-16T10:0" + string(rune('0'+i)) + ":00Z",
			"job": map[string]any{"namespace": "dataform", "name": "job-" + pair[1]}, "run": map[string]any{"runId": "r"},
			"inputs": []any{map[string]any{"namespace": "bigquery", "name": "proj-p.d." + pair[0]}}, "outputs": []any{map[string]any{"namespace": "bigquery", "name": "proj-p.d." + pair[1]}}})
		if _, err := api.ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: "projects/proj-p/locations/us", OpenLineage: ev}); err != nil {
			t.Fatal(err)
		}
	}
	s := lineageSections(ctx, api, "proj-p", "US", "bigquery:proj-p.d.mid")
	graph, list := s[0], s[1]
	if graph.Unavailable != "" || graph.JobGraph == nil {
		t.Fatalf("graph %+v", graph)
	}
	names := map[string]string{}
	for _, st := range graph.JobGraph.Steps {
		names[st.Name] = st.Kind
		if st.Kind == "Process" && (len(st.Inputs) != 1 || st.State != "COMPLETED") {
			t.Errorf("process step %+v", st)
		}
	}
	for _, want := range []string{"d.src", "d.mid", "d.out", "d.far1", "d.far2", "dataform:job-mid", "dataform:job-far2"} {
		if names[want] == "" {
			t.Errorf("graph has no %s: %v", want, names)
		}
	}
	if names["d.far3"] != "" {
		t.Errorf("the graph goes past three levels: %v", names)
	}
	var rows []string
	for _, r := range list.Listing.Items {
		rows = append(rows, r.Name+" "+r.Fields["Direction"]+" "+r.Fields["Depth"]+" "+r.Fields["System"]+" "+r.Fields["Project"])
	}
	if got := strings.Join(rows, ","); got != "d.src Upstream 1 BigQuery proj-p,d.out Downstream 1 BigQuery proj-p,d.far1 Downstream 2 BigQuery proj-p,d.far2 Downstream 3 BigQuery proj-p" {
		t.Errorf("list %s", got)
	}
	if strings.Join(list.Listing.Columns, ",") != "System,Project,FQN,Direction,Depth" || list.Listing.NameColumn != "Entity" {
		t.Errorf("columns %v", list.Listing.Columns)
	}
	if s := lineageSections(ctx, nil, "proj-p", "US", "bigquery:proj-p.d.mid"); s[0].Unavailable == "" {
		t.Error("no API: no explanation")
	}
}

// TestLineageSectionsAreOneLineageTab3095: the table's Graph and List are
// views inside one Lineage tab, as in Google's console (#3095), whether the
// Data Lineage API is served or not and whether the table has lineage.
func TestLineageSectionsAreOneLineageTab3095(t *testing.T) {
	ctx := context.Background()
	api, err := datalineage.NewServer("", datalineage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string][]console.Section{
		"no API":     lineageSections(ctx, nil, "proj-p", "US", "bigquery:proj-p.d.t"),
		"no lineage": lineageSections(ctx, api, "proj-p", "US", "bigquery:proj-p.d.t"),
	} {
		if len(s) != 2 || s[0].Label != "Graph" || s[1].Label != "List" {
			t.Errorf("%s: sections %+v; want Graph then List", name, s)
			continue
		}
		for _, sec := range s {
			if sec.Group != "Lineage" {
				t.Errorf("%s: %s is in group %q, so it would be a tab of its own; want Lineage", name, sec.Label, sec.Group)
			}
		}
	}
}
