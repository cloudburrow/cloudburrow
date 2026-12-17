package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	lpb "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/datalineage"
)

// The BigQuery table page's Lineage tab (#2783), from the Data Lineage
// API, as Google's lineage views draw it
// (https://docs.cloud.google.com/dataplex/docs/lineage-views, read
// 2026-12-16): a Graph of the table's upstream and downstream entities,
// joined by the processes that link them, expanded three levels each way
// as Google's focused view is; choosing a process shows its details and
// runs. Its List is the simplified table-level list view: System, Project,
// Entity, FQN, Direction and Depth.

// lineageDepth is how far the tab follows links each way: "The focused
// view automatically expands up to three levels."
const lineageDepth = 3

// lineageSystems names a fully qualified name's system as the views do.
var lineageSystems = map[string]string{"bigquery": "BigQuery", "gcs": "Cloud Storage", "custom": "Custom",
	"pubsub": "Pub/Sub", "spanner": "Spanner", "bigtable": "Bigtable", "cloudsql": "Cloud SQL",
	"dataproc_metastore": "Dataproc Metastore", "kafka": "Kafka", "s3": "Amazon S3", "abs": "Azure Blob Storage",
	"filesystem": "File system", "postgresql": "PostgreSQL", "mysql": "MySQL", "hdfs": "HDFS"}

// lineageEntity splits a fully qualified name into its system, project and
// entity name.
func lineageEntity(fqn string) (system, project, entity string) {
	sys, rest, _ := strings.Cut(fqn, ":")
	system = lineageSystems[sys]
	if system == "" {
		system = sys
	}
	project, entity = "-", rest
	if sys == "bigquery" {
		if p, e, ok := strings.Cut(rest, "."); ok {
			project, entity = p, e
		}
	}
	return system, project, entity
}

type lineageEdge struct {
	link      *lpb.Link
	direction string
	depth     int
}

// lineageSections are the Lineage tab's Graph and List, for the BigQuery
// table fqn in location; api is nil when the Data Lineage API is not
// served.
func lineageSections(ctx context.Context, api *datalineage.Server, project, location, fqn string) []console.Section {
	graph := console.Section{ID: "lineage", Label: "Graph", Group: "Lineage", Kind: console.KindGraph}
	list := console.Section{ID: "lineagelist", Label: "List", Group: "Lineage"}
	if api == nil {
		msg := "The Data Lineage API is not running on this instance: it is served with BigQuery (--port-datalineage)."
		graph.Unavailable, list.Unavailable = msg, msg
		return []console.Section{graph, list}
	}
	parent := "projects/" + project + "/locations/" + strings.ToLower(location)
	var edges []lineageEdge
	seen := map[string]bool{}
	for _, dir := range []string{"Upstream", "Downstream"} {
		frontier := []string{fqn}
		visited := map[string]bool{fqn: true}
		for depth := 1; depth <= lineageDepth && len(frontier) > 0; depth++ {
			var next []string
			for _, f := range frontier {
				req := &lpb.SearchLinksRequest{Parent: parent, PageSize: 100}
				if dir == "Upstream" {
					req.Criteria = &lpb.SearchLinksRequest_Target{Target: &lpb.EntityReference{FullyQualifiedName: f}}
				} else {
					req.Criteria = &lpb.SearchLinksRequest_Source{Source: &lpb.EntityReference{FullyQualifiedName: f}}
				}
				for {
					resp, err := api.SearchLinks(ctx, req)
					if err != nil {
						msg := "cannot search the table's lineage: " + err.Error()
						graph.Unavailable, list.Unavailable = msg, msg
						return []console.Section{graph, list}
					}
					for _, l := range resp.GetLinks() {
						if !seen[l.GetName()] {
							seen[l.GetName()] = true
							edges = append(edges, lineageEdge{l, dir, depth})
						}
						other := l.GetSource().GetFullyQualifiedName()
						if dir == "Downstream" {
							other = l.GetTarget().GetFullyQualifiedName()
						}
						if !visited[other] {
							visited[other] = true
							next = append(next, other)
						}
					}
					if resp.GetNextPageToken() == "" {
						break
					}
					req.PageToken = resp.GetNextPageToken()
				}
			}
			frontier = next
		}
	}
	if len(edges) == 0 {
		msg := "No lineage recorded for this table. Lineage is recorded when a Dataform invocation with lineage enabled writes it, " +
			"or when a process reports it to the Data Lineage API (ProcessOpenLineageRunEvent or CreateLineageEvent)."
		graph.Unavailable, list.Unavailable = msg, msg
		return []console.Section{graph, list}
	}

	// The processes behind each link, 100 links a call.
	processesOf := map[string][]string{}
	for i := 0; i < len(edges); i += 100 {
		var names []string
		for _, e := range edges[i:min(i+100, len(edges))] {
			names = append(names, e.link.GetName())
		}
		req := &lpb.BatchSearchLinkProcessesRequest{Parent: parent, Links: names, PageSize: 100}
		for {
			resp, err := api.BatchSearchLinkProcesses(ctx, req)
			if err != nil {
				break
			}
			for _, pl := range resp.GetProcessLinks() {
				for _, l := range pl.GetLinks() {
					processesOf[l.GetLink()] = append(processesOf[l.GetLink()], pl.GetProcess())
				}
			}
			if resp.GetNextPageToken() == "" {
				break
			}
			req.PageToken = resp.GetNextPageToken()
		}
	}

	g := &console.JobGraph{Steps: []console.JobGraphStep{}}
	steps := map[string]*console.JobGraphStep{}
	var order []string
	step := func(id string, mk func() console.JobGraphStep) *console.JobGraphStep {
		if s, ok := steps[id]; ok {
			return s
		}
		s := mk()
		steps[id] = &s
		order = append(order, id)
		return &s
	}
	entityStep := func(f string) *console.JobGraphStep {
		return step(f, func() console.JobGraphStep {
			sys, proj, ent := lineageEntity(f)
			return console.JobGraphStep{ID: f, Name: ent, Kind: sys, Properties: []console.Property{
				{Label: "System", Value: sys}, {Label: "Project", Value: proj}, {Label: "FQN", Value: f}}}
		})
	}
	entityStep(fqn)
	type row struct {
		fqn, direction string
		depth          int
	}
	rows := map[string]row{}
	for _, e := range edges {
		src, tgt := e.link.GetSource().GetFullyQualifiedName(), e.link.GetTarget().GetFullyQualifiedName()
		entityStep(src)
		target := entityStep(tgt)
		other := src
		if e.direction == "Downstream" {
			other = tgt
		}
		if r, ok := rows[other+"/"+e.direction]; !ok || e.depth < r.depth {
			rows[other+"/"+e.direction] = row{other, e.direction, e.depth}
		}
		procs := processesOf[e.link.GetName()]
		if len(procs) == 0 {
			target.Inputs = appendOnce(target.Inputs, src)
			continue
		}
		for _, pn := range procs {
			ps := step(pn, func() console.JobGraphStep { return processStep(ctx, api, pn) })
			ps.Inputs = appendOnce(ps.Inputs, src)
			target = steps[tgt]
			target.Inputs = appendOnce(target.Inputs, pn)
		}
	}
	for _, id := range order {
		g.Steps = append(g.Steps, *steps[id])
	}
	graph.JobGraph = g

	keys := make([]string, 0, len(rows))
	for k := range rows {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := rows[keys[i]], rows[keys[j]]
		if a.direction != b.direction {
			return a.direction > b.direction // Upstream first
		}
		if a.depth != b.depth {
			return a.depth < b.depth
		}
		return a.fqn < b.fqn
	})
	listing := console.Listing{Columns: []string{"System", "Project", "FQN", "Direction", "Depth"}, NameColumn: "Entity", NameAfter: "Project",
		Noun: "lineage entities", Items: []console.Resource{}}
	for _, k := range keys {
		r := rows[k]
		sys, proj, ent := lineageEntity(r.fqn)
		listing.Items = append(listing.Items, console.Resource{Name: ent, Fields: map[string]string{
			"System": sys, "Project": proj, "FQN": r.fqn, "Direction": r.direction, "Depth": fmt.Sprint(r.depth)}})
	}
	listing.Total = len(listing.Items)
	list.Listing = listing
	return []console.Section{graph, list}
}

func appendOnce(s []string, v string) []string {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

// processStep is a process's box: its Details (name, origin, attributes)
// and its Runs, latest first, as the process panel's two tabs show them.
func processStep(ctx context.Context, api *datalineage.Server, name string) console.JobGraphStep {
	s := console.JobGraphStep{ID: name, Name: name[strings.LastIndex(name, "/")+1:], Kind: "Process"}
	p, err := api.GetProcess(ctx, &lpb.GetProcessRequest{Name: name})
	if err != nil {
		s.Properties = []console.Property{{Label: "Process", Value: name}, {Label: "Error", Value: err.Error()}}
		return s
	}
	if p.GetDisplayName() != "" {
		s.Name = p.GetDisplayName()
	}
	s.Properties = []console.Property{{Label: "Process", Value: name}, {Label: "Display name", Value: orDash(p.GetDisplayName())}}
	if o := p.GetOrigin(); o != nil {
		s.Properties = append(s.Properties, console.Property{Label: "Origin", Value: strings.TrimSpace(o.GetSourceType().String() + " " + o.GetName())})
	}
	attrs := make([]string, 0, len(p.GetAttributes()))
	for k := range p.GetAttributes() {
		attrs = append(attrs, k)
	}
	sort.Strings(attrs)
	for _, k := range attrs {
		v := p.GetAttributes()[k]
		text := v.GetStringValue()
		if text == "" {
			b, _ := v.MarshalJSON()
			text = string(b)
		}
		s.Properties = append(s.Properties, console.Property{Label: k, Value: text})
	}
	runs, err := api.ListRuns(ctx, &lpb.ListRunsRequest{Parent: name, PageSize: 10})
	if err == nil {
		for i, r := range runs.GetRuns() {
			if i == 0 {
				s.State = r.GetState().String()
			}
			when := r.GetStartTime().AsTime().UTC().Format("2006-01-02 15:04:05 UTC")
			if r.GetEndTime() != nil {
				when += " – " + r.GetEndTime().AsTime().UTC().Format("15:04:05 UTC")
			}
			s.Properties = append(s.Properties, console.Property{Label: "Run " + orDash(r.GetDisplayName()), Value: r.GetState().String() + ", " + when})
		}
	}
	return s
}
