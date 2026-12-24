//go:build compat

package compat

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	lineage "cloud.google.com/go/datacatalog/lineage/apiv1"
	lpb "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"
	configmanagement "cloud.google.com/go/datacatalog/lineage/configmanagement/apiv1"
	cmpb "cloud.google.com/go/datacatalog/lineage/configmanagement/apiv1/configmanagementpb"
	b1pb "cloud.google.com/go/dataform/apiv1beta1/dataformpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/google/uuid"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// EnvDataLineage points at the local Data Lineage API (#2783), gRPC and
// JSON on one port.
const EnvDataLineage = "CLOUDBURROW_TEST_DATALINEAGE"

// dataLineageClients are the official Lineage and Config Management
// clients over gRPC and over REST, pointed at the local endpoint.
func dataLineageClients(t *testing.T, h *Harness) (map[string]*lineage.Client, map[string]*configmanagement.Client) {
	t.Helper()
	addr := h.Endpoint(EnvDataLineage)
	ctx := h.Context()
	grpcOpts := []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	restOpts := []option.ClientOption{option.WithEndpoint("http://" + addr), instanceREST()}
	lg, err := lineage.NewClient(ctx, grpcOpts...)
	if err != nil {
		t.Fatal(err)
	}
	lr, err := lineage.NewRESTClient(ctx, restOpts...)
	if err != nil {
		t.Fatal(err)
	}
	cg, err := configmanagement.NewClient(ctx, grpcOpts...)
	if err != nil {
		t.Fatal(err)
	}
	cr, err := configmanagement.NewRESTClient(ctx, restOpts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lg.Close(); _ = lr.Close(); _ = cg.Close(); _ = cr.Close() })
	return map[string]*lineage.Client{"grpc": lg, "rest": lr}, map[string]*configmanagement.Client{"grpc": cg, "rest": cr}
}

// lineageCode is err's code: a gRPC status, or the REST error's
// status name.
func lineageCode(err error) codes.Code { return quotaCode(err) }

func openLineageEvent(t *testing.T, eventType, when, job, run string, inputs, outputs []string) *structpb.Struct {
	t.Helper()
	ds := func(names []string) []any {
		out := []any{}
		for _, n := range names {
			ns, name, _ := strings.Cut(n, ":")
			out = append(out, map[string]any{"namespace": ns, "name": name})
		}
		return out
	}
	s, err := structpb.NewStruct(map[string]any{"eventType": eventType, "eventTime": when, "producer": "https://example.com/compat",
		"schemaURL": "https://openlineage.io/spec/2-0-2/OpenLineage.json#/$defs/RunEvent",
		"job":       map[string]any{"namespace": "compat", "name": job}, "run": map[string]any{"runId": run},
		"inputs": ds(inputs), "outputs": ds(outputs)})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// covers: google.cloud.datacatalog.lineage.v1.Lineage/CreateProcess, google.cloud.datacatalog.lineage.v1.Lineage/GetProcess, google.cloud.datacatalog.lineage.v1.Lineage/ListProcesses, google.cloud.datacatalog.lineage.v1.Lineage/UpdateProcess, google.cloud.datacatalog.lineage.v1.Lineage/DeleteProcess, google.cloud.datacatalog.lineage.v1.Lineage/CreateRun, google.cloud.datacatalog.lineage.v1.Lineage/GetRun, google.cloud.datacatalog.lineage.v1.Lineage/ListRuns, google.cloud.datacatalog.lineage.v1.Lineage/UpdateRun, google.cloud.datacatalog.lineage.v1.Lineage/DeleteRun, google.cloud.datacatalog.lineage.v1.Lineage/CreateLineageEvent, google.cloud.datacatalog.lineage.v1.Lineage/GetLineageEvent, google.cloud.datacatalog.lineage.v1.Lineage/ListLineageEvents, google.cloud.datacatalog.lineage.v1.Lineage/DeleteLineageEvent, google.cloud.datacatalog.lineage.v1.Lineage/SearchLinks, google.cloud.datacatalog.lineage.v1.Lineage/BatchSearchLinkProcesses
//
// TestDataLineageResources2783 (#2783): processes, runs and lineage
// events through the official clients, gRPC and REST: names by the
// project's number, list orders, whole-message updates with allow_missing,
// request_id retries, the documented limits, deletions as done operations
// that take the children, and the links the events make.
func TestDataLineageResources2783(t *testing.T) {
	h := New(t)
	clients, _ := dataLineageClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	sfx := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	for _, tr := range []string{"grpc", "rest"} {
		c := clients[tr]
		parent := fmt.Sprintf("projects/%s/locations/us", h.Project())
		p, err := c.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: &lpb.Process{
			Name: parent + "/processes/p-" + tr + sfx, DisplayName: "compat process",
			Attributes: map[string]*structpb.Value{"owner": structpb.NewStringValue("compat")},
			Origin:     &lpb.Origin{SourceType: lpb.Origin_CUSTOM, Name: "compat"}}})
		if err != nil {
			t.Fatalf("%s CreateProcess: %v", tr, err)
		}
		if !strings.HasPrefix(p.GetName(), "projects/") || strings.HasPrefix(p.GetName(), "projects/"+h.Project()+"/") {
			t.Errorf("%s: process named %s, want the project's number", tr, p.GetName())
		}
		t.Cleanup(func() {
			_, _ = c.DeleteProcess(context.Background(), &lpb.DeleteProcessRequest{Name: p.GetName(), AllowMissing: true})
		})
		if _, err := c.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: &lpb.Process{Name: parent + "/processes/p-" + tr + sfx}}); lineageCode(err) != codes.AlreadyExists {
			t.Errorf("%s duplicate CreateProcess: %v", tr, err)
		}
		if _, err := c.CreateProcess(ctx, &lpb.CreateProcessRequest{Parent: parent, Process: &lpb.Process{DisplayName: strings.Repeat("x", 201)}}); lineageCode(err) != codes.InvalidArgument {
			t.Errorf("%s 201-character display name: %v", tr, err)
		}
		if got, err := c.GetProcess(ctx, &lpb.GetProcessRequest{Name: parent + "/processes/p-" + tr + sfx}); err != nil || !proto.Equal(got, p) {
			t.Errorf("%s GetProcess by the project ID = %v, %v", tr, got, err)
		}
		// UpdateProcess replaces the whole message; allow_missing inserts.
		up, err := c.UpdateProcess(ctx, &lpb.UpdateProcessRequest{Process: &lpb.Process{Name: p.GetName(), DisplayName: "renamed"}})
		if err != nil || up.GetDisplayName() != "renamed" || len(up.GetAttributes()) != 0 {
			t.Errorf("%s UpdateProcess = %v, %v", tr, up, err)
		}
		ins, err := c.UpdateProcess(ctx, &lpb.UpdateProcessRequest{Process: &lpb.Process{Name: parent + "/processes/ins-" + tr + sfx}, AllowMissing: true})
		if err != nil {
			t.Fatalf("%s UpdateProcess allow_missing: %v", tr, err)
		}
		t.Cleanup(func() {
			_, _ = c.DeleteProcess(context.Background(), &lpb.DeleteProcessRequest{Name: ins.GetName(), AllowMissing: true})
		})
		// Newest first.
		it := c.ListProcesses(ctx, &lpb.ListProcessesRequest{Parent: parent, PageSize: 1})
		first, err := it.Next()
		if err != nil || first.GetName() != ins.GetName() {
			t.Errorf("%s ListProcesses first = %v, %v; want %s", tr, first.GetName(), err, ins.GetName())
		}

		// Runs: start_time and state are required; latest start first.
		if _, err := c.CreateRun(ctx, &lpb.CreateRunRequest{Parent: p.GetName(), Run: &lpb.Run{State: lpb.Run_STARTED}}); lineageCode(err) != codes.InvalidArgument {
			t.Errorf("%s CreateRun without start_time: %v", tr, err)
		}
		t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
		var runs []*lpb.Run
		for i, hr := range []int{1, 3, 2} {
			r, err := c.CreateRun(ctx, &lpb.CreateRunRequest{Parent: p.GetName(), RequestId: uuid.NewString(), Run: &lpb.Run{
				DisplayName: fmt.Sprint("run ", i), StartTime: timestamppb.New(t0.Add(time.Duration(hr) * time.Hour)), State: lpb.Run_STARTED}})
			if err != nil {
				t.Fatalf("%s CreateRun: %v", tr, err)
			}
			runs = append(runs, r)
		}
		var order []string
		rit := c.ListRuns(ctx, &lpb.ListRunsRequest{Parent: p.GetName()})
		for {
			r, err := rit.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatalf("%s ListRuns: %v", tr, err)
			}
			order = append(order, r.GetDisplayName())
		}
		if strings.Join(order, ",") != "run 1,run 2,run 0" {
			t.Errorf("%s ListRuns order %v", tr, order)
		}
		run := runs[0]
		run.State, run.EndTime = lpb.Run_COMPLETED, timestamppb.New(run.GetStartTime().AsTime().Add(time.Minute))
		if got, err := c.UpdateRun(ctx, &lpb.UpdateRunRequest{Run: run}); err != nil || got.GetState() != lpb.Run_COMPLETED {
			t.Errorf("%s UpdateRun = %v, %v", tr, got, err)
		}
		if got, err := c.GetRun(ctx, &lpb.GetRunRequest{Name: run.GetName()}); err != nil || got.GetState() != lpb.Run_COMPLETED {
			t.Errorf("%s GetRun = %v, %v", tr, got, err)
		}

		// Lineage events: at most 100 links; request_id retries answer
		// the first.
		src, tgt := "custom:compat-src-"+tr+sfx, "custom:compat-tgt-"+tr+sfx
		link := &lpb.EventLink{Source: &lpb.EntityReference{FullyQualifiedName: src}, Target: &lpb.EntityReference{FullyQualifiedName: tgt}}
		var many []*lpb.EventLink
		for range 101 {
			many = append(many, link)
		}
		if _, err := c.CreateLineageEvent(ctx, &lpb.CreateLineageEventRequest{Parent: run.GetName(), LineageEvent: &lpb.LineageEvent{
			StartTime: timestamppb.New(t0), Links: many}}); lineageCode(err) != codes.InvalidArgument {
			t.Errorf("%s 101 links: %v", tr, err)
		}
		rid := uuid.NewString()
		ev, err := c.CreateLineageEvent(ctx, &lpb.CreateLineageEventRequest{Parent: run.GetName(), RequestId: rid, LineageEvent: &lpb.LineageEvent{
			StartTime: timestamppb.New(t0), EndTime: timestamppb.New(t0.Add(time.Minute)), Links: []*lpb.EventLink{link}}})
		if err != nil {
			t.Fatalf("%s CreateLineageEvent: %v", tr, err)
		}
		if again, err := c.CreateLineageEvent(ctx, &lpb.CreateLineageEventRequest{Parent: run.GetName(), RequestId: rid, LineageEvent: &lpb.LineageEvent{
			StartTime: timestamppb.New(t0), Links: []*lpb.EventLink{link}}}); err != nil || again.GetName() != ev.GetName() {
			t.Errorf("%s retried CreateLineageEvent = %v, %v; want %s", tr, again.GetName(), err, ev.GetName())
		}
		if got, err := c.GetLineageEvent(ctx, &lpb.GetLineageEventRequest{Name: ev.GetName()}); err != nil || len(got.GetLinks()) != 1 {
			t.Errorf("%s GetLineageEvent = %v, %v", tr, got, err)
		}
		eit := c.ListLineageEvents(ctx, &lpb.ListLineageEventsRequest{Parent: run.GetName()})
		if e, err := eit.Next(); err != nil || e.GetName() != ev.GetName() {
			t.Errorf("%s ListLineageEvents = %v, %v", tr, e.GetName(), err)
		}

		// The event's link, from either end; its process.
		lit := c.SearchLinks(ctx, &lpb.SearchLinksRequest{Parent: parent, Criteria: &lpb.SearchLinksRequest_Target{Target: &lpb.EntityReference{FullyQualifiedName: tgt}}})
		l, err := lit.Next()
		if err != nil || l.GetSource().GetFullyQualifiedName() != src {
			t.Fatalf("%s SearchLinks by target = %v, %v", tr, l, err)
		}
		if _, err := c.SearchLinks(ctx, &lpb.SearchLinksRequest{Parent: parent}).Next(); lineageCode(err) != codes.InvalidArgument {
			t.Errorf("%s SearchLinks without source or target: %v", tr, err)
		}
		pit := c.BatchSearchLinkProcesses(ctx, &lpb.BatchSearchLinkProcessesRequest{Parent: parent, Links: []string{l.GetName()}})
		pl, err := pit.Next()
		if err != nil || pl.GetProcess() != p.GetName() || len(pl.GetLinks()) != 1 || pl.GetLinks()[0].GetLink() != l.GetName() {
			t.Errorf("%s BatchSearchLinkProcesses = %v, %v", tr, pl, err)
		}

		// DeleteLineageEvent, then the runs and the process, each a done
		// operation; a deleted process's runs go with it.
		if err := c.DeleteLineageEvent(ctx, &lpb.DeleteLineageEventRequest{Name: ev.GetName()}); err != nil {
			t.Errorf("%s DeleteLineageEvent: %v", tr, err)
		}
		if err := c.DeleteLineageEvent(ctx, &lpb.DeleteLineageEventRequest{Name: ev.GetName()}); lineageCode(err) != codes.NotFound {
			t.Errorf("%s second DeleteLineageEvent: %v", tr, err)
		}
		dop, err := c.DeleteRun(ctx, &lpb.DeleteRunRequest{Name: runs[1].GetName()})
		if err != nil {
			t.Fatalf("%s DeleteRun: %v", tr, err)
		}
		if err := dop.Wait(ctx); err != nil {
			t.Errorf("%s DeleteRun wait: %v", tr, err)
		}
		pop, err := c.DeleteProcess(ctx, &lpb.DeleteProcessRequest{Name: p.GetName()})
		if err != nil {
			t.Fatalf("%s DeleteProcess: %v", tr, err)
		}
		if err := pop.Wait(ctx); err != nil {
			t.Errorf("%s DeleteProcess wait: %v", tr, err)
		}
		if md, err := pop.Metadata(); err != nil || md.GetOperationType() != lpb.OperationMetadata_DELETE || md.GetResource() != p.GetName() {
			t.Errorf("%s DeleteProcess metadata = %v, %v", tr, md, err)
		}
		if _, err := c.GetRun(ctx, &lpb.GetRunRequest{Name: runs[2].GetName()}); lineageCode(err) != codes.NotFound {
			t.Errorf("%s a deleted process's run: %v", tr, err)
		}
	}
}

// covers: google.cloud.datacatalog.lineage.v1.Lineage/ProcessOpenLineageRunEvent, google.cloud.datacatalog.lineage.v1.Lineage/SearchLineageStreaming
//
// TestDataLineageOpenLineage2783 (#2783): ProcessOpenLineageRunEvent
// makes the process, run and lineage events the OpenLineage mapping
// documents (a process per job, a run per runId, links from inputs to
// outputs, BigQuery names converted to bigquery:{name}); a DatasetEvent is
// refused; SearchLineageStreaming walks the links by depth over gRPC and
// the REST client's JSON stream, with the full process only when the
// field mask asks for links.processes.process; and the deletion operations
// through the Operations mixin.
func TestDataLineageOpenLineage2783(t *testing.T) {
	h := New(t)
	clients, _ := dataLineageClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	sfx := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	parent := fmt.Sprintf("projects/%s/locations/us", h.Project())
	c := clients["grpc"]
	a, b, d := "bigquery:"+h.Project()+".ol_"+sfx+".a", "bigquery:"+h.Project()+".ol_"+sfx+".b", "bigquery:"+h.Project()+".ol_"+sfx+".c"
	bq := func(fqn string) string { return "bigquery:" + strings.TrimPrefix(fqn, "bigquery:") }
	start, err := clients["rest"].ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: parent, RequestId: uuid.NewString(),
		OpenLineage: openLineageEvent(t, "START", "2026-12-16T10:00:00Z", "job-ab-"+sfx, "run-1", nil, nil)})
	if err != nil {
		t.Fatalf("ProcessOpenLineageRunEvent START: %v", err)
	}
	if len(start.GetLineageEvents()) != 0 {
		t.Errorf("START made events %v", start.GetLineageEvents())
	}
	done, err := c.ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: parent,
		OpenLineage: openLineageEvent(t, "COMPLETE", "2026-12-16T10:05:00Z", "job-ab-"+sfx, "run-1", []string{bq(a)}, []string{bq(b)})})
	if err != nil {
		t.Fatalf("ProcessOpenLineageRunEvent COMPLETE: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DeleteProcess(context.Background(), &lpb.DeleteProcessRequest{Name: done.GetProcess(), AllowMissing: true})
	})
	if done.GetProcess() != start.GetProcess() || done.GetRun() != start.GetRun() || len(done.GetLineageEvents()) != 1 {
		t.Fatalf("COMPLETE = %v; START = %v", done, start)
	}
	if p, err := c.GetProcess(ctx, &lpb.GetProcessRequest{Name: done.GetProcess()}); err != nil || p.GetDisplayName() != "compat:job-ab-"+sfx {
		t.Errorf("the job's process = %v, %v", p, err)
	}
	if r, err := c.GetRun(ctx, &lpb.GetRunRequest{Name: done.GetRun()}); err != nil || r.GetState() != lpb.Run_COMPLETED || r.GetDisplayName() != "run-1" {
		t.Errorf("the run = %v, %v", r, err)
	}
	second, err := c.ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: parent,
		OpenLineage: openLineageEvent(t, "COMPLETE", "2026-12-16T10:10:00Z", "job-bc-"+sfx, "run-2", []string{bq(b)}, []string{bq(d)})})
	if err != nil {
		t.Fatalf("second job: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DeleteProcess(context.Background(), &lpb.DeleteProcessRequest{Name: second.GetProcess(), AllowMissing: true})
	})
	ds, _ := structpb.NewStruct(map[string]any{"eventTime": "2026-12-16T10:00:00Z", "dataset": map[string]any{"namespace": "bigquery", "name": "x.y.z"}})
	if _, err := c.ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: parent, OpenLineage: ds}); lineageCode(err) != codes.InvalidArgument {
		t.Errorf("a DatasetEvent: %v", err)
	}

	// Downstream from a: a -> b at depth 1, b -> c at depth 2, one message
	// a level, on both transports.
	req := &lpb.SearchLineageStreamingRequest{Parent: parent, Locations: []string{"us"}, Direction: lpb.SearchLineageStreamingRequest_DOWNSTREAM,
		RootCriteria: &lpb.SearchLineageStreamingRequest_RootCriteria{Criteria: &lpb.SearchLineageStreamingRequest_RootCriteria_Entities{
			Entities: &lpb.MultipleEntityReference{Entities: []*lpb.EntityReference{{FullyQualifiedName: a}}}}},
		Limits: &lpb.SearchLineageStreamingRequest_SearchLimits{MaxProcessPerLink: 1}}
	for _, tr := range []string{"grpc", "rest"} {
		for _, full := range []bool{false, true} {
			sctx := ctx
			var opts []gax.CallOption
			if full {
				sctx = metadata.AppendToOutgoingContext(ctx, "x-goog-fieldmask", "links.depth,links.target,links.processes.process")
			}
			st, err := clients[tr].SearchLineageStreaming(sctx, req, opts...)
			if err != nil {
				t.Fatalf("%s SearchLineageStreaming: %v", tr, err)
			}
			var depths []string
			var process *lpb.Process
			for {
				m, err := st.Recv()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("%s SearchLineageStreaming Recv: %v", tr, err)
				}
				for _, l := range m.GetLinks() {
					depths = append(depths, fmt.Sprint(l.GetDepth(), " ", l.GetTarget().GetFullyQualifiedName()))
					if l.GetDepth() == 1 && len(l.GetProcesses()) > 0 {
						process = l.GetProcesses()[0].GetProcess()
					}
				}
			}
			if strings.Join(depths, ",") != fmt.Sprintf("1 %s,2 %s", b, d) {
				t.Errorf("%s (mask %v) links %v", tr, full, depths)
			}
			if process.GetName() != done.GetProcess() || (process.GetDisplayName() != "") != full {
				t.Errorf("%s (mask %v) process %v", tr, full, process)
			}
		}
	}
	if st, err := c.SearchLineageStreaming(ctx, &lpb.SearchLineageStreamingRequest{Parent: parent, Locations: []string{"us"},
		RootCriteria: req.RootCriteria}); err == nil {
		if _, err := st.Recv(); lineageCode(err) != codes.InvalidArgument {
			t.Errorf("SearchLineageStreaming without direction: %v", err)
		}
	}

	// The deletion's operation, through the Operations mixin.
	op, err := c.DeleteProcess(ctx, &lpb.DeleteProcessRequest{Name: second.GetProcess()})
	if err != nil {
		t.Fatalf("DeleteProcess: %v", err)
	}
	for _, tr := range []string{"grpc", "rest"} {
		got, err := clients[tr].GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: op.Name()})
		if err != nil || !got.GetDone() {
			t.Errorf("%s GetOperation = %v, %v", tr, got, err)
		}
		if err := clients[tr].CancelOperation(ctx, &longrunningpb.CancelOperationRequest{Name: op.Name()}); err != nil {
			t.Errorf("%s CancelOperation of a done operation: %v", tr, err)
		}
	}
	found := false
	oit := clients["rest"].ListOperations(ctx, &longrunningpb.ListOperationsRequest{Name: op.Name()[:strings.Index(op.Name(), "/operations/")]})
	for {
		o, err := oit.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListOperations: %v", err)
		}
		found = found || o.GetName() == op.Name()
	}
	if !found {
		t.Errorf("ListOperations does not list %s", op.Name())
	}
	if err := c.DeleteOperation(ctx, &longrunningpb.DeleteOperationRequest{Name: op.Name()}); err != nil {
		t.Errorf("DeleteOperation: %v", err)
	}
	if _, err := c.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: op.Name()}); lineageCode(err) != codes.NotFound {
		t.Errorf("GetOperation after DeleteOperation: %v", err)
	}
}

// covers: google.cloud.datacatalog.lineage.configmanagement.v1.ConfigManagementService/GetConfig, google.cloud.datacatalog.lineage.configmanagement.v1.ConfigManagementService/UpdateConfig
//
// TestDataLineageConfig2783 (#2783): a project's config, by the project's
// number, its etag guarding updates.
func TestDataLineageConfig2783(t *testing.T) {
	h := New(t)
	_, clients := dataLineageClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	name := fmt.Sprintf("projects/%s/locations/global/config", h.Project())
	for _, tr := range []string{"grpc", "rest"} {
		c := clients[tr]
		cur, err := c.GetConfig(ctx, &cmpb.GetConfigRequest{Name: name})
		if err != nil || cur.GetEtag() == "" {
			t.Fatalf("%s GetConfig = %v, %v", tr, cur, err)
		}
		up, err := c.UpdateConfig(ctx, &cmpb.UpdateConfigRequest{Config: &cmpb.Config{Name: name, Etag: cur.GetEtag(),
			Ingestion: &cmpb.Config_Ingestion{Rules: []*cmpb.Config_Ingestion_IngestionRule{{
				IntegrationSelector: &cmpb.Config_Ingestion_IngestionRule_IntegrationSelector{Integration: cmpb.Config_Ingestion_IngestionRule_IntegrationSelector_DATAPROC},
				LineageEnablement:   &cmpb.Config_Ingestion_IngestionRule_LineageEnablement{Enabled: proto.Bool(tr == "rest")}}}}}})
		if err != nil || up.GetEtag() == cur.GetEtag() {
			t.Fatalf("%s UpdateConfig = %v, %v", tr, up, err)
		}
		if _, err := c.UpdateConfig(ctx, &cmpb.UpdateConfigRequest{Config: &cmpb.Config{Name: name, Etag: cur.GetEtag()}}); lineageCode(err) != codes.Aborted {
			t.Errorf("%s UpdateConfig with a stale etag: %v", tr, err)
		}
		if got, err := c.GetConfig(ctx, &cmpb.GetConfigRequest{Name: name}); err != nil || got.GetEtag() != up.GetEtag() ||
			got.GetIngestion().GetRules()[0].GetLineageEnablement().GetEnabled() != (tr == "rest") {
			t.Errorf("%s GetConfig after the update = %v, %v", tr, got, err)
		}
	}
}

// TestDataformEmitsOpenLineage2783 (#2783): a Dataform invocation whose
// project has lineage.enabled sends its actions' OpenLineage events to the
// Data Lineage API, as Google's runner does: the table's link from its
// dependency is found by SearchLinks, under a process in namespace
// dataform whose run COMPLETED; an invocation with lineage DISABLED sends
// none.
func TestDataformEmitsOpenLineage2783(t *testing.T) {
	h := New(t)
	lc, _ := dataLineageClients(t, h)
	clients := dataformBetaClients(t, h)
	bqc, project := dataformBigQuery(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	t.Cleanup(cancel)
	c := clients["grpc"]
	sfx := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	dataset := "dlin_" + sfx
	t.Cleanup(func() { _ = bqc.Dataset(dataset).DeleteWithContents(context.Background()) })
	if err := bqc.Dataset(dataset).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create the dataset: %v", err)
	}
	repo, err := c.CreateRepository(ctx, &b1pb.CreateRepositoryRequest{Parent: fmt.Sprintf("projects/%s/locations/us-central1", project),
		RepositoryId: "lin" + sfx, Repository: &b1pb.Repository{}})
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	t.Cleanup(func() {
		_ = c.DeleteRepository(context.Background(), &b1pb.DeleteRepositoryRequest{Name: repo.GetName(), Force: true})
	})
	ws, err := c.CreateWorkspace(ctx, &b1pb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "dev", Workspace: &b1pb.Workspace{}})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	write := func(path, body string) {
		t.Helper()
		if _, err := c.WriteFile(ctx, &b1pb.WriteFileRequest{Workspace: ws.GetName(), Path: path, Contents: []byte(body)}); err != nil {
			t.Fatalf("WriteFile %s: %v", path, err)
		}
	}
	write("workflow_settings.yaml", fmt.Sprintf("defaultProject: %s\ndefaultLocation: US\ndefaultDataset: %s\ndataformCoreVersion: 3.1.6\nlineage:\n  enabled: true\n", project, dataset))
	write("definitions/src.sqlx", "config { type: \"table\" }\nselect 1 as n\n")
	write("definitions/out.sqlx", "config { type: \"table\" }\nselect n from ${ref(\"src\")}\n")
	comp, err := c.CreateCompilationResult(ctx, &b1pb.CreateCompilationResultRequest{Parent: repo.GetName(),
		CompilationResult: &b1pb.CompilationResult{Source: &b1pb.CompilationResult_Workspace{Workspace: ws.GetName()}}})
	if err != nil || len(comp.GetCompilationErrors()) > 0 {
		t.Fatalf("CreateCompilationResult = %v, %v", comp, err)
	}
	invoke := func(mode *b1pb.InvocationConfig_LineageEmissionMode) {
		t.Helper()
		wi := &b1pb.WorkflowInvocation{CompilationSource: &b1pb.WorkflowInvocation_CompilationResult{CompilationResult: comp.GetName()}}
		if mode != nil {
			wi.InvocationConfig = &b1pb.InvocationConfig{LineageEmissionMode: mode}
		}
		inv, err := c.CreateWorkflowInvocation(ctx, &b1pb.CreateWorkflowInvocationRequest{Parent: repo.GetName(), WorkflowInvocation: wi})
		if err != nil {
			t.Fatalf("CreateWorkflowInvocation: %v", err)
		}
		for {
			got, err := c.GetWorkflowInvocation(ctx, &b1pb.GetWorkflowInvocationRequest{Name: inv.GetName()})
			if err != nil {
				t.Fatalf("GetWorkflowInvocation: %v", err)
			}
			if got.GetState() == b1pb.WorkflowInvocation_SUCCEEDED {
				return
			}
			if got.GetState() != b1pb.WorkflowInvocation_RUNNING {
				t.Fatalf("invocation %v", got.GetState())
			}
			time.Sleep(time.Second)
		}
	}
	parent := fmt.Sprintf("projects/%s/locations/us", project)
	out := fmt.Sprintf("bigquery:%s.%s.out", project, dataset)
	links := func() []*lpb.Link {
		t.Helper()
		var all []*lpb.Link
		it := lc["rest"].SearchLinks(ctx, &lpb.SearchLinksRequest{Parent: parent, Criteria: &lpb.SearchLinksRequest_Target{Target: &lpb.EntityReference{FullyQualifiedName: out}}})
		for {
			l, err := it.Next()
			if err == iterator.Done {
				return all
			}
			if err != nil {
				t.Fatalf("SearchLinks: %v", err)
			}
			all = append(all, l)
		}
	}
	invoke(b1pb.InvocationConfig_DISABLED.Enum())
	if got := links(); len(got) != 0 {
		t.Fatalf("lineage DISABLED recorded %v", got)
	}
	invoke(nil)
	got := links()
	if len(got) != 1 || got[0].GetSource().GetFullyQualifiedName() != fmt.Sprintf("bigquery:%s.%s.src", project, dataset) {
		t.Fatalf("links to %s: %v", out, got)
	}
	pl, err := lc["grpc"].BatchSearchLinkProcesses(ctx, &lpb.BatchSearchLinkProcessesRequest{Parent: parent, Links: []string{got[0].GetName()}}).Next()
	if err != nil {
		t.Fatalf("BatchSearchLinkProcesses: %v", err)
	}
	t.Cleanup(func() {
		_, _ = lc["grpc"].DeleteProcess(context.Background(), &lpb.DeleteProcessRequest{Name: pl.GetProcess(), AllowMissing: true})
	})
	p, err := lc["grpc"].GetProcess(ctx, &lpb.GetProcessRequest{Name: pl.GetProcess()})
	if err != nil || !strings.HasPrefix(p.GetDisplayName(), "dataform:") || !strings.HasSuffix(p.GetDisplayName(), "."+dataset+".out") {
		t.Errorf("the action's process = %v, %v", p, err)
	}
	r, err := lc["grpc"].ListRuns(ctx, &lpb.ListRunsRequest{Parent: pl.GetProcess()}).Next()
	if err != nil || r.GetState() != lpb.Run_COMPLETED || r.GetEndTime() == nil {
		t.Errorf("the action's run = %v, %v", r, err)
	}
}
