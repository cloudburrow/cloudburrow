package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/datastream"
)

// dsConsoleStorage is a Cloud Storage with the one bucket "cdc".
type dsConsoleStorage struct{}

func (dsConsoleStorage) Bucket(_ context.Context, bucket string) error {
	if bucket != "cdc" {
		return errors.New("The specified bucket does not exist.")
	}
	return nil
}

func (dsConsoleStorage) Write(context.Context, string, string, string, []byte) error { return nil }

// dsConsoleBigQuery is a BigQuery that takes everything.
type dsConsoleBigQuery struct{}

func (dsConsoleBigQuery) EnsureDataset(context.Context, string, string, string, string) error {
	return nil
}
func (dsConsoleBigQuery) EnsureTable(context.Context, string, string, string, []datastream.BQField, []string) error {
	return nil
}
func (dsConsoleBigQuery) Apply(context.Context, string, string, string, []datastream.BQField, []string, bool, []map[string]any) error {
	return nil
}

func dsConsoleServer(t *testing.T) *datastreamService {
	t.Helper()
	api, err := datastream.NewServer("", datastream.Options{Storage: dsConsoleStorage{}, BigQuery: dsConsoleBigQuery{},
		StaticIPs: func() []string { return []string{"172.18.0.1"} },
		Dial: func(context.Context, string, string, string, string, int) (net.Conn, error) {
			return nil, errors.New("connection refused")
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	return &datastreamService{api: api}
}

func dsOffered(fields []console.Field, name, want string) bool {
	for _, f := range fields {
		if f.Name == name {
			for _, o := range f.Options {
				if o == want {
					return true
				}
			}
		}
	}
	return false
}

// TestConsoleDatastream (#3040): Datastream's pages through their
// providers. A MySQL source profile is refused while its server does not
// answer (Run test) and created without the test; a Cloud Storage profile
// is refused for a missing bucket and created for one that exists; a
// BigQuery profile is created; the list shows each with its type, target
// and connectivity. A private connectivity configuration is refused for a
// /28 and created for a /29, and offered by Create profile. Create stream
// offers the source and the destinations; a stream to Cloud Storage and
// one to BigQuery are created without validation, listed and opened (its
// Overview and Objects tabs); Start is refused by the source's
// validation, Pause and Resume are not offered before the stream runs,
// Initiate backfill reaches the API, Edit renames and Delete removes it.
func TestConsoleDatastream(t *testing.T) {
	ctx := context.Background()
	const project = "ds-console"
	svc := dsConsoleServer(t)
	profiles, streams, private := dsProfilesProvider{svc: svc}, dsStreamsProvider{svc: svc}, dsPrivateProvider{svc: svc}

	// Private connectivity configurations.
	_, prf := private.CreateForm()
	if _, err := private.Create(ctx, project, formDefaults(prf, map[string]string{"id": "pc", "vpc": "projects/ds-console/global/networks/default",
		"subnet": "10.20.0.0/28"})); err == nil || !strings.Contains(err.Error(), "/29") {
		t.Errorf("a /28 range: %v", err)
	}
	pc, err := private.Create(ctx, project, formDefaults(prf, map[string]string{"id": "pc", "displayName": "Peering",
		"vpc": "projects/ds-console/global/networks/default", "subnet": "10.20.0.0/29"}))
	if err != nil {
		t.Fatalf("create the private connection: %v", err)
	}
	if l, err := private.List(ctx, project); err != nil || len(l.Items) != 1 || l.Items[0].Fields["IP range"] != "10.20.0.0/29" {
		t.Fatalf("Private connectivity configurations = %+v, %v", l, err)
	}

	// Connection profiles.
	pf := profiles.CreateFormFor(ctx, project)
	if !dsOffered(pf, "privateConnection", pc) {
		t.Error("Create profile does not offer the private connectivity configuration")
	}
	mysql := map[string]string{"type": "MYSQL", "id": "src", "displayName": "Orders", "hostname": "10.1.2.3", "username": "ds", "password": "pw"}
	if _, err := profiles.Create(ctx, project, formDefaults(pf, mysql)); err == nil {
		t.Error("an unreachable MySQL profile was created with its test")
	}
	mysql["force"] = "on"
	src, err := profiles.Create(ctx, project, formDefaults(pf, mysql))
	if err != nil {
		t.Fatalf("create the source profile without its test: %v", err)
	}
	if _, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"type": "GCS", "id": "gcs", "bucket": "nope"})); err == nil {
		t.Error("a missing bucket's profile was created")
	}
	gcs, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"type": "GCS", "id": "gcs", "bucket": "gs://cdc", "rootPath": "/streams"}))
	if err != nil {
		t.Fatalf("create the Cloud Storage profile: %v", err)
	}
	bq, err := profiles.Create(ctx, project, formDefaults(pf, map[string]string{"type": "BIGQUERY", "id": "bq"}))
	if err != nil {
		t.Fatalf("create the BigQuery profile: %v", err)
	}
	l, err := profiles.List(ctx, project)
	if err != nil || len(l.Items) != 3 {
		t.Fatalf("Connection profiles = %+v, %v", l, err)
	}
	want := map[string]map[string]string{src: {"Profile type": "MySQL", "Hostname / Bucket": "10.1.2.3:3306", "Connectivity method": "IP allowlisting"},
		gcs: {"Profile type": "Cloud Storage", "Hostname / Bucket": "gs://cdc/streams"}, bq: {"Profile type": "BigQuery"}}
	for _, r := range l.Items {
		for k, v := range want[r.Name] {
			if r.Fields[k] != v {
				t.Errorf("%s: %s = %q, want %q", r.Name, k, r.Fields[k], v)
			}
		}
	}

	// Streams.
	sf := streams.CreateFormFor(ctx, project)
	if !dsOffered(sf, "source", src) || !dsOffered(sf, "destination", gcs) || !dsOffered(sf, "destination", bq) || dsOffered(sf, "source", gcs) {
		t.Errorf("Create stream's profiles: %+v", sf)
	}
	if _, err := streams.Create(ctx, project, formDefaults(sf, map[string]string{"streamId": "to-gcs", "source": src, "destination": gcs, "destType": "GCS"})); err == nil {
		t.Error("a stream whose source does not answer passed validation")
	}
	st, err := streams.Create(ctx, project, formDefaults(sf, map[string]string{"streamId": "to-gcs", "displayName": "Orders to GCS", "source": src,
		"destination": gcs, "destType": "GCS", "format": "json-gzip", "rotationSeconds": "30", "include": "shop\nsales.orders", "force": "on"}))
	if err != nil {
		t.Fatalf("Create stream (Cloud Storage): %v", err)
	}
	got, err := svc.API().GetStream(ctx, &pb.GetStreamRequest{Name: st})
	if err != nil {
		t.Fatal(err)
	}
	g := got.GetDestinationConfig().GetGcsDestinationConfig()
	if g.GetJsonFileFormat().GetCompression() != pb.JsonFileFormat_GZIP || g.GetFileRotationInterval().AsDuration().Seconds() != 30 ||
		len(got.GetSourceConfig().GetMysqlSourceConfig().GetIncludeObjects().GetMysqlDatabases()) != 2 || got.GetBackfillAll() == nil {
		t.Errorf("the created stream: %v", got)
	}
	if _, err := streams.Create(ctx, project, formDefaults(sf, map[string]string{"streamId": "to-gcs-fast", "source": src, "destination": gcs,
		"destType": "GCS", "rotationSeconds": "5", "force": "on"})); err == nil {
		t.Error("a 5-second rotation was accepted")
	}
	stbq, err := streams.Create(ctx, project, formDefaults(sf, map[string]string{"streamId": "to-bq", "source": src, "destination": bq,
		"destType": "BIGQUERY", "datasetMode": "single", "dataset": "cdc", "writeMode": "append", "backfill": "manual", "force": "on"}))
	if err != nil {
		t.Fatalf("Create stream (BigQuery): %v", err)
	}
	if got, _ := svc.API().GetStream(ctx, &pb.GetStreamRequest{Name: stbq}); got.GetBackfillNone() == nil ||
		got.GetDestinationConfig().GetBigqueryDestinationConfig().GetAppendOnly() == nil {
		t.Errorf("the BigQuery stream: %v", got)
	}
	sl, err := streams.List(ctx, project)
	if err != nil || len(sl.Items) != 2 {
		t.Fatalf("Streams = %+v, %v", sl, err)
	}
	for _, r := range sl.Items {
		if r.Fields["Status"] != "Not started" || r.Fields["Source type"] != "MySQL" {
			t.Errorf("%s: %+v", r.Name, r.Fields)
		}
	}
	d, err := streams.Detail(ctx, project, []string{st})
	if err != nil || d.Unavailable != "" || len(d.Sections) != 2 || d.Sections[1].Label != "Objects" ||
		!strings.Contains(consoleDetailText(d), "JSON (gzip compressed)") {
		t.Errorf("the stream's page = %+v, %v", d, err)
	}
	acts := map[string]console.Action{}
	for _, a := range streams.DetailActions(ctx, project, []string{st}) {
		acts[a.ID] = a
	}
	if acts["start"].Unavailable != "" || acts["pause"].Unavailable == "" || acts["resume"].Unavailable == "" || acts["startBackfill"].Label != "Initiate backfill" {
		t.Errorf("a stream not started: %+v", acts)
	}
	if err := streams.ActAt(ctx, project, []string{st}, "start", nil); err == nil {
		t.Error("Start passed the validation of a source that does not answer")
	}
	if err := streams.ActAt(ctx, project, []string{st}, "pause", nil); err == nil {
		t.Error("Pause was allowed on a stream not started")
	}
	if err := streams.ActAt(ctx, project, []string{st}, "startBackfill", map[string]string{dsObjectsField: "missing"}); err == nil {
		t.Error("Initiate backfill of an object the stream does not have")
	}
	if err := streams.ActAt(ctx, project, []string{st}, "edit", map[string]string{"displayName": "Orders v2"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.API().GetStream(ctx, &pb.GetStreamRequest{Name: st}); got.GetDisplayName() != "Orders v2" {
		t.Errorf("after Edit: %q", got.GetDisplayName())
	}
	// A profile a stream uses is not deleted.
	if err := profiles.Delete(ctx, project, src); err == nil {
		t.Error("the source profile was deleted under its streams")
	}
	for _, n := range []string{st, stbq} {
		if err := streams.ActAt(ctx, project, []string{n}, "delete", nil); err != nil {
			t.Fatal(err)
		}
	}
	if sl, _ := streams.List(ctx, project); len(sl.Items) != 0 {
		t.Errorf("after Delete: %+v", sl.Items)
	}
	for _, n := range []string{src, gcs, bq} {
		if err := profiles.Delete(ctx, project, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := private.Delete(ctx, project, pc); err != nil {
		t.Fatal(err)
	}
	// Another project's resources are not this one's.
	if err := private.Delete(ctx, "other", pc); err == nil {
		t.Error("a delete crossed projects")
	}
}

// TestConsoleDatastreamNotStarted: before the API is up the pages say so.
func TestConsoleDatastreamNotStarted(t *testing.T) {
	svc := &datastreamService{}
	for _, p := range []console.Provider{dsStreamsProvider{svc: svc}, dsProfilesProvider{svc: svc}, dsPrivateProvider{svc: svc}} {
		if _, err := p.List(context.Background(), "p"); err == nil || err.Error() != dsNotStarted {
			t.Errorf("%s: %v", p.ID(), err)
		}
	}
}
