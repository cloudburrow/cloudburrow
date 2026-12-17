package dataplex

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// ref is a parsed lake, zone or asset name: its canonical project and the
// IDs it names.
type ref struct {
	project, location, lake, zone, leaf string
}

func (r ref) lakeKey() string {
	return keyPrefix + "lake/" + r.project + "/" + r.location + "/" + r.lake
}
func (r ref) zoneKey() string {
	return keyPrefix + "zone/" + r.project + "/" + r.location + "/" + r.lake + "/" + r.zone
}
func (r ref) assetKey() string { return keyPrefix + "asset/" + r.zoneTail() + "/" + r.leaf }
func (r ref) entityKey() string {
	return keyPrefix + "entity/" + r.zoneTail() + "/" + r.leaf
}
func (r ref) zoneTail() string { return r.project + "/" + r.location + "/" + r.lake + "/" + r.zone }

func (s *Server) parseLake(name string) (ref, error) {
	m := lakeRE.FindStringSubmatch(name)
	if m == nil {
		return ref{}, invalid("Invalid lake name %q: it must be projects/PROJECT/locations/LOCATION/lakes/LAKE.", name)
	}
	p, err := s.project(m[1])
	if err != nil {
		return ref{}, err
	}
	return ref{project: p, location: m[2], lake: m[3]}, nil
}

func (s *Server) parseZone(name string) (ref, error) {
	m := zoneRE.FindStringSubmatch(name)
	if m == nil {
		return ref{}, invalid("Invalid zone name %q: it must be projects/PROJECT/locations/LOCATION/lakes/LAKE/zones/ZONE.", name)
	}
	p, err := s.project(m[1])
	if err != nil {
		return ref{}, err
	}
	return ref{project: p, location: m[2], lake: m[3], zone: m[4]}, nil
}

func (s *Server) parseAsset(name string) (ref, error) {
	m := assetRE.FindStringSubmatch(name)
	if m == nil {
		return ref{}, invalid("Invalid asset name %q: it must be projects/PROJECT/locations/LOCATION/lakes/LAKE/zones/ZONE/assets/ASSET.", name)
	}
	p, err := s.project(m[1])
	if err != nil {
		return ref{}, err
	}
	return ref{project: p, location: m[2], lake: m[3], zone: m[4], leaf: m[5]}, nil
}

func (s *Server) getLake(r ref, name string) (*pb.Lake, error) {
	l := &pb.Lake{}
	if err := s.load(r.lakeKey(), l); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFound("Lake", name)
		}
		return nil, err
	}
	return l, nil
}

func (s *Server) getZone(r ref, name string) (*pb.Zone, error) {
	z := &pb.Zone{}
	if err := s.load(r.zoneKey(), z); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFound("Zone", name)
		}
		return nil, err
	}
	return z, nil
}

func (s *Server) getAsset(r ref, name string) (*pb.Asset, error) {
	a := &pb.Asset{}
	if err := s.load(r.assetKey(), a); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFound("Asset", name)
		}
		return nil, err
	}
	return a, nil
}

// assetCount counts the assets under prefix ("asset/P/L/LAKE/" for a
// lake, ".../ZONE/" for a zone).
func (s *Server) assetCount(prefix string) int32 {
	ks, err := s.st.List(keyPrefix + "asset/" + prefix)
	if err != nil {
		return 0
	}
	return int32(len(ks))
}

// lakeView is a stored lake as the API answers it: its asset status
// counts the lake's assets now.
func (s *Server) lakeView(r ref, l *pb.Lake) *pb.Lake {
	l = proto.Clone(l).(*pb.Lake)
	l.AssetStatus = &pb.AssetStatus{UpdateTime: l.GetUpdateTime(), ActiveAssets: s.assetCount(r.project + "/" + r.location + "/" + r.lake + "/")}
	return l
}

func (s *Server) zoneView(r ref, z *pb.Zone) *pb.Zone {
	z = proto.Clone(z).(*pb.Zone)
	z.AssetStatus = &pb.AssetStatus{UpdateTime: z.GetUpdateTime(), ActiveAssets: s.assetCount(r.zoneTail() + "/")}
	return z
}

func checkLabels(labels map[string]string) error {
	for k, v := range labels {
		if k == "" || len(k) > 63 || len(v) > 63 {
			return invalid("Invalid label %q=%q: keys are 1-63 characters and values at most 63.", k, v)
		}
	}
	return nil
}

// --- Lakes.

func (s *Server) CreateLake(_ context.Context, req *pb.CreateLakeRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	m := locRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, invalid("Invalid parent %q: it must be projects/PROJECT/locations/LOCATION.", req.GetParent())
	}
	p, err := s.location(m[1], m[2])
	if err != nil {
		return nil, err
	}
	if err := checkID("lake", req.GetLakeId()); err != nil {
		return nil, err
	}
	l := proto.Clone(req.GetLake()).(*pb.Lake)
	if l == nil {
		l = &pb.Lake{}
	}
	if err := checkCommon(l.GetDisplayName(), l.GetDescription(), l.GetLabels()); err != nil {
		return nil, err
	}
	if err := checkLabels(l.GetLabels()); err != nil {
		return nil, err
	}
	if l.GetMetastore().GetService() != "" {
		return nil, status.Error(codes.Unimplemented, "A lake's Dataproc Metastore service is not supported yet.")
	}
	r := ref{project: p, location: m[2], lake: req.GetLakeId()}
	name := req.GetParent() + "/lakes/" + req.GetLakeId()
	if ok, err := s.exists(r.lakeKey()); err != nil {
		return nil, err
	} else if ok {
		return nil, status.Errorf(codes.AlreadyExists, "Lake %s already exists.", name)
	}
	if req.GetValidateOnly() {
		return s.validated(m[1], m[2], name, "create")
	}
	now := s.ts()
	l.Name, l.Uid, l.CreateTime, l.UpdateTime = name, newUID(), now, now
	l.State = pb.State_CREATING
	l.MetastoreStatus = &pb.Lake_MetastoreStatus{State: pb.Lake_MetastoreStatus_NONE, UpdateTime: now}
	if n := s.projectNumber(m[1]); n != "" {
		l.ServiceAccount = "service-" + n + "@gcp-sa-dataplex.iam.gserviceaccount.com"
	}
	if err := s.save(r.lakeKey(), l); err != nil {
		return nil, err
	}
	return s.startOp(m[1], m[2], name, "create", func() (proto.Message, error) {
		l.State = pb.State_ACTIVE
		if err := s.save(r.lakeKey(), l); err != nil {
			return nil, err
		}
		return s.lakeView(r, l), nil
	})
}

// validated is the operation of a validate_only request: done, empty.
func (s *Server) validated(project, location, target, verb string) (*longrunningpb.Operation, error) {
	op, err := s.startOp(project, location, target, verb, func() (proto.Message, error) { return nil, nil })
	if err != nil {
		return nil, err
	}
	s.settle()
	return proto.Clone(s.ops[op.GetName()]).(*longrunningpb.Operation), nil
}

func (s *Server) GetLake(_ context.Context, req *pb.GetLakeRequest) (*pb.Lake, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseLake(req.GetName())
	if err != nil {
		return nil, err
	}
	l, err := s.getLake(r, req.GetName())
	if err != nil {
		return nil, err
	}
	return s.lakeView(r, l), nil
}

func (s *Server) ListLakes(_ context.Context, req *pb.ListLakesRequest) (*pb.ListLakesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	m := locRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, invalid("Invalid parent %q: it must be projects/PROJECT/locations/LOCATION.", req.GetParent())
	}
	p, err := s.project(m[1])
	if err != nil {
		return nil, err
	}
	ks, err := s.keys(keyPrefix + "lake/" + p + "/" + m[2] + "/")
	if err != nil {
		return nil, err
	}
	var all []*pb.Lake
	for _, k := range ks {
		l := &pb.Lake{}
		if err := s.load(k, l); err != nil {
			return nil, err
		}
		all = append(all, s.lakeView(ref{project: p, location: m[2], lake: l.GetName()[strings.LastIndex(l.GetName(), "/")+1:]}, l))
	}
	all, err = filterOrder(req.GetFilter(), req.GetOrderBy(), all)
	if err != nil {
		return nil, err
	}
	page, next, err := pageItems(req.GetParent()+"|lakes|"+req.GetFilter()+"|"+req.GetOrderBy(), all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &pb.ListLakesResponse{Lakes: page, NextPageToken: next}, nil
}

func (s *Server) UpdateLake(_ context.Context, req *pb.UpdateLakeRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	in := req.GetLake()
	r, err := s.parseLake(in.GetName())
	if err != nil {
		return nil, err
	}
	l, err := s.getLake(r, in.GetName())
	if err != nil {
		return nil, err
	}
	paths, err := maskPaths(req.GetUpdateMask(), map[string]bool{"display_name": true, "description": true, "labels": true, "metastore": true, "metastore.service": true})
	if err != nil {
		return nil, err
	}
	next := proto.Clone(l).(*pb.Lake)
	for _, p := range paths {
		switch p {
		case "display_name":
			next.DisplayName = in.GetDisplayName()
		case "description":
			next.Description = in.GetDescription()
		case "labels":
			next.Labels = in.GetLabels()
		case "metastore", "metastore.service":
			if in.GetMetastore().GetService() != "" {
				return nil, status.Error(codes.Unimplemented, "A lake's Dataproc Metastore service is not supported yet.")
			}
			next.Metastore = nil
		}
	}
	if err := checkCommon(next.GetDisplayName(), next.GetDescription(), next.GetLabels()); err != nil {
		return nil, err
	}
	if err := checkLabels(next.GetLabels()); err != nil {
		return nil, err
	}
	m := lakeRE.FindStringSubmatch(in.GetName())
	if req.GetValidateOnly() {
		return s.validated(m[1], m[2], l.GetName(), "update")
	}
	next.UpdateTime = s.ts()
	if err := s.save(r.lakeKey(), next); err != nil {
		return nil, err
	}
	return s.startOp(m[1], m[2], l.GetName(), "update", func() (proto.Message, error) { return s.lakeView(r, next), nil })
}

func (s *Server) DeleteLake(_ context.Context, req *pb.DeleteLakeRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseLake(req.GetName())
	if err != nil {
		return nil, err
	}
	l, err := s.getLake(r, req.GetName())
	if err != nil {
		return nil, err
	}
	zs, err := s.st.List(keyPrefix + "zone/" + r.project + "/" + r.location + "/" + r.lake + "/")
	if err != nil {
		return nil, err
	}
	if len(zs) > 0 {
		// DeleteLake: "All zones within the lake must be deleted before the
		// lake can be deleted." The code is UNVERIFIED.
		// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
		return nil, status.Errorf(codes.FailedPrecondition, "Lake %s has %d zone(s): all zones within the lake must be deleted before the lake can be deleted.", l.GetName(), len(zs))
	}
	l.State = pb.State_DELETING
	if err := s.save(r.lakeKey(), l); err != nil {
		return nil, err
	}
	m := lakeRE.FindStringSubmatch(req.GetName())
	return s.startOp(m[1], m[2], l.GetName(), "delete", func() (proto.Message, error) { return nil, s.del(r.lakeKey()) })
}

func (s *Server) ListLakeActions(_ context.Context, req *pb.ListLakeActionsRequest) (*pb.ListActionsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseLake(req.GetParent())
	if err != nil {
		return nil, err
	}
	if _, err := s.getLake(r, req.GetParent()); err != nil {
		return nil, err
	}
	// Actions are the issues discovery and security policy application
	// find, neither of which runs here: there are none.
	return &pb.ListActionsResponse{}, nil
}

// --- Zones.

func validZoneSpec(z *pb.Zone) error {
	if z.GetType() == pb.Zone_TYPE_UNSPECIFIED {
		return invalid("zone.type is required: RAW or CURATED.")
	}
	if z.GetResourceSpec().GetLocationType() == pb.Zone_ResourceSpec_LOCATION_TYPE_UNSPECIFIED {
		return invalid("zone.resource_spec.location_type is required: SINGLE_REGION or MULTI_REGION.")
	}
	if z.GetDiscoverySpec() == nil {
		return invalid("zone.discovery_spec is required.")
	}
	if z.GetDiscoverySpec().GetEnabled() {
		return status.Error(codes.Unimplemented, "Discovery is not supported yet: create the zone with discovery_spec.enabled false.")
	}
	return nil
}

func (s *Server) CreateZone(_ context.Context, req *pb.CreateZoneRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	lr, err := s.parseLake(req.GetParent())
	if err != nil {
		return nil, err
	}
	l, err := s.getLake(lr, req.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("zone", req.GetZoneId()); err != nil {
		return nil, err
	}
	if reserved[req.GetZoneId()] {
		return nil, invalid("Invalid zone_id %q: it is a reserved ID.", req.GetZoneId())
	}
	z := proto.Clone(req.GetZone()).(*pb.Zone)
	if z == nil {
		z = &pb.Zone{}
	}
	if err := checkCommon(z.GetDisplayName(), z.GetDescription(), z.GetLabels()); err != nil {
		return nil, err
	}
	if err := checkLabels(z.GetLabels()); err != nil {
		return nil, err
	}
	if err := validZoneSpec(z); err != nil {
		return nil, err
	}
	r := lr
	r.zone = req.GetZoneId()
	name := req.GetParent() + "/zones/" + req.GetZoneId()
	// A zone ID "must be unique across all lakes from all locations in a
	// project".
	zs, err := s.st.List(keyPrefix + "zone/" + r.project + "/")
	if err != nil {
		return nil, err
	}
	for _, k := range zs {
		if k[strings.LastIndex(k, "/")+1:] == r.zone {
			return nil, status.Errorf(codes.AlreadyExists, "Zone %s already exists: a zone ID is unique across all lakes from all locations in a project.", req.GetZoneId())
		}
	}
	m := lakeRE.FindStringSubmatch(req.GetParent())
	if req.GetValidateOnly() {
		return s.validated(m[1], m[2], name, "create")
	}
	if l.GetState() == pb.State_DELETING {
		return nil, status.Errorf(codes.FailedPrecondition, "Lake %s is being deleted.", l.GetName())
	}
	now := s.ts()
	z.Name, z.Uid, z.CreateTime, z.UpdateTime, z.State = name, newUID(), now, now, pb.State_CREATING
	if err := s.save(r.zoneKey(), z); err != nil {
		return nil, err
	}
	return s.startOp(m[1], m[2], name, "create", func() (proto.Message, error) {
		z.State = pb.State_ACTIVE
		if err := s.save(r.zoneKey(), z); err != nil {
			return nil, err
		}
		return s.zoneView(r, z), nil
	})
}

func (s *Server) GetZone(_ context.Context, req *pb.GetZoneRequest) (*pb.Zone, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseZone(req.GetName())
	if err != nil {
		return nil, err
	}
	z, err := s.getZone(r, req.GetName())
	if err != nil {
		return nil, err
	}
	return s.zoneView(r, z), nil
}

func (s *Server) ListZones(_ context.Context, req *pb.ListZonesRequest) (*pb.ListZonesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	lr, err := s.parseLake(req.GetParent())
	if err != nil {
		return nil, err
	}
	if _, err := s.getLake(lr, req.GetParent()); err != nil {
		return nil, err
	}
	ks, err := s.keys(keyPrefix + "zone/" + lr.project + "/" + lr.location + "/" + lr.lake + "/")
	if err != nil {
		return nil, err
	}
	var all []*pb.Zone
	for _, k := range ks {
		z := &pb.Zone{}
		if err := s.load(k, z); err != nil {
			return nil, err
		}
		r := lr
		r.zone = k[strings.LastIndex(k, "/")+1:]
		all = append(all, s.zoneView(r, z))
	}
	all, err = filterOrder(req.GetFilter(), req.GetOrderBy(), all)
	if err != nil {
		return nil, err
	}
	page, next, err := pageItems(req.GetParent()+"|zones|"+req.GetFilter()+"|"+req.GetOrderBy(), all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &pb.ListZonesResponse{Zones: page, NextPageToken: next}, nil
}

func (s *Server) UpdateZone(_ context.Context, req *pb.UpdateZoneRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	in := req.GetZone()
	r, err := s.parseZone(in.GetName())
	if err != nil {
		return nil, err
	}
	z, err := s.getZone(r, in.GetName())
	if err != nil {
		return nil, err
	}
	paths, err := maskPaths(req.GetUpdateMask(), map[string]bool{"display_name": true, "description": true, "labels": true,
		"discovery_spec": true, "type": true, "resource_spec": true})
	if err != nil {
		return nil, err
	}
	next := proto.Clone(z).(*pb.Zone)
	for _, p := range paths {
		switch p {
		case "display_name":
			next.DisplayName = in.GetDisplayName()
		case "description":
			next.Description = in.GetDescription()
		case "labels":
			next.Labels = in.GetLabels()
		case "discovery_spec":
			next.DiscoverySpec = in.GetDiscoverySpec()
		case "type", "resource_spec":
			// Zone.type and resource_spec are Immutable.
			return nil, invalid("zone.%s is immutable.", p)
		}
	}
	if err := checkCommon(next.GetDisplayName(), next.GetDescription(), next.GetLabels()); err != nil {
		return nil, err
	}
	if err := checkLabels(next.GetLabels()); err != nil {
		return nil, err
	}
	if err := validZoneSpec(next); err != nil {
		return nil, err
	}
	m := zoneRE.FindStringSubmatch(in.GetName())
	if req.GetValidateOnly() {
		return s.validated(m[1], m[2], z.GetName(), "update")
	}
	next.UpdateTime = s.ts()
	if err := s.save(r.zoneKey(), next); err != nil {
		return nil, err
	}
	return s.startOp(m[1], m[2], z.GetName(), "update", func() (proto.Message, error) { return s.zoneView(r, next), nil })
}

func (s *Server) DeleteZone(_ context.Context, req *pb.DeleteZoneRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseZone(req.GetName())
	if err != nil {
		return nil, err
	}
	z, err := s.getZone(r, req.GetName())
	if err != nil {
		return nil, err
	}
	if n := s.assetCount(r.zoneTail() + "/"); n > 0 {
		// DeleteZone: "All assets within a zone must be deleted before the
		// zone can be deleted." The code is UNVERIFIED.
		// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
		return nil, status.Errorf(codes.FailedPrecondition, "Zone %s has %d asset(s): all assets within a zone must be deleted before the zone can be deleted.", z.GetName(), n)
	}
	z.State = pb.State_DELETING
	if err := s.save(r.zoneKey(), z); err != nil {
		return nil, err
	}
	m := zoneRE.FindStringSubmatch(req.GetName())
	return s.startOp(m[1], m[2], z.GetName(), "delete", func() (proto.Message, error) {
		// The zone's entities (and their partitions) go with it.
		if err := s.deleteEntities(r, ""); err != nil {
			return nil, err
		}
		return nil, s.del(r.zoneKey())
	})
}

func (s *Server) ListZoneActions(_ context.Context, req *pb.ListZoneActionsRequest) (*pb.ListActionsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseZone(req.GetParent())
	if err != nil {
		return nil, err
	}
	if _, err := s.getZone(r, req.GetParent()); err != nil {
		return nil, err
	}
	return &pb.ListActionsResponse{}, nil
}

// --- Assets.

// bucketRE and datasetRE are an asset resource's relative names, as
// resource_spec.name's comment gives them:
// projects/{project}/buckets/{bucket_id} and
// projects/{project}/datasets/{dataset_id}; bareBucketRE is a bucket ID
// alone.
var (
	bucketRE     = regexp.MustCompile(`^projects/([^/]+)/buckets/([a-z0-9][a-z0-9._-]{1,220}[a-z0-9])$`)
	bareBucketRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$`)
	datasetRE    = regexp.MustCompile(`^projects/([^/]+)/datasets/([A-Za-z0-9_]+)$`)
)

// normalizeResource is the resource name an asset answers with. Google's
// own Dataplex templates read a bucket asset's resource_spec.name as the
// bucket's ID ("gs://" + name, DataplexJdbcIngestion and
// DataplexBigQueryToGcs) and a dataset asset's as
// projects/{project_id}/datasets/{dataset_id} (BigQueryUtils.parseDatasetUrn,
// whose project is an ID, never a number): so a bucket is answered by its
// ID, a dataset with its project's ID. Either is accepted with the
// project's ID or number, or a bucket by its ID alone (UNVERIFIED beyond
// the templates: Google's reference shows only the relative names).
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func (s *Server) normalizeResource(spec *pb.Asset_ResourceSpec) error {
	switch spec.GetType() {
	case pb.Asset_ResourceSpec_STORAGE_BUCKET:
		if m := bucketRE.FindStringSubmatch(spec.GetName()); m != nil {
			if _, err := s.project(m[1]); err != nil {
				return err
			}
			spec.Name = m[2]
			return nil
		}
		if !bareBucketRE.MatchString(spec.GetName()) {
			return invalid("Invalid asset.resource_spec.name %q: a Cloud Storage bucket is projects/{project}/buckets/{bucket_id}.", spec.GetName())
		}
	case pb.Asset_ResourceSpec_BIGQUERY_DATASET:
		m := datasetRE.FindStringSubmatch(spec.GetName())
		if m == nil || len(m[2]) > 1024 {
			return invalid("Invalid asset.resource_spec.name %q: a BigQuery dataset is projects/{project}/datasets/{dataset_id}.", spec.GetName())
		}
		p, err := s.project(m[1])
		if err != nil {
			return err
		}
		spec.Name = "projects/" + p + "/datasets/" + m[2]
	}
	return nil
}

func validAsset(a *pb.Asset) error {
	spec := a.GetResourceSpec()
	switch spec.GetType() {
	case pb.Asset_ResourceSpec_STORAGE_BUCKET:
	case pb.Asset_ResourceSpec_BIGQUERY_DATASET:
		if spec.GetReadAccessMode() != pb.Asset_ResourceSpec_ACCESS_MODE_UNSPECIFIED {
			return invalid("asset.resource_spec.read_access_mode is only available to storage bucket assets.")
		}
	default:
		return invalid("asset.resource_spec.type is required: STORAGE_BUCKET or BIGQUERY_DATASET.")
	}
	if spec.GetName() == "" {
		return invalid("asset.resource_spec.name is required.")
	}
	if a.GetDiscoverySpec().GetEnabled() {
		return status.Error(codes.Unimplemented, "Discovery is not supported yet: create the asset with discovery_spec.enabled false.")
	}
	return nil
}

// assetDefaults fills an asset's output-only statuses.
func (s *Server) assetDefaults(z *pb.Zone, a *pb.Asset) {
	now := s.ts()
	if a.GetResourceSpec().GetType() == pb.Asset_ResourceSpec_STORAGE_BUCKET && a.GetResourceSpec().GetReadAccessMode() == pb.Asset_ResourceSpec_ACCESS_MODE_UNSPECIFIED {
		// "If unspecified, the access mode is DIRECT" (UNVERIFIED: the
		// enum's comment says only that DIRECT is "Data is accessed
		// directly using storage APIs").
		// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
		a.ResourceSpec.ReadAccessMode = pb.Asset_ResourceSpec_DIRECT
	}
	a.ResourceStatus = &pb.Asset_ResourceStatus{State: pb.Asset_ResourceStatus_READY, UpdateTime: now}
	a.SecurityStatus = &pb.Asset_SecurityStatus{State: pb.Asset_SecurityStatus_READY, UpdateTime: now}
	if a.GetDiscoverySpec() == nil {
		// An asset without its own discovery spec inherits its zone's.
		a.DiscoverySpec = &pb.Asset_DiscoverySpec{Enabled: z.GetDiscoverySpec().GetEnabled(),
			IncludePatterns: z.GetDiscoverySpec().GetIncludePatterns(), ExcludePatterns: z.GetDiscoverySpec().GetExcludePatterns()}
	}
	a.DiscoveryStatus = &pb.Asset_DiscoveryStatus{State: pb.Asset_DiscoveryStatus_DISABLED, UpdateTime: now}
}

func (s *Server) CreateAsset(_ context.Context, req *pb.CreateAssetRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	zr, err := s.parseZone(req.GetParent())
	if err != nil {
		return nil, err
	}
	z, err := s.getZone(zr, req.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("asset", req.GetAssetId()); err != nil {
		return nil, err
	}
	a := proto.Clone(req.GetAsset()).(*pb.Asset)
	if a == nil {
		a = &pb.Asset{}
	}
	if err := checkCommon(a.GetDisplayName(), a.GetDescription(), a.GetLabels()); err != nil {
		return nil, err
	}
	if err := checkLabels(a.GetLabels()); err != nil {
		return nil, err
	}
	if err := validAsset(a); err != nil {
		return nil, err
	}
	if err := s.normalizeResource(a.ResourceSpec); err != nil {
		return nil, err
	}
	r := zr
	r.leaf = req.GetAssetId()
	name := req.GetParent() + "/assets/" + req.GetAssetId()
	if ok, err := s.exists(r.assetKey()); err != nil {
		return nil, err
	} else if ok {
		return nil, status.Errorf(codes.AlreadyExists, "Asset %s already exists.", name)
	}
	if err := s.resourceInUse(a.GetResourceSpec().GetName(), name); err != nil {
		return nil, err
	}
	m := zoneRE.FindStringSubmatch(req.GetParent())
	if req.GetValidateOnly() {
		return s.validated(m[1], m[2], name, "create")
	}
	now := s.ts()
	a.Name, a.Uid, a.CreateTime, a.UpdateTime, a.State = name, newUID(), now, now, pb.State_CREATING
	s.assetDefaults(z, a)
	if err := s.save(r.assetKey(), a); err != nil {
		return nil, err
	}
	return s.startOp(m[1], m[2], name, "create", func() (proto.Message, error) {
		a.State = pb.State_ACTIVE
		if err := s.save(r.assetKey(), a); err != nil {
			return nil, err
		}
		return a, nil
	})
}

// resourceInUse refuses a bucket or dataset another asset already
// manages: "a given storage bucket or BigQuery dataset can only be
// attached to a single lake" (UNVERIFIED: the docs' "you can add a bucket
// or dataset as an asset to only one zone").
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func (s *Server) resourceInUse(resource, name string) error {
	ks, err := s.st.List(keyPrefix + "asset/")
	if err != nil {
		return err
	}
	for _, k := range ks {
		a := &pb.Asset{}
		if err := s.load(k, a); err != nil {
			return err
		}
		if sameResource(a.GetResourceSpec().GetName(), resource) && a.GetName() != name {
			return status.Errorf(codes.AlreadyExists, "Resource %s is already attached to asset %s.", resource, a.GetName())
		}
	}
	return nil
}

// sameResource compares two resource names by what follows the project:
// a bucket's name is global, a dataset's is its project's.
func sameResource(a, b string) bool {
	if ma, mb := bucketRE.FindStringSubmatch(a), bucketRE.FindStringSubmatch(b); ma != nil && mb != nil {
		return ma[2] == mb[2]
	}
	return a == b
}

func (s *Server) GetAsset(_ context.Context, req *pb.GetAssetRequest) (*pb.Asset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseAsset(req.GetName())
	if err != nil {
		return nil, err
	}
	return s.getAsset(r, req.GetName())
}

func (s *Server) ListAssets(_ context.Context, req *pb.ListAssetsRequest) (*pb.ListAssetsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	zr, err := s.parseZone(req.GetParent())
	if err != nil {
		return nil, err
	}
	if _, err := s.getZone(zr, req.GetParent()); err != nil {
		return nil, err
	}
	ks, err := s.keys(keyPrefix + "asset/" + zr.zoneTail() + "/")
	if err != nil {
		return nil, err
	}
	var all []*pb.Asset
	for _, k := range ks {
		a := &pb.Asset{}
		if err := s.load(k, a); err != nil {
			return nil, err
		}
		all = append(all, a)
	}
	all, err = filterOrder(req.GetFilter(), req.GetOrderBy(), all)
	if err != nil {
		return nil, err
	}
	page, next, err := pageItems(req.GetParent()+"|assets|"+req.GetFilter()+"|"+req.GetOrderBy(), all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &pb.ListAssetsResponse{Assets: page, NextPageToken: next}, nil
}

func (s *Server) UpdateAsset(_ context.Context, req *pb.UpdateAssetRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	in := req.GetAsset()
	r, err := s.parseAsset(in.GetName())
	if err != nil {
		return nil, err
	}
	a, err := s.getAsset(r, in.GetName())
	if err != nil {
		return nil, err
	}
	z, err := s.getZone(r, in.GetName()[:strings.LastIndex(in.GetName(), "/assets/")])
	if err != nil {
		return nil, err
	}
	paths, err := maskPaths(req.GetUpdateMask(), map[string]bool{"display_name": true, "description": true, "labels": true,
		"discovery_spec": true, "resource_spec": true, "resource_spec.read_access_mode": true, "resource_spec.name": true, "resource_spec.type": true})
	if err != nil {
		return nil, err
	}
	next := proto.Clone(a).(*pb.Asset)
	for _, p := range paths {
		switch p {
		case "display_name":
			next.DisplayName = in.GetDisplayName()
		case "description":
			next.Description = in.GetDescription()
		case "labels":
			next.Labels = in.GetLabels()
		case "discovery_spec":
			next.DiscoverySpec = in.GetDiscoverySpec()
		case "resource_spec.read_access_mode":
			next.ResourceSpec.ReadAccessMode = in.GetResourceSpec().GetReadAccessMode()
		case "resource_spec", "resource_spec.name", "resource_spec.type":
			spec := proto.Clone(in.GetResourceSpec()).(*pb.Asset_ResourceSpec)
			if spec == nil {
				spec = &pb.Asset_ResourceSpec{}
			}
			if err := s.normalizeResource(spec); err != nil {
				return nil, err
			}
			if spec.GetName() != a.GetResourceSpec().GetName() || spec.GetType() != a.GetResourceSpec().GetType() {
				return nil, invalid("asset.resource_spec's name and type are immutable.")
			}
			next.ResourceSpec.ReadAccessMode = spec.GetReadAccessMode()
		}
	}
	if err := checkCommon(next.GetDisplayName(), next.GetDescription(), next.GetLabels()); err != nil {
		return nil, err
	}
	if err := checkLabels(next.GetLabels()); err != nil {
		return nil, err
	}
	if err := validAsset(next); err != nil {
		return nil, err
	}
	m := assetRE.FindStringSubmatch(in.GetName())
	if req.GetValidateOnly() {
		return s.validated(m[1], m[2], a.GetName(), "update")
	}
	next.UpdateTime = s.ts()
	s.assetDefaults(z, next)
	if err := s.save(r.assetKey(), next); err != nil {
		return nil, err
	}
	return s.startOp(m[1], m[2], a.GetName(), "update", func() (proto.Message, error) { return next, nil })
}

func (s *Server) DeleteAsset(_ context.Context, req *pb.DeleteAssetRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseAsset(req.GetName())
	if err != nil {
		return nil, err
	}
	a, err := s.getAsset(r, req.GetName())
	if err != nil {
		return nil, err
	}
	a.State = pb.State_DELETING
	if err := s.save(r.assetKey(), a); err != nil {
		return nil, err
	}
	m := assetRE.FindStringSubmatch(req.GetName())
	return s.startOp(m[1], m[2], a.GetName(), "delete", func() (proto.Message, error) {
		// DeleteAsset: "The referenced storage resource is detached
		// (default) or deleted based on the associated Lifecycle policy."
		// Detached: the bucket or dataset stays; the asset's entities, its
		// metadata in the zone, go with it (UNVERIFIED).
		// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
		if err := s.deleteEntities(r, r.leaf); err != nil {
			return nil, err
		}
		return nil, s.del(r.assetKey())
	})
}

func (s *Server) ListAssetActions(_ context.Context, req *pb.ListAssetActionsRequest) (*pb.ListActionsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseAsset(req.GetParent())
	if err != nil {
		return nil, err
	}
	if _, err := s.getAsset(r, req.GetParent()); err != nil {
		return nil, err
	}
	return &pb.ListActionsResponse{}, nil
}

// --- Helpers shared by the lists and updates.

// maskPaths are an update mask's paths, each one allowed names; an empty
// mask is every allowed top-level field (UNVERIFIED: the reference says
// "Required. Mask of fields to update.").
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func maskPaths(mask *fieldmaskpb.FieldMask, allowed map[string]bool) ([]string, error) {
	if len(mask.GetPaths()) == 0 {
		return nil, invalid("update_mask is required.")
	}
	var out []string
	for _, p := range mask.GetPaths() {
		p = camelToSnake(p)
		if !allowed[p] {
			return nil, invalid("Invalid update_mask path %q: it is not a field that can be updated.", p)
		}
		out = append(out, p)
	}
	return out, nil
}

func camelToSnake(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
			b.WriteRune(r + ('a' - 'A'))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// filterOrder applies an AIP-160 filter and an order_by to a list; the
// default order is by name.
func filterOrder[T proto.Message](filter, orderBy string, items []T) ([]T, error) {
	if orderBy == "" {
		orderBy = "name"
	}
	out, err := aipfilter.List(filter, orderBy, items)
	if err != nil {
		return nil, invalid("Invalid filter or order_by: %v", err)
	}
	return out, nil
}

// pageItems pages a list of lakes, zones or assets: page_size 0 answers
// everything (UNVERIFIED: the reference says "The service may return
// fewer than this value", with no default or maximum; 1000 here).
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func pageItems[T any](scope string, items []T, token string, size int32) ([]T, string, error) {
	idx := make([]string, len(items))
	for i := range items {
		idx[i] = strconv.Itoa(i)
	}
	page, next, err := pageOf(scope, idx, token, size, 1000, 1000)
	if err != nil {
		return nil, "", err
	}
	out := make([]T, 0, len(page))
	for _, i := range page {
		n, _ := strconv.Atoi(i)
		out = append(out, items[n])
	}
	return out, next, nil
}
