package logging

// Reports (#2771): observability.googleapis.com v1
// projects.locations.reports create, get, list, patch, delete and send, as
// google.golang.org/api v0.317.0's observability/v1 (its discovery
// document) describes them:
//
//   - a Report has name (projects/{project}/locations/{location}/reports/
//     {report}), displayName ("The maximum length is 63 characters"),
//     description, dashboard ("Required. The dashboard to render in the
//     report. Note that dashboards are snapshotted on report creation, so
//     changes to the dashboard after report creation will not be reflected
//     in the report", //monitoring.googleapis.com/projects/{p}/dashboards/
//     {d}), recipientEmails, renderingOptions (collapsibleGroupsExpanded,
//     legendsIncluded), reportType (PNG, PDF or HTML), schedulingJob (a
//     Cloud Scheduler job, cloudscheduler.googleapis.com/projects/{p}/
//     locations/{l}/jobs/{j}), timeWindow ("the time window of the report
//     data, ending at the time the report is generated. If not specified,
//     defaults to the last 7 days"), etag, createTime, updateTime,
//     latestRunTime ("When the report was last successfully run"),
//     creatorUsername and updaterUsername;
//   - create takes reportId ("Required ... The maximum length is 63
//     characters. Valid characters are a-zA-Z0-9-._~%!$&'()*+,;=@");
//     create, patch, delete and send answer a long-running operation;
//   - list's pageSize defaults to 10, "values above 100 will be coerced to
//     100";
//   - send "Sends a Report resource via email".
//
// send renders the dashboard snapshot (obsreportrender.go) in the report's
// type and mails it, attached, to every recipient through the instance's
// local mail sink (internal/mailsink, the console's Mail page): nothing
// leaves the machine.
//
// Choices Google does not document (UNVERIFIED (re-read 2026-12-13: the
// discovery document and the Go client's comments are the only reference;
// docs.cloud.google.com has no reports page)): a report's location is
// global or an observability bucket location, else INVALID_ARGUMENT; a
// dashboard that does not exist is NOT_FOUND at create, and patching the
// dashboard takes a new snapshot; a recipient that is not a bare email
// address, or more than 100 recipients, is INVALID_ARGUMENT; a
// schedulingJob that is not a Cloud Scheduler job name is INVALID_ARGUMENT,
// and the job is not run by CloudBurrow (the scheduler calls send); a
// timeWindow must be positive and at most 6 weeks, Cloud Monitoring's
// retention for a chart's range; an unspecified reportType renders PDF; a
// send with no recipients is FAILED_PRECONDITION; a stale etag is ABORTED;
// send's and patch's operations answer the Report, delete's Empty; the
// creator and updater are the caller the request names, or empty, as the
// reference allows ("This value may be empty").

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/mailsink"
	"github.com/cloudburrow/cloudburrow/internal/paging"
	"github.com/cloudburrow/cloudburrow/internal/store"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// Report is an Observability API Report resource.
type Report struct {
	Name             string            `json:"name,omitempty"`
	DisplayName      string            `json:"displayName,omitempty"`
	Description      string            `json:"description,omitempty"`
	Dashboard        string            `json:"dashboard,omitempty"`
	RecipientEmails  []string          `json:"recipientEmails,omitempty"`
	RenderingOptions *RenderingOptions `json:"renderingOptions,omitempty"`
	ReportType       string            `json:"reportType,omitempty"`
	SchedulingJob    string            `json:"schedulingJob,omitempty"`
	TimeWindow       string            `json:"timeWindow,omitempty"`
	Etag             string            `json:"etag,omitempty"`
	CreateTime       string            `json:"createTime,omitempty"`
	UpdateTime       string            `json:"updateTime,omitempty"`
	LatestRunTime    string            `json:"latestRunTime,omitempty"`
	CreatorUsername  string            `json:"creatorUsername,omitempty"`
	UpdaterUsername  string            `json:"updaterUsername,omitempty"`
}

// RenderingOptions are a report's rendering options.
type RenderingOptions struct {
	CollapsibleGroupsExpanded bool `json:"collapsibleGroupsExpanded,omitempty"`
	LegendsIncluded           bool `json:"legendsIncluded,omitempty"`
}

// The report types.
const (
	ReportTypePNG  = "PNG"
	ReportTypePDF  = "PDF"
	ReportTypeHTML = "HTML"
)

const (
	maxReportName       = 63
	maxReportRecipients = 100
	// DefaultReportWindow is a report's time window when it names none.
	DefaultReportWindow = 7 * 24 * time.Hour
	maxReportWindow     = 6 * 7 * 24 * time.Hour
	// ReportMailSource is a report email's X-CloudBurrow-Source.
	ReportMailSource = "observability"
	// ReportSender is a report email's sender.
	ReportSender = "observability-noreply@cloudburrow.localhost"
)

var (
	reportIDRe     = regexp.MustCompile(`^[a-zA-Z0-9\-._~%!$&'()*+,;=@]{1,63}$`)
	reportDashRe   = regexp.MustCompile(`^//monitoring\.googleapis\.com/(projects/[^/]+/dashboards/[^/]+)$`)
	reportSchedRe  = regexp.MustCompile(`^cloudscheduler\.googleapis\.com/projects/[^/]+/locations/[^/]+/jobs/[^/]+$`)
	reportTypeName = map[string]bool{"": true, "REPORT_TYPE_UNSPECIFIED": true, ReportTypePNG: true, ReportTypePDF: true, ReportTypeHTML: true}
)

// ReportHooks connect reports to Cloud Monitoring's dashboards and the
// local mail sink.
type ReportHooks struct {
	// Dashboard reads projects/{p}/dashboards/{d}; nil when Cloud
	// Monitoring is not served.
	Dashboard func(ctx context.Context, name string) (*dashboardpb.Dashboard, error)
	// Mail sends one message with an attached file; nil when the local
	// mail sink is not running.
	Mail func(ctx context.Context, to []string, subject, text string, att mailsink.Attachment) error
}

// SetReportHooks connects reports to the dashboards they render and the
// mail sink they are sent to.
func (a *Admin) SetReportHooks(h ReportHooks) {
	a.reportsMu.Lock()
	defer a.reportsMu.Unlock()
	a.reports = h
}

func (a *Admin) reportHooks() ReportHooks {
	a.reportsMu.Lock()
	defer a.reportsMu.Unlock()
	return a.reports
}

// reportRecord is a stored report: the resource and its dashboard's
// snapshot.
type reportRecord struct {
	Report   Report          `json:"report"`
	Snapshot json.RawMessage `json:"snapshot"`
}

func reportPrefix(project, loc string) string {
	return "observability/reports/" + hexs(project) + "/" + hexs(loc) + "/"
}

func reportName(project, loc, id string) string {
	return "projects/" + project + "/locations/" + loc + "/reports/" + id
}

// reportCaller is the account a request names, for creatorUsername and
// updaterUsername.
func reportCaller(r *http.Request) string {
	if v := r.Header.Get("X-Goog-Authenticated-User-Email"); v != "" {
		return strings.TrimPrefix(v, "accounts.google.com:")
	}
	return ""
}

// serveReports serves projects/{project}/locations/{loc}/reports[/{id}[:send]].
func (a *Admin) serveReports(w http.ResponseWriter, r *http.Request, project, loc string, rest0 []string) error {
	if project == "" {
		return apierror.InvalidArgument("parent must be projects/{project}/locations/{location}")
	}
	if err := a.checkObsLocation(loc); err != nil {
		return err
	}
	id, verb := "", ""
	if len(rest0) == 1 {
		id = rest0[0]
		if i := strings.LastIndex(id, ":"); i >= 0 {
			id, verb = id[:i], id[i+1:]
		}
		if id == "" {
			return apierror.InvalidArgument("a report ID is required")
		}
	}
	ctx := r.Context()
	switch {
	case len(rest0) == 0 && r.Method == http.MethodPost:
		return a.createReport(ctx, w, r, project, loc)
	case len(rest0) == 0 && r.Method == http.MethodGet:
		return a.listReports(w, r, project, loc)
	case len(rest0) == 1 && verb == "" && r.Method == http.MethodGet:
		a.mu.Lock()
		rec, err := a.report(project, loc, id)
		a.mu.Unlock()
		if err != nil {
			return err
		}
		return rest.WriteJSON(w, http.StatusOK, rec.Report)
	case len(rest0) == 1 && verb == "" && r.Method == http.MethodPatch:
		return a.patchReport(ctx, w, r, project, loc, id)
	case len(rest0) == 1 && verb == "" && r.Method == http.MethodDelete:
		return a.deleteReport(w, r, project, loc, id)
	case len(rest0) == 1 && verb == "send" && r.Method == http.MethodPost:
		return a.sendReport(ctx, w, project, loc, id)
	}
	return apierror.NotFound("no reports method answers %s %s", r.Method, r.URL.Path)
}

// report reads one; the caller holds a.mu.
func (a *Admin) report(project, loc, id string) (reportRecord, error) {
	raw, err := a.db.Get(reportPrefix(project, loc) + hexs(id))
	if errors.Is(err, store.ErrNotFound) {
		return reportRecord{}, apierror.NotFound("report %s does not exist", reportName(project, loc, id))
	}
	if err != nil {
		return reportRecord{}, apierror.Internal(err, "reading the report")
	}
	var rec reportRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return reportRecord{}, apierror.Internal(err, "decoding the report")
	}
	return rec, nil
}

func (a *Admin) putReport(project, loc, id string, rec reportRecord) error {
	rec.Report.Etag = reportEtag(rec.Report)
	raw, err := json.Marshal(rec)
	if err != nil {
		return apierror.Internal(err, "encoding the report")
	}
	if err := a.db.Put(reportPrefix(project, loc)+hexs(id), raw); err != nil {
		return apierror.Internal(err, "writing the report")
	}
	return nil
}

// reportEtag is a checksum of the report's other fields.
func reportEtag(r Report) string {
	r.Etag = ""
	b, _ := json.Marshal(r)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// checkReport checks a report's fields.
func checkReport(r *Report) error {
	if len([]rune(r.DisplayName)) > maxReportName {
		return apierror.InvalidArgument("displayName: the maximum length is %d characters, not %d", maxReportName, len([]rune(r.DisplayName)))
	}
	if r.Dashboard == "" {
		return apierror.InvalidArgument("dashboard is required: //monitoring.googleapis.com/projects/{project}/dashboards/{dashboard}")
	}
	if !reportDashRe.MatchString(r.Dashboard) {
		return apierror.InvalidArgument("dashboard %q is not //monitoring.googleapis.com/projects/{project}/dashboards/{dashboard}", r.Dashboard)
	}
	if len(r.RecipientEmails) > maxReportRecipients {
		return apierror.InvalidArgument("recipientEmails: at most %d recipients, not %d", maxReportRecipients, len(r.RecipientEmails))
	}
	seen := map[string]bool{}
	for _, e := range r.RecipientEmails {
		addr, err := mail.ParseAddress(e)
		if err != nil || addr.Address != e || addr.Name != "" {
			return apierror.InvalidArgument("recipientEmails: %q is not an email address", e)
		}
		if seen[strings.ToLower(e)] {
			return apierror.InvalidArgument("recipientEmails: %q is listed twice", e)
		}
		seen[strings.ToLower(e)] = true
	}
	if !reportTypeName[r.ReportType] {
		return apierror.InvalidArgument("reportType %q is not PNG, PDF or HTML", r.ReportType)
	}
	if r.ReportType == "REPORT_TYPE_UNSPECIFIED" {
		r.ReportType = ""
	}
	if r.SchedulingJob != "" && !reportSchedRe.MatchString(r.SchedulingJob) {
		return apierror.InvalidArgument("schedulingJob %q is not cloudscheduler.googleapis.com/projects/{project}/locations/{location}/jobs/{job}", r.SchedulingJob)
	}
	if r.TimeWindow != "" {
		d, err := parseReportWindow(r.TimeWindow)
		if err != nil {
			return err
		}
		r.TimeWindow = strconv.FormatInt(int64(d/time.Second), 10) + "s"
	}
	return nil
}

// parseReportWindow reads a google.protobuf.Duration's JSON form.
func parseReportWindow(v string) (time.Duration, error) {
	s, ok := strings.CutSuffix(v, "s")
	f, err := strconv.ParseFloat(s, 64)
	if !ok || err != nil {
		return 0, apierror.InvalidArgument("timeWindow %q is not a duration such as 604800s", v)
	}
	d := time.Duration(f * float64(time.Second))
	if d < time.Second || d > maxReportWindow {
		return 0, apierror.InvalidArgument("timeWindow %q must be between 1s and %ds", v, int64(maxReportWindow/time.Second))
	}
	return d.Truncate(time.Second), nil
}

// snapshot reads the report's dashboard, as JSON.
func (a *Admin) snapshot(ctx context.Context, dashboard string) (json.RawMessage, error) {
	h := a.reportHooks()
	if h.Dashboard == nil {
		return nil, apierror.FailedPrecondition("dashboard %s cannot be read: Cloud Monitoring is not served on this instance", dashboard)
	}
	m := reportDashRe.FindStringSubmatch(dashboard)
	d, err := h.Dashboard(ctx, m[1])
	if err != nil {
		if e := apierror.From(err); e != nil && e.HTTPStatus() == http.StatusNotFound {
			return nil, apierror.NotFound("dashboard %s does not exist", dashboard)
		}
		return nil, err
	}
	b, err := protojson.Marshal(d)
	if err != nil {
		return nil, apierror.Internal(err, "encoding the dashboard")
	}
	return b, nil
}

// writeReportOp answers a done operation whose response is the report, or
// Empty for nil.
func (a *Admin) writeReportOp(w http.ResponseWriter, project, loc, verb, target string, r *Report) error {
	var resp proto.Message
	if r != nil {
		m, err := reportMessage(*r)
		if err != nil {
			return err
		}
		resp = m
	}
	a.mu.Lock()
	op, err := a.obsOp(projectParent(project), loc, verb, target, resp)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	return writeObsProto(w, op)
}

func (a *Admin) createReport(ctx context.Context, w http.ResponseWriter, r *http.Request, project, loc string) error {
	id := r.URL.Query().Get("reportId")
	if id == "" {
		return apierror.InvalidArgument("reportId is required")
	}
	if !reportIDRe.MatchString(id) {
		return apierror.InvalidArgument("reportId %q: at most %d characters of a-zA-Z0-9-._~%%!$&'()*+,;=@", id, maxReportName)
	}
	var in Report
	if err := rest.DecodeJSON(r, &in); err != nil {
		return err
	}
	if err := checkReport(&in); err != nil {
		return err
	}
	snap, err := a.snapshot(ctx, in.Dashboard)
	if err != nil {
		return err
	}
	now := a.now().UTC().Format(time.RFC3339Nano)
	in.Name, in.Etag, in.CreateTime, in.UpdateTime, in.LatestRunTime = reportName(project, loc, id), "", now, now, ""
	in.CreatorUsername, in.UpdaterUsername = reportCaller(r), reportCaller(r)
	a.mu.Lock()
	if _, err := a.report(project, loc, id); err == nil {
		a.mu.Unlock()
		return apierror.AlreadyExists("report %s already exists", in.Name)
	}
	rec := reportRecord{Report: in, Snapshot: snap}
	err = a.putReport(project, loc, id, rec)
	if err == nil {
		rec, err = a.report(project, loc, id)
	}
	a.mu.Unlock()
	if err != nil {
		return err
	}
	return a.writeReportOp(w, project, loc, "create", in.Name, &rec.Report)
}

func (a *Admin) listReports(w http.ResponseWriter, r *http.Request, project, loc string) error {
	size, token, err := pageArgs(r)
	if err != nil {
		return err
	}
	switch {
	case size == 0:
		size = 10
	case size > 100:
		size = 100
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	keys, err := a.db.List(reportPrefix(project, loc))
	if err != nil {
		return apierror.Internal(err, "listing reports")
	}
	var ids []string
	for _, k := range keys {
		if raw, err := hex.DecodeString(strings.TrimPrefix(k, reportPrefix(project, loc))); err == nil {
			ids = append(ids, string(raw))
		}
	}
	sort.Strings(ids)
	page, next, err := paging.Page("observability-reports|"+project+"|"+loc, ids, token, size)
	if err != nil {
		return apierror.InvalidArgument("pageToken: %v", err)
	}
	out := struct {
		Reports       []Report `json:"reports,omitempty"`
		NextPageToken string   `json:"nextPageToken,omitempty"`
	}{NextPageToken: next}
	for _, id := range page {
		if rec, err := a.report(project, loc, id); err == nil {
			out.Reports = append(out.Reports, rec.Report)
		}
	}
	return rest.WriteJSON(w, http.StatusOK, out)
}

func (a *Admin) patchReport(ctx context.Context, w http.ResponseWriter, r *http.Request, project, loc, id string) error {
	var raw map[string]json.RawMessage
	var in Report
	if err := readReportBody(r, &raw, &in); err != nil {
		return err
	}
	paths := maskPaths(r)
	if len(paths) == 0 {
		for k := range raw {
			switch k {
			case "name", "etag", "createTime", "updateTime", "latestRunTime", "creatorUsername", "updaterUsername":
			default:
				paths = append(paths, k)
			}
		}
		sort.Strings(paths)
	}
	a.mu.Lock()
	rec, err := a.report(project, loc, id)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if in.Etag != "" && in.Etag != rec.Report.Etag {
		return apierror.Aborted("etag %q does not match the report's current etag %q: read it again", in.Etag, rec.Report.Etag)
	}
	next := rec.Report
	newDash := false
	for _, p := range paths {
		switch p {
		case "displayName", "display_name":
			next.DisplayName = in.DisplayName
		case "description":
			next.Description = in.Description
		case "dashboard":
			newDash = in.Dashboard != next.Dashboard
			next.Dashboard = in.Dashboard
		case "recipientEmails", "recipient_emails":
			next.RecipientEmails = in.RecipientEmails
		case "renderingOptions", "rendering_options":
			next.RenderingOptions = in.RenderingOptions
		case "renderingOptions.collapsibleGroupsExpanded", "rendering_options.collapsible_groups_expanded":
			if next.RenderingOptions == nil {
				next.RenderingOptions = &RenderingOptions{}
			}
			next.RenderingOptions.CollapsibleGroupsExpanded = in.RenderingOptions != nil && in.RenderingOptions.CollapsibleGroupsExpanded
		case "renderingOptions.legendsIncluded", "rendering_options.legends_included":
			if next.RenderingOptions == nil {
				next.RenderingOptions = &RenderingOptions{}
			}
			next.RenderingOptions.LegendsIncluded = in.RenderingOptions != nil && in.RenderingOptions.LegendsIncluded
		case "reportType", "report_type":
			next.ReportType = in.ReportType
		case "schedulingJob", "scheduling_job":
			next.SchedulingJob = in.SchedulingJob
		case "timeWindow", "time_window":
			next.TimeWindow = in.TimeWindow
		case "*":
			keep := next
			next = in
			next.Name, next.CreateTime, next.CreatorUsername, next.LatestRunTime = keep.Name, keep.CreateTime, keep.CreatorUsername, keep.LatestRunTime
			newDash = in.Dashboard != keep.Dashboard
		default:
			return apierror.InvalidArgument("updateMask path %q is not a field of a report that can be updated", p)
		}
	}
	if err := checkReport(&next); err != nil {
		return err
	}
	snap := rec.Snapshot
	if newDash {
		if snap, err = a.snapshot(ctx, next.Dashboard); err != nil {
			return err
		}
	}
	next.UpdateTime = a.now().UTC().Format(time.RFC3339Nano)
	next.UpdaterUsername = reportCaller(r)
	a.mu.Lock()
	cur, err := a.report(project, loc, id)
	if err == nil && cur.Report.Etag != rec.Report.Etag {
		err = apierror.Aborted("report %s changed while it was updated; try again", rec.Report.Name)
	}
	if err == nil {
		err = a.putReport(project, loc, id, reportRecord{Report: next, Snapshot: snap})
	}
	if err == nil {
		rec, err = a.report(project, loc, id)
	}
	a.mu.Unlock()
	if err != nil {
		return err
	}
	return a.writeReportOp(w, project, loc, "update", rec.Report.Name, &rec.Report)
}

// readReportBody reads a patch body both as fields present and as a
// Report.
func readReportBody(r *http.Request, raw *map[string]json.RawMessage, in *Report) error {
	var b json.RawMessage
	if err := rest.DecodeJSON(r, &b); err != nil {
		return err
	}
	if err := json.Unmarshal(b, raw); err != nil {
		return apierror.InvalidArgument("invalid JSON payload: %v", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(in); err != nil {
		return apierror.InvalidArgument("invalid JSON payload: %v", err)
	}
	return nil
}

func (a *Admin) deleteReport(w http.ResponseWriter, r *http.Request, project, loc, id string) error {
	a.mu.Lock()
	rec, err := a.report(project, loc, id)
	if err == nil {
		if e := r.URL.Query().Get("etag"); e != "" && e != rec.Report.Etag {
			err = apierror.Aborted("etag %q does not match the report's current etag %q", e, rec.Report.Etag)
		}
	}
	if err == nil {
		if derr := a.db.Delete(reportPrefix(project, loc) + hexs(id)); derr != nil {
			err = apierror.Internal(derr, "deleting the report")
		}
	}
	a.mu.Unlock()
	if err != nil {
		return err
	}
	return a.writeReportOp(w, project, loc, "delete", rec.Report.Name, nil)
}

func (a *Admin) sendReport(ctx context.Context, w http.ResponseWriter, project, loc, id string) error {
	a.mu.Lock()
	rec, err := a.report(project, loc, id)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if len(rec.Report.RecipientEmails) == 0 {
		return apierror.FailedPrecondition("report %s has no recipientEmails to send it to", rec.Report.Name)
	}
	h := a.reportHooks()
	if h.Mail == nil {
		return apierror.FailedPrecondition("report %s cannot be sent: the local mail sink is not running on this instance", rec.Report.Name)
	}
	now := a.now().UTC()
	att, subject, text, err := RenderReport(rec.Report, rec.Snapshot, now)
	if err != nil {
		return err
	}
	if err := h.Mail(ctx, rec.Report.RecipientEmails, subject, text, att); err != nil {
		return apierror.Internal(err, "sending report %s to the local mail sink", rec.Report.Name)
	}
	a.mu.Lock()
	cur, err := a.report(project, loc, id)
	if err == nil {
		cur.Report.LatestRunTime = now.Format(time.RFC3339Nano)
		err = a.putReport(project, loc, id, cur)
	}
	if err == nil {
		cur, err = a.report(project, loc, id)
	}
	a.mu.Unlock()
	if err != nil {
		return err
	}
	return a.writeReportOp(w, project, loc, "send", cur.Report.Name, &cur.Report)
}

// --- the Report message, for operations' responses -------------------------

// reportType is google.cloud.observability.v1.Report: the Go client of the
// version CloudBurrow builds with (observability/apiv1 v0.1.1) has no
// Report message, so an operation's response is built from a descriptor of
// the discovery document's fields (their field numbers are CloudBurrow's;
// only the JSON form reaches a client). A later client's own message is
// used when it is linked in.
var reportType = sync.OnceValues(func() (protoreflect.MessageType, error) {
	const full = "google.cloud.observability.v1.Report"
	if mt, err := protoregistry.GlobalTypes.FindMessageByName(full); err == nil {
		return mt, nil
	}
	str := descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum()
	msg := descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum()
	opt := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
	rep := descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
	f := func(name string, n int32, l *descriptorpb.FieldDescriptorProto_Label, t *descriptorpb.FieldDescriptorProto_Type, typeName string) *descriptorpb.FieldDescriptorProto {
		fd := &descriptorpb.FieldDescriptorProto{Name: proto.String(name), Number: proto.Int32(n), Label: l, Type: t}
		if typeName != "" {
			fd.TypeName = proto.String(typeName)
		}
		return fd
	}
	fdp := &descriptorpb.FileDescriptorProto{
		Name:       proto.String("cloudburrow/observability/v1/report.proto"),
		Package:    proto.String("google.cloud.observability.v1"),
		Syntax:     proto.String("proto3"),
		Dependency: []string{"google/protobuf/timestamp.proto", "google/protobuf/duration.proto"},
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("Report"),
			Field: []*descriptorpb.FieldDescriptorProto{
				f("name", 1, opt, str, ""), f("display_name", 2, opt, str, ""), f("description", 3, opt, str, ""),
				f("dashboard", 4, opt, str, ""), f("recipient_emails", 5, rep, str, ""),
				f("rendering_options", 6, opt, msg, ".google.cloud.observability.v1.RenderingOptions"),
				f("report_type", 7, opt, descriptorpb.FieldDescriptorProto_TYPE_ENUM.Enum(), ".google.cloud.observability.v1.Report.ReportType"),
				f("scheduling_job", 8, opt, str, ""),
				f("time_window", 9, opt, msg, ".google.protobuf.Duration"),
				f("etag", 10, opt, str, ""),
				f("create_time", 11, opt, msg, ".google.protobuf.Timestamp"),
				f("update_time", 12, opt, msg, ".google.protobuf.Timestamp"),
				f("latest_run_time", 13, opt, msg, ".google.protobuf.Timestamp"),
				f("creator_username", 14, opt, str, ""), f("updater_username", 15, opt, str, ""),
			},
			EnumType: []*descriptorpb.EnumDescriptorProto{{Name: proto.String("ReportType"), Value: []*descriptorpb.EnumValueDescriptorProto{
				{Name: proto.String("REPORT_TYPE_UNSPECIFIED"), Number: proto.Int32(0)}, {Name: proto.String("PNG"), Number: proto.Int32(1)},
				{Name: proto.String("PDF"), Number: proto.Int32(2)}, {Name: proto.String("HTML"), Number: proto.Int32(3)},
			}}},
		}, {
			Name: proto.String("RenderingOptions"),
			Field: []*descriptorpb.FieldDescriptorProto{
				f("collapsible_groups_expanded", 1, opt, descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum(), ""),
				f("legends_included", 2, opt, descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum(), ""),
			},
		}},
	}
	fd, err := protodesc.NewFile(fdp, protoregistry.GlobalFiles)
	if err != nil {
		return nil, err
	}
	mt := dynamicpb.NewMessageType(fd.Messages().ByName("Report"))
	if err := protoregistry.GlobalTypes.RegisterMessage(mt); err != nil {
		return nil, err
	}
	return mt, nil
})

// reportMessage is a report as a google.cloud.observability.v1.Report
// message.
func reportMessage(r Report) (proto.Message, error) {
	mt, err := reportType()
	if err != nil {
		return nil, apierror.Internal(err, "the Report message")
	}
	if r.ReportType == "" {
		r.ReportType = "REPORT_TYPE_UNSPECIFIED"
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, apierror.Internal(err, "encoding the report")
	}
	m := mt.New().Interface()
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, m); err != nil {
		return nil, apierror.Internal(err, "the Report message")
	}
	return m, nil
}

// ReportFileName is the attached file's name: the report's ID and its
// type's extension.
func ReportFileName(r Report) string {
	id := r.Name[strings.LastIndex(r.Name, "/")+1:]
	return fmt.Sprintf("%s.%s", id, strings.ToLower(reportTypeOrDefault(r.ReportType)))
}

func reportTypeOrDefault(t string) string {
	if t == "" || t == "REPORT_TYPE_UNSPECIFIED" {
		return ReportTypePDF
	}
	return t
}
