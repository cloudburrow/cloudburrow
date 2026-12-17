package datastream

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/linkedin/goavro/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

const parent = "projects/p/locations/us-central1"

// fakeStorage is a Cloud Storage with one bucket, "b".
type fakeStorage struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (f *fakeStorage) Bucket(_ context.Context, bucket string) error {
	if bucket != "b" {
		return errors.New("The specified bucket does not exist.")
	}
	return nil
}

func (f *fakeStorage) Write(_ context.Context, bucket, object, _ string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.objects == nil {
		f.objects = map[string][]byte{}
	}
	f.objects[bucket+"/"+object] = data
	return nil
}

// refuse is a source that never answers.
func refuse(context.Context, string, string, string, string, int) (net.Conn, error) {
	return nil, errors.New("connection refused")
}

func newTest(t *testing.T) (*Server, *fakeStorage) {
	t.Helper()
	fs := &fakeStorage{}
	s, err := NewServer("", Options{Storage: fs, Now: func() time.Time { return time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC) },
		Dial: refuse})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, fs
}

func wantCode(t *testing.T, what string, err error, code codes.Code) {
	t.Helper()
	if got := apierror.From(err).Code; err == nil || got != code {
		t.Fatalf("%s: %v, want %v", what, err, code)
	}
}

func opOK(t *testing.T, op *longrunningpb.Operation, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if !op.GetDone() || op.GetError() != nil || op.GetResponse() == nil {
		t.Fatalf("operation %s: done %v, error %v, response %v", op.GetName(), op.GetDone(), op.GetError(), op.GetResponse())
	}
}

func mysqlProfile() *pb.ConnectionProfile {
	return &pb.ConnectionProfile{DisplayName: "src", Profile: &pb.ConnectionProfile_MysqlProfile{MysqlProfile: &pb.MysqlProfile{
		Hostname: "10.0.0.5", Port: 3306, Username: "ds", Password: "secret"}},
		Connectivity: &pb.ConnectionProfile_StaticServiceIpConnectivity{StaticServiceIpConnectivity: &pb.StaticServiceIpConnectivity{}}}
}

func gcsProfile(bucket string) *pb.ConnectionProfile {
	return &pb.ConnectionProfile{DisplayName: "dst", Profile: &pb.ConnectionProfile_GcsProfile{GcsProfile: &pb.GcsProfile{Bucket: bucket, RootPath: "/root"}}}
}

func TestConnectionProfiles(t *testing.T) {
	s, _ := newTest(t)
	ctx := context.Background()
	// A source profile without force is tested: nothing answers here.
	_, err := s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "src",
		ConnectionProfile: mysqlProfile()})
	if err == nil {
		t.Fatal("an unreachable source was created without force")
	}
	op, err := s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "src",
		ConnectionProfile: mysqlProfile(), Force: true})
	opOK(t, op, err)
	got, err := s.GetConnectionProfile(ctx, &pb.GetConnectionProfileRequest{Name: parent + "/connectionProfiles/src"})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetMysqlProfile().GetPassword() != "" {
		t.Error("the password is input only")
	}
	if s.profiles[parent+"/connectionProfiles/src"].GetMysqlProfile().GetPassword() != "secret" {
		t.Error("the stored profile lost its password")
	}
	// The bucket is checked.
	_, err = s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "dst", ConnectionProfile: gcsProfile("nope")})
	wantCode(t, "a missing bucket", err, codes.FailedPrecondition)
	op, err = s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "dst", ConnectionProfile: gcsProfile("b")})
	opOK(t, op, err)
	_, err = s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "dst", ConnectionProfile: gcsProfile("b")})
	wantCode(t, "a duplicate", err, codes.AlreadyExists)
	// validate_only makes nothing.
	op, err = s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "v", ConnectionProfile: gcsProfile("b"), ValidateOnly: true})
	opOK(t, op, err)
	if _, ok := s.profiles[parent+"/connectionProfiles/v"]; ok {
		t.Error("validate_only created the profile")
	}
	// Bad IDs, parents and unserved sources.
	_, err = s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "Bad_ID", ConnectionProfile: gcsProfile("b")})
	wantCode(t, "a bad ID", err, codes.InvalidArgument)
	_, err = s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: "projects/p/locations/mars", ConnectionProfileId: "x", ConnectionProfile: gcsProfile("b")})
	wantCode(t, "a bad location", err, codes.InvalidArgument)
	_, err = s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "ora", Force: true,
		ConnectionProfile: &pb.ConnectionProfile{Profile: &pb.ConnectionProfile_OracleProfile{OracleProfile: &pb.OracleProfile{Hostname: "h"}}}})
	wantCode(t, "Oracle", err, codes.Unimplemented)
	// List, update with a mask, delete.
	list, err := s.ListConnectionProfiles(ctx, &pb.ListConnectionProfilesRequest{Parent: parent})
	if err != nil || len(list.GetConnectionProfiles()) != 2 {
		t.Fatalf("list: %v %v", list, err)
	}
	op, err = s.UpdateConnectionProfile(ctx, &pb.UpdateConnectionProfileRequest{Force: true,
		ConnectionProfile: &pb.ConnectionProfile{Name: parent + "/connectionProfiles/src", DisplayName: "renamed"},
		UpdateMask:        &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	opOK(t, op, err)
	if p := s.profiles[parent+"/connectionProfiles/src"]; p.GetDisplayName() != "renamed" || p.GetMysqlProfile().GetPassword() != "secret" {
		t.Errorf("after update: %v", p)
	}
	_, err = s.UpdateConnectionProfile(ctx, &pb.UpdateConnectionProfileRequest{Force: true,
		ConnectionProfile: &pb.ConnectionProfile{Name: parent + "/connectionProfiles/src"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name"}}})
	wantCode(t, "an update of the name", err, codes.InvalidArgument)
	op, err = s.DeleteConnectionProfile(ctx, &pb.DeleteConnectionProfileRequest{Name: parent + "/connectionProfiles/dst"})
	opOK(t, op, err)
	_, err = s.GetConnectionProfile(ctx, &pb.GetConnectionProfileRequest{Name: parent + "/connectionProfiles/dst"})
	wantCode(t, "a deleted profile", err, codes.NotFound)
}

func TestPrivateConnectionsAndRoutes(t *testing.T) {
	s, _ := newTest(t)
	ctx := context.Background()
	mk := func(id, subnet string) (*longrunningpb.Operation, error) {
		return s.CreatePrivateConnection(ctx, &pb.CreatePrivateConnectionRequest{Parent: parent, PrivateConnectionId: id,
			PrivateConnection: &pb.PrivateConnection{VpcPeeringConfig: &pb.VpcPeeringConfig{Vpc: "projects/p/global/networks/default", Subnet: subnet}}})
	}
	for _, bad := range []string{"10.0.0.0/24", "10.0.0.4/29", "100.64.0.8/29", "8.8.8.0/29", "nonsense"} {
		_, err := mk("bad", bad)
		wantCode(t, "subnet "+bad, err, codes.InvalidArgument)
	}
	op, err := mk("pc1", "10.1.0.0/29")
	opOK(t, op, err)
	_, err = mk("pc2", "10.1.0.0/29")
	wantCode(t, "an overlapping subnet", err, codes.FailedPrecondition)
	for i, sub := range []string{"10.2.0.0/29", "10.3.0.0/29", "10.4.0.0/29", "10.5.0.0/29"} {
		op, err := mk("pc"+string(rune('a'+i)), sub)
		opOK(t, op, err)
	}
	_, err = mk("pc6", "10.6.0.0/29")
	wantCode(t, "the sixth private connection", err, codes.ResourceExhausted)
	pc := parent + "/privateConnections/pc1"
	if got, _ := s.GetPrivateConnection(ctx, &pb.GetPrivateConnectionRequest{Name: pc}); got.GetState() != pb.PrivateConnection_CREATED {
		t.Errorf("state %v", got.GetState())
	}
	op, err = s.CreateRoute(ctx, &pb.CreateRouteRequest{Parent: pc, RouteId: "r1", Route: &pb.Route{DestinationAddress: "db.internal", DestinationPort: 3306}})
	opOK(t, op, err)
	routes, err := s.ListRoutes(ctx, &pb.ListRoutesRequest{Parent: pc})
	if err != nil || len(routes.GetRoutes()) != 1 {
		t.Fatalf("routes: %v %v", routes, err)
	}
	_, err = s.DeletePrivateConnection(ctx, &pb.DeletePrivateConnectionRequest{Name: pc})
	wantCode(t, "a delete with routes", err, codes.FailedPrecondition)
	op, err = s.DeletePrivateConnection(ctx, &pb.DeletePrivateConnectionRequest{Name: pc, Force: true})
	opOK(t, op, err)
	if len(s.routes) != 0 {
		t.Error("force left the routes")
	}
	ips, err := s.FetchStaticIps(ctx, &pb.FetchStaticIpsRequest{Name: parent})
	if err != nil || len(ips.GetStaticIps()) == 0 {
		t.Errorf("static IPs: %v %v", ips, err)
	}
}

func setupStream(t *testing.T, s *Server, dest *pb.DestinationConfig) string {
	t.Helper()
	ctx := context.Background()
	for id, p := range map[string]*pb.ConnectionProfile{"src": mysqlProfile(), "dst": gcsProfile("b"),
		"bq": {Profile: &pb.ConnectionProfile_BigqueryProfile{BigqueryProfile: &pb.BigQueryProfile{}}}} {
		if _, err := s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: id, ConnectionProfile: p, Force: true}); err != nil {
			t.Fatal(id, err)
		}
	}
	op, err := s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "st", Force: true, Stream: &pb.Stream{DisplayName: "st",
		SourceConfig: &pb.SourceConfig{SourceConnectionProfile: parent + "/connectionProfiles/src",
			SourceStreamConfig: &pb.SourceConfig_MysqlSourceConfig{MysqlSourceConfig: &pb.MysqlSourceConfig{}}},
		DestinationConfig: dest}})
	opOK(t, op, err)
	return parent + "/streams/st"
}

func gcsDest() *pb.DestinationConfig {
	return &pb.DestinationConfig{DestinationConnectionProfile: parent + "/connectionProfiles/dst",
		DestinationStreamConfig: &pb.DestinationConfig_GcsDestinationConfig{GcsDestinationConfig: &pb.GcsDestinationConfig{
			Path: "/cdc", FileFormat: &pb.GcsDestinationConfig_JsonFileFormat{JsonFileFormat: &pb.JsonFileFormat{}}}}}
}

func TestStreams(t *testing.T) {
	s, _ := newTest(t)
	ctx := context.Background()
	name := setupStream(t, s, gcsDest())
	st, err := s.GetStream(ctx, &pb.GetStreamRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if st.GetState() != pb.Stream_NOT_STARTED || st.GetBackfillAll() == nil {
		t.Errorf("a new stream: state %v, backfill %v", st.GetState(), st.GetBackfillStrategy())
	}
	// Wrong profile kinds and rotation intervals are refused.
	_, err = s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "bad", Force: true, Stream: &pb.Stream{
		SourceConfig: &pb.SourceConfig{SourceConnectionProfile: parent + "/connectionProfiles/dst",
			SourceStreamConfig: &pb.SourceConfig_MysqlSourceConfig{MysqlSourceConfig: &pb.MysqlSourceConfig{}}},
		DestinationConfig: gcsDest()}})
	wantCode(t, "a GCS profile as source", err, codes.InvalidArgument)
	d := gcsDest()
	d.GetGcsDestinationConfig().FileRotationInterval = durationpb.New(5 * time.Second)
	_, err = s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "bad", Force: true, Stream: &pb.Stream{
		SourceConfig: &pb.SourceConfig{SourceConnectionProfile: parent + "/connectionProfiles/src",
			SourceStreamConfig: &pb.SourceConfig_MysqlSourceConfig{MysqlSourceConfig: &pb.MysqlSourceConfig{}}},
		DestinationConfig: d}})
	wantCode(t, "a 5s rotation", err, codes.InvalidArgument)
	// A profile a stream uses cannot be deleted.
	_, err = s.DeleteConnectionProfile(ctx, &pb.DeleteConnectionProfileRequest{Name: parent + "/connectionProfiles/src"})
	wantCode(t, "a used profile's delete", err, codes.FailedPrecondition)
	// Only a running stream pauses.
	_, err = s.UpdateStream(ctx, &pb.UpdateStreamRequest{Stream: &pb.Stream{Name: name, State: pb.Stream_PAUSED},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}}})
	wantCode(t, "pausing a stream that never ran", err, codes.FailedPrecondition)
	// Starting it validates the source, which does not answer.
	op, err := s.UpdateStream(ctx, &pb.UpdateStreamRequest{Stream: &pb.Stream{Name: name, State: pb.Stream_RUNNING},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}}})
	if err == nil && op.GetError() == nil {
		t.Fatal("a stream whose source does not answer started")
	}
	// A label update.
	op, err = s.UpdateStream(ctx, &pb.UpdateStreamRequest{Stream: &pb.Stream{Name: name, Labels: map[string]string{"a": "b"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
	opOK(t, op, err)
	if got, _ := s.GetStream(ctx, &pb.GetStreamRequest{Name: name}); got.GetLabels()["a"] != "b" || got.GetState() != pb.Stream_NOT_STARTED {
		t.Errorf("after update: %v", got)
	}
	// Stream objects.
	objs, err := s.ListStreamObjects(ctx, &pb.ListStreamObjectsRequest{Parent: name})
	if err != nil || len(objs.GetStreamObjects()) != 0 {
		t.Errorf("objects: %v %v", objs, err)
	}
	r := &runner{s: s, name: name}
	tb := &table{Schema: "shop", Name: "orders", Columns: []column{{Name: "id", Type: "int", PK: true}}}
	if added := r.ensureObjects([]*table{tb}, nil); len(added) != 1 {
		t.Fatalf("ensureObjects: %v", added)
	}
	o, err := s.LookupStreamObject(ctx, &pb.LookupStreamObjectRequest{Parent: name, SourceObjectIdentifier: &pb.SourceObjectIdentifier{
		SourceIdentifier: &pb.SourceObjectIdentifier_MysqlIdentifier{MysqlIdentifier: &pb.SourceObjectIdentifier_MysqlObjectIdentifier{Database: "shop", Table: "orders"}}}})
	if err != nil || o.GetDisplayName() != "shop.orders" || o.GetBackfillJob().GetState() != pb.BackfillJob_NOT_STARTED {
		t.Fatalf("lookup: %v %v", o, err)
	}
	_, err = s.StartBackfillJob(ctx, &pb.StartBackfillJobRequest{Object: o.GetName()})
	wantCode(t, "a backfill of a stream that is not running", err, codes.FailedPrecondition)
	_, err = s.StopBackfillJob(ctx, &pb.StopBackfillJobRequest{Object: o.GetName()})
	wantCode(t, "stopping a backfill that is not running", err, codes.FailedPrecondition)
	op, err = s.DeleteStream(ctx, &pb.DeleteStreamRequest{Name: name})
	opOK(t, op, err)
	if len(s.objects) != 0 {
		t.Error("the stream's objects outlived it")
	}
}

func TestPersistence(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "datastream.json")
	s, err := NewServer(state, Options{Storage: &fakeStorage{}})
	if err != nil {
		t.Fatal(err)
	}
	setupStream(t, s, gcsDest())
	s.Close()
	again, err := NewServer(state, Options{Storage: &fakeStorage{}})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if _, err := again.GetStream(context.Background(), &pb.GetStreamRequest{Name: parent + "/streams/st"}); err != nil {
		t.Fatal(err)
	}
	if again.profiles[parent+"/connectionProfiles/src"].GetMysqlProfile().GetPassword() != "secret" {
		t.Error("the password did not survive a restart")
	}
}

func TestScope(t *testing.T) {
	st := &pb.Stream{SourceConfig: &pb.SourceConfig{SourceStreamConfig: &pb.SourceConfig_MysqlSourceConfig{MysqlSourceConfig: &pb.MysqlSourceConfig{
		IncludeObjects: &pb.MysqlRdbms{MysqlDatabases: []*pb.MysqlDatabase{{Database: "shop"}}},
		ExcludeObjects: &pb.MysqlRdbms{MysqlDatabases: []*pb.MysqlDatabase{{Database: "shop", MysqlTables: []*pb.MysqlTable{
			{Table: "secret"}, {Table: "users", MysqlColumns: []*pb.MysqlColumn{{Column: "password"}}}}}}}}}}}
	sc := newScope(st)
	users := &table{Schema: "shop", Name: "users", Columns: []column{{Name: "id"}, {Name: "password"}}}
	for _, c := range []struct {
		t    *table
		want bool
	}{{users, true}, {&table{Schema: "shop", Name: "secret"}, false}, {&table{Schema: "other", Name: "x"}, false}, {&table{Schema: "mysql", Name: "user"}, false}} {
		if got := sc.includes(c.t); got != c.want {
			t.Errorf("includes(%s) = %v", c.t.key(), got)
		}
	}
	if got := sc.columns(users); len(got.Columns) != 1 || got.Columns[0].Name != "id" || len(got.all()) != 2 {
		t.Errorf("columns: %+v", got)
	}
}

func TestFilesAndRecords(t *testing.T) {
	tb := &table{Schema: "shop", Name: "orders", Columns: []column{{Name: "id", Type: "int", PK: true}, {Name: "note", Type: "varchar"}}}
	when := time.Date(2026, 12, 16, 9, 7, 3, 0, time.UTC)
	got := filePath("root/cdc", tb, when, strings.Repeat("a", 40), mysqlCDC, 1, 2, fileFormat{gzip: true})
	want := "root/cdc/shop_orders/2026/12/16/09/07/" + strings.Repeat("a", 40) + "_mysql-cdc-binlog_"
	if !strings.HasPrefix(got, want) || !strings.HasSuffix(got, ".jsonl.gz") {
		t.Errorf("filePath = %s, want %s…jsonl.gz", got, want)
	}
	e := event{c: change{table: tb, readMethod: mysqlCDC, changeType: "INSERT", values: map[string]any{"id": int64(7), "note": "hi"},
		sourceTime: when, meta: map[string]any{"log_file": "binlog.000001", "log_position": int64(42)}},
		stream: parent + "/streams/st", uuid: "u", readTime: when, mysql: true}
	data, ctype, err := fileFormat{gzip: true}.encode(tb, true, false, []event{e})
	if err != nil {
		t.Fatal(err)
	}
	if ctype == "" {
		t.Error("no content type")
	}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(zr)
	var rec map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &rec); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	meta, _ := rec["source_metadata"].(map[string]any)
	payload, _ := rec["payload"].(map[string]any)
	if rec["read_method"] != mysqlCDC || rec["object"] != "shop_orders" && rec["object"] != "shop.orders" || meta["change_type"] != "INSERT" ||
		meta["log_file"] != "binlog.000001" || payload["note"] != "hi" {
		t.Errorf("record: %s", raw)
	}
	// BigQuery: merge mode's metadata, and append-only's.
	schema := bqSchema(tb, true, true)
	md := schema[len(schema)-1]
	if md.Name != "datastream_metadata" || len(md.Fields) != 2 {
		t.Errorf("merge metadata: %+v", md)
	}
	if md := bqSchema(tb, true, false); len(md[len(md)-1].Fields) != 5 {
		t.Errorf("append-only metadata: %+v", md[len(md)-1])
	}
	row := e.bqRow(true, 1)
	if row["_deleted"] != false || row["id"] != int64(7) {
		t.Errorf("row: %v", row)
	}
	e.c.changeType = "DELETE"
	if row := e.bqRow(true, 2); row["_deleted"] != true {
		t.Errorf("a delete's row: %v", row)
	}
	if got := bqName("a.b$c"); got != "a_b_c" {
		t.Errorf("bqName = %s", got)
	}
}

// pgMsg builds pgoutput messages.
func pgRel(oid uint32, schema, name string, cols ...string) []byte {
	b := []byte{'R'}
	b = binary.BigEndian.AppendUint32(b, oid)
	b = append(append(b, schema...), 0)
	b = append(append(b, name...), 0)
	b = append(b, 'd')
	b = binary.BigEndian.AppendUint16(b, uint16(len(cols)))
	for i, c := range cols {
		flag := byte(0)
		if i == 0 {
			flag = 1
		}
		b = append(b, flag)
		b = append(append(b, c...), 0)
		b = binary.BigEndian.AppendUint32(b, 25) // text
		b = binary.BigEndian.AppendUint32(b, 0xffffffff)
	}
	return b
}

func pgTuple(vals ...any) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(vals)))
	for _, v := range vals {
		switch x := v.(type) {
		case nil:
			b = append(b, 'n')
		case string:
			b = append(b, 't')
			b = binary.BigEndian.AppendUint32(b, uint32(len(x)))
			b = append(b, x...)
		}
	}
	return b
}

func TestPgoutput(t *testing.T) {
	p := &pgSource{relations: map[uint32]*pgRelation{}}
	r := p.relation(pgRel(16384, "public", "items", "id", "name")[1:])
	if r == nil || r.schema != "public" || len(r.cols) != 2 {
		t.Fatalf("relation: %+v", r)
	}
	tb := &table{Schema: "public", Name: "items", Columns: []column{{Name: "id", Type: "text", PK: true}, {Name: "name", Type: "text"}}}
	lookup := func(schema, name string, _ bool) *table {
		if schema == "public" && name == "items" {
			return tb
		}
		return nil
	}
	ins := append(binary.BigEndian.AppendUint32([]byte{'I'}, 16384), 'N')
	ins = append(ins, pgTuple("1", "apple")...)
	cs, err := p.rowChange(ins, "0/10", "7", time.Unix(0, 0), lookup)
	if err != nil || len(cs) != 1 || cs[0].changeType != "INSERT" || cs[0].values["name"] != "apple" {
		t.Fatalf("insert: %+v %v", cs, err)
	}
	// An update of the key: DELETE of the old row, then INSERT.
	upd := append(binary.BigEndian.AppendUint32([]byte{'U'}, 16384), 'K')
	upd = append(upd, pgTuple("1", nil)...)
	upd = append(upd, 'N')
	upd = append(upd, pgTuple("2", "apple")...)
	cs, err = p.rowChange(upd, "0/20", "8", time.Unix(0, 0), lookup)
	if err != nil || len(cs) != 2 || cs[0].changeType != "DELETE" || cs[1].changeType != "INSERT" {
		t.Fatalf("key update: %+v %v", cs, err)
	}
	upd = append(binary.BigEndian.AppendUint32([]byte{'U'}, 16384), 'N')
	upd = append(upd, pgTuple("2", "pear")...)
	cs, err = p.rowChange(upd, "0/30", "9", time.Unix(0, 0), lookup)
	if err != nil || len(cs) != 1 || cs[0].changeType != "UPDATE" || cs[0].values["name"] != "pear" {
		t.Fatalf("update: %+v %v", cs, err)
	}
	del := append(binary.BigEndian.AppendUint32([]byte{'D'}, 16384), 'K')
	del = append(del, pgTuple("2", nil)...)
	cs, err = p.rowChange(del, "0/40", "10", time.Unix(0, 0), lookup)
	if err != nil || len(cs) != 1 || cs[0].changeType != "DELETE" || cs[0].values["id"] != "2" {
		t.Fatalf("delete: %+v %v", cs, err)
	}
	if parseLSN("1/A") != 1<<32|10 || parseLSN("bad") != 0 {
		t.Error("parseLSN")
	}
}

func TestUpdateMask(t *testing.T) {
	cur := mysqlProfile()
	in := &pb.ConnectionProfile{Profile: &pb.ConnectionProfile_MysqlProfile{MysqlProfile: &pb.MysqlProfile{Hostname: "new"}}}
	if err := applyPath(cur, in, "mysqlProfile.hostname", profileFields); err != nil {
		t.Fatal(err)
	}
	if cur.GetMysqlProfile().GetHostname() != "new" || cur.GetMysqlProfile().GetUsername() != "ds" {
		t.Errorf("after mask: %v", cur)
	}
	if err := applyPath(cur, in, "name", profileFields); err == nil {
		t.Error("name is not updatable")
	}
}

// TestStreamLimits: a PostgreSQL source's slot and publication are
// required and the slot cannot change; rule sets and customer-managed
// keys are 501; a project has at most 200 streams in a region.
func TestStreamLimits(t *testing.T) {
	s, _ := newTest(t)
	ctx := context.Background()
	setupStream(t, s, gcsDest())
	pg := &pb.ConnectionProfile{Profile: &pb.ConnectionProfile_PostgresqlProfile{PostgresqlProfile: &pb.PostgresqlProfile{
		Hostname: "10.0.0.6", Port: 5432, Username: "u", Password: "p", Database: "d"}},
		Connectivity: &pb.ConnectionProfile_StaticServiceIpConnectivity{StaticServiceIpConnectivity: &pb.StaticServiceIpConnectivity{}}}
	if _, err := s.CreateConnectionProfile(ctx, &pb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "pg", ConnectionProfile: pg, Force: true}); err != nil {
		t.Fatal(err)
	}
	pgStream := func(slot, pub string) *pb.Stream {
		return &pb.Stream{SourceConfig: &pb.SourceConfig{SourceConnectionProfile: parent + "/connectionProfiles/pg",
			SourceStreamConfig: &pb.SourceConfig_PostgresqlSourceConfig{PostgresqlSourceConfig: &pb.PostgresqlSourceConfig{ReplicationSlot: slot, Publication: pub}}},
			DestinationConfig: gcsDest()}
	}
	_, err := s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "noslot", Force: true, Stream: pgStream("", "pub")})
	wantCode(t, "no replication slot", err, codes.InvalidArgument)
	_, err = s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "nopub", Force: true, Stream: pgStream("slot", "")})
	wantCode(t, "no publication", err, codes.InvalidArgument)
	op, err := s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "pgs", Force: true, Stream: pgStream("slot", "pub")})
	opOK(t, op, err)
	next := pgStream("other", "pub")
	next.Name = parent + "/streams/pgs"
	_, err = s.UpdateStream(ctx, &pb.UpdateStreamRequest{Stream: next, Force: true,
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"source_config.postgresql_source_config.replication_slot"}}})
	wantCode(t, "a new replication slot", err, codes.InvalidArgument)

	rules := pgStream("s2", "pub")
	rules.RuleSets = []*pb.Stream_RuleSet{{}}
	_, err = s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "rules", Force: true, Stream: rules})
	wantCode(t, "rule sets", err, codes.Unimplemented)
	key := "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k"
	cmek := pgStream("s3", "pub")
	cmek.CustomerManagedEncryptionKey = &key
	_, err = s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "cmek", Force: true, Stream: cmek})
	wantCode(t, "a customer-managed key", err, codes.Unimplemented)

	// The quota: two streams exist, 198 more fit.
	for i := 0; i < maxStreams-2; i++ {
		op, err := s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "q" + strconv.Itoa(i), Force: true, Stream: pgStream("q"+strconv.Itoa(i), "pub")})
		opOK(t, op, err)
	}
	_, err = s.CreateStream(ctx, &pb.CreateStreamRequest{Parent: parent, StreamId: "over", Force: true, Stream: pgStream("over", "pub")})
	wantCode(t, "the 201st stream", err, codes.ResourceExhausted)
}

// TestAvroFile: an Avro file is an object container file of Datastream's
// record (uuid, read_method, source_metadata, payload) that reads back.
func TestAvroFile(t *testing.T) {
	tb := &table{Schema: "shop", Name: "orders", Columns: []column{{Name: "id", Type: "int", PK: true}, {Name: "note", Type: "varchar"}}}
	when := time.Date(2026, 12, 16, 9, 7, 3, 0, time.UTC)
	e := event{c: change{table: tb, readMethod: mysqlCDC, changeType: "INSERT", values: map[string]any{"id": int64(7), "note": "hi"},
		sourceTime: when, meta: map[string]any{"log_file": "binlog.000001", "log_position": int64(42)}},
		stream: parent + "/streams/st", uuid: "u", readTime: when, mysql: true}
	data, _, err := fileFormat{avro: true}.encode(tb, true, false, []event{e})
	if err != nil {
		t.Fatal(err)
	}
	r, err := goavro.NewOCFReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for r.Scan() {
		rec, err := r.Read()
		if err != nil {
			t.Fatal(err)
		}
		m, _ := rec.(map[string]any)
		if m["uuid"] != "u" || m["read_method"] != mysqlCDC {
			t.Errorf("record: %v", m)
		}
		n++
	}
	if n != 1 {
		t.Errorf("%d records, want 1", n)
	}
}
