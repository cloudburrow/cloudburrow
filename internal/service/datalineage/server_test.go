package datalineage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lpb "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"
	cmpb "cloud.google.com/go/datacatalog/lineage/configmanagement/apiv1/configmanagementpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type numbers map[string]string

func (n numbers) Number(ref string) (string, bool) {
	if v, ok := n[ref]; ok {
		return v, true
	}
	for _, v := range n {
		if v == ref {
			return v, true
		}
	}
	return "", false
}

var t0 = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

func newServer(t *testing.T, state string) *Server {
	t.Helper()
	s, err := NewServer(state, Options{Now: func() time.Time { return t0 }, Projects: numbers{"proj-a": "111", "proj-b": "222"}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func code(err error) codes.Code { return status.Code(err) }

func TestResourcesAreNamedByProjectNumberAndListedInDocumentedOrder(t *testing.T) {
	s := newServer(t, "")
	ctx := context.Background()
	parent := "projects/proj-a/locations/us"
	var names []string
	for i := range 3 {
		p, err := s.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: &lpb.Process{
			Name: fmt.Sprintf("%s/processes/p%d", parent, i), DisplayName: "My process: 1&2."}})
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("projects/111/locations/us/processes/p%d", i); p.GetName() != want {
			t.Fatalf("name %q, want %q", p.GetName(), want)
		}
		names = append(names, p.GetName())
	}
	// By the number or the ID.
	if _, err := s.GetProcess(ctx, &lpb.GetProcessRequest{Name: parent + "/processes/p1"}); err != nil {
		t.Fatal(err)
	}
	// Newest first, two a page.
	l, err := s.ListProcesses(ctx, &lpb.ListProcessesRequest{Parent: "projects/111/locations/us", PageSize: 2})
	if err != nil || len(l.GetProcesses()) != 2 || l.GetProcesses()[0].GetName() != names[2] || l.GetNextPageToken() == "" {
		t.Fatalf("first page %v, %v", l, err)
	}
	l2, err := s.ListProcesses(ctx, &lpb.ListProcessesRequest{Parent: parent, PageSize: 2, PageToken: l.GetNextPageToken()})
	if err != nil || len(l2.GetProcesses()) != 1 || l2.GetProcesses()[0].GetName() != names[0] || l2.GetNextPageToken() != "" {
		t.Fatalf("second page %v, %v", l2, err)
	}
	// Runs by start time, latest first.
	for i, h := range []int{2, 5, 3} {
		_, err := s.CreateRun(ctx, &lpb.CreateRunRequest{Parent: names[0], Run: &lpb.Run{Name: fmt.Sprintf("%s/runs/r%d", names[0], i),
			StartTime: timestamppb.New(t0.Add(time.Duration(h) * time.Hour)), State: lpb.Run_COMPLETED}})
		if err != nil {
			t.Fatal(err)
		}
	}
	runs, err := s.ListRuns(ctx, &lpb.ListRunsRequest{Parent: names[0]})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range runs.GetRuns() {
		got = append(got, r.GetName()[strings.LastIndex(r.GetName(), "/")+1:])
	}
	if strings.Join(got, ",") != "r1,r2,r0" {
		t.Fatalf("runs in order %v", got)
	}
}

func TestDocumentedLimitsAndValidation(t *testing.T) {
	s := newServer(t, "")
	ctx := context.Background()
	parent := "projects/proj-a/locations/us"
	attrs := map[string]*structpb.Value{}
	for i := range 101 {
		attrs[fmt.Sprint(i)] = structpb.NewStringValue("v")
	}
	long := strings.Repeat("a", 201)
	for name, p := range map[string]*lpb.Process{
		"long ID":             {Name: parent + "/processes/" + long},
		"bad ID":              {Name: parent + "/processes/a/b"},
		"other parent":        {Name: "projects/proj-a/locations/eu/processes/x"},
		"long display name":   {DisplayName: long},
		"display name symbol": {DisplayName: "a/b"},
		"101 attributes":      {Attributes: attrs},
		"origin elsewhere":    {Origin: &lpb.Origin{SourceType: lpb.Origin_BIGQUERY, Name: "projects/other/locations/us"}},
	} {
		if _, err := s.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: p}); code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want INVALID_ARGUMENT", name, err)
		}
	}
	// A non-CUSTOM origin in the process's project and location.
	if _, err := s.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: &lpb.Process{
		Origin: &lpb.Origin{SourceType: lpb.Origin_BIGQUERY, Name: parent}}}); err != nil {
		t.Errorf("origin in the project: %v", err)
	}
	if _, err := s.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: "projects/nope-proj/locations/us", Process: &lpb.Process{}}); code(err) != codes.NotFound {
		t.Errorf("unknown project: %v", err)
	}
	if _, err := s.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: &lpb.Process{}, RequestId: strings.Repeat("x", 37)}); code(err) != codes.InvalidArgument {
		t.Errorf("long request ID: %v", err)
	}
	p, err := s.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: &lpb.Process{Name: parent + "/processes/dup"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: &lpb.Process{Name: parent + "/processes/dup"}}); code(err) != codes.AlreadyExists {
		t.Errorf("duplicate: %v", err)
	}
	for name, r := range map[string]*lpb.Run{
		"no start":       {State: lpb.Run_STARTED},
		"no state":       {StartTime: timestamppb.New(t0)},
		"end before":     {StartTime: timestamppb.New(t0), EndTime: timestamppb.New(t0.Add(-time.Second)), State: lpb.Run_COMPLETED},
		"state not enum": {StartTime: timestamppb.New(t0), State: 9},
	} {
		if _, err := s.CreateRun(ctx, &lpb.CreateRunRequest{Parent: p.GetName(), Run: r}); code(err) != codes.InvalidArgument {
			t.Errorf("run %s: %v, want INVALID_ARGUMENT", name, err)
		}
	}
	r, err := s.CreateRun(ctx, &lpb.CreateRunRequest{Parent: p.GetName(), Run: &lpb.Run{StartTime: timestamppb.New(t0), State: lpb.Run_STARTED}})
	if err != nil {
		t.Fatal(err)
	}
	ent := func(fqn string, fields ...string) *lpb.EntityReference {
		return &lpb.EntityReference{FullyQualifiedName: fqn, Field: fields}
	}
	var many []*lpb.EventLink
	for i := range 101 {
		many = append(many, &lpb.EventLink{Source: ent(fmt.Sprintf("custom:s%d", i)), Target: ent("custom:t")})
	}
	deep := make([]string, 21)
	for i := range deep {
		deep[i] = "f"
	}
	for name, e := range map[string]*lpb.LineageEvent{
		"no start":    {Links: []*lpb.EventLink{{Source: ent("custom:a"), Target: ent("custom:b")}}},
		"101 links":   {StartTime: timestamppb.New(t0), Links: many},
		"no fqn":      {StartTime: timestamppb.New(t0), Links: []*lpb.EventLink{{Source: ent(""), Target: ent("custom:b")}}},
		"no target":   {StartTime: timestamppb.New(t0), Links: []*lpb.EventLink{{Source: ent("custom:a")}}},
		"long fqn":    {StartTime: timestamppb.New(t0), Links: []*lpb.EventLink{{Source: ent("custom:" + strings.Repeat("a", 4000)), Target: ent("custom:b")}}},
		"21 levels":   {StartTime: timestamppb.New(t0), Links: []*lpb.EventLink{{Source: ent("custom:a", deep...), Target: ent("custom:b")}}},
		"long field":  {StartTime: timestamppb.New(t0), Links: []*lpb.EventLink{{Source: ent("custom:a", strings.Repeat("f", 501)), Target: ent("custom:b")}}},
		"end earlier": {StartTime: timestamppb.New(t0), EndTime: timestamppb.New(t0.Add(-time.Minute))},
	} {
		if _, err := s.CreateLineageEvent(ctx, &lpb.CreateLineageEventRequest{Parent: r.GetName(), LineageEvent: e}); code(err) != codes.InvalidArgument {
			t.Errorf("event %s: %v, want INVALID_ARGUMENT", name, err)
		}
	}
	// Page sizes over 100 are cut to 100; a negative one is refused.
	if _, err := s.ListProcesses(ctx, &lpb.ListProcessesRequest{Parent: parent, PageSize: 1000}); err != nil {
		t.Errorf("page size 1000: %v", err)
	}
	if _, err := s.ListProcesses(ctx, &lpb.ListProcessesRequest{Parent: parent, PageSize: -1}); code(err) != codes.InvalidArgument {
		t.Errorf("negative page size: %v", err)
	}
	if _, err := s.ListProcesses(ctx, &lpb.ListProcessesRequest{Parent: parent, PageToken: "garbage"}); code(err) != codes.InvalidArgument {
		t.Errorf("bad page token: %v", err)
	}
}

func TestRequestIDsMakeCreatesIdempotent(t *testing.T) {
	s := newServer(t, "")
	ctx := context.Background()
	parent := "projects/proj-a/locations/us"
	a, err := s.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: &lpb.Process{}, RequestId: "11111111-1111-4111-8111-111111111111"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: &lpb.Process{}, RequestId: "11111111-1111-4111-8111-111111111111"})
	if err != nil || b.GetName() != a.GetName() {
		t.Fatalf("retry made %v (%v), want %s", b.GetName(), err, a.GetName())
	}
	l, _ := s.ListProcesses(ctx, &lpb.ListProcessesRequest{Parent: parent})
	if len(l.GetProcesses()) != 1 {
		t.Fatalf("%d processes after a retry", len(l.GetProcesses()))
	}
}

func TestUpdatesReplaceTheWholeMessageAndAllowMissingInserts(t *testing.T) {
	s := newServer(t, "")
	ctx := context.Background()
	name := "projects/proj-a/locations/us/processes/up"
	if _, err := s.UpdateProcess(ctx, &lpb.UpdateProcessRequest{Process: &lpb.Process{Name: name}}); code(err) != codes.NotFound {
		t.Fatalf("missing: %v", err)
	}
	p, err := s.UpdateProcess(ctx, &lpb.UpdateProcessRequest{Process: &lpb.Process{Name: name, DisplayName: "one",
		Attributes: map[string]*structpb.Value{"k": structpb.NewStringValue("v")}}, AllowMissing: true})
	if err != nil || p.GetName() != "projects/111/locations/us/processes/up" {
		t.Fatalf("insert: %v, %v", p, err)
	}
	p, err = s.UpdateProcess(ctx, &lpb.UpdateProcessRequest{Process: &lpb.Process{Name: name, DisplayName: "two"}})
	if err != nil || p.GetDisplayName() != "two" || len(p.GetAttributes()) != 0 {
		t.Fatalf("whole-message update: %v, %v", p, err)
	}
	r, err := s.UpdateRun(ctx, &lpb.UpdateRunRequest{Run: &lpb.Run{Name: name + "/runs/r", StartTime: timestamppb.New(t0), State: lpb.Run_STARTED}, AllowMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	r.State = lpb.Run_COMPLETED
	r.EndTime = timestamppb.New(t0.Add(time.Minute))
	if got, err := s.UpdateRun(ctx, &lpb.UpdateRunRequest{Run: r}); err != nil || got.GetState() != lpb.Run_COMPLETED {
		t.Fatalf("UpdateRun: %v, %v", got, err)
	}
}

func olEvent(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func dataset(ns, name string) map[string]any { return map[string]any{"namespace": ns, "name": name} }

func TestOpenLineageRunEventsMakeProcessesRunsAndLinks(t *testing.T) {
	s := newServer(t, "")
	ctx := context.Background()
	parent := "projects/proj-a/locations/us"
	ev := func(typ, when string, inputs, outputs []any) map[string]any {
		return map[string]any{"eventType": typ, "eventTime": when, "producer": "test", "schemaURL": "https://openlineage.io/spec/2-0-2/OpenLineage.json#/$defs/RunEvent",
			"job": map[string]any{"namespace": "dataform", "name": "proj-a.us.repo.ds.out",
				"facets": map[string]any{"gcp_bq_pipelines_job": map[string]any{"actionType": "TABLE"}}},
			"run":    map[string]any{"runId": "run-1", "facets": map[string]any{"environment-properties": map[string]any{"environment-properties": map[string]any{"origin.sourcetype": "CUSTOM", "origin.name": "mine", "other": "x"}}}},
			"inputs": inputs, "outputs": outputs}
	}
	start, err := s.ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: parent,
		OpenLineage: olEvent(t, ev("START", "2026-12-16T10:00:00Z", []any{}, []any{}))})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(start.GetProcess(), "projects/111/locations/us/processes/") || len(start.GetLineageEvents()) != 0 {
		t.Fatalf("START: %v", start)
	}
	done, err := s.ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: parent,
		OpenLineage: olEvent(t, ev("COMPLETE", "2026-12-16T10:05:00Z",
			[]any{dataset("bigquery", "proj-a.ds.in1"), dataset("bigquery", "proj-a.ds.in2"), dataset("hive://h:1", "db.t")},
			[]any{dataset("bigquery", "proj-a.ds.out")}))})
	if err != nil {
		t.Fatal(err)
	}
	if done.GetProcess() != start.GetProcess() || done.GetRun() != start.GetRun() || len(done.GetLineageEvents()) != 1 {
		t.Fatalf("COMPLETE: %v (START %v)", done, start)
	}
	p, _ := s.GetProcess(ctx, &lpb.GetProcessRequest{Name: done.GetProcess()})
	if p.GetDisplayName() != "dataform:proj-a.us.repo.ds.out" || len(p.GetAttributes()) != 0 || p.GetOrigin().GetName() != "mine" {
		t.Errorf("process %v", p)
	}
	r, _ := s.GetRun(ctx, &lpb.GetRunRequest{Name: done.GetRun()})
	if r.GetDisplayName() != "run-1" || r.GetState() != lpb.Run_COMPLETED || !r.GetStartTime().AsTime().Equal(t0) ||
		!r.GetEndTime().AsTime().Equal(t0.Add(5*time.Minute)) {
		t.Errorf("run %v", r)
	}
	env := r.GetAttributes()["environment-properties"].GetStructValue().AsMap()
	if env["origin.name"] != "mine" || env["other"] != nil {
		t.Errorf("stored run facets %v", r.GetAttributes())
	}
	e, _ := s.GetLineageEvent(ctx, &lpb.GetLineageEventRequest{Name: done.GetLineageEvents()[0]})
	if len(e.GetLinks()) != 2 || e.GetLinks()[0].GetTarget().GetFullyQualifiedName() != "bigquery:proj-a.ds.out" {
		t.Fatalf("event links %v (the hive input is not supported)", e.GetLinks())
	}
	// SearchLinks from either end, then the processes of the links.
	links, err := s.SearchLinks(ctx, &lpb.SearchLinksRequest{Parent: "projects/proj-b/locations/us",
		Criteria: &lpb.SearchLinksRequest_Target{Target: &lpb.EntityReference{FullyQualifiedName: "bigquery:proj-a.ds.out"}}})
	if err != nil || len(links.GetLinks()) != 2 {
		t.Fatalf("SearchLinks by target from another project: %v, %v", links, err)
	}
	l := links.GetLinks()[0]
	if !strings.HasPrefix(l.GetName(), "projects/111/locations/us/links/") || !l.GetStartTime().AsTime().Equal(t0.Add(5*time.Minute)) {
		t.Errorf("link %v", l)
	}
	src, _ := s.SearchLinks(ctx, &lpb.SearchLinksRequest{Parent: parent, PageSize: 1,
		Criteria: &lpb.SearchLinksRequest_Sources{Sources: &lpb.MultipleEntityReference{Entities: []*lpb.EntityReference{{FullyQualifiedName: "bigquery:proj-a.ds.in1"}}}}})
	if len(src.GetLinks()) != 1 || src.GetNextPageToken() != "" {
		t.Errorf("SearchLinks by sources: %v", src)
	}
	if other, _ := s.SearchLinks(ctx, &lpb.SearchLinksRequest{Parent: "projects/proj-a/locations/eu",
		Criteria: &lpb.SearchLinksRequest_Target{Target: &lpb.EntityReference{FullyQualifiedName: "bigquery:proj-a.ds.out"}}}); len(other.GetLinks()) != 0 {
		t.Errorf("links found in another location: %v", other)
	}
	bp, err := s.BatchSearchLinkProcesses(ctx, &lpb.BatchSearchLinkProcessesRequest{Parent: parent, Links: []string{links.GetLinks()[0].GetName(), links.GetLinks()[1].GetName()}})
	if err != nil || len(bp.GetProcessLinks()) != 1 || bp.GetProcessLinks()[0].GetProcess() != done.GetProcess() || len(bp.GetProcessLinks()[0].GetLinks()) != 2 {
		t.Fatalf("BatchSearchLinkProcesses: %v, %v", bp, err)
	}
	var tooMany []string
	for range 101 {
		tooMany = append(tooMany, links.GetLinks()[0].GetName())
	}
	if _, err := s.BatchSearchLinkProcesses(ctx, &lpb.BatchSearchLinkProcessesRequest{Parent: parent, Links: tooMany}); code(err) != codes.InvalidArgument {
		t.Errorf("101 links: %v", err)
	}
	if _, err := s.SearchLinks(ctx, &lpb.SearchLinksRequest{Parent: parent}); code(err) != codes.InvalidArgument {
		t.Errorf("SearchLinks without criteria: %v", err)
	}
	if _, err := s.SearchLinks(ctx, &lpb.SearchLinksRequest{Parent: parent, Criteria: &lpb.SearchLinksRequest_Sources{Sources: &lpb.MultipleEntityReference{
		Entities: []*lpb.EntityReference{{FullyQualifiedName: "custom:a"}, {FullyQualifiedName: "custom:b"}}}}}); code(err) != codes.InvalidArgument {
		t.Errorf("sources of two FQNs: %v", err)
	}
	// A retried request ID answers the same.
	again, err := s.ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: parent, RequestId: "r1",
		OpenLineage: olEvent(t, ev("FAIL", "2026-12-16T11:00:00Z", nil, nil))})
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: parent, RequestId: "r1",
		OpenLineage: olEvent(t, ev("COMPLETE", "2026-12-16T12:00:00Z", nil, nil))})
	if err != nil || !proto.Equal(again, replay) {
		t.Errorf("replay %v, %v; want %v", replay, err, again)
	}
	if r, _ := s.GetRun(ctx, &lpb.GetRunRequest{Name: done.GetRun()}); r.GetState() != lpb.Run_FAILED {
		t.Errorf("a replayed request changed the run: %v", r.GetState())
	}
}

func TestOpenLineageRefusals(t *testing.T) {
	s := newServer(t, "")
	ctx := context.Background()
	base := func() map[string]any {
		return map[string]any{"eventType": "START", "eventTime": "2026-12-16T10:00:00Z",
			"job": map[string]any{"namespace": "n", "name": "j"}, "run": map[string]any{"runId": "r"}}
	}
	for name, mut := range map[string]func(map[string]any){
		"dataset event": func(m map[string]any) {
			delete(m, "run")
			delete(m, "job")
			m["dataset"] = map[string]any{"namespace": "n", "name": "d"}
		},
		"job event":     func(m map[string]any) { delete(m, "run") },
		"no runId":      func(m map[string]any) { m["run"] = map[string]any{} },
		"no job name":   func(m map[string]any) { m["job"] = map[string]any{"namespace": "n"} },
		"no eventTime":  func(m map[string]any) { delete(m, "eventTime") },
		"bad eventTime": func(m map[string]any) { m["eventTime"] = "yesterday" },
		"bad eventType": func(m map[string]any) { m["eventType"] = "DONE" },
		"long FQN":      func(m map[string]any) { m["outputs"] = []any{dataset("custom", strings.Repeat("x", 4000))} },
		"1001 links": func(m map[string]any) {
			var in, out []any
			for i := range 11 {
				in = append(in, dataset("custom", fmt.Sprint("i", i)))
			}
			for i := range 91 {
				out = append(out, dataset("custom", fmt.Sprint("o", i)))
			}
			m["inputs"], m["outputs"] = in, out
		},
	} {
		m := base()
		mut(m)
		if _, err := s.ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: "projects/proj-a/locations/us", OpenLineage: olEvent(t, m)}); code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want INVALID_ARGUMENT", name, err)
		}
	}
}

func TestOpenLineageGroupsLinksIntoEventsOfAHundred(t *testing.T) {
	s := newServer(t, "")
	var in []any
	for i := range 250 {
		in = append(in, dataset("custom", fmt.Sprint("in", i)))
	}
	resp, err := s.ProcessOpenLineageRunEvent(context.Background(), &lpb.ProcessOpenLineageRunEventRequest{Parent: "projects/proj-a/locations/us",
		OpenLineage: olEvent(t, map[string]any{"eventType": "COMPLETE", "eventTime": "2026-12-16T10:00:00Z",
			"job": map[string]any{"namespace": "n", "name": "j"}, "run": map[string]any{"runId": "r"},
			"inputs": in, "outputs": []any{dataset("custom", "out")}})})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetLineageEvents()) != 3 {
		t.Fatalf("%d events for 250 links, want 3", len(resp.GetLineageEvents()))
	}
}

func TestOpenLineageFQNMapping(t *testing.T) {
	for _, c := range []struct{ ns, name, want string }{
		{"bigquery", "p.d.t", "bigquery:p.d.t"},
		{"custom", "anything", "custom:anything"},
		{"gs://bucket", "dir/file.csv", "gcs:bucket.`dir/file.csv`"},
		{"gs://bucket", "", "gcs:bucket"},
		{"s3a://b", "k", "s3:b.k"},
		{"file", "/tmp/x", "filesystem:localhost./tmp/x"},
		{"pubsub", "topic:p:t", "pubsub:topic:p.t"},
		{"pubsub", "subscription:p:s", "pubsub:subscription:p.s"},
		{"postgres://h:5432", "db.s.t", "postgresql:`h:5432`.db.s.t"},
		{"kafka://broker:9092", "topic", "kafka:`broker:9092`.topic"},
		{"abfss://c@svc.dfs.core.windows.net", "p", "abs:svc.c.p"},
		{"dataproc_metastore", "dataproc_metastore:p.l.i", "dataproc_metastore:p.l.i"},
	} {
		if got, ok := openLineageFQN(c.ns, c.name); !ok || got != c.want {
			t.Errorf("%s %s = %q, %v; want %q", c.ns, c.name, got, ok, c.want)
		}
	}
	for _, ns := range []string{"hive://h:1", "sqlserver://h:1", "spanner://p:i", "unknown"} {
		if got, ok := openLineageFQN(ns, "a.b"); ok {
			t.Errorf("%s converted to %q; it is not supported", ns, got)
		}
	}
}

func TestColumnLineageNeedsTransformations(t *testing.T) {
	out := map[string]any{"namespace": "bigquery", "name": "p.d.out", "facets": map[string]any{"columnLineage": map[string]any{"fields": map[string]any{
		"a": map[string]any{"inputFields": []any{map[string]any{"namespace": "bigquery", "name": "p.d.in", "field": "x",
			"transformations": []any{map[string]any{"type": "DIRECT", "subtype": "IDENTITY"}}}}},
		"b": map[string]any{"inputFields": []any{map[string]any{"namespace": "bigquery", "name": "p.d.in", "field": "y"}}},
		"c": map[string]any{"inputFields": []any{map[string]any{"namespace": "bigquery", "name": "p.d.in", "field": "z",
			"transformations": []any{map[string]any{"type": "INDIRECT", "subtype": "FILTER"}}}}},
	}}}}
	ins, _ := datasets([]any{dataset("bigquery", "p.d.in")})
	outs, _ := datasets([]any{out})
	links, err := openLineageLinks(ins, outs)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 3 {
		t.Fatalf("%d links, want the table link and two column links: %v", len(links), links)
	}
	if links[1].GetTarget().GetField()[0] != "a" || links[1].GetDependencyInfo().GetDependencyType() != lpb.DependencyType_EXACT_COPY ||
		links[2].GetTarget().GetField()[0] != "c" || links[2].GetDependencyInfo().GetDependencyType() != lpb.DependencyType_OTHER {
		t.Errorf("column links %v", links[1:])
	}
}

// chain makes a -> b -> c -> d with one process each.
func chain(t *testing.T, s *Server) {
	t.Helper()
	for i, pair := range [][2]string{{"a", "b"}, {"b", "c"}, {"c", "d"}} {
		_, err := s.ProcessOpenLineageRunEvent(context.Background(), &lpb.ProcessOpenLineageRunEventRequest{Parent: "projects/proj-a/locations/us",
			OpenLineage: olEvent(t, map[string]any{"eventType": "COMPLETE", "eventTime": t0.Add(time.Duration(i) * time.Hour).Format(time.RFC3339),
				"job": map[string]any{"namespace": "n", "name": "job-" + pair[0]}, "run": map[string]any{"runId": "r"},
				"inputs": []any{dataset("custom", pair[0])}, "outputs": []any{dataset("custom", pair[1])}})})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestSearchLineageStreamingWalksTheGraphOverJSON(t *testing.T) {
	s := newServer(t, "")
	chain(t, s)
	srv := httptest.NewServer(NewRESTHandler(s))
	defer srv.Close()
	post := func(body string, header ...string) (int, []map[string]any) {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/projects/proj-a/locations/us:searchLineageStreaming", strings.NewReader(body))
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out []map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	root := `"locations":["us"],"rootCriteria":{"entities":{"entities":[{"fullyQualifiedName":"custom:a"}]}}`
	code, msgs := post(`{` + root + `,"direction":"DOWNSTREAM"}`)
	if code != 200 || len(msgs) != 3 {
		t.Fatalf("%d, %v", code, msgs)
	}
	for i, m := range msgs {
		l := m["links"].([]any)[0].(map[string]any)
		if int(l["depth"].(float64)) != i+1 || l["location"] != "us" || l["processes"] != nil {
			t.Errorf("depth %d link %v", i+1, l)
		}
	}
	_, msgs = post(`{` + root + `,"direction":"DOWNSTREAM","limits":{"maxDepth":2,"maxProcessPerLink":1}}`)
	if len(msgs) != 2 {
		t.Fatalf("max_depth 2: %v", msgs)
	}
	p := msgs[0]["links"].([]any)[0].(map[string]any)["processes"].([]any)[0].(map[string]any)["process"].(map[string]any)
	if p["name"] == nil || p["displayName"] != nil {
		t.Errorf("a process without the field mask is its name only: %v", p)
	}
	_, msgs = post(`{`+root+`,"direction":"DOWNSTREAM","limits":{"maxProcessPerLink":1}}`, "X-Goog-FieldMask", "links.depth,links.processes.process")
	p = msgs[0]["links"].([]any)[0].(map[string]any)["processes"].([]any)[0].(map[string]any)["process"].(map[string]any)
	if p["displayName"] != "n:job-a" {
		t.Errorf("links.processes.process in the mask: %v", p)
	}
	_, msgs = post(`{"locations":["us"],"rootCriteria":{"entities":{"entities":[{"fullyQualifiedName":"custom:d"}]}},"direction":"UPSTREAM","limits":{"maxResults":2}}`)
	n := 0
	for _, m := range msgs {
		l, _ := m["links"].([]any)
		n += len(l)
	}
	if n != 2 {
		t.Errorf("max_results 2 upstream: %d links", n)
	}
	for _, body := range []string{
		`{` + root + `}`, // no direction
		`{"rootCriteria":{"entities":{"entities":[{"fullyQualifiedName":"custom:a"}]}},"direction":"UPSTREAM"}`, // no locations
		`{` + root + `,"direction":"UPSTREAM","limits":{"maxDepth":101}}`,
		`{` + root + `,"direction":"UPSTREAM","limits":{"maxResults":10001}}`,
		`{` + root + `,"direction":"UPSTREAM","limits":{"maxProcessPerLink":101}}`,
		`{` + root + `,"direction":"UPSTREAM","filters":{"timeRange":{"startTime":"2026-01-01T00:00:00Z","endTime":"2027-01-01T00:00:00Z"}}}`,
	} {
		if code, _ := post(body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
	// A time range from after the first link's end leaves it out.
	_, msgs = post(`{` + root + `,"direction":"DOWNSTREAM","filters":{"timeRange":{"startTime":"2026-12-16T10:30:00Z"}}}`)
	var depths []float64
	for _, m := range msgs {
		l, _ := m["links"].([]any)
		for _, x := range l {
			depths = append(depths, x.(map[string]any)["depth"].(float64))
		}
	}
	if len(depths) != 0 {
		t.Errorf("time range after the root's link: links at depths %v", depths)
	}
}

func TestDeletionsAreDoneOperationsAndTakeTheChildren(t *testing.T) {
	s := newServer(t, "")
	ctx := context.Background()
	chain(t, s)
	procs, _ := s.ListProcesses(ctx, &lpb.ListProcessesRequest{Parent: "projects/proj-a/locations/us"})
	victim := procs.GetProcesses()[0].GetName()
	op, err := s.DeleteProcess(ctx, &lpb.DeleteProcessRequest{Name: victim})
	if err != nil || !op.GetDone() {
		t.Fatalf("DeleteProcess: %v, %v", op, err)
	}
	md := &lpb.OperationMetadata{}
	if err := op.GetMetadata().UnmarshalTo(md); err != nil || md.GetOperationType() != lpb.OperationMetadata_DELETE || md.GetResource() != victim {
		t.Errorf("metadata %v, %v", md, err)
	}
	if got, err := (&operations{s: s}).GetOperation(ctx, nil); err == nil {
		t.Errorf("GetOperation of nothing: %v", got)
	}
	if _, err := s.ListRuns(ctx, &lpb.ListRunsRequest{Parent: victim}); code(err) != codes.NotFound {
		t.Errorf("runs of a deleted process: %v", err)
	}
	links, _ := s.SearchLinks(ctx, &lpb.SearchLinksRequest{Parent: "projects/proj-a/locations/us",
		Criteria: &lpb.SearchLinksRequest_Target{Target: &lpb.EntityReference{FullyQualifiedName: "custom:d"}}})
	if len(links.GetLinks()) != 0 {
		t.Errorf("the deleted process's link remains: %v", links)
	}
	if _, err := s.DeleteProcess(ctx, &lpb.DeleteProcessRequest{Name: victim}); code(err) != codes.NotFound {
		t.Errorf("second delete: %v", err)
	}
	if _, err := s.DeleteProcess(ctx, &lpb.DeleteProcessRequest{Name: victim, AllowMissing: true}); err != nil {
		t.Errorf("allow_missing: %v", err)
	}
}

func TestConfigEtags(t *testing.T) {
	s := newServer(t, "")
	ctx := context.Background()
	cm := s.ConfigManagement()
	c, err := cm.GetConfig(ctx, &cmpb.GetConfigRequest{Name: "projects/proj-a/locations/global/config"})
	if err != nil || c.GetName() != "projects/111/locations/global/config" || c.GetEtag() == "" || c.GetIngestion() != nil {
		t.Fatalf("default config %v, %v", c, err)
	}
	rule := &cmpb.Config_Ingestion{Rules: []*cmpb.Config_Ingestion_IngestionRule{{
		IntegrationSelector: &cmpb.Config_Ingestion_IngestionRule_IntegrationSelector{Integration: cmpb.Config_Ingestion_IngestionRule_IntegrationSelector_DATAPROC},
		LineageEnablement:   &cmpb.Config_Ingestion_IngestionRule_LineageEnablement{Enabled: proto.Bool(false)}}}}
	up, err := cm.UpdateConfig(ctx, &cmpb.UpdateConfigRequest{Config: &cmpb.Config{Name: c.GetName(), Ingestion: rule, Etag: c.GetEtag()}})
	if err != nil || up.GetEtag() == c.GetEtag() {
		t.Fatalf("update %v, %v", up, err)
	}
	if _, err := cm.UpdateConfig(ctx, &cmpb.UpdateConfigRequest{Config: &cmpb.Config{Name: c.GetName(), Etag: c.GetEtag()}}); code(err) != codes.Aborted {
		t.Errorf("stale etag: %v", err)
	}
	if _, err := cm.UpdateConfig(ctx, &cmpb.UpdateConfigRequest{Config: &cmpb.Config{Name: c.GetName()}}); err != nil {
		t.Errorf("no etag overwrites: %v", err)
	}
	if _, err := cm.GetConfig(ctx, &cmpb.GetConfigRequest{Name: "projects/proj-a/locations/us/config"}); code(err) != codes.InvalidArgument {
		t.Errorf("config outside global: %v", err)
	}
	if _, err := cm.UpdateConfig(ctx, &cmpb.UpdateConfigRequest{Config: &cmpb.Config{Name: "folders/1/locations/global/config",
		Ingestion: &cmpb.Config_Ingestion{Rules: []*cmpb.Config_Ingestion_IngestionRule{{}}}}}); code(err) != codes.InvalidArgument {
		t.Errorf("rule without a selector: %v", err)
	}
}

func TestRecordsPersistAndResetByProject(t *testing.T) {
	state := filepath.Join(t.TempDir(), "datalineage.json")
	s := newServer(t, state)
	chain(t, s)
	again := newServer(t, state)
	ctx := context.Background()
	l, err := again.ListProcesses(ctx, &lpb.ListProcessesRequest{Parent: "projects/proj-a/locations/us"})
	if err != nil || len(l.GetProcesses()) != 3 || !strings.HasSuffix(l.GetProcesses()[2].GetDisplayName(), "job-a") {
		t.Fatalf("after reload %v, %v", l, err)
	}
	if err := again.ResetProject("111"); err != nil {
		t.Fatal(err)
	}
	if l, _ := again.ListProcesses(ctx, &lpb.ListProcessesRequest{Parent: "projects/proj-a/locations/us"}); len(l.GetProcesses()) != 0 {
		t.Fatalf("after reset %v", l)
	}
}
