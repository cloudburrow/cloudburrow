package datalineage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"time"

	lpb "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// ProcessOpenLineageRunEvent "creates new lineage events together with
// their parents: process and run. Updates the process and run if they
// already exist." The mapping is Google's OpenLineage mapping page
// (docs.cloud.google.com/dataplex/docs/openlineage-mapping, read
// 2026-12-16):
//
//   - the process is projects/PROJECT_NUMBER/locations/LOCATION/processes/
//     HASH_OF_NAMESPACE_AND_NAME, displayed as job.namespace:job.name, its
//     attributes the stored job facets;
//   - the run is .../runs/HASH_OF_RUNID, displayed as run.runId, its
//     attributes the stored run facets, its start and end eventTime and its
//     state the eventType;
//   - each lineage event is .../lineageEvents/HASH_OF_JOB_RUN_INPUT_OUTPUTS
//     with start and end eventTime, its links from the inputs (sources) to
//     the outputs (targets), each named by the fully qualified name the
//     FQN mapping table converts its namespace and name to.
//
// The limits are the OpenLineage page's (docs.cloud.google.com/dataplex/docs/open-lineage):
// a message is at most 5 MB, a fully qualified name 4,000 characters;
// links are grouped into events of at most 100; a message makes at most
// 1,000 table-level links, and its column-level links are skipped beyond
// 1,500; DatasetEvent and JobEvent are not supported. Only the documented
// facet fields are stored ("Stored OpenLineage facet data"): spark_version,
// spark.logicalPlan and environment-properties, whose origin.sourcetype
// and origin.name are the process's origin.
//
// UNVERIFIED, as the docs do not say: eventType START and RUNNING are
// STARTED, COMPLETE COMPLETED, FAIL FAILED, ABORT ABORTED, and OTHER (or
// none) leaves the run's state (UNKNOWN for a new run); a run's start is
// its earliest eventTime and its end the eventTime of a COMPLETE, FAIL or
// ABORT; a message with no inputs or no outputs makes no lineage event; a
// dataset whose namespace the FQN table does not convert (or marks "Not
// supported") is left out of the links; the hashes are SHA-256.
// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/dataplex/docs/open-lineage

const (
	maxOpenLineageBytes = 5 << 20
	maxTableLinks       = 1000
	maxColumnLinks      = 1500
)

// olDataset is an OpenLineage input or output.
type olDataset struct {
	fqn     string
	columns map[string][]olInputField // output field -> its inputs
}

type olInputField struct {
	fqn, field string
	exact      bool
}

func hashOf(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:16])
}

func str(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func obj(m map[string]any, key string) map[string]any {
	v, _ := m[key].(map[string]any)
	return v
}

// quoteSegment backticks an FQN segment with reserved characters:
// "Surround segments that contain reserved characters, such as colons,
// dots, and whitespace, with backticks. Use double backticks to specify a
// backtick within a segment."
func quoteSegment(s string) string {
	if strings.ContainsAny(s, ":.` \t\n") {
		return "`" + strings.ReplaceAll(s, "`", "``") + "`"
	}
	return s
}

// unsupportedNamespaces are the FQN table's "Not supported" systems.
var unsupportedNamespaces = map[string]bool{"sqlserver": true, "crate": true, "hive": true, "mssql": true,
	"oceanbase": true, "teradata": true, "spanner": true}

// hostDotted are the systems whose FQN is {system}:{hostWithPort}.{name},
// name already dot-separated.
var hostDotted = map[string]string{"postgres": "postgresql", "mysql": "mysql", "cassandra": "cassandra",
	"trino": "trino", "oracle": "oracle", "db2": "db2"}

// openLineageFQN converts an OpenLineage namespace and name to a fully
// qualified name, as the FQN mapping table does; ok is false for a system
// it does not convert.
func openLineageFQN(namespace, name string) (string, bool) {
	switch namespace {
	case "bigquery":
		return "bigquery:" + name, name != ""
	case "custom":
		return "custom:" + name, name != ""
	case "dataproc_metastore":
		return name, strings.HasPrefix(name, "dataproc_metastore:")
	case "pubsub":
		for _, kind := range []string{"topic", "subscription"} {
			if rest, ok := strings.CutPrefix(name, kind+":"); ok {
				if p, id, ok := strings.Cut(rest, ":"); ok {
					return "pubsub:" + kind + ":" + p + "." + id, true
				}
			}
		}
		return "", false
	case "file":
		return "filesystem:localhost." + quoteSegment(name), name != ""
	}
	u, err := url.Parse(namespace)
	if err != nil || u.Scheme == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if unsupportedNamespaces[scheme] {
		return "", false
	}
	path := func(prefix string) string {
		if p := strings.TrimPrefix(name, "/"); p != "" {
			return prefix + "." + quoteSegment(p)
		}
		return prefix
	}
	switch scheme {
	case "gs":
		return path("gcs:" + u.Host), u.Host != ""
	case "s3", "s3a", "s3n":
		return path("s3:" + u.Host), u.Host != ""
	case "file":
		return "filesystem:" + quoteSegment(u.Host) + "." + quoteSegment(name), u.Host != "" && name != ""
	case "hdfs":
		return path("hdfs:" + quoteSegment(u.Host)), u.Host != ""
	case "kafka":
		return "kafka:" + quoteSegment(u.Host) + "." + quoteSegment(name), u.Host != "" && name != ""
	case "dbfs":
		return path("dbfs:" + u.Host), u.Host != ""
	case "abfss", "wasbs":
		container := u.User.Username()
		service, _, _ := strings.Cut(u.Hostname(), ".")
		return path("abs:" + service + "." + container), service != "" && container != ""
	}
	if sys, ok := hostDotted[scheme]; ok && u.Host != "" && name != "" {
		return sys + ":" + quoteSegment(u.Host) + "." + name, true
	}
	return "", false
}

// datasets converts a message's inputs or outputs, leaving out those the
// FQN table does not convert.
func datasets(v any) ([]olDataset, error) {
	list, _ := v.([]any)
	var out []olDataset
	for _, d := range list {
		m, _ := d.(map[string]any)
		fqn, ok := openLineageFQN(str(m, "namespace"), str(m, "name"))
		if !ok {
			continue
		}
		if len([]rune(fqn)) > maxFQNLength {
			return nil, apierror.InvalidArgument("the fully qualified name of %s %s is longer than %d characters", str(m, "namespace"), str(m, "name"), maxFQNLength)
		}
		ds := olDataset{fqn: fqn}
		// The columnLineage facet, in the dataset's facets (OpenLineage's
		// place) or beside them (Google's sample).
		cl := obj(obj(m, "facets"), "columnLineage")
		if cl == nil {
			cl = obj(m, "columnLineage")
		}
		for out, f := range obj(cl, "fields") {
			fm, _ := f.(map[string]any)
			ins, _ := fm["inputFields"].([]any)
			for _, in := range ins {
				im, _ := in.(map[string]any)
				// "You must include the transformations field; without it,
				// column-level lineage won't be ingested."
				ts, ok := im["transformations"].([]any)
				if !ok {
					continue
				}
				ifqn, ok := openLineageFQN(str(im, "namespace"), str(im, "name"))
				if !ok || str(im, "field") == "" {
					continue
				}
				exact := len(ts) > 0
				for _, t := range ts {
					tm, _ := t.(map[string]any)
					exact = exact && str(tm, "type") == "DIRECT" && str(tm, "subtype") == "IDENTITY"
				}
				if ds.columns == nil {
					ds.columns = map[string][]olInputField{}
				}
				ds.columns[out] = append(ds.columns[out], olInputField{fqn: ifqn, field: str(im, "field"), exact: exact})
			}
		}
		out = append(out, ds)
	}
	return out, nil
}

// storedFacets are the facet fields the API keeps ("Stored OpenLineage
// facet data"), as attributes.
func storedFacets(facets map[string]any) map[string]*structpb.Value {
	out := map[string]*structpb.Value{}
	for k, v := range facets {
		switch {
		case k == "spark_version", k == "spark.logicalPlan", strings.HasPrefix(k, "spark.logicalPlan."):
		case k == "environment-properties":
			env := obj(obj(facets, k), "environment-properties")
			if env == nil {
				env = obj(facets, k)
			}
			kept := map[string]any{}
			for ek, ev := range env {
				if strings.HasPrefix(ek, "spark.") || strings.HasPrefix(ek, "origin.") {
					kept[ek] = ev
				}
			}
			v = kept
		default:
			continue
		}
		if sv, err := structpb.NewValue(v); err == nil {
			out[k] = sv
		}
		if len(out) == maxAttributes {
			break
		}
	}
	return out
}

// originOf is the origin environment-properties names, if any.
func originOf(facets map[string]any) *lpb.Origin {
	env := obj(obj(facets, "environment-properties"), "environment-properties")
	if env == nil {
		env = obj(facets, "environment-properties")
	}
	t := strings.ToUpper(str(env, "origin.sourcetype"))
	if t == "" {
		return nil
	}
	v, ok := lpb.Origin_SourceType_value[t]
	if !ok {
		return nil
	}
	return &lpb.Origin{SourceType: lpb.Origin_SourceType(v), Name: str(env, "origin.name")}
}

// runState maps an OpenLineage eventType; ok is false for OTHER or none,
// which leaves the state. terminal says the run has ended.
func runState(eventType string) (state lpb.Run_State, terminal, ok bool, err error) {
	switch eventType {
	case "START", "RUNNING":
		return lpb.Run_STARTED, false, true, nil
	case "COMPLETE":
		return lpb.Run_COMPLETED, true, true, nil
	case "FAIL":
		return lpb.Run_FAILED, true, true, nil
	case "ABORT":
		return lpb.Run_ABORTED, true, true, nil
	case "OTHER", "":
		return 0, false, false, nil
	}
	return 0, false, false, apierror.InvalidArgument("eventType %q is not an OpenLineage event type: START, RUNNING, COMPLETE, ABORT, FAIL or OTHER", eventType)
}

func (s *Server) ProcessOpenLineageRunEvent(_ context.Context, req *lpb.ProcessOpenLineageRunEventRequest) (*lpb.ProcessOpenLineageRunEventResponse, error) {
	parent, _, err := s.checkParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	if req.GetOpenLineage() == nil {
		return nil, apierror.InvalidArgument("open_lineage is required")
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	raw, err := protojson.Marshal(req.GetOpenLineage())
	if err != nil {
		return nil, apierror.InvalidArgument("open_lineage: %v", err)
	}
	if len(raw) > maxOpenLineageBytes {
		return nil, apierror.InvalidArgument("the OpenLineage message is %d bytes; the maximum is 5 MB", len(raw))
	}
	msg := req.GetOpenLineage().AsMap()
	job, run := obj(msg, "job"), obj(msg, "run")
	if run == nil {
		if msg["dataset"] != nil {
			return nil, apierror.InvalidArgument("open_lineage is a DatasetEvent, which the Data Lineage API does not support: send a RunEvent")
		}
		if job != nil {
			return nil, apierror.InvalidArgument("open_lineage is a JobEvent, which the Data Lineage API does not support: send a RunEvent")
		}
		return nil, apierror.InvalidArgument("open_lineage.run is required")
	}
	runID := str(run, "runId")
	if runID == "" {
		return nil, apierror.InvalidArgument("open_lineage.run.runId is required")
	}
	ns, jobName := str(job, "namespace"), str(job, "name")
	if ns == "" || jobName == "" {
		return nil, apierror.InvalidArgument("open_lineage.job.namespace and open_lineage.job.name are required")
	}
	et := str(msg, "eventTime")
	if et == "" {
		return nil, apierror.InvalidArgument("open_lineage.eventTime is required")
	}
	when, err := time.Parse(time.RFC3339Nano, et)
	if err != nil {
		return nil, apierror.InvalidArgument("open_lineage.eventTime %q is not an RFC 3339 time", et)
	}
	state, terminal, hasState, err := runState(str(msg, "eventType"))
	if err != nil {
		return nil, err
	}
	inputs, err := datasets(msg["inputs"])
	if err != nil {
		return nil, err
	}
	outputs, err := datasets(msg["outputs"])
	if err != nil {
		return nil, err
	}
	links, err := openLineageLinks(inputs, outputs)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	key := "ProcessOpenLineageRunEvent/" + req.GetRequestId()
	if req.GetRequestId() != "" {
		var r replayed
		if b, ok := s.requests[key]; ok && json.Unmarshal([]byte(b), &r) == nil {
			return &lpb.ProcessOpenLineageRunEventResponse{Process: r.Process, Run: r.Run, LineageEvents: r.Events}, nil
		}
	}

	ts := timestamppb.New(when)
	processName := parent + "/processes/" + hashOf(ns, jobName)
	p, ok := s.processes[processName]
	if !ok {
		s.seq++
		p = &process{P: &lpb.Process{Name: processName}, Seq: s.seq, Job: ns + ":" + jobName}
		s.processes[processName] = p
	}
	p.P.DisplayName = ns + ":" + jobName
	if a := storedFacets(obj(job, "facets")); len(a) > 0 {
		p.P.Attributes = a
	}
	if o := originOf(obj(run, "facets")); o != nil {
		p.P.Origin = o
	} else if o := originOf(obj(job, "facets")); o != nil {
		p.P.Origin = o
	}

	runName := processName + "/runs/" + hashOf(runID)
	r, ok := s.runs[runName]
	if !ok {
		r = &lpb.Run{Name: runName, StartTime: ts}
		s.runs[runName] = r
	}
	r.DisplayName = runID
	if a := storedFacets(obj(run, "facets")); len(a) > 0 {
		r.Attributes = a
	}
	if when.Before(r.GetStartTime().AsTime()) {
		r.StartTime = ts
	}
	if hasState {
		r.State = state
	}
	if terminal {
		r.EndTime = ts
	}

	out := &lpb.ProcessOpenLineageRunEventResponse{Process: processName, Run: runName}
	for i := 0; i < len(links); i += maxEventLinks {
		chunk := links[i:min(i+maxEventLinks, len(links))]
		parts := []string{ns, jobName, runID, et}
		for _, l := range chunk {
			parts = append(parts, entityKey(l.GetSource()), entityKey(l.GetTarget()))
		}
		e := &lpb.LineageEvent{Name: runName + "/lineageEvents/" + hashOf(parts...), Links: chunk, StartTime: ts, EndTime: ts}
		s.events[e.GetName()] = e
		out.LineageEvents = append(out.LineageEvents, e.GetName())
	}
	if req.GetRequestId() != "" {
		b, _ := json.Marshal(replayed{Process: out.GetProcess(), Run: out.GetRun(), Events: out.GetLineageEvents()})
		s.requests[key] = string(b)
	}
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return out, nil
}

// openLineageLinks are the links of inputs x outputs, table-level and,
// from the outputs' columnLineage facets, column-level.
func openLineageLinks(inputs, outputs []olDataset) ([]*lpb.EventLink, error) {
	var links []*lpb.EventLink
	seen := map[string]bool{}
	add := func(l *lpb.EventLink) {
		k := entityKey(l.GetSource()) + "\x01" + entityKey(l.GetTarget())
		if !seen[k] {
			seen[k] = true
			links = append(links, l)
		}
	}
	for _, o := range outputs {
		for _, in := range inputs {
			add(&lpb.EventLink{Source: &lpb.EntityReference{FullyQualifiedName: in.fqn}, Target: &lpb.EntityReference{FullyQualifiedName: o.fqn}})
		}
	}
	if len(links) > maxTableLinks {
		return nil, apierror.InvalidArgument("the message makes %d table-level links; the maximum is %d", len(links), maxTableLinks)
	}
	var cols []*lpb.EventLink
	for _, o := range outputs {
		fields := make([]string, 0, len(o.columns))
		for f := range o.columns {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		for _, f := range fields {
			for _, in := range o.columns[f] {
				dep := lpb.DependencyType_OTHER
				if in.exact {
					dep = lpb.DependencyType_EXACT_COPY
				}
				cols = append(cols, &lpb.EventLink{
					Source:         &lpb.EntityReference{FullyQualifiedName: in.fqn, Field: []string{in.field}},
					Target:         &lpb.EntityReference{FullyQualifiedName: o.fqn, Field: []string{f}},
					DependencyInfo: &lpb.DependencyInfo{DependencyType: dep}})
			}
		}
	}
	// "If a message contains more than 1500 column-level links, the
	// column-level information is skipped."
	if len(cols) <= maxColumnLinks {
		for _, l := range cols {
			add(l)
		}
	}
	return links, nil
}

// replayed is the response a request ID already had.
type replayed struct {
	Process string   `json:"process"`
	Run     string   `json:"run"`
	Events  []string `json:"lineageEvents,omitempty"`
}
