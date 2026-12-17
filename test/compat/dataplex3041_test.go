//go:build compat

package compat

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	dataplex "cloud.google.com/go/dataplex/apiv1"
	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// dataplexClients are the official cloud.google.com/go/dataplex clients
// (DataplexService's Client and MetadataService's MetadataClient) over
// gRPC and JSON on the Resource Manager port (#3041).
type dataplexClients struct {
	lakes *dataplex.Client
	meta  *dataplex.MetadataClient
	scans *dataplex.DataScanClient
}

func newDataplexClients(t *testing.T, h *Harness) map[string]dataplexClients {
	t.Helper()
	return newDataplexClientsAt(t, h, h.Endpoint(EnvResourceManager))
}

// newDataplexClientsAt are the clients on the Resource Manager port at ep.
func newDataplexClientsAt(t *testing.T, h *Harness, ep string) map[string]dataplexClients {
	t.Helper()
	rest := []option.ClientOption{option.WithEndpoint("http://" + ep), option.WithoutAuthentication(), option.WithHTTPClient(&http.Client{})}
	var g, r dataplexClients
	var err error
	if g.lakes, err = dataplex.NewClient(h.Context(), rmOptionsAt(ep)...); err != nil {
		t.Fatal(err)
	}
	if g.meta, err = dataplex.NewMetadataClient(h.Context(), rmOptionsAt(ep)...); err != nil {
		t.Fatal(err)
	}
	if g.scans, err = dataplex.NewDataScanClient(h.Context(), rmOptionsAt(ep)...); err != nil {
		t.Fatal(err)
	}
	if r.lakes, err = dataplex.NewRESTClient(h.Context(), rest...); err != nil {
		t.Fatal(err)
	}
	if r.meta, err = dataplex.NewMetadataRESTClient(h.Context(), rest...); err != nil {
		t.Fatal(err)
	}
	if r.scans, err = dataplex.NewDataScanRESTClient(h.Context(), rest...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, c := range []dataplexClients{g, r} {
			_ = c.lakes.Close()
			_ = c.meta.Close()
			_ = c.scans.Close()
		}
	})
	return map[string]dataplexClients{"grpc": g, "rest": r}
}

// covers: google.cloud.dataplex.v1.DataplexService/CreateLake, google.cloud.dataplex.v1.DataplexService/GetLake, google.cloud.dataplex.v1.DataplexService/ListLakes, google.cloud.dataplex.v1.DataplexService/UpdateLake, google.cloud.dataplex.v1.DataplexService/DeleteLake, google.cloud.dataplex.v1.DataplexService/ListLakeActions, google.cloud.dataplex.v1.DataplexService/CreateZone, google.cloud.dataplex.v1.DataplexService/GetZone, google.cloud.dataplex.v1.DataplexService/ListZones, google.cloud.dataplex.v1.DataplexService/UpdateZone, google.cloud.dataplex.v1.DataplexService/DeleteZone, google.cloud.dataplex.v1.DataplexService/ListZoneActions, google.cloud.dataplex.v1.DataplexService/CreateAsset, google.cloud.dataplex.v1.DataplexService/GetAsset, google.cloud.dataplex.v1.DataplexService/ListAssets, google.cloud.dataplex.v1.DataplexService/UpdateAsset, google.cloud.dataplex.v1.DataplexService/DeleteAsset, google.cloud.dataplex.v1.DataplexService/ListAssetActions
//
// TestDataplexLakesZonesAssets (#3041), with cloud.google.com/go/dataplex
// over gRPC and JSON: a lake, a raw and a curated zone and a bucket and a
// dataset asset made through long-running operations the client waits
// on, read with their asset counts, listed, updated by mask and deleted
// children first, with Google's documented refusals: a taken ID, a
// reserved or project-wide taken zone ID, a zone without a type, a bucket
// in two assets, an update without a mask, a lake or zone that still has
// children, and discovery (not served yet) UNIMPLEMENTED; and the
// project's data scans (#3064), none.
func TestDataplexLakesZonesAssets(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	project := h.Project()
	for transport, c := range newDataplexClients(t, h) {
		t.Run(transport, func(t *testing.T) {
			suffix := fmt.Sprintf("%s%d", transport[:1], time.Now().UnixNano()%1e6)
			parent := "projects/" + project + "/locations/us-central1"
			lakeID := "lake-" + suffix
			op, err := c.lakes.CreateLake(ctx, &pb.CreateLakeRequest{Parent: parent, LakeId: lakeID,
				Lake: &pb.Lake{DisplayName: "Sales " + suffix, Labels: map[string]string{"team": "sales"}}})
			if err != nil {
				t.Fatalf("CreateLake: %v", err)
			}
			lake, err := op.Wait(ctx)
			if err != nil {
				t.Fatalf("CreateLake's operation: %v", err)
			}
			t.Cleanup(func() {
				if op, err := c.lakes.DeleteLake(ctx, &pb.DeleteLakeRequest{Name: lake.GetName()}); err == nil {
					_ = op.Wait(ctx)
				}
			})
			if lake.GetName() != parent+"/lakes/"+lakeID || lake.GetState() != pb.State_ACTIVE || lake.GetUid() == "" ||
				!strings.HasSuffix(lake.GetServiceAccount(), "@gcp-sa-dataplex.iam.gserviceaccount.com") {
				t.Errorf("the lake is %v", lake)
			}
			if _, err := c.lakes.CreateLake(ctx, &pb.CreateLakeRequest{Parent: parent, LakeId: lakeID, Lake: &pb.Lake{}}); quotaCode(err) != codes.AlreadyExists {
				t.Errorf("CreateLake(taken ID) = %v; want ALREADY_EXISTS", err)
			}
			if _, err := c.lakes.CreateLake(ctx, &pb.CreateLakeRequest{Parent: parent, LakeId: "Bad_ID", Lake: &pb.Lake{}}); quotaCode(err) != codes.InvalidArgument {
				t.Errorf("CreateLake(Bad_ID) = %v; want INVALID_ARGUMENT", err)
			}

			zone := func(id string, typ pb.Zone_Type) (*pb.Zone, error) {
				op, err := c.lakes.CreateZone(ctx, &pb.CreateZoneRequest{Parent: lake.GetName(), ZoneId: id, Zone: &pb.Zone{Type: typ,
					ResourceSpec: &pb.Zone_ResourceSpec{LocationType: pb.Zone_ResourceSpec_SINGLE_REGION}, DiscoverySpec: &pb.Zone_DiscoverySpec{}}})
				if err != nil {
					return nil, err
				}
				return op.Wait(ctx)
			}
			raw, err := zone("raw-"+suffix, pb.Zone_RAW)
			if err != nil {
				t.Fatalf("CreateZone(raw): %v", err)
			}
			curated, err := zone("cur-"+suffix, pb.Zone_CURATED)
			if err != nil {
				t.Fatalf("CreateZone(curated): %v", err)
			}
			if _, err := zone("default", pb.Zone_RAW); quotaCode(err) != codes.InvalidArgument {
				t.Errorf("CreateZone(default) = %v; want INVALID_ARGUMENT", err)
			}
			if _, err := zone("raw-"+suffix, pb.Zone_RAW); quotaCode(err) != codes.AlreadyExists {
				t.Errorf("CreateZone(taken ID) = %v; want ALREADY_EXISTS", err)
			}
			if _, err := zone("notype-"+suffix, pb.Zone_TYPE_UNSPECIFIED); quotaCode(err) != codes.InvalidArgument {
				t.Errorf("CreateZone(no type) = %v; want INVALID_ARGUMENT", err)
			}
			if _, err := c.lakes.CreateZone(ctx, &pb.CreateZoneRequest{Parent: lake.GetName(), ZoneId: "disc-" + suffix, Zone: &pb.Zone{Type: pb.Zone_RAW,
				ResourceSpec: &pb.Zone_ResourceSpec{LocationType: pb.Zone_ResourceSpec_SINGLE_REGION}, DiscoverySpec: &pb.Zone_DiscoverySpec{Enabled: true}}}); quotaCode(err) != codes.Unimplemented {
				t.Errorf("CreateZone(discovery) = %v; want UNIMPLEMENTED", err)
			}

			asset := func(z *pb.Zone, id string, typ pb.Asset_ResourceSpec_Type, resource string) (*pb.Asset, error) {
				op, err := c.lakes.CreateAsset(ctx, &pb.CreateAssetRequest{Parent: z.GetName(), AssetId: id, Asset: &pb.Asset{
					ResourceSpec: &pb.Asset_ResourceSpec{Type: typ, Name: resource}, DiscoverySpec: &pb.Asset_DiscoverySpec{}}})
				if err != nil {
					return nil, err
				}
				return op.Wait(ctx)
			}
			bucket := "projects/" + project + "/buckets/dp-files-" + suffix
			files, err := asset(raw, "files", pb.Asset_ResourceSpec_STORAGE_BUCKET, bucket)
			if err != nil {
				t.Fatalf("CreateAsset(bucket): %v", err)
			}
			if files.GetResourceSpec().GetReadAccessMode() != pb.Asset_ResourceSpec_DIRECT || files.GetResourceStatus().GetState() != pb.Asset_ResourceStatus_READY {
				t.Errorf("the bucket asset is %v", files)
			}
			tables, err := asset(curated, "tables", pb.Asset_ResourceSpec_BIGQUERY_DATASET, "projects/"+project+"/datasets/dp_"+suffix)
			if err != nil {
				t.Fatalf("CreateAsset(dataset): %v", err)
			}
			if _, err := asset(curated, "again", pb.Asset_ResourceSpec_STORAGE_BUCKET, bucket); quotaCode(err) != codes.AlreadyExists {
				t.Errorf("CreateAsset(a bucket another asset holds) = %v; want ALREADY_EXISTS", err)
			}

			got, err := c.lakes.GetLake(ctx, &pb.GetLakeRequest{Name: lake.GetName()})
			if err != nil || got.GetAssetStatus().GetActiveAssets() != 2 {
				t.Errorf("GetLake = %v, %v; want 2 active assets", got, err)
			}
			if z, err := c.lakes.GetZone(ctx, &pb.GetZoneRequest{Name: raw.GetName()}); err != nil || z.GetType() != pb.Zone_RAW || z.GetAssetStatus().GetActiveAssets() != 1 {
				t.Errorf("GetZone = %v, %v", z, err)
			}
			if a, err := c.lakes.GetAsset(ctx, &pb.GetAssetRequest{Name: tables.GetName()}); err != nil || a.GetResourceSpec().GetType() != pb.Asset_ResourceSpec_BIGQUERY_DATASET {
				t.Errorf("GetAsset = %v, %v", a, err)
			}
			var lakes []string
			for it := c.lakes.ListLakes(ctx, &pb.ListLakesRequest{Parent: parent, Filter: `labels.team = "sales"`}); ; {
				l, err := it.Next()
				if errors.Is(err, iterator.Done) {
					break
				}
				if err != nil {
					t.Fatalf("ListLakes: %v", err)
				}
				lakes = append(lakes, l.GetName())
			}
			if !containsString(lakes, lake.GetName()) {
				t.Errorf("ListLakes(labels.team = sales) = %v; want %s in it", lakes, lake.GetName())
			}
			var zones []string
			for it := c.lakes.ListZones(ctx, &pb.ListZonesRequest{Parent: lake.GetName(), PageSize: 1}); ; {
				z, err := it.Next()
				if errors.Is(err, iterator.Done) {
					break
				}
				if err != nil {
					t.Fatalf("ListZones: %v", err)
				}
				zones = append(zones, z.GetName())
			}
			if len(zones) != 2 {
				t.Errorf("ListZones, a page at a time = %v; want the 2 zones", zones)
			}
			if _, err := c.lakes.ListAssets(ctx, &pb.ListAssetsRequest{Parent: raw.GetName()}).Next(); err != nil {
				t.Errorf("ListAssets: %v", err)
			}
			for name, it := range map[string]*dataplex.ActionIterator{
				"lake":  c.lakes.ListLakeActions(ctx, &pb.ListLakeActionsRequest{Parent: lake.GetName()}),
				"zone":  c.lakes.ListZoneActions(ctx, &pb.ListZoneActionsRequest{Parent: raw.GetName()}),
				"asset": c.lakes.ListAssetActions(ctx, &pb.ListAssetActionsRequest{Parent: files.GetName()}),
			} {
				if _, err := it.Next(); !errors.Is(err, iterator.Done) {
					t.Errorf("the %s's actions: %v; want none", name, err)
				}
			}

			uop, err := c.lakes.UpdateLake(ctx, &pb.UpdateLakeRequest{Lake: &pb.Lake{Name: lake.GetName(), Description: "all sales"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err != nil {
				t.Fatalf("UpdateLake: %v", err)
			}
			if l, err := uop.Wait(ctx); err != nil || l.GetDescription() != "all sales" || l.GetDisplayName() != "Sales "+suffix {
				t.Errorf("the updated lake is %v, %v", l, err)
			}
			zop, err := c.lakes.UpdateZone(ctx, &pb.UpdateZoneRequest{Zone: &pb.Zone{Name: raw.GetName(), DisplayName: "Raw"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err != nil {
				t.Fatalf("UpdateZone: %v", err)
			}
			if z, err := zop.Wait(ctx); err != nil || z.GetDisplayName() != "Raw" {
				t.Errorf("the updated zone is %v, %v", z, err)
			}
			aop, err := c.lakes.UpdateAsset(ctx, &pb.UpdateAssetRequest{Asset: &pb.Asset{Name: files.GetName(), Labels: map[string]string{"tier": "raw"}},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
			if err != nil {
				t.Fatalf("UpdateAsset: %v", err)
			}
			if a, err := aop.Wait(ctx); err != nil || a.GetLabels()["tier"] != "raw" {
				t.Errorf("the updated asset is %v, %v", a, err)
			}
			if _, err := c.lakes.UpdateLake(ctx, &pb.UpdateLakeRequest{Lake: &pb.Lake{Name: lake.GetName()}}); quotaCode(err) != codes.InvalidArgument {
				t.Errorf("UpdateLake(no mask) = %v; want INVALID_ARGUMENT", err)
			}

			if _, err := c.lakes.DeleteLake(ctx, &pb.DeleteLakeRequest{Name: lake.GetName()}); quotaCode(err) != codes.FailedPrecondition {
				t.Errorf("DeleteLake(with zones) = %v; want FAILED_PRECONDITION", err)
			}
			if _, err := c.lakes.DeleteZone(ctx, &pb.DeleteZoneRequest{Name: raw.GetName()}); quotaCode(err) != codes.FailedPrecondition {
				t.Errorf("DeleteZone(with an asset) = %v; want FAILED_PRECONDITION", err)
			}
			for _, a := range []*pb.Asset{files, tables} {
				op, err := c.lakes.DeleteAsset(ctx, &pb.DeleteAssetRequest{Name: a.GetName()})
				if err != nil {
					t.Fatalf("DeleteAsset: %v", err)
				}
				if err := op.Wait(ctx); err != nil {
					t.Fatalf("DeleteAsset's operation: %v", err)
				}
			}
			for _, z := range []*pb.Zone{raw, curated} {
				op, err := c.lakes.DeleteZone(ctx, &pb.DeleteZoneRequest{Name: z.GetName()})
				if err != nil {
					t.Fatalf("DeleteZone: %v", err)
				}
				if err := op.Wait(ctx); err != nil {
					t.Fatalf("DeleteZone's operation: %v", err)
				}
			}
			dop, err := c.lakes.DeleteLake(ctx, &pb.DeleteLakeRequest{Name: lake.GetName()})
			if err != nil {
				t.Fatalf("DeleteLake: %v", err)
			}
			if err := dop.Wait(ctx); err != nil {
				t.Fatalf("DeleteLake's operation: %v", err)
			}
			if _, err := c.lakes.GetLake(ctx, &pb.GetLakeRequest{Name: lake.GetName()}); quotaCode(err) != codes.NotFound {
				t.Errorf("GetLake(deleted) = %v; want NOT_FOUND", err)
			}
			if o, err := c.lakes.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: dop.Name()}); err != nil || !o.GetDone() {
				t.Errorf("GetOperation(%s) = %v, %v; want done", dop.Name(), o, err)
			}
			// Data scans are served (#3064): this project has none.
			if _, err := c.scans.ListDataScans(ctx, &pb.ListDataScansRequest{Parent: parent}).Next(); !errors.Is(err, iterator.Done) {
				t.Errorf("ListDataScans = %v; want no data scans", err)
			}
		})
	}
}

// covers: google.cloud.dataplex.v1.MetadataService/CreateEntity, google.cloud.dataplex.v1.MetadataService/GetEntity, google.cloud.dataplex.v1.MetadataService/ListEntities, google.cloud.dataplex.v1.MetadataService/UpdateEntity, google.cloud.dataplex.v1.MetadataService/DeleteEntity, google.cloud.dataplex.v1.MetadataService/CreatePartition, google.cloud.dataplex.v1.MetadataService/GetPartition, google.cloud.dataplex.v1.MetadataService/ListPartitions, google.cloud.dataplex.v1.MetadataService/DeletePartition
//
// TestDataplexEntitiesPartitions (#3041), with cloud.google.com/go/dataplex
// over gRPC and JSON: a table entity on a bucket asset, read in its FULL
// view with its schema and listed without, filtered by asset and data
// path; updated with its etag (a stale etag ABORTED, a change in the
// number of partition fields INVALID_ARGUMENT); partitions created (taken
// values refused), listed by a filter, read and deleted; and the entity
// deleted with its etag.
func TestDataplexEntitiesPartitions(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	project := h.Project()
	for transport, c := range newDataplexClients(t, h) {
		t.Run(transport, func(t *testing.T) {
			suffix := fmt.Sprintf("%s%d", transport[:1], time.Now().UnixNano()%1e6)
			parent := "projects/" + project + "/locations/us-central1"
			op, err := c.lakes.CreateLake(ctx, &pb.CreateLakeRequest{Parent: parent, LakeId: "meta-" + suffix, Lake: &pb.Lake{}})
			if err != nil {
				t.Fatalf("CreateLake: %v", err)
			}
			lake, err := op.Wait(ctx)
			if err != nil {
				t.Fatal(err)
			}
			zop, err := c.lakes.CreateZone(ctx, &pb.CreateZoneRequest{Parent: lake.GetName(), ZoneId: "mz-" + suffix, Zone: &pb.Zone{Type: pb.Zone_CURATED,
				ResourceSpec: &pb.Zone_ResourceSpec{LocationType: pb.Zone_ResourceSpec_SINGLE_REGION}, DiscoverySpec: &pb.Zone_DiscoverySpec{}}})
			if err != nil {
				t.Fatalf("CreateZone: %v", err)
			}
			zone, err := zop.Wait(ctx)
			if err != nil {
				t.Fatal(err)
			}
			bucket := "dp-meta-" + suffix
			aop, err := c.lakes.CreateAsset(ctx, &pb.CreateAssetRequest{Parent: zone.GetName(), AssetId: "out", Asset: &pb.Asset{
				ResourceSpec:  &pb.Asset_ResourceSpec{Type: pb.Asset_ResourceSpec_STORAGE_BUCKET, Name: "projects/" + project + "/buckets/" + bucket},
				DiscoverySpec: &pb.Asset_DiscoverySpec{}}})
			if err != nil {
				t.Fatalf("CreateAsset: %v", err)
			}
			asset, err := aop.Wait(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if op, err := c.lakes.DeleteAsset(ctx, &pb.DeleteAssetRequest{Name: asset.GetName()}); err == nil {
					_ = op.Wait(ctx)
				}
				if op, err := c.lakes.DeleteZone(ctx, &pb.DeleteZoneRequest{Name: zone.GetName()}); err == nil {
					_ = op.Wait(ctx)
				}
				if op, err := c.lakes.DeleteLake(ctx, &pb.DeleteLakeRequest{Name: lake.GetName()}); err == nil {
					_ = op.Wait(ctx)
				}
			})
			dataPath := "gs://" + bucket + "/orders"
			e, err := c.meta.CreateEntity(ctx, &pb.CreateEntityRequest{Parent: zone.GetName(), Entity: &pb.Entity{Id: "orders", Type: pb.Entity_TABLE,
				Asset: "out", DataPath: dataPath, System: pb.StorageSystem_CLOUD_STORAGE, Format: &pb.StorageFormat{MimeType: "application/x-parquet"},
				Schema: &pb.Schema{UserManaged: true, Fields: []*pb.Schema_SchemaField{{Name: "id", Type: pb.Schema_INT64, Mode: pb.Schema_REQUIRED}},
					PartitionFields: []*pb.Schema_PartitionField{{Name: "day", Type: pb.Schema_STRING}}, PartitionStyle: pb.Schema_HIVE_COMPATIBLE}}})
			if err != nil {
				t.Fatalf("CreateEntity: %v", err)
			}
			if e.GetName() != zone.GetName()+"/entities/orders" || e.GetEtag() == "" || e.GetFormat().GetFormat() != pb.StorageFormat_PARQUET {
				t.Errorf("the entity is %v", e)
			}
			if _, err := c.meta.CreateEntity(ctx, &pb.CreateEntityRequest{Parent: zone.GetName(), Entity: &pb.Entity{Id: "orders", Type: pb.Entity_TABLE,
				Asset: "out", DataPath: dataPath + "2", System: pb.StorageSystem_CLOUD_STORAGE, Format: &pb.StorageFormat{MimeType: "application/x-parquet"},
				Schema: &pb.Schema{UserManaged: true}}}); quotaCode(err) != codes.AlreadyExists {
				t.Errorf("CreateEntity(taken ID) = %v; want ALREADY_EXISTS", err)
			}
			full, err := c.meta.GetEntity(ctx, &pb.GetEntityRequest{Name: e.GetName(), View: pb.GetEntityRequest_FULL})
			if err != nil || len(full.GetSchema().GetFields()) != 1 {
				t.Fatalf("GetEntity(FULL) = %v, %v", full, err)
			}
			for _, f := range []string{"asset=out", fmt.Sprintf("data_path=%q", dataPath)} {
				l, err := c.meta.ListEntities(ctx, &pb.ListEntitiesRequest{Parent: zone.GetName(), View: pb.ListEntitiesRequest_TABLES, Filter: f}).Next()
				if err != nil || l.GetName() != e.GetName() || l.GetSchema() != nil {
					t.Errorf("ListEntities(%s) = %v, %v; want the entity without its schema", f, l, err)
				}
			}
			full.Description = "orders, tiered"
			up, err := c.meta.UpdateEntity(ctx, &pb.UpdateEntityRequest{Entity: full})
			if err != nil || up.GetDescription() != "orders, tiered" || up.GetEtag() == full.GetEtag() {
				t.Fatalf("UpdateEntity = %v, %v", up, err)
			}
			if _, err := c.meta.UpdateEntity(ctx, &pb.UpdateEntityRequest{Entity: full}); quotaCode(err) != codes.Aborted {
				t.Errorf("UpdateEntity(stale etag) = %v; want ABORTED", err)
			}
			up.Schema = full.GetSchema()
			up.Schema.PartitionFields = nil
			if _, err := c.meta.UpdateEntity(ctx, &pb.UpdateEntityRequest{Entity: up}); quotaCode(err) != codes.InvalidArgument {
				t.Errorf("UpdateEntity(dropping the partition field) = %v; want INVALID_ARGUMENT", err)
			}

			for _, day := range []string{"2026-12-01", "2026-12-02"} {
				if _, err := c.meta.CreatePartition(ctx, &pb.CreatePartitionRequest{Parent: e.GetName(), Partition: &pb.Partition{
					Values: []string{day}, Location: dataPath + "/day=" + day}}); err != nil {
					t.Fatalf("CreatePartition(%s): %v", day, err)
				}
			}
			if _, err := c.meta.CreatePartition(ctx, &pb.CreatePartitionRequest{Parent: e.GetName(), Partition: &pb.Partition{
				Values: []string{"2026-12-01"}, Location: dataPath + "/day=2026-12-01"}}); err == nil {
				t.Error("CreatePartition(taken values) succeeded")
			}
			p, err := c.meta.ListPartitions(ctx, &pb.ListPartitionsRequest{Parent: e.GetName(), Filter: `day = "2026-12-02"`}).Next()
			if err != nil || p.GetValues()[0] != "2026-12-02" {
				t.Fatalf("ListPartitions(day = 2026-12-02) = %v, %v", p, err)
			}
			if got, err := c.meta.GetPartition(ctx, &pb.GetPartitionRequest{Name: p.GetName()}); err != nil || got.GetLocation() != dataPath+"/day=2026-12-02" {
				t.Errorf("GetPartition = %v, %v", got, err)
			}
			if err := c.meta.DeletePartition(ctx, &pb.DeletePartitionRequest{Name: p.GetName()}); err != nil {
				t.Fatalf("DeletePartition: %v", err)
			}
			if _, err := c.meta.GetPartition(ctx, &pb.GetPartitionRequest{Name: p.GetName()}); quotaCode(err) != codes.NotFound {
				t.Errorf("GetPartition(deleted) = %v; want NOT_FOUND", err)
			}
			if err := c.meta.DeleteEntity(ctx, &pb.DeleteEntityRequest{Name: e.GetName(), Etag: up.GetEtag()}); err != nil {
				t.Fatalf("DeleteEntity: %v", err)
			}
			if _, err := c.meta.GetEntity(ctx, &pb.GetEntityRequest{Name: e.GetName()}); quotaCode(err) != codes.NotFound {
				t.Errorf("GetEntity(deleted) = %v; want NOT_FOUND", err)
			}
		})
	}
}

// TestDataplexLakesThroughTheConsole (#3041): Dataplex's Manage lakes
// page, each change read back through cloud.google.com/go/dataplex:
// Create lake makes the lake in its region; its page's Add zone makes a
// raw zone, and the zone's Add asset a bucket asset; an entity created
// through the API shows on the zone's page with its schema on its own;
// Edit changes the lake's description; Delete of a zone with an asset is
// refused with Google's reason, and the asset, zone and lake are deleted
// from their pages.
func TestDataplexLakesThroughTheConsole(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	project := h.Project()
	addr := consoleAddr(t, h)
	c := newDataplexClients(t, h)["grpc"]
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	lakeID := "console-" + suffix
	if code, out := consoleCreate(t, addr, "dataplex-lakes", project, map[string]string{"lakeId": lakeID, "region": "europe-west1",
		"displayName": "Console lake", "labels": `{"team":"data"}`}); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("Create lake = %d: %s", code, out)
	}
	lake := "projects/" + project + "/locations/europe-west1/lakes/" + lakeID
	got, err := c.lakes.GetLake(ctx, &pb.GetLakeRequest{Name: lake})
	if err != nil || got.GetDisplayName() != "Console lake" || got.GetLabels()["team"] != "data" {
		t.Fatalf("GetLake = %v, %v", got, err)
	}
	t.Cleanup(func() {
		if op, err := c.lakes.DeleteLake(ctx, &pb.DeleteLakeRequest{Name: lake}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	act := func(path []string, action string, values map[string]string) (int, string) {
		t.Helper()
		return consoleAct(t, addr, "dataplex-lakes", project, path, action, values)
	}
	zoneID := "zone-" + suffix
	if code, out := act([]string{lake}, "add-zone", map[string]string{"zoneId": zoneID, "type": "RAW", "locationType": "SINGLE_REGION"}); code != http.StatusOK {
		t.Fatalf("Add zone = %d: %s", code, out)
	}
	zone := lake + "/zones/" + zoneID
	if z, err := c.lakes.GetZone(ctx, &pb.GetZoneRequest{Name: zone}); err != nil || z.GetType() != pb.Zone_RAW || z.GetDiscoverySpec().GetEnabled() {
		t.Fatalf("GetZone = %v, %v", z, err)
	}
	bucket := "console-dp-" + suffix
	if code, out := act([]string{lake, zoneID}, "add-asset", map[string]string{"assetId": "files", "type": "STORAGE_BUCKET",
		"resource": bucket, "readAccessMode": "MANAGED"}); code != http.StatusOK {
		t.Fatalf("Add asset = %d: %s", code, out)
	}
	a, err := c.lakes.GetAsset(ctx, &pb.GetAssetRequest{Name: zone + "/assets/files"})
	if err != nil || a.GetResourceSpec().GetName() != bucket || a.GetResourceSpec().GetReadAccessMode() != pb.Asset_ResourceSpec_MANAGED {
		t.Fatalf("GetAsset = %v, %v", a, err)
	}
	if _, err := c.meta.CreateEntity(ctx, &pb.CreateEntityRequest{Parent: zone, Entity: &pb.Entity{Id: "events", Type: pb.Entity_TABLE,
		Asset: "files", DataPath: "gs://" + bucket + "/events", System: pb.StorageSystem_CLOUD_STORAGE, Format: &pb.StorageFormat{MimeType: "application/json"},
		Schema: &pb.Schema{UserManaged: true, Fields: []*pb.Schema_SchemaField{{Name: "kind", Type: pb.Schema_STRING, Mode: pb.Schema_NULLABLE}}}}}); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	q := url.Values{"project": {project}, "name": {lake, zoneID}}
	code, body := consoleDo(t, addr, http.MethodGet, "/api/detail/dataplex-lakes?"+q.Encode(), "")
	if code != http.StatusOK || !strings.Contains(body, `"events"`) || !strings.Contains(body, bucket) {
		t.Errorf("the zone's page = %d: %s; want its asset and its entity", code, body)
	}
	q = url.Values{"project": {project}, "name": {lake, zoneID, "entities", "events"}}
	if code, body := consoleDo(t, addr, http.MethodGet, "/api/detail/dataplex-lakes?"+q.Encode(), ""); code != http.StatusOK || !strings.Contains(body, `"kind"`) {
		t.Errorf("the entity's page = %d: %s; want its schema", code, body)
	}
	if code, out := act([]string{lake}, "edit", map[string]string{"displayName": "Console lake", "description": "edited", "labels": `{"team":"data"}`}); code != http.StatusOK {
		t.Fatalf("Edit = %d: %s", code, out)
	}
	if got, err := c.lakes.GetLake(ctx, &pb.GetLakeRequest{Name: lake}); err != nil || got.GetDescription() != "edited" {
		t.Errorf("the edited lake is %v, %v", got, err)
	}
	if code, out := act([]string{lake, zoneID}, "delete", nil); code == http.StatusOK || !strings.Contains(out, "asset") {
		t.Errorf("Delete of a zone with an asset = %d: %s; want refused", code, out)
	}
	for _, step := range []struct {
		path []string
		name string
	}{{[]string{lake, zoneID, "assets", "files"}, "asset"}, {[]string{lake, zoneID}, "zone"}, {[]string{lake}, "lake"}} {
		if code, out := act(step.path, "delete", nil); code != http.StatusOK {
			t.Fatalf("Delete %s = %d: %s", step.name, code, out)
		}
	}
	if _, err := c.lakes.GetLake(ctx, &pb.GetLakeRequest{Name: lake}); quotaCode(err) != codes.NotFound {
		t.Errorf("GetLake after Delete = %v; want NOT_FOUND", err)
	}
}
