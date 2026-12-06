package vertexai

// Agent Platform's Vertex AI Feature Store (#2402): FeatureRegistryService
// (feature groups and their features), FeatureOnlineStoreAdminService
// (online stores, feature views and their syncs) and
// FeatureOnlineStoreService (FetchFeatureValues and SearchNearestEntities),
// over gRPC and REST. A feature view's sync reads its BigQuery source from
// the instance's BigQuery and keeps the latest row of each entity, which
// online serving answers.
//
// Documented behaviour (the FeatureRegistryService,
// FeatureOnlineStoreAdminService, FeatureOnlineStoreService, FeatureGroup,
// Feature, FeatureOnlineStore, FeatureView and FeatureViewSync protos,
// cloud.google.com/go/aiplatform v1.127.0; the REST reference of
// projects.locations.featureGroups and .featureOnlineStores;
// https://cloud.google.com/vertex-ai/docs/featurestore/latest/overview,
// .../create-featuregroup, .../create-feature, .../create-onlinestore,
// .../create-featureview, .../sync-data, .../serve-feature-values,
// .../prepare-data-source; read 2026-12-02):
//   - feature group and feature IDs are "up to 128 characters, and valid
//     characters are [a-z0-9_]. The first character cannot be a number";
//     online store and feature view IDs the same, up to 60 characters;
//   - a feature group's big_query.big_query_source.input_uri is required,
//     its entity_id_columns default to entity_id; a feature's
//     version_column_name defaults to its ID;
//   - create, update and delete are long-running; deleting a feature group
//     or an online store that holds features or feature views needs force;
//   - an online store is Bigtable or Optimized; an Optimized one has a
//     dedicated serving endpoint;
//   - a feature view's source is a BigQuery table or view (its
//     entity_id_columns required) or feature groups and their features;
//     run_sync_immediately starts a sync at create, a sync_config's cron
//     runs one on schedule, and SyncFeatureView one on demand;
//   - "the data source must have a feature_timestamp column" for a feature
//     group's time series; online serving answers each entity's latest
//     values;
//   - FetchFeatureValues takes a key or a composite key's parts in the
//     entity ID columns' order, answers KEY_VALUE unless PROTO_STRUCT is
//     asked, and NOT_FOUND for a key the view does not hold;
//   - SearchNearestEntities needs an Optimized store and an index_config's
//     embedding column.
//
// Local: a Bigtable online store's nodes and an Optimized one's serving
// endpoint are not provisioned: both serve from the instance's state, on
// this endpoint. A sync's total_slot is 0 (no BigQuery slots are metered).

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/genproto/googleapis/type/interval"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

var (
	fsIDRE       = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,127}$`)
	fsOnlineIDRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,59}$`)
)

const (
	fsIDRule       = "it may be up to 128 characters, and valid characters are [a-z0-9_]; the first character cannot be a number"
	fsOnlineIDRule = "it may be up to 60 characters, and valid characters are [a-z0-9_]; the first character cannot be a number"
)

var (
	featureGroupKind = &apKind{title: "FeatureGroup", coll: "featureGroups", field: "feature_group", id: fsIDRE, idRule: fsIDRule,
		mutable: []string{"labels", "description", "big_query"}, filter: []string{"create_time", "update_time", "labels"}, orderID: "feature_group_id"}
	featureKind = &apKind{title: "Feature", coll: "features", field: "feature", parent: featureGroupKind, id: fsIDRE, idRule: fsIDRule,
		mutable: []string{"description", "labels", "disable_monitoring", "point_of_contact"},
		filter:  []string{"create_time", "update_time", "labels", "value_type"}, orderID: "feature_id"}
	onlineStoreKind = &apKind{title: "FeatureOnlineStore", coll: "featureOnlineStores", field: "feature_online_store", id: fsOnlineIDRE,
		idRule: fsOnlineIDRule, mutable: []string{"labels", "bigtable", "dedicated_serving_endpoint"}, filter: []string{"create_time", "update_time", "labels"},
		orderID: "feature_online_store_id"}
	featureViewKind = &apKind{title: "FeatureView", coll: "featureViews", field: "feature_view", parent: onlineStoreKind, id: fsOnlineIDRE,
		idRule: fsOnlineIDRule, mutable: []string{"labels", "service_agent_type", "big_query_source", "feature_registry_source", "sync_config", "optimized_config"},
		filter: []string{"create_time", "update_time", "labels"}, orderID: "feature_view_id"}
	viewSyncKind = &apKind{title: "FeatureViewSync", coll: "featureViewSyncs", field: "feature_view_sync", parent: featureViewKind,
		id: regexp.MustCompile(`^[0-9]+$`), idRule: "it is generated", genID: true, filter: []string{"create_time"}}
)

type featureRegistryService struct {
	aiplatformpb.UnimplementedFeatureRegistryServiceServer
	s *Server
}

type featureOnlineAdminService struct {
	aiplatformpb.UnimplementedFeatureOnlineStoreAdminServiceServer
	s *Server
}

type featureOnlineService struct {
	aiplatformpb.UnimplementedFeatureOnlineStoreServiceServer
	s *Server
}

// apCreateOp stores in and answers a finished operation with meta.
func (s *Server) apCreateOp(k *apKind, parent, id string, in proto.Message, check func(st *apStore, m proto.Message) error, meta proto.Message) (*longrunningpb.Operation, error) {
	st := s.agentPlatform()
	st.mu.Lock()
	m, err := st.create(k, parent, id, in)
	if err == nil && check != nil {
		if err = check(st, m); err != nil {
			delete(st.res, apName(m))
		}
	}
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	st.save()
	out := proto.Clone(m)
	st.mu.Unlock()
	return s.finished(apName(out), meta, out, nil)
}

// apUpdateOp updates in and answers a finished operation with meta.
func (s *Server) apUpdateOp(k *apKind, in proto.Message, paths []string, emptyAll bool, check func(st *apStore, m proto.Message) error, meta proto.Message) (*longrunningpb.Operation, error) {
	st := s.agentPlatform()
	st.mu.Lock()
	m, err := st.update(k, in, maskPaths(paths), emptyAll)
	if err == nil && check != nil {
		err = check(st, m)
	}
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	st.res[apName(m)] = m
	st.save()
	out := proto.Clone(m)
	st.mu.Unlock()
	return s.finished(apName(out), meta, out, nil)
}

// apDeleteForce deletes name, refusing when it holds children of coll
// unless force.
func (s *Server) apDeleteForce(k *apKind, name string, force bool, coll string) (*longrunningpb.Operation, error) {
	st := s.agentPlatform()
	st.mu.Lock()
	if _, err := st.lookup(k, "name", name); err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	if !force {
		for _, c := range st.children(name) {
			if strings.HasPrefix(c, name+"/"+coll+"/") {
				st.mu.Unlock()
				return nil, grpcError(apierror.FailedPrecondition("%s %s holds %s (%s); delete them first, or set force to delete them with it",
					k.title, name, coll, c))
			}
		}
	}
	st.drop(name)
	st.save()
	st.mu.Unlock()
	return s.finished(name, &aiplatformpb.DeleteOperationMetadata{GenericMetadata: generic()}, &emptypb.Empty{}, nil)
}

// ---- FeatureRegistryService

func checkFeatureGroup(_ *apStore, m proto.Message) error {
	g := m.(*aiplatformpb.FeatureGroup)
	bq := g.GetBigQuery()
	if bq == nil {
		return apierror.InvalidArgument("feature_group.big_query is required: a feature group's source is a BigQuery table or view")
	}
	if bqTableURI(bq.GetBigQuerySource().GetInputUri()) == nil {
		return apierror.InvalidArgument("feature_group.big_query.big_query_source.input_uri %q is not bq://project.dataset.table", bq.GetBigQuerySource().GetInputUri())
	}
	return nil
}

func (f *featureRegistryService) CreateFeatureGroup(_ context.Context, req *aiplatformpb.CreateFeatureGroupRequest) (*longrunningpb.Operation, error) {
	return f.s.apCreateOp(featureGroupKind, req.GetParent(), req.GetFeatureGroupId(), req.GetFeatureGroup(), checkFeatureGroup,
		&aiplatformpb.CreateFeatureGroupOperationMetadata{GenericMetadata: generic()})
}

func (f *featureRegistryService) GetFeatureGroup(_ context.Context, req *aiplatformpb.GetFeatureGroupRequest) (*aiplatformpb.FeatureGroup, error) {
	return apGetAs[*aiplatformpb.FeatureGroup](f.s, featureGroupKind, req.GetName())
}

func (f *featureRegistryService) ListFeatureGroups(_ context.Context, req *aiplatformpb.ListFeatureGroupsRequest) (*aiplatformpb.ListFeatureGroupsResponse, error) {
	items, next, err := apListAs[*aiplatformpb.FeatureGroup](f.s, featureGroupKind, req.GetParent(), req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.ListFeatureGroupsResponse{FeatureGroups: items, NextPageToken: next}, nil
}

func (f *featureRegistryService) UpdateFeatureGroup(_ context.Context, req *aiplatformpb.UpdateFeatureGroupRequest) (*longrunningpb.Operation, error) {
	return f.s.apUpdateOp(featureGroupKind, req.GetFeatureGroup(), req.GetUpdateMask().GetPaths(), true, checkFeatureGroup,
		&aiplatformpb.UpdateFeatureGroupOperationMetadata{GenericMetadata: generic()})
}

func (f *featureRegistryService) DeleteFeatureGroup(_ context.Context, req *aiplatformpb.DeleteFeatureGroupRequest) (*longrunningpb.Operation, error) {
	return f.s.apDeleteForce(featureGroupKind, req.GetName(), req.GetForce(), "features")
}

// prepFeature defaults a feature's version column to its ID.
func prepFeature(in *aiplatformpb.Feature, id string) *aiplatformpb.Feature {
	if in == nil {
		return nil
	}
	in = proto.Clone(in).(*aiplatformpb.Feature)
	if in.VersionColumnName == "" {
		in.VersionColumnName = id
	}
	in.MonitoringStatsAnomalies = nil
	return in
}

func checkFeatureParent(parent string) error {
	if strings.Contains(parent, "/featurestores/") {
		return apierror.Unimplemented("parent %q: the legacy Feature Store's entity types are not served; create the feature in a feature group "+
			"(projects/{project}/locations/{location}/featureGroups/{feature_group})", parent)
	}
	return nil
}

func (f *featureRegistryService) CreateFeature(_ context.Context, req *aiplatformpb.CreateFeatureRequest) (*longrunningpb.Operation, error) {
	if err := checkFeatureParent(req.GetParent()); err != nil {
		return nil, grpcError(err)
	}
	return f.s.apCreateOp(featureKind, req.GetParent(), req.GetFeatureId(), prepFeature(req.GetFeature(), req.GetFeatureId()), nil,
		&aiplatformpb.CreateFeatureOperationMetadata{GenericMetadata: generic()})
}

func (f *featureRegistryService) BatchCreateFeatures(_ context.Context, req *aiplatformpb.BatchCreateFeaturesRequest) (*longrunningpb.Operation, error) {
	if err := checkFeatureParent(req.GetParent()); err != nil {
		return nil, grpcError(err)
	}
	st := f.s.agentPlatform()
	st.mu.Lock()
	out := &aiplatformpb.BatchCreateFeaturesResponse{}
	for i, r := range req.GetRequests() {
		if p := r.GetParent(); p != "" && p != req.GetParent() {
			for _, done := range out.Features {
				delete(st.res, done.GetName())
			}
			st.mu.Unlock()
			return nil, grpcError(apierror.InvalidArgument("requests[%d].parent %q is not the batch's parent %q", i, p, req.GetParent()))
		}
		m, err := st.create(featureKind, req.GetParent(), r.GetFeatureId(), prepFeature(r.GetFeature(), r.GetFeatureId()))
		if err != nil {
			for _, done := range out.Features {
				delete(st.res, done.GetName())
			}
			st.mu.Unlock()
			return nil, grpcError(apPrefix(err, "requests[%d]: ", i))
		}
		out.Features = append(out.Features, proto.Clone(m).(*aiplatformpb.Feature))
	}
	st.save()
	st.mu.Unlock()
	return f.s.finished(req.GetParent(), &aiplatformpb.BatchCreateFeaturesOperationMetadata{GenericMetadata: generic()}, out, nil)
}

func (f *featureRegistryService) GetFeature(_ context.Context, req *aiplatformpb.GetFeatureRequest) (*aiplatformpb.Feature, error) {
	if err := checkFeatureParent(req.GetName()); err != nil {
		return nil, grpcError(err)
	}
	return apGetAs[*aiplatformpb.Feature](f.s, featureKind, req.GetName())
}

func (f *featureRegistryService) ListFeatures(_ context.Context, req *aiplatformpb.ListFeaturesRequest) (*aiplatformpb.ListFeaturesResponse, error) {
	if err := checkFeatureParent(req.GetParent()); err != nil {
		return nil, grpcError(err)
	}
	items, next, err := apListAs[*aiplatformpb.Feature](f.s, featureKind, req.GetParent(), req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.ListFeaturesResponse{Features: items, NextPageToken: next}, nil
}

func (f *featureRegistryService) UpdateFeature(_ context.Context, req *aiplatformpb.UpdateFeatureRequest) (*longrunningpb.Operation, error) {
	if err := checkFeatureParent(req.GetFeature().GetName()); err != nil {
		return nil, grpcError(err)
	}
	return f.s.apUpdateOp(featureKind, req.GetFeature(), req.GetUpdateMask().GetPaths(), true, nil,
		&aiplatformpb.UpdateFeatureOperationMetadata{GenericMetadata: generic()})
}

func (f *featureRegistryService) DeleteFeature(_ context.Context, req *aiplatformpb.DeleteFeatureRequest) (*longrunningpb.Operation, error) {
	if err := checkFeatureParent(req.GetName()); err != nil {
		return nil, grpcError(err)
	}
	return f.s.apDelete(featureKind, req.GetName())
}

// ---- FeatureOnlineStoreAdminService

func checkOnlineStore(_ *apStore, m proto.Message) error {
	fos := m.(*aiplatformpb.FeatureOnlineStore)
	if fos.GetBigtable() == nil && fos.GetOptimized() == nil {
		return apierror.InvalidArgument("feature_online_store's storage type is required: bigtable or optimized")
	}
	if bt := fos.GetBigtable(); bt != nil {
		as := bt.GetAutoScaling()
		if as.GetMinNodeCount() < 1 {
			return apierror.InvalidArgument("feature_online_store.bigtable.auto_scaling.min_node_count must be at least 1")
		}
		if as.GetMaxNodeCount() < as.GetMinNodeCount() {
			return apierror.InvalidArgument("feature_online_store.bigtable.auto_scaling.max_node_count must be at least min_node_count")
		}
		if c := as.GetCpuUtilizationTarget(); c != 0 && (c < 10 || c > 80) {
			return apierror.InvalidArgument("feature_online_store.bigtable.auto_scaling.cpu_utilization_target must be between 10 and 80")
		}
	}
	if fos.GetEncryptionSpec().GetKmsKeyName() != "" {
		return apierror.Unimplemented("feature_online_store.encryption_spec: customer-managed keys are not served for Feature Store on this instance")
	}
	if fos.GetDedicatedServingEndpoint().GetPrivateServiceConnectConfig().GetEnablePrivateServiceConnect() {
		return apierror.Unimplemented("feature_online_store.dedicated_serving_endpoint.private_service_connect_config: Private Service Connect " +
			"is not served for Feature Store on this instance")
	}
	return nil
}

// onlineView fills an online store's output fields.
func onlineView(fos *aiplatformpb.FeatureOnlineStore) {
	fos.State = aiplatformpb.FeatureOnlineStore_STABLE
	if fos.GetOptimized() != nil {
		project, location, _, _ := parseChild("name", "featureOnlineStores", fos.GetName())
		if fos.DedicatedServingEndpoint == nil {
			fos.DedicatedServingEndpoint = &aiplatformpb.FeatureOnlineStore_DedicatedServingEndpoint{}
		}
		fos.DedicatedServingEndpoint.PublicEndpointDomainName = fmt.Sprintf("%s.%s-%s.featurestore.vertexai.goog",
			numericID()[:10], location, project)
	}
}

func (f *featureOnlineAdminService) CreateFeatureOnlineStore(_ context.Context, req *aiplatformpb.CreateFeatureOnlineStoreRequest) (*longrunningpb.Operation, error) {
	return f.s.apCreateOp(onlineStoreKind, req.GetParent(), req.GetFeatureOnlineStoreId(), req.GetFeatureOnlineStore(),
		func(st *apStore, m proto.Message) error {
			if err := checkOnlineStore(st, m); err != nil {
				return err
			}
			onlineView(m.(*aiplatformpb.FeatureOnlineStore))
			return nil
		}, &aiplatformpb.CreateFeatureOnlineStoreOperationMetadata{GenericMetadata: generic()})
}

func (f *featureOnlineAdminService) GetFeatureOnlineStore(_ context.Context, req *aiplatformpb.GetFeatureOnlineStoreRequest) (*aiplatformpb.FeatureOnlineStore, error) {
	return apGetAs[*aiplatformpb.FeatureOnlineStore](f.s, onlineStoreKind, req.GetName())
}

func (f *featureOnlineAdminService) ListFeatureOnlineStores(_ context.Context, req *aiplatformpb.ListFeatureOnlineStoresRequest) (*aiplatformpb.ListFeatureOnlineStoresResponse, error) {
	items, next, err := apListAs[*aiplatformpb.FeatureOnlineStore](f.s, onlineStoreKind, req.GetParent(), req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.ListFeatureOnlineStoresResponse{FeatureOnlineStores: items, NextPageToken: next}, nil
}

func (f *featureOnlineAdminService) UpdateFeatureOnlineStore(_ context.Context, req *aiplatformpb.UpdateFeatureOnlineStoreRequest) (*longrunningpb.Operation, error) {
	return f.s.apUpdateOp(onlineStoreKind, req.GetFeatureOnlineStore(), req.GetUpdateMask().GetPaths(), true,
		func(st *apStore, m proto.Message) error {
			fos := m.(*aiplatformpb.FeatureOnlineStore)
			prev := st.res[fos.GetName()].(*aiplatformpb.FeatureOnlineStore)
			if (prev.GetOptimized() != nil) != (fos.GetOptimized() != nil) || (prev.GetBigtable() != nil) != (fos.GetBigtable() != nil) {
				return apierror.InvalidArgument("an online store's storage type cannot change")
			}
			if err := checkOnlineStore(st, m); err != nil {
				return err
			}
			if fos.GetOptimized() != nil {
				fos.DedicatedServingEndpoint = prev.GetDedicatedServingEndpoint()
			}
			return nil
		}, &aiplatformpb.UpdateFeatureOnlineStoreOperationMetadata{GenericMetadata: generic()})
}

func (f *featureOnlineAdminService) DeleteFeatureOnlineStore(_ context.Context, req *aiplatformpb.DeleteFeatureOnlineStoreRequest) (*longrunningpb.Operation, error) {
	return f.s.apDeleteForce(onlineStoreKind, req.GetName(), req.GetForce(), "featureViews")
}

// checkFeatureView validates a view's source against the store; the
// caller holds st.mu.
func checkFeatureView(st *apStore, m proto.Message) error {
	fv := m.(*aiplatformpb.FeatureView)
	switch {
	case fv.GetBigQuerySource() != nil:
		src := fv.GetBigQuerySource()
		if bqTableURI(src.GetUri()) == nil {
			return apierror.InvalidArgument("feature_view.big_query_source.uri %q is not bq://project.dataset.table", src.GetUri())
		}
		if len(src.GetEntityIdColumns()) == 0 {
			return apierror.InvalidArgument("feature_view.big_query_source.entity_id_columns is required")
		}
	case fv.GetFeatureRegistrySource() != nil:
		groups := fv.GetFeatureRegistrySource().GetFeatureGroups()
		if len(groups) == 0 {
			return apierror.InvalidArgument("feature_view.feature_registry_source.feature_groups is required")
		}
		project, location, _, _ := parseChild("name", "featureOnlineStores", apParent(fv.GetName()))
		for i, g := range groups {
			gn := "projects/" + project + "/locations/" + location + "/featureGroups/" + g.GetFeatureGroupId()
			if _, ok := st.res[gn]; !ok {
				return apierror.NotFound("feature_view.feature_registry_source.feature_groups[%d]: FeatureGroup %s not found", i, gn)
			}
			if len(g.GetFeatureIds()) == 0 {
				return apierror.InvalidArgument("feature_view.feature_registry_source.feature_groups[%d].feature_ids is required", i)
			}
			for _, id := range g.GetFeatureIds() {
				if _, ok := st.res[gn+"/features/"+id]; !ok {
					return apierror.NotFound("feature_view.feature_registry_source.feature_groups[%d]: Feature %s/features/%s not found", i, gn, id)
				}
			}
		}
	case fv.GetVertexRagSource() != nil:
		return apierror.Unimplemented("feature_view.vertex_rag_source is not served: a RAG source's feature views are not built on this instance")
	default:
		return apierror.InvalidArgument("feature_view's source is required: big_query_source or feature_registry_source")
	}
	if c := fv.GetSyncConfig().GetCron(); c != "" {
		if _, err := parseCron(c); err != nil {
			return apierror.InvalidArgument("feature_view.sync_config.cron %q: %v", c, err)
		}
	}
	if fv.GetSyncConfig().GetContinuous() {
		return apierror.Unimplemented("feature_view.sync_config.continuous: continuous sync is not served; use a cron schedule or SyncFeatureView")
	}
	store, _ := st.res[apParent(fv.GetName())].(*aiplatformpb.FeatureOnlineStore)
	if ic := fv.GetIndexConfig(); ic != nil {
		if store.GetOptimized() == nil {
			return apierror.InvalidArgument("feature_view.index_config needs an Optimized online store; %s is Bigtable", store.GetName())
		}
		if ic.GetEmbeddingColumn() == "" {
			return apierror.InvalidArgument("feature_view.index_config.embedding_column is required")
		}
	}
	return nil
}

func (f *featureOnlineAdminService) CreateFeatureView(_ context.Context, req *aiplatformpb.CreateFeatureViewRequest) (*longrunningpb.Operation, error) {
	op, err := f.s.apCreateOp(featureViewKind, req.GetParent(), req.GetFeatureViewId(), req.GetFeatureView(), checkFeatureView,
		&aiplatformpb.CreateFeatureViewOperationMetadata{GenericMetadata: generic()})
	if err == nil && req.GetRunSyncImmediately() {
		_, _ = f.s.startSync(req.GetParent() + "/featureViews/" + req.GetFeatureViewId())
	}
	return op, err
}

func (f *featureOnlineAdminService) GetFeatureView(_ context.Context, req *aiplatformpb.GetFeatureViewRequest) (*aiplatformpb.FeatureView, error) {
	return apGetAs[*aiplatformpb.FeatureView](f.s, featureViewKind, req.GetName())
}

func (f *featureOnlineAdminService) ListFeatureViews(_ context.Context, req *aiplatformpb.ListFeatureViewsRequest) (*aiplatformpb.ListFeatureViewsResponse, error) {
	items, next, err := apListAs[*aiplatformpb.FeatureView](f.s, featureViewKind, req.GetParent(), req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.ListFeatureViewsResponse{FeatureViews: items, NextPageToken: next}, nil
}

func (f *featureOnlineAdminService) UpdateFeatureView(_ context.Context, req *aiplatformpb.UpdateFeatureViewRequest) (*longrunningpb.Operation, error) {
	return f.s.apUpdateOp(featureViewKind, req.GetFeatureView(), req.GetUpdateMask().GetPaths(), true, checkFeatureView,
		&aiplatformpb.UpdateFeatureViewOperationMetadata{GenericMetadata: generic()})
}

func (f *featureOnlineAdminService) DeleteFeatureView(_ context.Context, req *aiplatformpb.DeleteFeatureViewRequest) (*longrunningpb.Operation, error) {
	return f.s.apDelete(featureViewKind, req.GetName())
}

func (f *featureOnlineAdminService) SyncFeatureView(_ context.Context, req *aiplatformpb.SyncFeatureViewRequest) (*aiplatformpb.SyncFeatureViewResponse, error) {
	name, err := f.s.startSync(req.GetFeatureView())
	if err != nil {
		return nil, grpcError(err)
	}
	return &aiplatformpb.SyncFeatureViewResponse{FeatureViewSync: name}, nil
}

func (f *featureOnlineAdminService) GetFeatureViewSync(_ context.Context, req *aiplatformpb.GetFeatureViewSyncRequest) (*aiplatformpb.FeatureViewSync, error) {
	return apGetAs[*aiplatformpb.FeatureViewSync](f.s, viewSyncKind, req.GetName())
}

func (f *featureOnlineAdminService) ListFeatureViewSyncs(_ context.Context, req *aiplatformpb.ListFeatureViewSyncsRequest) (*aiplatformpb.ListFeatureViewSyncsResponse, error) {
	order := req.GetOrderBy()
	if order == "" {
		order = "create_time desc"
	}
	items, next, err := apListAs[*aiplatformpb.FeatureViewSync](f.s, viewSyncKind, req.GetParent(), req.GetFilter(), order, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.ListFeatureViewSyncsResponse{FeatureViewSyncs: items, NextPageToken: next}, nil
}

// ---- syncs

// fvSource is one BigQuery table a view reads: its columns as features
// (all but the entity ID columns and feature_timestamp when nil).
type fvSource struct {
	uri      string
	entity   []string
	features map[string]string // feature name -> column
}

// sourcesOf are a view's tables; the caller holds st.mu.
func (st *apStore) sourcesOf(fv *aiplatformpb.FeatureView) ([]fvSource, error) {
	if src := fv.GetBigQuerySource(); src != nil {
		return []fvSource{{uri: src.GetUri(), entity: src.GetEntityIdColumns()}}, nil
	}
	project, location, _, _ := parseChild("name", "featureOnlineStores", apParent(fv.GetName()))
	var out []fvSource
	for _, g := range fv.GetFeatureRegistrySource().GetFeatureGroups() {
		gn := "projects/" + project + "/locations/" + location + "/featureGroups/" + g.GetFeatureGroupId()
		gm, ok := st.res[gn].(*aiplatformpb.FeatureGroup)
		if !ok {
			return nil, apierror.NotFound("FeatureGroup %s not found", gn)
		}
		ent := gm.GetBigQuery().GetEntityIdColumns()
		if len(ent) == 0 {
			ent = []string{"entity_id"}
		}
		src := fvSource{uri: gm.GetBigQuery().GetBigQuerySource().GetInputUri(), entity: ent, features: map[string]string{}}
		for _, id := range g.GetFeatureIds() {
			ft, ok := st.res[gn+"/features/"+id].(*aiplatformpb.Feature)
			if !ok {
				return nil, apierror.NotFound("Feature %s/features/%s not found", gn, id)
			}
			src.features[id] = ft.GetVersionColumnName()
		}
		out = append(out, src)
	}
	return out, nil
}

// startSync starts a sync of view, answering its name.
func (s *Server) startSync(view string) (string, error) {
	st := s.agentPlatform()
	st.mu.Lock()
	m, err := st.lookup(featureViewKind, "feature_view", view)
	if err != nil {
		st.mu.Unlock()
		return "", err
	}
	fv := m.(*aiplatformpb.FeatureView)
	srcs, err := st.sourcesOf(fv)
	if err != nil {
		st.mu.Unlock()
		return "", err
	}
	now := time.Now()
	sm, err := st.create(viewSyncKind, view, "", &aiplatformpb.FeatureViewSync{RunTime: &interval.Interval{StartTime: timestamppb.New(now)}})
	if err != nil {
		st.mu.Unlock()
		return "", err
	}
	name := apName(sm)
	st.save()
	st.bg.Add(1)
	st.mu.Unlock()
	go func() {
		defer st.bg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		rows, err := s.readSources(ctx, srcs)
		st.mu.Lock()
		defer st.mu.Unlock()
		cur, ok := st.res[name].(*aiplatformpb.FeatureViewSync)
		if !ok {
			return // the view was deleted meanwhile
		}
		cur = proto.Clone(cur).(*aiplatformpb.FeatureViewSync)
		end := time.Now()
		cur.RunTime.EndTime = timestamppb.New(end)
		if err != nil {
			e := apierror.From(err)
			cur.FinalStatus = &spb.Status{Code: int32(e.Code), Message: e.Message}
		} else {
			cur.FinalStatus = &spb.Status{}
			cur.SyncSummary = &aiplatformpb.FeatureViewSync_SyncSummary{RowSynced: int64(len(rows)), SystemWatermarkTime: timestamppb.New(now)}
			st.dataOf(view).Rows = rows
		}
		st.res[name] = cur
		st.save()
	}()
	return name, nil
}

// readSources reads each source's latest row per entity, merged by entity.
func (s *Server) readSources(ctx context.Context, srcs []fvSource) (map[string]map[string]json.RawMessage, error) {
	nb := s.notebooks()
	nb.mu.Lock()
	runner := nb.pipelineRunner
	nb.mu.Unlock()
	if runner == nil {
		return nil, apierror.FailedPrecondition("BigQuery is not served on this instance (start with --services including bigquery)")
	}
	out := map[string]map[string]json.RawMessage{}
	for _, src := range srcs {
		u := bqTableURI(src.uri)
		schema, rows, err := bigQueryTable(ctx, runner, u[1], u[2], u[3])
		if err != nil {
			return nil, err
		}
		types := map[string]bqField{}
		for _, f := range schema.Fields {
			types[f.Name] = f
		}
		for _, c := range src.entity {
			if _, ok := types[c]; !ok {
				return nil, apierror.InvalidArgument("%s has no entity ID column %q", src.uri, c)
			}
		}
		cols := src.features
		if cols == nil {
			cols = map[string]string{}
			for _, f := range schema.Fields {
				if !containsString(src.entity, f.Name) && f.Name != "feature_timestamp" {
					cols[f.Name] = f.Name
				}
			}
		}
		for name, c := range cols {
			if _, ok := types[c]; !ok {
				return nil, apierror.InvalidArgument("%s has no column %q for feature %s", src.uri, c, name)
			}
		}
		_, timed := types["feature_timestamp"]
		latest := map[string]float64{}
		for _, r := range rows {
			key, err := entityKey(src.entity, r)
			if err != nil {
				return nil, apierror.InvalidArgument("%s: %v", src.uri, err)
			}
			if timed {
				ts := bqTimestamp(r["feature_timestamp"])
				if prev, ok := latest[key]; ok && prev > ts {
					continue
				}
				latest[key] = ts
			}
			row := out[key]
			if row == nil {
				row = map[string]json.RawMessage{}
				out[key] = row
			}
			for name, c := range cols {
				v, err := featureValue(types[c], r[c])
				if err != nil {
					return nil, apierror.InvalidArgument("%s column %s: %v", src.uri, c, err)
				}
				b, _ := protojson.Marshal(v)
				row[name] = b
			}
		}
	}
	return out, nil
}

// entityKey is a row's entity ID: its ID columns' values joined, as the
// key or composite key's parts name it.
func entityKey(cols []string, r map[string]any) (string, error) {
	parts := make([]string, len(cols))
	for i, c := range cols {
		v := r[c]
		switch x := v.(type) {
		case nil:
			return "", fmt.Errorf("entity ID column %s is NULL", c)
		case string:
			parts[i] = x
		case float64:
			parts[i] = formatNumber(x)
		default:
			parts[i] = fmt.Sprint(x)
		}
	}
	return compositeKey(parts), nil
}

func compositeKey(parts []string) string {
	if len(parts) == 1 {
		return parts[0]
	}
	b, _ := json.Marshal(parts)
	return string(b)
}

func formatNumber(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e18 {
		return fmt.Sprintf("%d", int64(f))
	}
	return fmt.Sprint(f)
}

// bqTimestamp reads a TIMESTAMP cell (seconds since the epoch, as a
// string or number) as seconds.
func bqTimestamp(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		var f float64
		if _, err := fmt.Sscan(x, &f); err == nil {
			return f
		}
		if t, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return float64(t.UnixNano()) / 1e9
		}
	}
	return 0
}

// featureValue converts a BigQuery cell to a FeatureValue by its column's
// type.
func featureValue(f bqField, v any) (*aiplatformpb.FeatureValue, error) {
	out := &aiplatformpb.FeatureValue{}
	if v == nil {
		return out, nil
	}
	scalar := func(t string, x any) (*aiplatformpb.FeatureValue, error) {
		switch t {
		case "INTEGER", "INT64":
			n, _ := x.(float64)
			return &aiplatformpb.FeatureValue{Value: &aiplatformpb.FeatureValue_Int64Value{Int64Value: int64(n)}}, nil
		case "FLOAT", "FLOAT64", "NUMERIC", "BIGNUMERIC":
			n, _ := x.(float64)
			return &aiplatformpb.FeatureValue{Value: &aiplatformpb.FeatureValue_DoubleValue{DoubleValue: n}}, nil
		case "BOOLEAN", "BOOL":
			b, _ := x.(bool)
			return &aiplatformpb.FeatureValue{Value: &aiplatformpb.FeatureValue_BoolValue{BoolValue: b}}, nil
		case "BYTES":
			s, _ := x.(string)
			return &aiplatformpb.FeatureValue{Value: &aiplatformpb.FeatureValue_BytesValue{BytesValue: []byte(s)}}, nil
		case "RECORD", "STRUCT", "JSON":
			return nil, fmt.Errorf("%s values are not served as feature values", t)
		}
		return &aiplatformpb.FeatureValue{Value: &aiplatformpb.FeatureValue_StringValue{StringValue: fmt.Sprint(x)}}, nil
	}
	if f.Mode != "REPEATED" {
		return scalar(f.Type, v)
	}
	list, _ := v.([]any)
	switch f.Type {
	case "INTEGER", "INT64":
		a := &aiplatformpb.Int64Array{}
		for _, x := range list {
			n, _ := x.(float64)
			a.Values = append(a.Values, int64(n))
		}
		out.Value = &aiplatformpb.FeatureValue_Int64ArrayValue{Int64ArrayValue: a}
	case "FLOAT", "FLOAT64", "NUMERIC", "BIGNUMERIC":
		a := &aiplatformpb.DoubleArray{}
		for _, x := range list {
			n, _ := x.(float64)
			a.Values = append(a.Values, n)
		}
		out.Value = &aiplatformpb.FeatureValue_DoubleArrayValue{DoubleArrayValue: a}
	case "BOOLEAN", "BOOL":
		a := &aiplatformpb.BoolArray{}
		for _, x := range list {
			b, _ := x.(bool)
			a.Values = append(a.Values, b)
		}
		out.Value = &aiplatformpb.FeatureValue_BoolArrayValue{BoolArrayValue: a}
	case "STRING":
		a := &aiplatformpb.StringArray{}
		for _, x := range list {
			a.Values = append(a.Values, fmt.Sprint(x))
		}
		out.Value = &aiplatformpb.FeatureValue_StringArrayValue{StringArrayValue: a}
	default:
		return nil, fmt.Errorf("REPEATED %s values are not served as feature values", f.Type)
	}
	return out, nil
}

// runDueSyncs starts the syncs whose cron is due since last.
func (s *Server) runDueSyncs(last, now time.Time) {
	st := s.agentPlatform()
	st.mu.Lock()
	var due []string
	for n, m := range st.res {
		fv, ok := m.(*aiplatformpb.FeatureView)
		if !ok || fv.GetSyncConfig().GetCron() == "" {
			continue
		}
		sc, err := parseCron(fv.GetSyncConfig().GetCron())
		if err == nil && !sc.Next(last).After(now) {
			due = append(due, n)
		}
	}
	st.mu.Unlock()
	sort.Strings(due)
	for _, n := range due {
		_, _ = s.startSync(n)
	}
}

// ---- FeatureOnlineStoreService

// viewRows are a view's synced rows and its store; the caller holds st.mu.
func (st *apStore) viewRows(view string) (*aiplatformpb.FeatureView, *aiplatformpb.FeatureOnlineStore, map[string]map[string]json.RawMessage, error) {
	m, err := st.lookup(featureViewKind, "feature_view", view)
	if err != nil {
		return nil, nil, nil, err
	}
	store, _ := st.res[apParent(view)].(*aiplatformpb.FeatureOnlineStore)
	var rows map[string]map[string]json.RawMessage
	if d := st.data[view]; d != nil {
		rows = d.Rows
	}
	return m.(*aiplatformpb.FeatureView), store, rows, nil
}

// fetchFormat renders one entity's features in format.
func fetchFormat(row map[string]json.RawMessage, format aiplatformpb.FeatureViewDataFormat) (*aiplatformpb.FetchFeatureValuesResponse, error) {
	names := sortedNames(row)
	if format == aiplatformpb.FeatureViewDataFormat_PROTO_STRUCT {
		s := &structpb.Struct{Fields: map[string]*structpb.Value{}}
		for _, n := range names {
			v := &aiplatformpb.FeatureValue{}
			_ = protojson.Unmarshal(row[n], v)
			s.Fields[n] = structOf(v)
		}
		return &aiplatformpb.FetchFeatureValuesResponse{Format: &aiplatformpb.FetchFeatureValuesResponse_ProtoStruct{ProtoStruct: s}}, nil
	}
	kv := &aiplatformpb.FetchFeatureValuesResponse_FeatureNameValuePairList{}
	for _, n := range names {
		v := &aiplatformpb.FeatureValue{}
		_ = protojson.Unmarshal(row[n], v)
		kv.Features = append(kv.Features, &aiplatformpb.FetchFeatureValuesResponse_FeatureNameValuePairList_FeatureNameValuePair{
			Name: n, Data: &aiplatformpb.FetchFeatureValuesResponse_FeatureNameValuePairList_FeatureNameValuePair_Value{Value: v}})
	}
	return &aiplatformpb.FetchFeatureValuesResponse{Format: &aiplatformpb.FetchFeatureValuesResponse_KeyValues{KeyValues: kv}}, nil
}

// structOf is a feature value as a Struct value.
func structOf(v *aiplatformpb.FeatureValue) *structpb.Value {
	switch x := v.GetValue().(type) {
	case *aiplatformpb.FeatureValue_BoolValue:
		return structpb.NewBoolValue(x.BoolValue)
	case *aiplatformpb.FeatureValue_DoubleValue:
		return structpb.NewNumberValue(x.DoubleValue)
	case *aiplatformpb.FeatureValue_Int64Value:
		return structpb.NewNumberValue(float64(x.Int64Value))
	case *aiplatformpb.FeatureValue_StringValue:
		return structpb.NewStringValue(x.StringValue)
	case *aiplatformpb.FeatureValue_DoubleArrayValue:
		l := &structpb.ListValue{}
		for _, d := range x.DoubleArrayValue.GetValues() {
			l.Values = append(l.Values, structpb.NewNumberValue(d))
		}
		return structpb.NewListValue(l)
	case *aiplatformpb.FeatureValue_Int64ArrayValue:
		l := &structpb.ListValue{}
		for _, d := range x.Int64ArrayValue.GetValues() {
			l.Values = append(l.Values, structpb.NewNumberValue(float64(d)))
		}
		return structpb.NewListValue(l)
	case *aiplatformpb.FeatureValue_StringArrayValue:
		l := &structpb.ListValue{}
		for _, d := range x.StringArrayValue.GetValues() {
			l.Values = append(l.Values, structpb.NewStringValue(d))
		}
		return structpb.NewListValue(l)
	case *aiplatformpb.FeatureValue_BoolArrayValue:
		l := &structpb.ListValue{}
		for _, d := range x.BoolArrayValue.GetValues() {
			l.Values = append(l.Values, structpb.NewBoolValue(d))
		}
		return structpb.NewListValue(l)
	case *aiplatformpb.FeatureValue_BytesValue:
		return structpb.NewStringValue(string(x.BytesValue))
	}
	return structpb.NewNullValue()
}

func (f *featureOnlineService) FetchFeatureValues(_ context.Context, req *aiplatformpb.FetchFeatureValuesRequest) (*aiplatformpb.FetchFeatureValuesResponse, error) {
	var key string
	switch {
	case req.GetDataKey().GetKey() != "":
		key = req.GetDataKey().GetKey()
	case len(req.GetDataKey().GetCompositeKey().GetParts()) > 0:
		key = compositeKey(req.GetDataKey().GetCompositeKey().GetParts())
	default:
		return nil, grpcError(apierror.InvalidArgument("data_key is required: a key or a composite_key"))
	}
	st := f.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	_, _, rows, err := st.viewRows(req.GetFeatureView())
	if err != nil {
		return nil, grpcError(err)
	}
	row, ok := rows[key]
	if !ok {
		return nil, grpcError(apierror.NotFound("Key %q of FeatureView %s not found: no synced row has that entity ID", key, req.GetFeatureView()))
	}
	out, err := fetchFormat(row, req.GetDataFormat())
	if err != nil {
		return nil, grpcError(err)
	}
	out.DataKey = req.GetDataKey()
	return out, nil
}

// featureVector reads a FeatureValue as a vector.
func featureVector(b json.RawMessage) []float64 {
	v := &aiplatformpb.FeatureValue{}
	if protojson.Unmarshal(b, v) != nil {
		return nil
	}
	if d := v.GetDoubleArrayValue(); d != nil {
		return d.GetValues()
	}
	var out []float64
	for _, n := range v.GetInt64ArrayValue().GetValues() {
		out = append(out, float64(n))
	}
	return out
}

func featureText(b json.RawMessage) []string {
	v := &aiplatformpb.FeatureValue{}
	if protojson.Unmarshal(b, v) != nil {
		return nil
	}
	if s := v.GetStringArrayValue(); s != nil {
		return s.GetValues()
	}
	if s, ok := v.GetValue().(*aiplatformpb.FeatureValue_StringValue); ok {
		return []string{s.StringValue}
	}
	return nil
}

func featureNumber(b json.RawMessage) (float64, bool) {
	v := &aiplatformpb.FeatureValue{}
	if protojson.Unmarshal(b, v) != nil {
		return 0, false
	}
	switch x := v.GetValue().(type) {
	case *aiplatformpb.FeatureValue_DoubleValue:
		return x.DoubleValue, true
	case *aiplatformpb.FeatureValue_Int64Value:
		return float64(x.Int64Value), true
	}
	return 0, false
}

func numericFilterValue(nf *aiplatformpb.NearestNeighborQuery_NumericFilter) float64 {
	switch x := nf.GetValue().(type) {
	case *aiplatformpb.NearestNeighborQuery_NumericFilter_ValueInt:
		return float64(x.ValueInt)
	case *aiplatformpb.NearestNeighborQuery_NumericFilter_ValueFloat:
		return float64(x.ValueFloat)
	case *aiplatformpb.NearestNeighborQuery_NumericFilter_ValueDouble:
		return x.ValueDouble
	}
	return 0
}

func numericPass(op aiplatformpb.NearestNeighborQuery_NumericFilter_Operator, a, b float64) bool {
	switch op {
	case aiplatformpb.NearestNeighborQuery_NumericFilter_LESS:
		return a < b
	case aiplatformpb.NearestNeighborQuery_NumericFilter_LESS_EQUAL:
		return a <= b
	case aiplatformpb.NearestNeighborQuery_NumericFilter_EQUAL:
		return a == b
	case aiplatformpb.NearestNeighborQuery_NumericFilter_GREATER_EQUAL:
		return a >= b
	case aiplatformpb.NearestNeighborQuery_NumericFilter_GREATER:
		return a > b
	case aiplatformpb.NearestNeighborQuery_NumericFilter_NOT_EQUAL:
		return a != b
	}
	return false
}

// vectorDistance is the distance measure's value; for the dot product it
// is the product itself (larger is nearer), as Vector Search answers.
func vectorDistance(m aiplatformpb.FeatureView_IndexConfig_DistanceMeasureType, a, b []float64) (float64, bool) {
	if len(a) != len(b) {
		return 0, false
	}
	var dot, na, nb, l2 float64
	for i := range a {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
		l2 += (a[i] - b[i]) * (a[i] - b[i])
	}
	switch m {
	case aiplatformpb.FeatureView_IndexConfig_SQUARED_L2_DISTANCE:
		return l2, true
	case aiplatformpb.FeatureView_IndexConfig_COSINE_DISTANCE:
		if na == 0 || nb == 0 {
			return 1, true
		}
		return 1 - dot/math.Sqrt(na*nb), true
	}
	return dot, true
}

func (f *featureOnlineService) SearchNearestEntities(_ context.Context, req *aiplatformpb.SearchNearestEntitiesRequest) (*aiplatformpb.SearchNearestEntitiesResponse, error) {
	st := f.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	fv, store, rows, err := st.viewRows(req.GetFeatureView())
	if err != nil {
		return nil, grpcError(err)
	}
	ic := fv.GetIndexConfig()
	if store.GetOptimized() == nil || ic == nil {
		return nil, grpcError(apierror.FailedPrecondition("FeatureView %s has no embedding index: SearchNearestEntities needs an Optimized online store "+
			"and a feature view with an index_config", fv.GetName()))
	}
	q := req.GetQuery()
	var query []float64
	switch {
	case q.GetEntityId() != "":
		row, ok := rows[q.GetEntityId()]
		if !ok {
			return nil, grpcError(apierror.NotFound("entity %q of FeatureView %s not found", q.GetEntityId(), fv.GetName()))
		}
		query = featureVector(row[ic.GetEmbeddingColumn()])
	case q.GetEmbedding() != nil:
		for _, x := range q.GetEmbedding().GetValue() {
			query = append(query, float64(x))
		}
	default:
		return nil, grpcError(apierror.InvalidArgument("query.instance is required: an entity_id or an embedding"))
	}
	if d := ic.GetEmbeddingDimension(); d > 0 && len(query) != int(d) {
		return nil, grpcError(apierror.InvalidArgument("the query's embedding has %d dimensions; the index's embedding_dimension is %d", len(query), d))
	}
	count := int(q.GetNeighborCount())
	if count <= 0 {
		count = 10
	}
	type hit struct {
		id   string
		dist float64
	}
	var hits []hit
	for _, id := range sortedNames(rows) {
		row := rows[id]
		if q.GetEntityId() == id {
			continue
		}
		ok := true
		for _, sf := range q.GetStringFilters() {
			vals := featureText(row[sf.GetName()])
			if len(sf.GetAllowTokens()) > 0 && !anyIn(vals, sf.GetAllowTokens()) {
				ok = false
			}
			if anyIn(vals, sf.GetDenyTokens()) {
				ok = false
			}
		}
		for _, nf := range q.GetNumericFilters() {
			n, has := featureNumber(row[nf.GetName()])
			if !has || !numericPass(nf.GetOp(), n, numericFilterValue(nf)) {
				ok = false
			}
		}
		if !ok {
			continue
		}
		d, valid := vectorDistance(ic.GetDistanceMeasureType(), query, featureVector(row[ic.GetEmbeddingColumn()]))
		if valid {
			hits = append(hits, hit{id, d})
		}
	}
	larger := ic.GetDistanceMeasureType() == aiplatformpb.FeatureView_IndexConfig_DOT_PRODUCT_DISTANCE ||
		ic.GetDistanceMeasureType() == aiplatformpb.FeatureView_IndexConfig_DISTANCE_MEASURE_TYPE_UNSPECIFIED
	sort.SliceStable(hits, func(i, j int) bool {
		if larger {
			return hits[i].dist > hits[j].dist
		}
		return hits[i].dist < hits[j].dist
	})
	if per := int(q.GetPerCrowdingAttributeNeighborCount()); per > 0 && ic.GetCrowdingColumn() != "" {
		seen := map[string]int{}
		kept := hits[:0]
		for _, h := range hits {
			tag := strings.Join(featureText(rows[h.id][ic.GetCrowdingColumn()]), ",")
			if seen[tag] < per {
				seen[tag]++
				kept = append(kept, h)
			}
		}
		hits = kept
	}
	if len(hits) > count {
		hits = hits[:count]
	}
	out := &aiplatformpb.NearestNeighbors{}
	for _, h := range hits {
		n := &aiplatformpb.NearestNeighbors_Neighbor{EntityId: h.id, Distance: h.dist}
		if req.GetReturnFullEntity() {
			n.EntityKeyValues, _ = fetchFormat(rows[h.id], aiplatformpb.FeatureViewDataFormat_KEY_VALUE)
		}
		out.Neighbors = append(out.Neighbors, n)
	}
	return &aiplatformpb.SearchNearestEntitiesResponse{NearestNeighbors: out}, nil
}

func (f *featureOnlineService) GenerateFetchAccessToken(_ context.Context, req *aiplatformpb.GenerateFetchAccessTokenRequest) (*aiplatformpb.GenerateFetchAccessTokenResponse, error) {
	return nil, grpcError(apierror.Unimplemented("GenerateFetchAccessToken is not served: an Optimized store's dedicated endpoint is this endpoint, " +
		"which the instance's own credentials reach"))
}

func maskPaths(paths []string) *fieldmaskpb.FieldMask { return &fieldmaskpb.FieldMask{Paths: paths} }
