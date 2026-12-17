package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/datastream"
)

// The console's Datastream pages (#3040), as Google's menu has them
// (console.cloud.google.com/datastream, docs.cloud.google.com/datastream/docs,
// read 2026-12-16): Streams (a project's streams in every region; Create
// stream with its source and destination connection profiles, the
// source's objects and backfill mode, and the destination's
// configuration; a stream's page with its Overview and Objects tabs, the
// Objects tab's Initiate backfill and Stop backfill; Start, Pause, Resume,
// Recover and Delete), Connection profiles (Create profile for a MySQL or
// PostgreSQL source, a Cloud Storage or a BigQuery destination, with IP
// allowlisting or private connectivity; Delete) and Private connectivity
// configurations (Create with a VPC network and a /29 range; Delete).

const dsNotStarted = "Datastream has not started"

func dsAPI(svc *datastreamService) (*datastream.Server, error) {
	s := svc.API()
	if s == nil {
		return nil, errors.New(dsNotStarted)
	}
	return s, nil
}

// dsWait waits a short while for an operation the console started, so a
// quick one's error is shown on the form; a long one goes on.
func dsWait(s *datastream.Server) func(op *longrunningpb.Operation, err error) error {
	return func(op *longrunningpb.Operation, err error) error { return dsWaitOp(s, op, err) }
}

func dsWaitOp(s *datastream.Server, op *longrunningpb.Operation, err error) error {
	if err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Second)
	for !op.GetDone() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		next, gerr := s.Operation(op.GetName())
		if gerr != nil {
			return nil
		}
		op = next
	}
	if e := op.GetError(); e != nil {
		return errors.New(e.GetMessage())
	}
	return nil
}

const dsIDPattern = `^[a-z]([a-z0-9\-]{0,58}[a-z0-9])?$`

// dsProfiles are a project's connection profiles in every region.
func dsProfiles(ctx context.Context, s *datastream.Server, project string) []*pb.ConnectionProfile {
	var out []*pb.ConnectionProfile
	for _, loc := range datastream.Locations() {
		resp, err := s.ListConnectionProfiles(ctx, &pb.ListConnectionProfilesRequest{Parent: "projects/" + project + "/locations/" + loc, PageSize: 1000})
		if err == nil {
			out = append(out, resp.GetConnectionProfiles()...)
		}
	}
	return out
}

// dsProfileType is a profile's type as the console names it.
func dsProfileType(p *pb.ConnectionProfile) string {
	switch {
	case p.GetMysqlProfile() != nil:
		return "MySQL"
	case p.GetPostgresqlProfile() != nil:
		return "PostgreSQL"
	case p.GetGcsProfile() != nil:
		return "Cloud Storage"
	case p.GetBigqueryProfile() != nil:
		return "BigQuery"
	case p.GetOracleProfile() != nil:
		return "Oracle"
	case p.GetSqlServerProfile() != nil:
		return "SQL Server"
	}
	return "-"
}

func dsIsSource(p *pb.ConnectionProfile) bool {
	return p.GetMysqlProfile() != nil || p.GetPostgresqlProfile() != nil
}

func dsProfileTarget(p *pb.ConnectionProfile) string {
	switch {
	case p.GetMysqlProfile() != nil:
		return p.GetMysqlProfile().GetHostname() + ":" + strconv.Itoa(int(p.GetMysqlProfile().GetPort()))
	case p.GetPostgresqlProfile() != nil:
		pg := p.GetPostgresqlProfile()
		return pg.GetHostname() + ":" + strconv.Itoa(int(pg.GetPort())) + "/" + pg.GetDatabase()
	case p.GetGcsProfile() != nil:
		return "gs://" + p.GetGcsProfile().GetBucket() + "/" + strings.TrimPrefix(p.GetGcsProfile().GetRootPath(), "/")
	}
	return "-"
}

func dsConnectivity(p *pb.ConnectionProfile) string {
	switch {
	case p.GetPrivateConnectivity() != nil:
		return "Private connectivity (VPC peering): " + lastSegment(p.GetPrivateConnectivity().GetPrivateConnection())
	case p.GetForwardSshConnectivity() != nil:
		return "Forward-SSH tunnel"
	case p.GetStaticServiceIpConnectivity() != nil:
		return "IP allowlisting"
	}
	return "-"
}

func dsLabels(names []string) map[string]string {
	m := map[string]string{}
	for _, n := range names {
		m[n] = lastSegment(n) + " (" + kmsLocation(n) + ")"
	}
	return m
}

// ---- Streams ----

type dsStreamsProvider struct{ svc *datastreamService }

func (dsStreamsProvider) ID() string    { return "datastream" }
func (dsStreamsProvider) Title() string { return "Streams" }

var dsStates = map[pb.Stream_State]string{pb.Stream_NOT_STARTED: "Not started", pb.Stream_RUNNING: "Running", pb.Stream_PAUSED: "Paused",
	pb.Stream_MAINTENANCE: "Maintenance", pb.Stream_FAILED: "Failed", pb.Stream_FAILED_PERMANENTLY: "Failed permanently",
	pb.Stream_STARTING: "Starting", pb.Stream_DRAINING: "Draining"}

func dsState(st pb.Stream_State) string {
	if s, ok := dsStates[st]; ok {
		return s
	}
	return st.String()
}

func dsSourceType(st *pb.Stream) string {
	switch {
	case st.GetSourceConfig().GetMysqlSourceConfig() != nil:
		return "MySQL"
	case st.GetSourceConfig().GetPostgresqlSourceConfig() != nil:
		return "PostgreSQL"
	}
	return "-"
}

func dsDestType(st *pb.Stream) string {
	switch {
	case st.GetDestinationConfig().GetGcsDestinationConfig() != nil:
		return "Cloud Storage"
	case st.GetDestinationConfig().GetBigqueryDestinationConfig() != nil:
		return "BigQuery"
	}
	return "-"
}

func (p dsStreamsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	s, err := dsAPI(p.svc)
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Display name", "Status", "Region", "Source type", "Destination type", "Created"},
		NameColumn: "Stream ID", Noun: "streams"}
	if project == "" {
		l.Prompt = "Datastream lists a project's streams. Choose one in the toolbar."
		return l, nil
	}
	for _, loc := range datastream.Locations() {
		resp, err := s.ListStreams(ctx, &pb.ListStreamsRequest{Parent: "projects/" + project + "/locations/" + loc, PageSize: 1000})
		if err != nil {
			return console.Listing{}, err
		}
		for _, st := range resp.GetStreams() {
			l.Items = append(l.Items, console.Resource{Name: st.GetName(), Status: st.GetState().String(), Fields: map[string]string{
				"Display name": kmsOrDash(st.GetDisplayName()), "Status": dsState(st.GetState()), "Region": kmsLocation(st.GetName()),
				"Source type": dsSourceType(st), "Destination type": dsDestType(st), "Created": kmsTime(st.GetCreateTime())}})
		}
	}
	l.Total, l.RowsOpenable = len(l.Items), true
	return l, nil
}

func (dsStreamsProvider) CreateTitle() string { return "Create stream" }

func (p dsStreamsProvider) CreateForm() (string, []console.Field) {
	return "Create", dsStreamFields(nil, nil)
}

// CreateFormFor offers the project's source and destination profiles.
func (p dsStreamsProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	s, err := dsAPI(p.svc)
	if err != nil || project == "" {
		return dsStreamFields(nil, nil)
	}
	var srcs, dsts []string
	for _, pr := range dsProfiles(ctx, s, project) {
		if dsIsSource(pr) {
			srcs = append(srcs, pr.GetName())
		} else if pr.GetGcsProfile() != nil || pr.GetBigqueryProfile() != nil {
			dsts = append(dsts, pr.GetName())
		}
	}
	return dsStreamFields(srcs, dsts)
}

// dsStreamFields are Create stream's steps, as Google's wizard has them:
// Get started, Define connection profile (source), Configure stream
// source, Define destination, Configure destination, Review and create.
func dsStreamFields(srcs, dsts []string) []console.Field {
	const start, source, configure, dest, destConf, review = "Get started", "Define connection profile", "Configure stream source",
		"Define destination", "Configure destination", "Review and create stream"
	return []console.Field{
		{Name: "displayName", Label: "Stream name", Type: "text", Section: start},
		{Name: "streamId", Label: "Stream ID", Type: "text", Required: true, Section: start, Pattern: dsIDPattern,
			Help: "Lower-case letters, numbers and hyphens, starting with a letter; at most 60 characters."},
		{Name: "region", Label: "Region", Type: "select", Required: true, Section: start, Options: datastream.Locations(), Default: "us-central1",
			Help: "The region of the stream and of its connection profiles."},
		{Name: "sourceType", Label: "Source type", Type: "select", Section: start, Options: []string{"MYSQL", "POSTGRESQL"}, Default: "MYSQL",
			OptionLabels: map[string]string{"MYSQL": "MySQL", "POSTGRESQL": "PostgreSQL"}},
		{Name: "destType", Label: "Destination type", Type: "select", Section: start, Options: []string{"GCS", "BIGQUERY"}, Default: "BIGQUERY",
			OptionLabels: map[string]string{"GCS": "Cloud Storage", "BIGQUERY": "BigQuery"}},
		{Name: "source", Label: "Source connection profile", Type: "select", Required: true, Section: source, Options: srcs, OptionLabels: dsLabels(srcs),
			Help: "A MySQL or PostgreSQL connection profile of the stream's region. Create one on Connection profiles."},
		{Name: "replicationSlot", Label: "Replication slot name", Type: "text", Section: configure, ShowWhen: "sourceType=POSTGRESQL",
			Help: "The source's logical replication slot (pgoutput), which the stream reads its changes from."},
		{Name: "publication", Label: "Publication name", Type: "text", Section: configure, ShowWhen: "sourceType=POSTGRESQL",
			Help: "The source's publication of the tables to replicate."},
		{Name: "include", Label: "Objects to include", Type: "textarea", Section: configure,
			Help: "One per line: a database (MySQL) or schema (PostgreSQL), or database.table; empty includes all of them."},
		{Name: "exclude", Label: "Objects to exclude", Type: "textarea", Section: configure,
			Help: "One per line, as Objects to include."},
		{Name: "backfill", Label: "Backfill mode for historical data", Type: "radio", Section: configure, Options: []string{"automatic", "manual"},
			Default: "automatic", OptionLabels: map[string]string{"automatic": "Automatic", "manual": "Manual"},
			Help: "Automatic backfills every object when the stream starts; Manual backfills an object when you initiate it on the Objects tab."},
		{Name: "destination", Label: "Destination connection profile", Type: "select", Required: true, Section: dest, Options: dsts, OptionLabels: dsLabels(dsts),
			Help: "A Cloud Storage or BigQuery connection profile of the stream's region."},
		{Name: "path", Label: "Stream path prefix", Type: "text", Section: destConf, ShowWhen: "destType=GCS",
			Help: "A folder under the connection profile's root path that the stream's files are written in."},
		{Name: "format", Label: "Output format", Type: "select", Section: destConf, ShowWhen: "destType=GCS", Options: []string{"avro", "json", "json-gzip"},
			Default: "avro", OptionLabels: map[string]string{"avro": "Avro", "json": "JSON", "json-gzip": "JSON (gzip compressed)"}},
		{Name: "rotationMb", Label: "Max file size (MB)", Type: "number", Section: destConf, ShowWhen: "destType=GCS"},
		{Name: "rotationSeconds", Label: "Max file duration (seconds)", Type: "number", Section: destConf, ShowWhen: "destType=GCS",
			Help: "Between 15 and 60 seconds."},
		{Name: "datasetMode", Label: "Schema grouping", Type: "radio", Section: destConf, ShowWhen: "destType=BIGQUERY", Options: []string{"perSchema", "single"},
			Default: "perSchema", OptionLabels: map[string]string{"perSchema": "Dataset for each schema", "single": "Single dataset for all schemas"}},
		{Name: "datasetLocation", Label: "Location", Type: "text", Section: destConf, ShowWhen: "destType=BIGQUERY&datasetMode=perSchema", Default: "US"},
		{Name: "datasetPrefix", Label: "Dataset prefix", Type: "text", Section: destConf, ShowWhen: "destType=BIGQUERY&datasetMode=perSchema"},
		{Name: "dataset", Label: "Dataset", Type: "text", Section: destConf, ShowWhen: "destType=BIGQUERY&datasetMode=single",
			Help: "A dataset ID, or PROJECT:DATASET."},
		{Name: "writeMode", Label: "Write mode", Type: "radio", Section: destConf, ShowWhen: "destType=BIGQUERY", Options: []string{"merge", "append"},
			Default: "merge", OptionLabels: map[string]string{"merge": "Merge", "append": "Append-only"}},
		{Name: "staleness", Label: "Specify limit of staleness (seconds)", Type: "number", Section: destConf, ShowWhen: "destType=BIGQUERY&writeMode=merge", Default: "900"},
		{Name: "start", Label: "Start stream after creation", Type: "checkbox", Section: review,
			Help: "Run validation, then start the stream. Unchecked, the stream is created Not started."},
		{Name: "force", Label: "Create without validating", Type: "checkbox", Section: review,
			Help: "Skips the source's and destination's validation."},
	}
}

// dsObjectLines reads Objects to include or exclude: a name is a
// database or schema, schema.table a table.
func dsObjectLines(text string) map[string][]string {
	out := map[string][]string{}
	var order []string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		schema, table, _ := strings.Cut(l, ".")
		if _, ok := out[schema]; !ok {
			order = append(order, schema)
			out[schema] = nil
		}
		if table != "" && table != "*" {
			out[schema] = append(out[schema], table)
		}
	}
	return out
}

func dsMysqlRdbms(text string) *pb.MysqlRdbms {
	m := dsObjectLines(text)
	if len(m) == 0 {
		return nil
	}
	out := &pb.MysqlRdbms{}
	for _, db := range sortedStringKeys(m) {
		d := &pb.MysqlDatabase{Database: db}
		for _, t := range m[db] {
			d.MysqlTables = append(d.MysqlTables, &pb.MysqlTable{Table: t})
		}
		out.MysqlDatabases = append(out.MysqlDatabases, d)
	}
	return out
}

func dsPostgresRdbms(text string) *pb.PostgresqlRdbms {
	m := dsObjectLines(text)
	if len(m) == 0 {
		return nil
	}
	out := &pb.PostgresqlRdbms{}
	for _, sch := range sortedStringKeys(m) {
		d := &pb.PostgresqlSchema{Schema: sch}
		for _, t := range m[sch] {
			d.PostgresqlTables = append(d.PostgresqlTables, &pb.PostgresqlTable{Table: t})
		}
		out.PostgresqlSchemas = append(out.PostgresqlSchemas, d)
	}
	return out
}

func sortedStringKeys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func (p dsStreamsProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	s, err := dsAPI(p.svc)
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a stream")
	}
	parent := "projects/" + project + "/locations/" + strings.TrimSpace(v["region"])
	id := strings.TrimSpace(v["streamId"])
	st := &pb.Stream{DisplayName: strings.TrimSpace(v["displayName"])}
	sc := &pb.SourceConfig{SourceConnectionProfile: strings.TrimSpace(v["source"])}
	if v["sourceType"] == "POSTGRESQL" {
		sc.SourceStreamConfig = &pb.SourceConfig_PostgresqlSourceConfig{PostgresqlSourceConfig: &pb.PostgresqlSourceConfig{
			ReplicationSlot: strings.TrimSpace(v["replicationSlot"]), Publication: strings.TrimSpace(v["publication"]),
			IncludeObjects: dsPostgresRdbms(v["include"]), ExcludeObjects: dsPostgresRdbms(v["exclude"])}}
	} else {
		sc.SourceStreamConfig = &pb.SourceConfig_MysqlSourceConfig{MysqlSourceConfig: &pb.MysqlSourceConfig{
			IncludeObjects: dsMysqlRdbms(v["include"]), ExcludeObjects: dsMysqlRdbms(v["exclude"])}}
	}
	st.SourceConfig = sc
	dc := &pb.DestinationConfig{DestinationConnectionProfile: strings.TrimSpace(v["destination"])}
	if v["destType"] == "GCS" {
		g := &pb.GcsDestinationConfig{Path: strings.TrimSpace(v["path"])}
		switch v["format"] {
		case "json", "json-gzip":
			j := &pb.JsonFileFormat{SchemaFileFormat: pb.JsonFileFormat_NO_SCHEMA_FILE}
			if v["format"] == "json-gzip" {
				j.Compression = pb.JsonFileFormat_GZIP
			}
			g.FileFormat = &pb.GcsDestinationConfig_JsonFileFormat{JsonFileFormat: j}
		default:
			g.FileFormat = &pb.GcsDestinationConfig_AvroFileFormat{AvroFileFormat: &pb.AvroFileFormat{}}
		}
		if n, err := strconv.Atoi(strings.TrimSpace(v["rotationMb"])); err == nil && n > 0 {
			g.FileRotationMb = int32(n)
		}
		if n, err := strconv.Atoi(strings.TrimSpace(v["rotationSeconds"])); err == nil && n > 0 {
			g.FileRotationInterval = durationpb.New(time.Duration(n) * time.Second)
		}
		dc.DestinationStreamConfig = &pb.DestinationConfig_GcsDestinationConfig{GcsDestinationConfig: g}
	} else {
		bq := &pb.BigQueryDestinationConfig{}
		if v["datasetMode"] == "single" {
			bq.DatasetConfig = &pb.BigQueryDestinationConfig_SingleTargetDataset_{SingleTargetDataset: &pb.BigQueryDestinationConfig_SingleTargetDataset{
				DatasetId: strings.TrimSpace(v["dataset"])}}
		} else {
			loc := strings.TrimSpace(v["datasetLocation"])
			if loc == "" {
				loc = "US"
			}
			bq.DatasetConfig = &pb.BigQueryDestinationConfig_SourceHierarchyDatasets_{SourceHierarchyDatasets: &pb.BigQueryDestinationConfig_SourceHierarchyDatasets{
				DatasetTemplate: &pb.BigQueryDestinationConfig_SourceHierarchyDatasets_DatasetTemplate{Location: loc, DatasetIdPrefix: strings.TrimSpace(v["datasetPrefix"])}}}
		}
		if v["writeMode"] == "append" {
			bq.WriteMode = &pb.BigQueryDestinationConfig_AppendOnly_{AppendOnly: &pb.BigQueryDestinationConfig_AppendOnly{}}
		} else {
			bq.WriteMode = &pb.BigQueryDestinationConfig_Merge_{Merge: &pb.BigQueryDestinationConfig_Merge{}}
			if n, err := strconv.Atoi(strings.TrimSpace(v["staleness"])); err == nil && n >= 0 {
				bq.DataFreshness = durationpb.New(time.Duration(n) * time.Second)
			}
		}
		dc.DestinationStreamConfig = &pb.DestinationConfig_BigqueryDestinationConfig{BigqueryDestinationConfig: bq}
	}
	st.DestinationConfig = dc
	if v["backfill"] == "manual" {
		st.BackfillStrategy = &pb.Stream_BackfillNone{BackfillNone: &pb.Stream_BackfillNoneStrategy{}}
	} else {
		st.BackfillStrategy = &pb.Stream_BackfillAll{BackfillAll: &pb.Stream_BackfillAllStrategy{}}
	}
	if dmsChecked(v["start"]) {
		st.State = pb.Stream_RUNNING
	}
	if err := dsWait(s)(s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: id, Stream: st, Force: dmsChecked(v["force"])})); err != nil {
		return "", err
	}
	return parent + "/streams/" + id, nil
}

func (p dsStreamsProvider) stream(ctx context.Context, project, name string) (*datastream.Server, *pb.Stream, error) {
	s, err := dsAPI(p.svc)
	if err != nil {
		return nil, nil, err
	}
	if err := kmsOwned(project, name); err != nil {
		return nil, nil, err
	}
	st, err := s.GetStream(ctx, &pb.GetStreamRequest{Name: name})
	return s, st, err
}

// dsObjectsField carries the Objects tab's checked objects.
const dsObjectsField = "objects"

// dsObjectSelectActions are the Objects tab's Initiate backfill and Stop
// backfill of the checked objects ("Select the objects ... click Initiate
// backfill", docs.cloud.google.com/datastream/docs/manage-backfill-for-the-objects-of-a-stream,
// read 2026-12-16).
func dsObjectSelectActions() []console.Action {
	sel := []console.Field{{Name: dsObjectsField, Type: "hidden"}}
	return []console.Action{
		{ID: "startBackfill", Label: "Initiate backfill", SelectionField: dsObjectsField, Fields: sel, Submit: "Initiate backfill"},
		{ID: "stopBackfill", Label: "Stop backfill", SelectionField: dsObjectsField, Fields: sel, Submit: "Stop backfill",
			ConfirmStyle: console.DeleteConfirmClick, ConfirmTitle: "Stop backfill?",
			Confirm: "The checked objects' backfill stops; their changes go on streaming."},
	}
}

func dsBackfillState(o *pb.StreamObject) string {
	switch o.GetBackfillJob().GetState() {
	case pb.BackfillJob_NOT_STARTED:
		return "Not started"
	case pb.BackfillJob_PENDING:
		return "Pending"
	case pb.BackfillJob_ACTIVE:
		return "Running"
	case pb.BackfillJob_STOPPED:
		return "Stopped"
	case pb.BackfillJob_FAILED:
		return "Failed"
	case pb.BackfillJob_COMPLETED:
		return "Completed"
	case pb.BackfillJob_UNSUPPORTED:
		return "Unsupported"
	}
	return "-"
}

func (p dsStreamsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	s, st, err := p.stream(ctx, project, path[0])
	if err != nil {
		return console.Detail{Unavailable: "cannot read the stream: " + consoleErr(err)}, nil
	}
	var errs []string
	for _, e := range st.GetErrors() {
		errs = append(errs, e.GetMessage())
	}
	backfill := "Automatic"
	if st.GetBackfillNone() != nil {
		backfill = "Manual"
	}
	srcProps := []console.Property{{Label: "Connection profile", Value: st.GetSourceConfig().GetSourceConnectionProfile()},
		{Label: "Source type", Value: dsSourceType(st)}, {Label: "Backfill mode", Value: backfill}}
	if pg := st.GetSourceConfig().GetPostgresqlSourceConfig(); pg != nil {
		srcProps = append(srcProps, console.Property{Label: "Replication slot name", Value: pg.GetReplicationSlot()},
			console.Property{Label: "Publication name", Value: pg.GetPublication()})
	}
	dstProps := []console.Property{{Label: "Connection profile", Value: st.GetDestinationConfig().GetDestinationConnectionProfile()},
		{Label: "Destination type", Value: dsDestType(st)}}
	if g := st.GetDestinationConfig().GetGcsDestinationConfig(); g != nil {
		format := "Avro"
		if j := g.GetJsonFileFormat(); j != nil {
			format = "JSON"
			if j.GetCompression() == pb.JsonFileFormat_GZIP {
				format = "JSON (gzip compressed)"
			}
		}
		dstProps = append(dstProps, console.Property{Label: "Stream path prefix", Value: kmsOrDash(g.GetPath())},
			console.Property{Label: "Output format", Value: format})
	}
	if bq := st.GetDestinationConfig().GetBigqueryDestinationConfig(); bq != nil {
		mode := "Merge"
		if bq.GetAppendOnly() != nil {
			mode = "Append-only"
		}
		grouping := "Dataset for each schema"
		if bq.GetSingleTargetDataset() != nil {
			grouping = "Single dataset for all schemas: " + bq.GetSingleTargetDataset().GetDatasetId()
		}
		dstProps = append(dstProps, console.Property{Label: "Schema grouping", Value: grouping}, console.Property{Label: "Write mode", Value: mode})
	}
	objects := console.Listing{Columns: []string{"Source object", "Backfill status", "Backfill trigger", "Last backfill started"}, NameColumn: "Object",
		Noun: "objects (the stream lists its source's tables once it runs)", SelectActions: dsObjectSelectActions()}
	if resp, err := s.ListStreamObjects(ctx, &pb.ListStreamObjectsRequest{Parent: st.GetName(), PageSize: 1000}); err == nil {
		for _, o := range resp.GetStreamObjects() {
			trigger := "-"
			switch o.GetBackfillJob().GetTrigger() {
			case pb.BackfillJob_AUTOMATIC:
				trigger = "Automatic"
			case pb.BackfillJob_MANUAL:
				trigger = "Manual"
			}
			objects.Items = append(objects.Items, console.Resource{Name: o.GetName(), Selectable: true, Fields: map[string]string{
				"Object": lastSegment(o.GetName()), "Source object": o.GetDisplayName(), "Backfill status": dsBackfillState(o),
				"Backfill trigger": trigger, "Last backfill started": kmsTime(o.GetBackfillJob().GetLastStartTime())}})
		}
	}
	objects.Total = len(objects.Items)
	return console.Detail{
		Summary: []console.Property{{Label: "Status", Value: dsState(st.GetState())}, {Label: "Region", Value: kmsLocation(st.GetName())}},
		Sections: []console.Section{{ID: "overview", Label: "Overview", Kind: console.KindProperties, Groups: []console.PropertyGroup{
			{Heading: "Stream", Properties: []console.Property{{Label: "Stream ID", Value: lastSegment(st.GetName())},
				{Label: "Display name", Value: kmsOrDash(st.GetDisplayName())}, {Label: "Status", Value: dsState(st.GetState())},
				{Label: "Errors", Value: kmsOrDash(strings.Join(errs, "; "))},
				{Label: "Created", Value: kmsTime(st.GetCreateTime())}, {Label: "Last updated", Value: kmsTime(st.GetUpdateTime())}}},
			{Heading: "Source", Properties: srcProps},
			{Heading: "Destination", Properties: dstProps},
		}}, {ID: "objects", Label: "Objects", Listing: objects}},
	}, nil
}

func (p dsStreamsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 {
		return nil
	}
	_, st, err := p.stream(ctx, project, path[0])
	if err != nil {
		return nil
	}
	state := st.GetState()
	unavail := func(ok bool, why string) string {
		if ok {
			return ""
		}
		return why
	}
	out := dsObjectSelectActions()
	return append(out, []console.Action{
		{ID: "start", Label: "Start", Unavailable: unavail(state == pb.Stream_NOT_STARTED, "Only a stream not started yet is started."),
			Fields: []console.Field{{Name: "force", Label: "Start without validating", Type: "checkbox"}}},
		{ID: "pause", Label: "Pause", Unavailable: unavail(state == pb.Stream_RUNNING || state == pb.Stream_STARTING || state == pb.Stream_FAILED,
			"Only a running stream is paused."), ConfirmStyle: console.DeleteConfirmClick, ConfirmTitle: "Pause stream?",
			Confirm: "The stream stops reading its source; what it has read is written first."},
		{ID: "resume", Label: "Resume", Unavailable: unavail(state == pb.Stream_PAUSED, "Only a paused stream is resumed."),
			Fields: []console.Field{{Name: "force", Label: "Resume without validating", Type: "checkbox"}}},
		{ID: "recover", Label: "Recover", Unavailable: unavail(state == pb.Stream_FAILED_PERMANENTLY || state == pb.Stream_FAILED,
			"Only a failed stream is recovered."), Fields: []console.Field{
			{Name: "position", Label: "Recovery strategy", Type: "radio", Options: []string{"retry", "current", "skip"}, Default: "retry",
				OptionLabels: map[string]string{"retry": "Retry from the current position", "current": "Resume from the most recent position", "skip": "Skip the current position"}}}},
		{ID: "edit", Label: "Edit", Fields: []console.Field{{Name: "displayName", Label: "Stream name", Type: "text", Default: st.GetDisplayName()}}},
		{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, Confirm: "The stream stops and is deleted; what it wrote stays in the destination.",
			ConfirmWord: lastSegment(st.GetName())},
	}...)
}

func (p dsStreamsProvider) ActAt(ctx context.Context, project string, path []string, action string, v map[string]string) error {
	if len(path) != 1 {
		return fmt.Errorf("no stream")
	}
	s, st, err := p.stream(ctx, project, path[0])
	if err != nil {
		return err
	}
	n := st.GetName()
	state := func(to pb.Stream_State) error {
		return dsWait(s)(s.UpdateStream(ctx, &pb.UpdateStreamRequest{Stream: &pb.Stream{Name: n, State: to},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}}, Force: dmsChecked(v["force"])}))
	}
	switch action {
	case "start", "resume":
		return state(pb.Stream_RUNNING)
	case "pause":
		return state(pb.Stream_PAUSED)
	case "recover":
		req := &pb.RunStreamRequest{Name: n}
		switch v["position"] {
		case "current":
			req.CdcStrategy = &pb.CdcStrategy{StartPosition: &pb.CdcStrategy_MostRecentStartPosition_{MostRecentStartPosition: &pb.CdcStrategy_MostRecentStartPosition{}}}
		case "skip", "retry":
			req.CdcStrategy = &pb.CdcStrategy{StartPosition: &pb.CdcStrategy_NextAvailableStartPosition_{NextAvailableStartPosition: &pb.CdcStrategy_NextAvailableStartPosition{}}}
		}
		return dsWait(s)(s.RunStream(ctx, req))
	case "edit":
		return dsWait(s)(s.UpdateStream(ctx, &pb.UpdateStreamRequest{Stream: &pb.Stream{Name: n, DisplayName: v["displayName"]},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}}))
	case "delete":
		return dsWait(s)(s.DeleteStream(ctx, &pb.DeleteStreamRequest{Name: n}))
	case "startBackfill", "stopBackfill":
		var objs []string
		for _, l := range strings.Split(v[dsObjectsField], "\n") {
			if l = strings.TrimSpace(l); l != "" {
				if !strings.HasPrefix(l, n+"/objects/") {
					l = n + "/objects/" + l
				}
				objs = append(objs, l)
			}
		}
		if len(objs) == 0 {
			return fmt.Errorf("check the objects to backfill")
		}
		for _, o := range objs {
			if action == "startBackfill" {
				_, err = s.StartBackfillJob(ctx, &pb.StartBackfillJobRequest{Object: o})
			} else {
				_, err = s.StopBackfillJob(ctx, &pb.StopBackfillJobRequest{Object: o})
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("unknown action %q", action)
}

// ---- Connection profiles ----

type dsProfilesProvider struct{ svc *datastreamService }

func (dsProfilesProvider) ID() string    { return "datastream-profiles" }
func (dsProfilesProvider) Title() string { return "Connection profiles" }

func (p dsProfilesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	s, err := dsAPI(p.svc)
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Display name", "Profile type", "Hostname / Bucket", "Connectivity method", "Region", "Created"},
		NameColumn: "Connection profile ID", Noun: "connection profiles"}
	if project == "" {
		l.Prompt = "Datastream lists a project's connection profiles. Choose one in the toolbar."
		return l, nil
	}
	for _, pr := range dsProfiles(ctx, s, project) {
		l.Items = append(l.Items, console.Resource{Name: pr.GetName(), Fields: map[string]string{
			"Display name": kmsOrDash(pr.GetDisplayName()), "Profile type": dsProfileType(pr), "Hostname / Bucket": dsProfileTarget(pr),
			"Connectivity method": dsConnectivity(pr), "Region": kmsLocation(pr.GetName()), "Created": kmsTime(pr.GetCreateTime())}})
	}
	l.Total = len(l.Items)
	return l, nil
}

func (dsProfilesProvider) CreateTitle() string { return "Create connection profile" }

func (p dsProfilesProvider) CreateForm() (string, []console.Field) {
	return "Create", dsProfileFields(nil)
}

// CreateFormFor offers the project's private connectivity configurations.
func (p dsProfilesProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	s, err := dsAPI(p.svc)
	if err != nil || project == "" {
		return dsProfileFields(nil)
	}
	var pcs []string
	for _, loc := range datastream.Locations() {
		resp, err := s.ListPrivateConnections(ctx, &pb.ListPrivateConnectionsRequest{Parent: "projects/" + project + "/locations/" + loc, PageSize: 1000})
		if err != nil {
			continue
		}
		for _, pc := range resp.GetPrivateConnections() {
			pcs = append(pcs, pc.GetName())
		}
	}
	return dsProfileFields(pcs)
}

func dsProfileFields(pcs []string) []console.Field {
	const typ, settings, conn = "Profile type", "Define connection settings", "Define connectivity method"
	return []console.Field{
		{Name: "type", Label: "Profile type", Type: "select", Section: typ, Options: []string{"MYSQL", "POSTGRESQL", "GCS", "BIGQUERY"}, Default: "MYSQL",
			OptionLabels: map[string]string{"MYSQL": "MySQL", "POSTGRESQL": "PostgreSQL", "GCS": "Cloud Storage", "BIGQUERY": "BigQuery"}},
		{Name: "displayName", Label: "Connection profile name", Type: "text", Section: settings},
		{Name: "id", Label: "Connection profile ID", Type: "text", Required: true, Section: settings, Pattern: dsIDPattern},
		{Name: "region", Label: "Region", Type: "select", Required: true, Section: settings, Options: datastream.Locations(), Default: "us-central1"},
		{Name: "hostname", Label: "Hostname or IP", Type: "text", Section: settings, ShowWhen: "type=MYSQL|POSTGRESQL"},
		{Name: "port", Label: "Port", Type: "number", Section: settings, ShowWhen: "type=MYSQL|POSTGRESQL", Help: "3306 for MySQL, 5432 for PostgreSQL when empty."},
		{Name: "username", Label: "Username", Type: "text", Section: settings, ShowWhen: "type=MYSQL|POSTGRESQL"},
		{Name: "password", Label: "Password", Type: "password", Section: settings, ShowWhen: "type=MYSQL|POSTGRESQL"},
		{Name: "database", Label: "Database", Type: "text", Section: settings, ShowWhen: "type=POSTGRESQL"},
		{Name: "bucket", Label: "Bucket name", Type: "text", Section: settings, ShowWhen: "type=GCS", Browse: "storage"},
		{Name: "rootPath", Label: "Connection profile path prefix", Type: "text", Section: settings, ShowWhen: "type=GCS"},
		{Name: "connectivity", Label: "Connectivity method", Type: "select", Section: conn, ShowWhen: "type=MYSQL|POSTGRESQL", Options: []string{"ip", "private"},
			Default: "ip", OptionLabels: map[string]string{"ip": "IP allowlisting", "private": "Private connectivity (VPC peering)"},
			Help: "IP allowlisting: allow Datastream's static IP addresses on the source."},
		{Name: "privateConnection", Label: "Private connectivity configuration", Type: "select", Section: conn, ShowWhen: "type=MYSQL|POSTGRESQL&connectivity=private",
			Options: pcs, OptionLabels: dsLabels(pcs)},
		{Name: "force", Label: "Create without running the test", Type: "checkbox", Section: conn,
			Help: "Skips Run test: the profile is created without connecting to it."},
	}
}

func (p dsProfilesProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	s, err := dsAPI(p.svc)
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a connection profile")
	}
	parent := "projects/" + project + "/locations/" + strings.TrimSpace(v["region"])
	id := strings.TrimSpace(v["id"])
	cp := &pb.ConnectionProfile{DisplayName: strings.TrimSpace(v["displayName"])}
	port := int32(0)
	if n, err := strconv.Atoi(strings.TrimSpace(v["port"])); err == nil {
		port = int32(n)
	}
	switch v["type"] {
	case "POSTGRESQL":
		if port == 0 {
			port = 5432
		}
		cp.Profile = &pb.ConnectionProfile_PostgresqlProfile{PostgresqlProfile: &pb.PostgresqlProfile{Hostname: strings.TrimSpace(v["hostname"]), Port: port,
			Username: strings.TrimSpace(v["username"]), Password: v["password"], Database: strings.TrimSpace(v["database"])}}
	case "GCS":
		cp.Profile = &pb.ConnectionProfile_GcsProfile{GcsProfile: &pb.GcsProfile{Bucket: strings.TrimPrefix(strings.TrimSpace(v["bucket"]), "gs://"),
			RootPath: strings.TrimSpace(v["rootPath"])}}
	case "BIGQUERY":
		cp.Profile = &pb.ConnectionProfile_BigqueryProfile{BigqueryProfile: &pb.BigQueryProfile{}}
	default:
		if port == 0 {
			port = 3306
		}
		cp.Profile = &pb.ConnectionProfile_MysqlProfile{MysqlProfile: &pb.MysqlProfile{Hostname: strings.TrimSpace(v["hostname"]), Port: port,
			Username: strings.TrimSpace(v["username"]), Password: v["password"]}}
	}
	if dsIsSource(cp) {
		if v["connectivity"] == "private" {
			cp.Connectivity = &pb.ConnectionProfile_PrivateConnectivity{PrivateConnectivity: &pb.PrivateConnectivity{PrivateConnection: strings.TrimSpace(v["privateConnection"])}}
		} else {
			cp.Connectivity = &pb.ConnectionProfile_StaticServiceIpConnectivity{StaticServiceIpConnectivity: &pb.StaticServiceIpConnectivity{}}
		}
	}
	if err := dsWait(s)(s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: id,
		ConnectionProfile: cp, Force: dmsChecked(v["force"])})); err != nil {
		return "", err
	}
	return parent + "/connectionProfiles/" + id, nil
}

func (p dsProfilesProvider) Delete(ctx context.Context, project, name string) error {
	s, err := dsAPI(p.svc)
	if err != nil {
		return err
	}
	if err := kmsOwned(project, name); err != nil {
		return err
	}
	return dsWait(s)(s.DeleteConnectionProfile(ctx, &pb.DeleteConnectionProfileRequest{Name: name}))
}

// ---- Private connectivity configurations ----

type dsPrivateProvider struct{ svc *datastreamService }

func (dsPrivateProvider) ID() string    { return "datastream-private" }
func (dsPrivateProvider) Title() string { return "Private connectivity configurations" }

func (p dsPrivateProvider) List(ctx context.Context, project string) (console.Listing, error) {
	s, err := dsAPI(p.svc)
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Display name", "VPC network", "IP range", "Region", "Status", "Created"},
		NameColumn: "Configuration ID", Noun: "private connectivity configurations"}
	if project == "" {
		l.Prompt = "Datastream lists a project's private connectivity configurations. Choose one in the toolbar."
		return l, nil
	}
	for _, loc := range datastream.Locations() {
		resp, err := s.ListPrivateConnections(ctx, &pb.ListPrivateConnectionsRequest{Parent: "projects/" + project + "/locations/" + loc, PageSize: 1000})
		if err != nil {
			return console.Listing{}, err
		}
		for _, pc := range resp.GetPrivateConnections() {
			vpc, rng := pc.GetVpcPeeringConfig().GetVpc(), pc.GetVpcPeeringConfig().GetSubnet()
			if att := pc.GetPscInterfaceConfig().GetNetworkAttachment(); att != "" {
				vpc, rng = "-", att
			}
			l.Items = append(l.Items, console.Resource{Name: pc.GetName(), Status: pc.GetState().String(), Fields: map[string]string{
				"Display name": kmsOrDash(pc.GetDisplayName()), "VPC network": kmsOrDash(vpc), "IP range": kmsOrDash(rng),
				"Region": kmsLocation(pc.GetName()), "Status": pc.GetState().String(), "Created": kmsTime(pc.GetCreateTime())}})
		}
	}
	l.Total = len(l.Items)
	return l, nil
}

func (dsPrivateProvider) CreateTitle() string { return "Create private connectivity configuration" }

func (dsPrivateProvider) CreateForm() (string, []console.Field) {
	return "Create", []console.Field{
		{Name: "displayName", Label: "Configuration name", Type: "text"},
		{Name: "id", Label: "Configuration ID", Type: "text", Required: true, Pattern: dsIDPattern},
		{Name: "region", Label: "Region", Type: "select", Required: true, Options: datastream.Locations(), Default: "us-central1"},
		{Name: "vpc", Label: "VPC network", Type: "text", Required: true, Help: "projects/PROJECT/global/networks/NETWORK"},
		{Name: "subnet", Label: "IP range", Type: "text", Required: true, Help: "A free /29 range, such as 10.20.0.0/29, not in 100.64.0.0/16 or 100.65.0.0/24."},
	}
}

func (p dsPrivateProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	s, err := dsAPI(p.svc)
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a private connectivity configuration")
	}
	parent := "projects/" + project + "/locations/" + strings.TrimSpace(v["region"])
	id := strings.TrimSpace(v["id"])
	pc := &pb.PrivateConnection{DisplayName: strings.TrimSpace(v["displayName"]), VpcPeeringConfig: &pb.VpcPeeringConfig{
		Vpc: strings.TrimSpace(v["vpc"]), Subnet: strings.TrimSpace(v["subnet"])}}
	if err := dsWait(s)(s.CreatePrivateConnection(ctx, &pb.CreatePrivateConnectionRequest{Parent: parent, PrivateConnectionId: id, PrivateConnection: pc})); err != nil {
		return "", err
	}
	return parent + "/privateConnections/" + id, nil
}

func (p dsPrivateProvider) Delete(ctx context.Context, project, name string) error {
	s, err := dsAPI(p.svc)
	if err != nil {
		return err
	}
	if err := kmsOwned(project, name); err != nil {
		return err
	}
	// The console's Delete removes the configuration's routes with it.
	return dsWait(s)(s.DeletePrivateConnection(ctx, &pb.DeletePrivateConnectionRequest{Name: name, Force: true}))
}
