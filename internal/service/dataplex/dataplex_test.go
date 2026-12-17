package dataplex

import (
	"context"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

type fakeProjects map[string]int64

func (f fakeProjects) Project(ref string) (string, int64, bool) {
	for id, n := range f {
		if ref == id || ref == itoa(n) {
			return id, n, true
		}
	}
	return "", 0, false
}

func itoa(n int64) string {
	var b []byte
	if n == 0 {
		return "0"
	}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func newTestServer(t *testing.T) *Server {
	t.Helper()
	s := NewServer(store.NewMemory(), fakeProjects{"proj-a": 1234, "proj-b": 5678})
	s.now = func() time.Time { return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) }
	return s
}

func code(err error) codes.Code { return status.Code(err) }

// done polls an operation as a client's Wait does.
func done(t *testing.T, s *Server, op *longrunningpb.Operation) *longrunningpb.Operation {
	t.Helper()
	if op.GetDone() {
		t.Fatalf("operation %s is done when returned; it settles at the next call", op.GetName())
	}
	got, err := s.Operations().GetOperation(context.Background(), &longrunningpb.GetOperationRequest{Name: op.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if !got.GetDone() {
		t.Fatalf("operation %s not done after a poll", op.GetName())
	}
	if e := got.GetError(); e != nil {
		t.Fatalf("operation %s failed: %v", op.GetName(), e)
	}
	return got
}

const parent = "projects/proj-a/locations/us-central1"

func mkLake(t *testing.T, s *Server, id string) string {
	t.Helper()
	op, err := s.CreateLake(context.Background(), &pb.CreateLakeRequest{Parent: parent, LakeId: id, Lake: &pb.Lake{DisplayName: "Lake " + id}})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, op)
	return parent + "/lakes/" + id
}

func mkZone(t *testing.T, s *Server, lake, id string, typ pb.Zone_Type) string {
	t.Helper()
	op, err := s.CreateZone(context.Background(), &pb.CreateZoneRequest{Parent: lake, ZoneId: id, Zone: &pb.Zone{Type: typ,
		ResourceSpec: &pb.Zone_ResourceSpec{LocationType: pb.Zone_ResourceSpec_SINGLE_REGION}, DiscoverySpec: &pb.Zone_DiscoverySpec{}}})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, op)
	return lake + "/zones/" + id
}

func mkAsset(t *testing.T, s *Server, zone, id string, typ pb.Asset_ResourceSpec_Type, resource string) string {
	t.Helper()
	op, err := s.CreateAsset(context.Background(), &pb.CreateAssetRequest{Parent: zone, AssetId: id, Asset: &pb.Asset{
		ResourceSpec: &pb.Asset_ResourceSpec{Type: typ, Name: resource}, DiscoverySpec: &pb.Asset_DiscoverySpec{}}})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, op)
	return zone + "/assets/" + id
}

// TestLakeZoneAssetLifecycle (#3041): a lake, zone and asset are created
// through operations that settle at the next call, read with their
// counts, listed, updated by mask and deleted children first.
func TestLakeZoneAssetLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(t)
	op, err := s.CreateLake(ctx, &pb.CreateLakeRequest{Parent: parent, LakeId: "sales", Lake: &pb.Lake{DisplayName: "Sales", Labels: map[string]string{"team": "a"}}})
	if err != nil {
		t.Fatal(err)
	}
	md := &pb.OperationMetadata{}
	if err := op.GetMetadata().UnmarshalTo(md); err != nil || md.GetVerb() != "create" || md.GetTarget() != parent+"/lakes/sales" {
		t.Fatalf("metadata %v, %v", md, err)
	}
	got := done(t, s, op)
	l := &pb.Lake{}
	if err := got.GetResponse().UnmarshalTo(l); err != nil || l.GetState() != pb.State_ACTIVE || l.GetUid() == "" {
		t.Fatalf("lake %v, %v", l, err)
	}
	if l.GetServiceAccount() != "service-1234@gcp-sa-dataplex.iam.gserviceaccount.com" {
		t.Errorf("service account %q", l.GetServiceAccount())
	}
	if _, err := s.CreateLake(ctx, &pb.CreateLakeRequest{Parent: parent, LakeId: "sales", Lake: &pb.Lake{}}); code(err) != codes.AlreadyExists {
		t.Errorf("duplicate lake = %v", err)
	}
	for _, bad := range []string{"Sales", "1sales", "sales-", strings.Repeat("a", 64), ""} {
		if _, err := s.CreateLake(ctx, &pb.CreateLakeRequest{Parent: parent, LakeId: bad, Lake: &pb.Lake{}}); code(err) != codes.InvalidArgument {
			t.Errorf("lake id %q = %v", bad, err)
		}
	}
	if _, err := s.CreateLake(ctx, &pb.CreateLakeRequest{Parent: "projects/proj-a/locations/mars-north1", LakeId: "x", Lake: &pb.Lake{}}); code(err) != codes.InvalidArgument {
		t.Errorf("unknown region = %v", err)
	}
	lake := parent + "/lakes/sales"
	zone := mkZone(t, s, lake, "raw", pb.Zone_RAW)
	if _, err := s.CreateZone(ctx, &pb.CreateZoneRequest{Parent: lake, ZoneId: "default", Zone: &pb.Zone{Type: pb.Zone_RAW,
		ResourceSpec: &pb.Zone_ResourceSpec{LocationType: pb.Zone_ResourceSpec_SINGLE_REGION}, DiscoverySpec: &pb.Zone_DiscoverySpec{}}}); code(err) != codes.InvalidArgument {
		t.Errorf("reserved zone id = %v", err)
	}
	if _, err := s.CreateZone(ctx, &pb.CreateZoneRequest{Parent: lake, ZoneId: "notype", Zone: &pb.Zone{
		ResourceSpec: &pb.Zone_ResourceSpec{LocationType: pb.Zone_ResourceSpec_SINGLE_REGION}, DiscoverySpec: &pb.Zone_DiscoverySpec{}}}); code(err) != codes.InvalidArgument {
		t.Errorf("zone without a type = %v", err)
	}
	if _, err := s.CreateZone(ctx, &pb.CreateZoneRequest{Parent: lake, ZoneId: "disc", Zone: &pb.Zone{Type: pb.Zone_RAW,
		ResourceSpec: &pb.Zone_ResourceSpec{LocationType: pb.Zone_ResourceSpec_SINGLE_REGION}, DiscoverySpec: &pb.Zone_DiscoverySpec{Enabled: true}}}); code(err) != codes.Unimplemented {
		t.Errorf("zone with discovery = %v, want UNIMPLEMENTED", err)
	}
	// A zone ID is unique across the project's lakes in every location.
	other := "projects/proj-a/locations/europe-west1"
	op, err = s.CreateLake(ctx, &pb.CreateLakeRequest{Parent: other, LakeId: "eu", Lake: &pb.Lake{}})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, op)
	if _, err := s.CreateZone(ctx, &pb.CreateZoneRequest{Parent: other + "/lakes/eu", ZoneId: "raw", Zone: &pb.Zone{Type: pb.Zone_RAW,
		ResourceSpec: &pb.Zone_ResourceSpec{LocationType: pb.Zone_ResourceSpec_SINGLE_REGION}, DiscoverySpec: &pb.Zone_DiscoverySpec{}}}); code(err) != codes.AlreadyExists {
		t.Errorf("zone id taken in another lake = %v", err)
	}

	asset := mkAsset(t, s, zone, "files", pb.Asset_ResourceSpec_STORAGE_BUCKET, "projects/proj-a/buckets/sales-files")
	a, err := s.GetAsset(ctx, &pb.GetAssetRequest{Name: asset})
	if err != nil {
		t.Fatal(err)
	}
	if a.GetResourceSpec().GetName() != "sales-files" || a.GetResourceSpec().GetReadAccessMode() != pb.Asset_ResourceSpec_DIRECT ||
		a.GetResourceStatus().GetState() != pb.Asset_ResourceStatus_READY || a.GetDiscoveryStatus().GetState() != pb.Asset_DiscoveryStatus_DISABLED {
		t.Errorf("asset %v", a)
	}
	ds := mkAsset(t, s, zone, "tables", pb.Asset_ResourceSpec_BIGQUERY_DATASET, "projects/1234/datasets/sales")
	if a, _ := s.GetAsset(ctx, &pb.GetAssetRequest{Name: ds}); a.GetResourceSpec().GetName() != "projects/proj-a/datasets/sales" {
		t.Errorf("dataset asset resource %q", a.GetResourceSpec().GetName())
	}
	if _, err := s.CreateAsset(ctx, &pb.CreateAssetRequest{Parent: zone, AssetId: "again", Asset: &pb.Asset{
		ResourceSpec: &pb.Asset_ResourceSpec{Type: pb.Asset_ResourceSpec_STORAGE_BUCKET, Name: "sales-files"}}}); code(err) != codes.AlreadyExists {
		t.Errorf("a bucket in two assets = %v", err)
	}
	if _, err := s.CreateAsset(ctx, &pb.CreateAssetRequest{Parent: zone, AssetId: "bad", Asset: &pb.Asset{
		ResourceSpec: &pb.Asset_ResourceSpec{Type: pb.Asset_ResourceSpec_BIGQUERY_DATASET, Name: "sales"}}}); code(err) != codes.InvalidArgument {
		t.Errorf("a dataset without its project = %v", err)
	}

	gotLake, err := s.GetLake(ctx, &pb.GetLakeRequest{Name: "projects/1234/locations/us-central1/lakes/sales"})
	if err != nil || gotLake.GetAssetStatus().GetActiveAssets() != 2 {
		t.Fatalf("lake by project number: %v, %v", gotLake, err)
	}
	z, err := s.GetZone(ctx, &pb.GetZoneRequest{Name: zone})
	if err != nil || z.GetAssetStatus().GetActiveAssets() != 2 || z.GetState() != pb.State_ACTIVE {
		t.Fatalf("zone %v, %v", z, err)
	}
	lakes, err := s.ListLakes(ctx, &pb.ListLakesRequest{Parent: parent})
	if err != nil || len(lakes.GetLakes()) != 1 {
		t.Fatalf("lakes %v, %v", lakes, err)
	}
	assets, err := s.ListAssets(ctx, &pb.ListAssetsRequest{Parent: zone, PageSize: 1})
	if err != nil || len(assets.GetAssets()) != 1 || assets.GetNextPageToken() == "" {
		t.Fatalf("assets page 1 %v, %v", assets, err)
	}
	next, err := s.ListAssets(ctx, &pb.ListAssetsRequest{Parent: zone, PageSize: 1, PageToken: assets.GetNextPageToken()})
	if err != nil || len(next.GetAssets()) != 1 || next.GetNextPageToken() != "" || next.GetAssets()[0].GetName() == assets.GetAssets()[0].GetName() {
		t.Fatalf("assets page 2 %v, %v", next, err)
	}

	op, err = s.UpdateLake(ctx, &pb.UpdateLakeRequest{Lake: &pb.Lake{Name: lake, Description: "all sales"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
	if err != nil {
		t.Fatal(err)
	}
	up := &pb.Lake{}
	if err := done(t, s, op).GetResponse().UnmarshalTo(up); err != nil || up.GetDescription() != "all sales" || up.GetDisplayName() != "Sales" {
		t.Errorf("updated lake %v, %v", up, err)
	}
	if _, err := s.UpdateLake(ctx, &pb.UpdateLakeRequest{Lake: &pb.Lake{Name: lake}}); code(err) != codes.InvalidArgument {
		t.Errorf("update without a mask = %v", err)
	}
	if _, err := s.UpdateZone(ctx, &pb.UpdateZoneRequest{Zone: &pb.Zone{Name: zone, Type: pb.Zone_CURATED},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"type"}}}); code(err) != codes.InvalidArgument {
		t.Errorf("zone type update = %v", err)
	}

	if _, err := s.DeleteLake(ctx, &pb.DeleteLakeRequest{Name: lake}); code(err) != codes.FailedPrecondition {
		t.Errorf("delete a lake with zones = %v", err)
	}
	if _, err := s.DeleteZone(ctx, &pb.DeleteZoneRequest{Name: zone}); code(err) != codes.FailedPrecondition {
		t.Errorf("delete a zone with assets = %v", err)
	}
	for _, n := range []string{asset, ds} {
		op, err := s.DeleteAsset(ctx, &pb.DeleteAssetRequest{Name: n})
		if err != nil {
			t.Fatal(err)
		}
		done(t, s, op)
	}
	op, err = s.DeleteZone(ctx, &pb.DeleteZoneRequest{Name: zone})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, op)
	op, err = s.DeleteLake(ctx, &pb.DeleteLakeRequest{Name: lake})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, op)
	if _, err := s.GetLake(ctx, &pb.GetLakeRequest{Name: lake}); code(err) != codes.NotFound {
		t.Errorf("deleted lake = %v", err)
	}
	ops, err := s.Operations().ListOperations(ctx, &longrunningpb.ListOperationsRequest{Name: parent})
	if err != nil || len(ops.GetOperations()) == 0 {
		t.Fatalf("operations %v, %v", ops, err)
	}
	for _, o := range ops.GetOperations() {
		if !o.GetDone() {
			t.Errorf("listed operation %s is not done", o.GetName())
		}
	}
	if !OwnsOperation(ops.GetOperations()[0].GetName()) || !OwnsOperation(parent) || OwnsOperation("operations/x") {
		t.Error("OwnsOperation")
	}
	if _, err := s.CreateLake(ctx, &pb.CreateLakeRequest{Parent: "projects/nobody/locations/us-central1", LakeId: "x", Lake: &pb.Lake{}}); code(err) != codes.NotFound {
		t.Errorf("unknown project = %v", err)
	}
}

func tableEntity(asset, path string) *pb.Entity {
	return &pb.Entity{Id: "orders", Type: pb.Entity_TABLE, Asset: asset, DataPath: path, System: pb.StorageSystem_CLOUD_STORAGE,
		Format: &pb.StorageFormat{MimeType: "application/x-avro"},
		Schema: &pb.Schema{UserManaged: true, Fields: []*pb.Schema_SchemaField{{Name: "id", Type: pb.Schema_INT64, Mode: pb.Schema_REQUIRED}},
			PartitionFields: []*pb.Schema_PartitionField{{Name: "day", Type: pb.Schema_STRING}}, PartitionStyle: pb.Schema_HIVE_COMPATIBLE}}
}

// TestEntitiesAndPartitions (#3041): the metadata API as Google's
// Dataplex templates use it: an entity created with an ID (a taken one is
// ALREADY_EXISTS), read in the FULL view with its schema and listed
// without, filtered by asset and data path, updated with its etag (a
// change in the number of partition fields refused with Google's
// message), and partitions created (taken values a 400 saying "already
// exists"), listed in creation order, filtered and deleted.
func TestEntitiesAndPartitions(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(t)
	md := s.Metadata()
	zone := mkZone(t, s, mkLake(t, s, "lk"), "cur", pb.Zone_CURATED)
	mkAsset(t, s, zone, "out", pb.Asset_ResourceSpec_STORAGE_BUCKET, "out-bucket")
	e, err := md.CreateEntity(ctx, &pb.CreateEntityRequest{Parent: zone, Entity: tableEntity("out", "gs://out-bucket/orders")})
	if err != nil {
		t.Fatal(err)
	}
	if e.GetName() != zone+"/entities/orders" || e.GetEtag() == "" || e.GetFormat().GetFormat() != pb.StorageFormat_AVRO ||
		!e.GetCompatibility().GetBigquery().GetCompatible() || e.GetAccess().GetRead() != pb.StorageAccess_DIRECT {
		t.Fatalf("created %v", e)
	}
	if _, err := md.CreateEntity(ctx, &pb.CreateEntityRequest{Parent: zone, Entity: tableEntity("out", "gs://out-bucket/orders2")}); code(err) != codes.AlreadyExists ||
		!strings.Contains(err.Error(), "already exists") {
		t.Errorf("a taken entity ID = %v", err)
	}
	bad := tableEntity("missing", "gs://out-bucket/x")
	bad.Id = "x"
	if _, err := md.CreateEntity(ctx, &pb.CreateEntityRequest{Parent: zone, Entity: bad}); code(err) != codes.InvalidArgument {
		t.Errorf("an asset not in the zone = %v", err)
	}
	bad = tableEntity("out", "gs://out-bucket/x")
	bad.Id = "has-hyphen"
	if _, err := md.CreateEntity(ctx, &pb.CreateEntityRequest{Parent: zone, Entity: bad}); code(err) != codes.InvalidArgument {
		t.Errorf("a bad entity ID = %v", err)
	}
	bad = tableEntity("out", "gs://out-bucket/x")
	bad.Id, bad.System = "bq", pb.StorageSystem_BIGQUERY
	bad.DataPath = "projects/proj-a/datasets/d/tables/t"
	if _, err := md.CreateEntity(ctx, &pb.CreateEntityRequest{Parent: zone, Entity: bad}); code(err) != codes.InvalidArgument {
		t.Errorf("a BigQuery entity on a bucket asset = %v", err)
	}

	full, err := md.GetEntity(ctx, &pb.GetEntityRequest{Name: e.GetName(), View: pb.GetEntityRequest_FULL})
	if err != nil || len(full.GetSchema().GetFields()) != 1 {
		t.Fatalf("FULL %v, %v", full, err)
	}
	basic, err := md.GetEntity(ctx, &pb.GetEntityRequest{Name: e.GetName()})
	if err != nil || basic.GetSchema() != nil {
		t.Fatalf("BASIC %v, %v", basic, err)
	}
	for _, f := range []string{"", "asset=out", `data_path="gs://out-bucket/orders"`, "id=orders AND bigquery_compatible=true"} {
		l, err := md.ListEntities(ctx, &pb.ListEntitiesRequest{Parent: zone, Filter: f})
		if err != nil || len(l.GetEntities()) != 1 || l.GetEntities()[0].GetSchema() != nil || l.GetNextPageToken() != "" {
			t.Errorf("list %q = %v, %v", f, l, err)
		}
	}
	for _, f := range []string{"asset=other", `data_path="gs://out-bucket/other"`, "hive_compatible=false"} {
		if l, err := md.ListEntities(ctx, &pb.ListEntitiesRequest{Parent: zone, Filter: f}); err != nil || len(l.GetEntities()) != 0 {
			t.Errorf("list %q = %v, %v", f, l, err)
		}
	}
	if l, err := md.ListEntities(ctx, &pb.ListEntitiesRequest{Parent: zone, View: pb.ListEntitiesRequest_FILESETS}); err != nil || len(l.GetEntities()) != 0 {
		t.Errorf("FILESETS = %v, %v", l, err)
	}
	if _, err := md.ListEntities(ctx, &pb.ListEntitiesRequest{Parent: zone, Filter: "color=blue"}); code(err) != codes.InvalidArgument {
		t.Errorf("unknown filter key = %v", err)
	}

	up := full
	up.Schema.Fields = append(up.Schema.Fields, &pb.Schema_SchemaField{Name: "total", Type: pb.Schema_DOUBLE, Mode: pb.Schema_NULLABLE})
	up.Format = &pb.StorageFormat{MimeType: "application/x-parquet"}
	stale := up.GetEtag()
	got, err := md.UpdateEntity(ctx, &pb.UpdateEntityRequest{Entity: up})
	if err != nil || len(got.GetSchema().GetFields()) != 2 || got.GetFormat().GetFormat() != pb.StorageFormat_PARQUET || got.GetEtag() == stale {
		t.Fatalf("update %v, %v", got, err)
	}
	if _, err := md.UpdateEntity(ctx, &pb.UpdateEntityRequest{Entity: up}); code(err) != codes.Aborted {
		t.Errorf("a stale etag = %v", err)
	}
	up = got
	up.Schema.PartitionFields = nil
	if _, err := md.UpdateEntity(ctx, &pb.UpdateEntityRequest{Entity: up}); code(err) != codes.InvalidArgument ||
		!strings.Contains(err.Error(), "The number of the partition fields 0 is inconsistent with the current count 1") {
		t.Errorf("dropping the partition field = %v", err)
	}

	for _, day := range []string{"2026-12-02", "2026-12-01"} {
		p, err := md.CreatePartition(ctx, &pb.CreatePartitionRequest{Parent: e.GetName(), Partition: &pb.Partition{
			Values: []string{day}, Location: "gs://out-bucket/orders/day=" + day}})
		if err != nil || p.GetName() != e.GetName()+"/partitions/"+day {
			t.Fatalf("partition %v, %v", p, err)
		}
	}
	_, err = md.CreatePartition(ctx, &pb.CreatePartitionRequest{Parent: e.GetName(), Partition: &pb.Partition{
		Values: []string{"2026-12-01"}, Location: "gs://out-bucket/orders/day=2026-12-01"}})
	if code(err) != codes.InvalidArgument || !strings.Contains(strings.ToLower(err.Error()), "already exists") {
		t.Errorf("taken partition values = %v", err)
	}
	if _, err := md.CreatePartition(ctx, &pb.CreatePartitionRequest{Parent: e.GetName(), Partition: &pb.Partition{
		Values: []string{"a", "b"}, Location: "gs://out-bucket/x"}}); code(err) != codes.InvalidArgument {
		t.Errorf("two values for one partition field = %v", err)
	}
	ps, err := md.ListPartitions(ctx, &pb.ListPartitionsRequest{Parent: e.GetName()})
	if err != nil || len(ps.GetPartitions()) != 2 || ps.GetPartitions()[0].GetValues()[0] != "2026-12-02" {
		t.Fatalf("partitions in creation order: %v, %v", ps, err)
	}
	for f, want := range map[string]int{`DAY = "2026-12-01"`: 1, `day > "2026-12-01" OR day LIKE ".*01"`: 2, `(day != "x") AND day < "2026-12-02"`: 1} {
		ps, err := md.ListPartitions(ctx, &pb.ListPartitionsRequest{Parent: e.GetName(), Filter: f})
		if err != nil || len(ps.GetPartitions()) != want {
			t.Errorf("filter %q = %v, %v; want %d", f, ps, err, want)
		}
	}
	if _, err := md.ListPartitions(ctx, &pb.ListPartitionsRequest{Parent: e.GetName(), Filter: "month = 1"}); code(err) != codes.InvalidArgument {
		t.Errorf("filter on an unknown key = %v", err)
	}
	if _, err := md.DeletePartition(ctx, &pb.DeletePartitionRequest{Name: e.GetName() + "/partitions/2026-12-01"}); err != nil {
		t.Fatal(err)
	}
	if _, err := md.GetPartition(ctx, &pb.GetPartitionRequest{Name: e.GetName() + "/partitions/2026-12-01"}); code(err) != codes.NotFound {
		t.Errorf("deleted partition = %v", err)
	}
	if _, err := md.DeleteEntity(ctx, &pb.DeleteEntityRequest{Name: e.GetName()}); code(err) != codes.InvalidArgument {
		t.Errorf("delete without an etag = %v", err)
	}
	cur, _ := md.GetEntity(ctx, &pb.GetEntityRequest{Name: e.GetName()})
	if _, err := md.DeleteEntity(ctx, &pb.DeleteEntityRequest{Name: e.GetName(), Etag: cur.GetEtag()}); err != nil {
		t.Fatal(err)
	}
	if _, err := md.ListPartitions(ctx, &pb.ListPartitionsRequest{Parent: e.GetName()}); code(err) != codes.NotFound {
		t.Errorf("partitions of a deleted entity = %v", err)
	}
}

// TestPartitionNameEncoding (#3041): a value with characters a URL
// escapes is named encoded, and found by its name encoded once or twice.
func TestPartitionNameEncoding(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(t)
	md := s.Metadata()
	zone := mkZone(t, s, mkLake(t, s, "enc"), "z1", pb.Zone_RAW)
	mkAsset(t, s, zone, "b", pb.Asset_ResourceSpec_STORAGE_BUCKET, "enc-bucket")
	e, err := md.CreateEntity(ctx, &pb.CreateEntityRequest{Parent: zone, Entity: tableEntity("b", "gs://enc-bucket/orders")})
	if err != nil {
		t.Fatal(err)
	}
	p, err := md.CreatePartition(ctx, &pb.CreatePartitionRequest{Parent: e.GetName(), Partition: &pb.Partition{
		Values: []string{"US:CA/CA#Sunnyvale"}, Location: "gs://enc-bucket/orders/x"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(p.GetName(), "/partitions/US:CA%2FCA%23Sunnyvale") {
		t.Errorf("name %s", p.GetName())
	}
	for _, n := range []string{p.GetName(), e.GetName() + "/partitions/US%253ACA%252FCA%2523Sunnyvale"} {
		if got, err := md.GetPartition(ctx, &pb.GetPartitionRequest{Name: n}); err != nil || got.GetValues()[0] != "US:CA/CA#Sunnyvale" {
			t.Errorf("get %s = %v, %v", n, got, err)
		}
	}
}

// TestResetProject (#3041) deletes a project's resources only.
func TestResetProject(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(t)
	mkLake(t, s, "a")
	op, err := s.CreateLake(ctx, &pb.CreateLakeRequest{Parent: "projects/proj-b/locations/us-central1", LakeId: "b", Lake: &pb.Lake{}})
	if err != nil {
		t.Fatal(err)
	}
	done(t, s, op)
	if err := s.ResetProject("1234"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetLake(ctx, &pb.GetLakeRequest{Name: parent + "/lakes/a"}); code(err) != codes.NotFound {
		t.Errorf("reset project's lake = %v", err)
	}
	if _, err := s.GetLake(ctx, &pb.GetLakeRequest{Name: "projects/proj-b/locations/us-central1/lakes/b"}); err != nil {
		t.Errorf("other project's lake = %v", err)
	}
}

// TestPartitionsOfSeveralKeys (#3041): Dataplex JDBC Ingestion's daily
// partitions (year, month, day): created, read and deleted by the name
// its values make joined by "/", as the template's createOrUpdatePartition
// deletes one that already exists before creating it again.
func TestPartitionsOfSeveralKeys(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(t)
	md := s.Metadata()
	zone := mkZone(t, s, mkLake(t, s, "daily"), "dz", pb.Zone_CURATED)
	mkAsset(t, s, zone, "b", pb.Asset_ResourceSpec_STORAGE_BUCKET, "daily-bucket")
	ent := tableEntity("b", "gs://daily-bucket/members")
	ent.Schema.PartitionFields = []*pb.Schema_PartitionField{{Name: "year", Type: pb.Schema_STRING}, {Name: "month", Type: pb.Schema_STRING}, {Name: "day", Type: pb.Schema_STRING}}
	e, err := md.CreateEntity(ctx, &pb.CreateEntityRequest{Parent: zone, Entity: ent})
	if err != nil {
		t.Fatal(err)
	}
	part := &pb.Partition{Values: []string{"2026", "12", "2"}, Location: "gs://daily-bucket/members/year=2026/month=12/day=2"}
	p, err := md.CreatePartition(ctx, &pb.CreatePartitionRequest{Parent: e.GetName(), Partition: part})
	if err != nil || p.GetName() != e.GetName()+"/partitions/2026/12/2" {
		t.Fatalf("CreatePartition = %v, %v", p, err)
	}
	if _, err := md.CreatePartition(ctx, &pb.CreatePartitionRequest{Parent: e.GetName(), Partition: part}); code(err) != codes.InvalidArgument ||
		!strings.Contains(err.Error(), "already exists") {
		t.Errorf("again = %v", err)
	}
	if got, err := md.GetPartition(ctx, &pb.GetPartitionRequest{Name: p.GetName()}); err != nil || got.GetLocation() != part.GetLocation() {
		t.Errorf("GetPartition = %v, %v", got, err)
	}
	if _, err := md.DeletePartition(ctx, &pb.DeletePartitionRequest{Name: p.GetName()}); err != nil {
		t.Fatal(err)
	}
	if _, err := md.CreatePartition(ctx, &pb.CreatePartitionRequest{Parent: e.GetName(), Partition: part}); err != nil {
		t.Fatalf("re-create = %v", err)
	}
	if l, err := md.ListPartitions(ctx, &pb.ListPartitionsRequest{Parent: e.GetName(), Filter: `year = "2026" AND day = 2`}); err != nil || len(l.GetPartitions()) != 1 {
		t.Errorf("ListPartitions = %v, %v", l, err)
	}
}
