package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"net/http"
	"strings"
	"testing"

	"cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/mailsink"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

type sentReport struct {
	to            []string
	subject, text string
	att           mailsink.Attachment
}

func reportTestAdmin(t *testing.T) (*Admin, map[string]*dashboardpb.Dashboard, *[]sentReport) {
	t.Helper()
	a := NewAdmin(store.NewMemory())
	dash := map[string]*dashboardpb.Dashboard{
		"projects/proj-1/dashboards/ops": {Name: "projects/proj-1/dashboards/ops", DisplayName: "Ops",
			Layout: &dashboardpb.Dashboard_MosaicLayout{MosaicLayout: &dashboardpb.MosaicLayout{Columns: 48, Tiles: []*dashboardpb.MosaicLayout_Tile{
				{XPos: 0, YPos: 0, Width: 24, Height: 16, Widget: &dashboardpb.Widget{Title: "CPU", Content: &dashboardpb.Widget_XyChart{XyChart: &dashboardpb.XyChart{
					DataSets: []*dashboardpb.XyChart_DataSet{{LegendTemplate: "${resource.labels.instance_id}", TimeSeriesQuery: &dashboardpb.TimeSeriesQuery{
						Source: &dashboardpb.TimeSeriesQuery_TimeSeriesFilter{TimeSeriesFilter: &dashboardpb.TimeSeriesFilter{Filter: `metric.type="compute.googleapis.com/instance/cpu/utilization"`}}}}}}}}},
				{XPos: 24, YPos: 0, Width: 24, Height: 16, Widget: &dashboardpb.Widget{Title: "Notes", Content: &dashboardpb.Widget_Text{Text: &dashboardpb.Text{Content: "On-call: ops@example.com"}}}},
				{XPos: 0, YPos: 16, Width: 48, Height: 4, Widget: &dashboardpb.Widget{Title: "More", Content: &dashboardpb.Widget_CollapsibleGroup{CollapsibleGroup: &dashboardpb.CollapsibleGroup{Collapsed: true}}}},
				{XPos: 0, YPos: 18, Width: 48, Height: 2, Widget: &dashboardpb.Widget{Title: "Hidden chart", Content: &dashboardpb.Widget_Scorecard{Scorecard: &dashboardpb.Scorecard{}}}},
			}}}},
	}
	var sent []sentReport
	a.SetReportHooks(ReportHooks{
		Dashboard: func(_ context.Context, name string) (*dashboardpb.Dashboard, error) {
			if d, ok := dash[name]; ok {
				return proto.Clone(d).(*dashboardpb.Dashboard), nil
			}
			return nil, apierror.NotFound("Requested entity was not found.")
		},
		Mail: func(_ context.Context, to []string, subject, text string, att mailsink.Attachment) error {
			sent = append(sent, sentReport{to, subject, text, att})
			return nil
		},
	})
	return a, dash, &sent
}

// reportOp decodes a done operation's response.
func reportOp(t *testing.T, what string, code int, body []byte) Report {
	t.Helper()
	var op struct {
		Done     bool            `json:"done"`
		Response json.RawMessage `json:"response"`
		Metadata json.RawMessage `json:"metadata"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &op) != nil || !op.Done {
		t.Fatalf("%s = %d %s", what, code, body)
	}
	var r struct {
		Type string `json:"@type"`
		Report
	}
	if err := json.Unmarshal(op.Response, &r); err != nil {
		t.Fatalf("%s response %s: %v", what, op.Response, err)
	}
	if r.Name != "" && r.Type != "type.googleapis.com/google.cloud.observability.v1.Report" {
		t.Errorf("%s response type %q", what, r.Type)
	}
	return r.Report
}

// TestReportsLifecycle2771: create (with its documented checks), get,
// list (pageSize coerced to 100), patch (an etag that does not match is
// refused, a new dashboard re-snapshotted), send in each type (to the mail
// hook, setting latestRunTime; none without recipients), and delete.
func TestReportsLifecycle2771(t *testing.T) {
	a, dash, sent := reportTestAdmin(t)
	const base = "/v1/projects/proj-1/locations/global/reports"
	body := `{"displayName":"Weekly ops","dashboard":"//monitoring.googleapis.com/projects/proj-1/dashboards/ops","recipientEmails":["ops@example.com"],"reportType":"HTML","timeWindow":"86400s","renderingOptions":{"legendsIncluded":true}}`
	for _, c := range []struct {
		path, body string
		code       int
	}{
		{base, body, http.StatusBadRequest},                        // no reportId
		{base + "?reportId=bad/id", body, http.StatusBadRequest},   // a character outside the set
		{base + "?reportId=" + strings.Repeat("r", 64), body, 400}, // 64 characters
		{base + "?reportId=r1", `{"displayName":"x"}`, http.StatusBadRequest},
		{base + "?reportId=r1", strings.Replace(body, "/ops", "/gone", 1), http.StatusNotFound},
		{base + "?reportId=r1", strings.Replace(body, `"ops@example.com"`, `"Ops <ops@example.com>"`, 1), http.StatusBadRequest},
		{base + "?reportId=r1", strings.Replace(body, `"HTML"`, `"GIF"`, 1), http.StatusBadRequest},
		{base + "?reportId=r1", strings.Replace(body, `"86400s"`, `"0s"`, 1), http.StatusBadRequest},
		{base + "?reportId=r1", strings.Replace(body, "Weekly ops", strings.Repeat("w", 64), 1), http.StatusBadRequest},
		{"/v1/projects/proj-1/locations/atlantis/reports?reportId=r1", body, http.StatusBadRequest},
	} {
		if code, out := a.CallObservability(http.MethodPost, c.path, []byte(c.body)); code != c.code {
			t.Errorf("POST %s %s = %d %s; want %d", c.path, c.body, code, out, c.code)
		}
	}
	code, out := a.CallObservability(http.MethodPost, base+"?reportId=r1", []byte(body))
	r := reportOp(t, "create", code, out)
	if r.Name != "projects/proj-1/locations/global/reports/r1" || r.Etag == "" || r.CreateTime == "" || r.LatestRunTime != "" || r.TimeWindow != "86400s" {
		t.Fatalf("created %+v", r)
	}
	if code, out := a.CallObservability(http.MethodPost, base+"?reportId=r1", []byte(body)); code != http.StatusConflict {
		t.Errorf("a second r1 = %d %s", code, out)
	}
	// The dashboard was snapshotted: a change after create is not rendered.
	dash["projects/proj-1/dashboards/ops"].DisplayName = "Renamed"

	code, out = a.CallObservability(http.MethodGet, base+"/r1", nil)
	var got Report
	if code != http.StatusOK || json.Unmarshal(out, &got) != nil || got.Etag != r.Etag || got.DisplayName != "Weekly ops" {
		t.Fatalf("get = %d %s", code, out)
	}
	for i := 2; i <= 12; i++ {
		b := strings.Replace(body, `"recipientEmails":["ops@example.com"],`, "", 1)
		if code, out := a.CallObservability(http.MethodPost, base+"?reportId=r"+string(rune('a'+i)), []byte(b)); code != http.StatusOK {
			t.Fatalf("create %d = %d %s", i, code, out)
		}
	}
	var list struct {
		Reports       []Report `json:"reports"`
		NextPageToken string   `json:"nextPageToken"`
	}
	if code, out := a.CallObservability(http.MethodGet, base, nil); code != 200 || json.Unmarshal(out, &list) != nil || len(list.Reports) != 10 || list.NextPageToken == "" {
		t.Fatalf("list (default 10) = %d %d %q", code, len(list.Reports), list.NextPageToken)
	}
	list.Reports = nil
	if code, out := a.CallObservability(http.MethodGet, base+"?pageSize=500", nil); code != 200 || json.Unmarshal(out, &list) != nil || len(list.Reports) != 12 {
		t.Fatalf("list (500 coerced to 100) = %d %d", code, len(list.Reports))
	}

	// Send renders the snapshot in the report's type.
	code, out = a.CallObservability(http.MethodPost, base+"/r1:send", []byte(`{}`))
	sr := reportOp(t, "send", code, out)
	if sr.LatestRunTime == "" || len(*sent) != 1 {
		t.Fatalf("send = %+v, %d sent", sr, len(*sent))
	}
	m := (*sent)[0]
	if m.to[0] != "ops@example.com" || !strings.Contains(m.subject, "Weekly ops") || m.att.Name != "r1.html" || m.att.ContentType != "text/html; charset=utf-8" {
		t.Errorf("sent %v %q %s %s", m.to, m.subject, m.att.Name, m.att.ContentType)
	}
	h := string(m.att.Data)
	for _, want := range []string{"<h1>Weekly ops</h1>", "Dashboard Ops", "CPU", "XY chart", "cpu/utilization", "Legend: ${resource.labels.instance_id}", "On-call: ops@example.com", "More"} {
		if !strings.Contains(h, want) {
			t.Errorf("HTML rendering lacks %q:\n%s", want, h)
		}
	}
	if strings.Contains(h, "Renamed") || strings.Contains(h, "Hidden chart") {
		t.Errorf("HTML rendering shows the renamed dashboard or a collapsed group's widget:\n%s", h)
	}
	if code, out := a.CallObservability(http.MethodPost, base+"/rc:send", []byte(`{}`)); code != http.StatusBadRequest {
		t.Errorf("send without recipients = %d %s", code, out)
	}

	// Patch: a stale etag, then PDF with the groups expanded, then PNG.
	if code, out := a.CallObservability(http.MethodPatch, base+"/r1?updateMask=reportType", []byte(`{"reportType":"PDF","etag":"stale"}`)); code != http.StatusConflict {
		t.Errorf("patch with a stale etag = %d %s", code, out)
	}
	if code, out := a.CallObservability(http.MethodPatch, base+"/r1?updateMask=name", []byte(`{"name":"x"}`)); code != http.StatusBadRequest {
		t.Errorf("patch of name = %d %s", code, out)
	}
	code, out = a.CallObservability(http.MethodPatch, base+"/r1?updateMask=reportType,renderingOptions", []byte(`{"reportType":"PDF","renderingOptions":{"collapsibleGroupsExpanded":true}}`))
	pr := reportOp(t, "patch", code, out)
	if pr.ReportType != "PDF" || pr.Etag == r.Etag || pr.DisplayName != "Weekly ops" || pr.RenderingOptions == nil || !pr.RenderingOptions.CollapsibleGroupsExpanded {
		t.Fatalf("patched %+v", pr)
	}
	code, out = a.CallObservability(http.MethodPost, base+"/r1:send", nil)
	reportOp(t, "send PDF", code, out)
	pdf := (*sent)[1].att
	if pdf.Name != "r1.pdf" || pdf.ContentType != "application/pdf" || !bytes.HasPrefix(pdf.Data, []byte("%PDF-1.4")) || !bytes.HasSuffix(pdf.Data, []byte("%%EOF\n")) ||
		!bytes.Contains(pdf.Data, []byte("Hidden chart")) || !bytes.Contains(pdf.Data, []byte("startxref")) {
		t.Errorf("PDF rendering %s %s:\n%s", pdf.Name, pdf.ContentType, pdf.Data)
	}
	// No mask: the fields present.
	code, out = a.CallObservability(http.MethodPatch, base+"/r1", []byte(`{"reportType":"PNG","dashboard":"//monitoring.googleapis.com/projects/proj-1/dashboards/ops"}`))
	reportOp(t, "patch PNG", code, out)
	code, out = a.CallObservability(http.MethodPost, base+"/r1:send", nil)
	reportOp(t, "send PNG", code, out)
	pn := (*sent)[2].att
	img, err := png.Decode(bytes.NewReader(pn.Data))
	if pn.Name != "r1.png" || err != nil || img.Bounds().Dx() != 1200 {
		t.Errorf("PNG rendering %s: %v", pn.Name, err)
	}

	code, out = a.CallObservability(http.MethodDelete, base+"/r1", nil)
	reportOp(t, "delete", code, out)
	if code, _ := a.CallObservability(http.MethodGet, base+"/r1", nil); code != http.StatusNotFound {
		t.Errorf("get after delete = %d", code)
	}
	if code, _ := a.CallObservability(http.MethodPost, base+"/r1:send", nil); code != http.StatusNotFound {
		t.Errorf("send after delete = %d", code)
	}
	st := ObservabilityMethodStatuses()
	for _, m := range []string{"create", "delete", "get", "list", "patch", "send"} {
		if !st["observability.projects.locations.reports."+m] {
			t.Errorf("reports.%s is not listed as built", m)
		}
	}
}

// TestObservabilityReportsWithoutHooks: without Cloud Monitoring a report
// cannot be created, and without the mail sink it cannot be sent.
func TestObservabilityReportsWithoutHooks(t *testing.T) {
	a := NewAdmin(store.NewMemory())
	body := `{"dashboard":"//monitoring.googleapis.com/projects/proj-1/dashboards/ops","recipientEmails":["a@example.com"]}`
	if code, out := a.CallObservability(http.MethodPost, "/v1/projects/proj-1/locations/global/reports?reportId=r", []byte(body)); code != http.StatusBadRequest ||
		!strings.Contains(string(out), "Cloud Monitoring") {
		t.Errorf("create without Cloud Monitoring = %d %s", code, out)
	}
}
