package vertexai

// Agent Platform's Vertex AI TensorBoard (#2402):
// google.cloud.aiplatform.v1.TensorboardService over gRPC and REST, its
// tensorboards, experiments, runs and time series, and their data.
//
// Documented behaviour (the TensorboardService, Tensorboard,
// TensorboardExperiment, TensorboardRun, TensorboardTimeSeries and
// TensorboardData protos, cloud.google.com/go/aiplatform v1.127.0; the REST
// reference of projects.locations.tensorboards and its children;
// https://cloud.google.com/vertex-ai/docs/experiments/tensorboard-introduction;
// read 2026-12-02):
//   - a tensorboard's display_name is required; create, update and delete
//     are long-running; at most one tensorboard of a project and location
//     is_default, and making one default makes every other not;
//   - an experiment's and a run's ID is required, and a time series' ID
//     optional (generated otherwise), each matching [a-z0-9][a-z0-9-]{0,127};
//     a run's display_name is required and unique in its experiment, a time
//     series' display_name and value_type required, the display_name unique
//     in its run;
//   - BatchCreateTensorboardRuns and BatchCreateTensorboardTimeSeries take
//     at most 1000 requests, each under the batch's experiment;
//   - WriteTensorboardRunData writes at most 5000 data points; "Values with
//     in a time series are indexed by their step value. Repeated writes to
//     the same step will overwrite the existing value for that step", and
//     each value's type must be its time series';
//   - ReadTensorboardTimeSeriesData answers every point when a series has at
//     most max_data_points (default 1000; "can't be greater than 10k"), and
//     otherwise that many "randomly selected"; BatchRead's limit is 1000 for
//     scalars and 100 for tensors and blob sequences;
//   - ExportTensorboardTimeSeriesData pages (page_size at most 10000,
//     default 1000) and orders by step or wall_time;
//   - deleting a tensorboard, experiment, run or time series deletes what it
//     holds.
//
// Local: a blob sequence's blobs are kept with the instance's state, not
// in Cloud Storage under blob_storage_path_prefix, and ReadTensorboardUsage
// answers no monthly views (the console's TensorBoard pages are not counted
// as TensorBoard web app views; UNVERIFIED, re-read 2026-12-02: what Google
// counts as a view is not documented).

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"regexp"
	"sort"
	"strings"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

var tbIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)

const (
	tbIDRule        = "it must match [a-z0-9][a-z0-9-]{0,127}"
	tbMaxBatch      = 1000
	tbMaxWrite      = 5000
	tbDefaultRead   = 1000
	tbMaxRead       = 10000
	tbBatchTensor   = 100
	tbMaxExportPage = 10000
)

var (
	tensorboardKind = &apKind{title: "Tensorboard", coll: "tensorboards", field: "tensorboard", id: regexp.MustCompile(`^[0-9]+$`),
		idRule: "it is generated", genID: true, mutable: []string{"display_name", "description", "labels", "is_default"},
		filter: []string{"display_name", "create_time", "update_time", "labels", "is_default"}}
	tbExperimentKind = &apKind{title: "TensorboardExperiment", coll: "experiments", field: "tensorboard_experiment", parent: tensorboardKind,
		id: tbIDRE, idRule: tbIDRule, mutable: []string{"display_name", "description", "labels"},
		filter: []string{"display_name", "create_time", "update_time", "labels", "source"}}
	tbRunKind = &apKind{title: "TensorboardRun", coll: "runs", field: "tensorboard_run", parent: tbExperimentKind,
		id: tbIDRE, idRule: tbIDRule, mutable: []string{"display_name", "description", "labels"},
		filter: []string{"display_name", "create_time", "update_time", "labels"}}
	tbSeriesKind = &apKind{title: "TensorboardTimeSeries", coll: "timeSeries", field: "tensorboard_time_series", parent: tbRunKind,
		id: tbIDRE, idRule: tbIDRule, genID: true, mutable: []string{"display_name", "description", "plugin_name", "plugin_data"},
		filter: []string{"display_name", "create_time", "update_time", "value_type", "plugin_name"}}
)

type tensorboardService struct {
	aiplatformpb.UnimplementedTensorboardServiceServer
	s *Server
}

// tbMeta wraps generic metadata for the tensorboard's operations.
func tbOp[T proto.Message](s *Server, resource string, meta proto.Message, out T, err error) (*longrunningpb.Operation, error) {
	if err != nil {
		return nil, grpcError(err)
	}
	return s.finished(resource, meta, out, nil)
}

// tbView is a tensorboard with its run_count.
func (st *apStore) tbView(m proto.Message) *aiplatformpb.Tensorboard {
	tb := proto.Clone(m).(*aiplatformpb.Tensorboard)
	n := int32(0)
	for name := range st.res {
		if strings.HasPrefix(name, tb.GetName()+"/experiments/") && tbRunKind.nameOK(name) {
			n++
		}
	}
	tb.RunCount = n
	return tb
}

// clearDefaults makes every other tensorboard of keep's location not the default.
func (st *apStore) clearDefaults(keep string) {
	loc := apParent(keep)
	for n, m := range st.res {
		if tb, ok := m.(*aiplatformpb.Tensorboard); ok && n != keep && apParent(n) == loc && tb.IsDefault {
			tb = proto.Clone(tb).(*aiplatformpb.Tensorboard)
			tb.IsDefault = false
			st.res[n] = tb
		}
	}
}

func (t *tensorboardService) CreateTensorboard(_ context.Context, req *aiplatformpb.CreateTensorboardRequest) (*longrunningpb.Operation, error) {
	in := req.GetTensorboard()
	if err := checkDisplayName("tensorboard.display_name", in.GetDisplayName()); err != nil {
		return nil, grpcError(err)
	}
	if in.GetEncryptionSpec().GetKmsKeyName() != "" {
		return nil, grpcError(apierror.Unimplemented("tensorboard.encryption_spec: customer-managed keys are not served for TensorBoard on this instance"))
	}
	st := t.s.agentPlatform()
	st.mu.Lock()
	in = proto.Clone(in).(*aiplatformpb.Tensorboard)
	in.RunCount, in.SatisfiesPzs, in.SatisfiesPzi = 0, false, false
	m, err := st.create(tensorboardKind, req.GetParent(), "", in)
	var out *aiplatformpb.Tensorboard
	if err == nil {
		tb := m.(*aiplatformpb.Tensorboard)
		// Google's blob_storage_path_prefix is a bucket in its tenant
		// project; here the blobs are kept with the instance's state.
		tb.BlobStoragePathPrefix = "cloud-ai-platform-" + strings.ReplaceAll(newEtag(), "-", "")[:16] + "/" + apID(tb.GetName())
		if tb.IsDefault {
			st.clearDefaults(tb.GetName())
		}
		st.save()
		out = st.tbView(tb)
	}
	st.mu.Unlock()
	return tbOp(t.s, apName(outOrNil(out)), &aiplatformpb.CreateTensorboardOperationMetadata{GenericMetadata: generic()}, out, err)
}

func outOrNil(m *aiplatformpb.Tensorboard) proto.Message {
	if m == nil {
		return &aiplatformpb.Tensorboard{}
	}
	return m
}

func (t *tensorboardService) GetTensorboard(_ context.Context, req *aiplatformpb.GetTensorboardRequest) (*aiplatformpb.Tensorboard, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	m, err := st.lookup(tensorboardKind, "name", req.GetName())
	if err != nil {
		return nil, grpcError(err)
	}
	return st.tbView(m), nil
}

func (t *tensorboardService) ListTensorboards(_ context.Context, req *aiplatformpb.ListTensorboardsRequest) (*aiplatformpb.ListTensorboardsResponse, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	items, next, err := apList[*aiplatformpb.Tensorboard](st, tensorboardKind, req.GetParent(), req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, grpcError(err)
	}
	out := &aiplatformpb.ListTensorboardsResponse{NextPageToken: next}
	for _, m := range items {
		out.Tensorboards = append(out.Tensorboards, st.tbView(m))
	}
	return out, nil
}

func (t *tensorboardService) UpdateTensorboard(_ context.Context, req *aiplatformpb.UpdateTensorboardRequest) (*longrunningpb.Operation, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	m, err := st.update(tensorboardKind, req.GetTensorboard(), req.GetUpdateMask(), false)
	var out *aiplatformpb.Tensorboard
	if err == nil {
		tb := m.(*aiplatformpb.Tensorboard)
		err = checkDisplayName("tensorboard.display_name", tb.GetDisplayName())
		if err == nil {
			st.res[tb.GetName()] = tb
			if tb.IsDefault {
				st.clearDefaults(tb.GetName())
			}
			st.save()
			out = st.tbView(tb)
		}
	}
	st.mu.Unlock()
	return tbOp(t.s, apName(outOrNil(out)), &aiplatformpb.UpdateTensorboardOperationMetadata{GenericMetadata: generic()}, out, err)
}

// deleteKind deletes name of kind k and everything it holds.
func (s *Server) apDelete(k *apKind, name string) (*longrunningpb.Operation, error) {
	st := s.agentPlatform()
	st.mu.Lock()
	if _, err := st.lookup(k, "name", name); err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	st.drop(name)
	st.save()
	st.mu.Unlock()
	return s.finished(name, &aiplatformpb.DeleteOperationMetadata{GenericMetadata: generic()}, &emptypb.Empty{}, nil)
}

func (t *tensorboardService) DeleteTensorboard(_ context.Context, req *aiplatformpb.DeleteTensorboardRequest) (*longrunningpb.Operation, error) {
	return t.s.apDelete(tensorboardKind, req.GetName())
}

// tbBytes is the size of the data kept under name.
func (st *apStore) tbBytes(name string) int64 {
	var n int64
	for _, c := range append(st.children(name), name) {
		if d := st.data[c]; d != nil {
			for _, p := range d.Points {
				n += int64(len(p))
			}
			for _, b := range d.Blobs {
				n += int64(len(b))
			}
		}
	}
	return n
}

func (t *tensorboardService) ReadTensorboardUsage(_ context.Context, req *aiplatformpb.ReadTensorboardUsageRequest) (*aiplatformpb.ReadTensorboardUsageResponse, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.lookup(tensorboardKind, "tensorboard", req.GetTensorboard()); err != nil {
		return nil, grpcError(err)
	}
	return &aiplatformpb.ReadTensorboardUsageResponse{MonthlyUsageData: map[string]*aiplatformpb.ReadTensorboardUsageResponse_PerMonthUsageData{}}, nil
}

func (t *tensorboardService) ReadTensorboardSize(_ context.Context, req *aiplatformpb.ReadTensorboardSizeRequest) (*aiplatformpb.ReadTensorboardSizeResponse, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.lookup(tensorboardKind, "tensorboard", req.GetTensorboard()); err != nil {
		return nil, grpcError(err)
	}
	return &aiplatformpb.ReadTensorboardSizeResponse{StorageSizeByte: st.tbBytes(req.GetTensorboard())}, nil
}

// ---- experiments

func (t *tensorboardService) CreateTensorboardExperiment(_ context.Context, req *aiplatformpb.CreateTensorboardExperimentRequest) (*aiplatformpb.TensorboardExperiment, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	in := req.GetTensorboardExperiment()
	if in == nil {
		in = &aiplatformpb.TensorboardExperiment{}
	}
	if err := checkOptionalDisplayName("tensorboard_experiment.display_name", in.GetDisplayName()); err != nil {
		return nil, grpcError(err)
	}
	m, err := st.create(tbExperimentKind, req.GetParent(), req.GetTensorboardExperimentId(), in)
	if err != nil {
		return nil, grpcError(err)
	}
	st.save()
	return proto.Clone(m).(*aiplatformpb.TensorboardExperiment), nil
}

func checkOptionalDisplayName(field, name string) error {
	if name == "" {
		return nil
	}
	return checkDisplayName(field, name)
}

func (t *tensorboardService) GetTensorboardExperiment(_ context.Context, req *aiplatformpb.GetTensorboardExperimentRequest) (*aiplatformpb.TensorboardExperiment, error) {
	return apGetAs[*aiplatformpb.TensorboardExperiment](t.s, tbExperimentKind, req.GetName())
}

// apGetAs is name, of kind k.
func apGetAs[T proto.Message](s *Server, k *apKind, name string) (T, error) {
	var zero T
	st := s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	m, err := st.lookup(k, "name", name)
	if err != nil {
		return zero, grpcError(err)
	}
	return proto.Clone(m).(T), nil
}

// apListAs lists parent's children of kind k.
func apListAs[T proto.Message](s *Server, k *apKind, parent, filter, order, token string, size int32) ([]T, string, error) {
	st := s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	items, next, err := apList[T](st, k, parent, filter, order, token, size)
	return items, next, grpcError(err)
}

// apUpdateAs updates in, checking the result with check.
func apUpdateAs[T proto.Message](s *Server, k *apKind, in T, mask *fieldmaskpb.FieldMask, emptyAll bool, check func(T) error) (T, error) {
	var zero T
	st := s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	m, err := st.update(k, in, mask, emptyAll)
	if err != nil {
		return zero, grpcError(err)
	}
	out := m.(T)
	if check != nil {
		if err := check(out); err != nil {
			return zero, grpcError(err)
		}
	}
	st.res[apName(out)] = out
	st.save()
	return proto.Clone(out).(T), nil
}

func (t *tensorboardService) ListTensorboardExperiments(_ context.Context, req *aiplatformpb.ListTensorboardExperimentsRequest) (*aiplatformpb.ListTensorboardExperimentsResponse, error) {
	items, next, err := apListAs[*aiplatformpb.TensorboardExperiment](t.s, tbExperimentKind, req.GetParent(), req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.ListTensorboardExperimentsResponse{TensorboardExperiments: items, NextPageToken: next}, nil
}

func (t *tensorboardService) UpdateTensorboardExperiment(_ context.Context, req *aiplatformpb.UpdateTensorboardExperimentRequest) (*aiplatformpb.TensorboardExperiment, error) {
	return apUpdateAs(t.s, tbExperimentKind, req.GetTensorboardExperiment(), req.GetUpdateMask(), false,
		func(e *aiplatformpb.TensorboardExperiment) error {
			return checkOptionalDisplayName("tensorboard_experiment.display_name", e.GetDisplayName())
		})
}

func (t *tensorboardService) DeleteTensorboardExperiment(_ context.Context, req *aiplatformpb.DeleteTensorboardExperimentRequest) (*longrunningpb.Operation, error) {
	return t.s.apDelete(tbExperimentKind, req.GetName())
}

// ---- runs

// createRun stores one run; the caller holds st.mu.
func (st *apStore) createRun(parent, id string, in *aiplatformpb.TensorboardRun) (*aiplatformpb.TensorboardRun, error) {
	if in == nil {
		return nil, apierror.InvalidArgument("tensorboard_run is required")
	}
	if err := checkDisplayName("tensorboard_run.display_name", in.GetDisplayName()); err != nil {
		return nil, err
	}
	if err := st.uniqueDisplayName(tbRunKind, parent, "", in.GetDisplayName()); err != nil {
		return nil, err
	}
	m, err := st.create(tbRunKind, parent, id, in)
	if err != nil {
		return nil, err
	}
	return proto.Clone(m).(*aiplatformpb.TensorboardRun), nil
}

// uniqueDisplayName refuses a display name another of parent's k children has.
func (st *apStore) uniqueDisplayName(k *apKind, parent, self, name string) error {
	for n, m := range st.res {
		if n != self && apParent(n) == parent && strings.HasPrefix(n, parent+"/"+k.coll+"/") && apGetString(m, "display_name") == name {
			return apierror.AlreadyExists("%s %s already has the display_name %q, which must be unique in %s", k.title, n, name, parent)
		}
	}
	return nil
}

func (t *tensorboardService) CreateTensorboardRun(_ context.Context, req *aiplatformpb.CreateTensorboardRunRequest) (*aiplatformpb.TensorboardRun, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	out, err := st.createRun(req.GetParent(), req.GetTensorboardRunId(), req.GetTensorboardRun())
	if err != nil {
		return nil, grpcError(err)
	}
	st.save()
	return out, nil
}

func (t *tensorboardService) BatchCreateTensorboardRuns(_ context.Context, req *aiplatformpb.BatchCreateTensorboardRunsRequest) (*aiplatformpb.BatchCreateTensorboardRunsResponse, error) {
	if n := len(req.GetRequests()); n > tbMaxBatch {
		return nil, grpcError(apierror.InvalidArgument("requests has %d entries; at most %d runs can be created in a batch", n, tbMaxBatch))
	}
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.lookup(tbExperimentKind, "parent", req.GetParent()); err != nil {
		return nil, grpcError(err)
	}
	out := &aiplatformpb.BatchCreateTensorboardRunsResponse{}
	for i, r := range req.GetRequests() {
		if p := r.GetParent(); p != "" && p != req.GetParent() {
			for _, done := range out.TensorboardRuns {
				delete(st.res, done.GetName())
			}
			return nil, grpcError(apierror.InvalidArgument("requests[%d].parent %q is not the batch's parent %q", i, p, req.GetParent()))
		}
		run, err := st.createRun(req.GetParent(), r.GetTensorboardRunId(), r.GetTensorboardRun())
		if err != nil {
			for _, done := range out.TensorboardRuns {
				delete(st.res, done.GetName())
			}
			return nil, grpcError(apPrefix(err, "requests[%d]: ", i))
		}
		out.TensorboardRuns = append(out.TensorboardRuns, run)
	}
	st.save()
	return out, nil
}

func (t *tensorboardService) GetTensorboardRun(_ context.Context, req *aiplatformpb.GetTensorboardRunRequest) (*aiplatformpb.TensorboardRun, error) {
	return apGetAs[*aiplatformpb.TensorboardRun](t.s, tbRunKind, req.GetName())
}

func (t *tensorboardService) ListTensorboardRuns(_ context.Context, req *aiplatformpb.ListTensorboardRunsRequest) (*aiplatformpb.ListTensorboardRunsResponse, error) {
	items, next, err := apListAs[*aiplatformpb.TensorboardRun](t.s, tbRunKind, req.GetParent(), req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.ListTensorboardRunsResponse{TensorboardRuns: items, NextPageToken: next}, nil
}

func (t *tensorboardService) UpdateTensorboardRun(_ context.Context, req *aiplatformpb.UpdateTensorboardRunRequest) (*aiplatformpb.TensorboardRun, error) {
	st := t.s.agentPlatform()
	return apUpdateAs(t.s, tbRunKind, req.GetTensorboardRun(), req.GetUpdateMask(), false,
		func(r *aiplatformpb.TensorboardRun) error {
			if err := checkDisplayName("tensorboard_run.display_name", r.GetDisplayName()); err != nil {
				return err
			}
			return st.uniqueDisplayName(tbRunKind, apParent(r.GetName()), r.GetName(), r.GetDisplayName())
		})
}

func (t *tensorboardService) DeleteTensorboardRun(_ context.Context, req *aiplatformpb.DeleteTensorboardRunRequest) (*longrunningpb.Operation, error) {
	return t.s.apDelete(tbRunKind, req.GetName())
}

// ---- time series

func (st *apStore) createSeries(parent, id string, in *aiplatformpb.TensorboardTimeSeries) (*aiplatformpb.TensorboardTimeSeries, error) {
	if in == nil {
		return nil, apierror.InvalidArgument("tensorboard_time_series is required")
	}
	if err := checkDisplayName("tensorboard_time_series.display_name", in.GetDisplayName()); err != nil {
		return nil, err
	}
	if in.GetValueType() == aiplatformpb.TensorboardTimeSeries_VALUE_TYPE_UNSPECIFIED {
		return nil, apierror.InvalidArgument("tensorboard_time_series.value_type is required: SCALAR, TENSOR or BLOB_SEQUENCE")
	}
	if err := st.uniqueDisplayName(tbSeriesKind, parent, "", in.GetDisplayName()); err != nil {
		return nil, err
	}
	in = proto.Clone(in).(*aiplatformpb.TensorboardTimeSeries)
	in.Metadata = nil
	m, err := st.create(tbSeriesKind, parent, id, in)
	if err != nil {
		return nil, err
	}
	return proto.Clone(m).(*aiplatformpb.TensorboardTimeSeries), nil
}

func (t *tensorboardService) CreateTensorboardTimeSeries(_ context.Context, req *aiplatformpb.CreateTensorboardTimeSeriesRequest) (*aiplatformpb.TensorboardTimeSeries, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	out, err := st.createSeries(req.GetParent(), req.GetTensorboardTimeSeriesId(), req.GetTensorboardTimeSeries())
	if err != nil {
		return nil, grpcError(err)
	}
	st.save()
	return out, nil
}

func (t *tensorboardService) BatchCreateTensorboardTimeSeries(_ context.Context, req *aiplatformpb.BatchCreateTensorboardTimeSeriesRequest) (*aiplatformpb.BatchCreateTensorboardTimeSeriesResponse, error) {
	if n := len(req.GetRequests()); n > tbMaxBatch {
		return nil, grpcError(apierror.InvalidArgument("requests has %d entries; at most %d time series can be created in a batch", n, tbMaxBatch))
	}
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.lookup(tbExperimentKind, "parent", req.GetParent()); err != nil {
		return nil, grpcError(err)
	}
	out := &aiplatformpb.BatchCreateTensorboardTimeSeriesResponse{}
	undo := func() {
		for _, done := range out.TensorboardTimeSeries {
			delete(st.res, done.GetName())
		}
	}
	for i, r := range req.GetRequests() {
		if !strings.HasPrefix(r.GetParent(), req.GetParent()+"/runs/") {
			undo()
			return nil, grpcError(apierror.InvalidArgument("requests[%d].parent %q is not a run of the batch's experiment %q", i, r.GetParent(), req.GetParent()))
		}
		ts, err := st.createSeries(r.GetParent(), r.GetTensorboardTimeSeriesId(), r.GetTensorboardTimeSeries())
		if err != nil {
			undo()
			return nil, grpcError(apPrefix(err, "requests[%d]: ", i))
		}
		out.TensorboardTimeSeries = append(out.TensorboardTimeSeries, ts)
	}
	st.save()
	return out, nil
}

func (t *tensorboardService) GetTensorboardTimeSeries(_ context.Context, req *aiplatformpb.GetTensorboardTimeSeriesRequest) (*aiplatformpb.TensorboardTimeSeries, error) {
	return apGetAs[*aiplatformpb.TensorboardTimeSeries](t.s, tbSeriesKind, req.GetName())
}

func (t *tensorboardService) ListTensorboardTimeSeries(_ context.Context, req *aiplatformpb.ListTensorboardTimeSeriesRequest) (*aiplatformpb.ListTensorboardTimeSeriesResponse, error) {
	items, next, err := apListAs[*aiplatformpb.TensorboardTimeSeries](t.s, tbSeriesKind, req.GetParent(), req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.ListTensorboardTimeSeriesResponse{TensorboardTimeSeries: items, NextPageToken: next}, nil
}

func (t *tensorboardService) UpdateTensorboardTimeSeries(_ context.Context, req *aiplatformpb.UpdateTensorboardTimeSeriesRequest) (*aiplatformpb.TensorboardTimeSeries, error) {
	st := t.s.agentPlatform()
	return apUpdateAs(t.s, tbSeriesKind, req.GetTensorboardTimeSeries(), req.GetUpdateMask(), false,
		func(r *aiplatformpb.TensorboardTimeSeries) error {
			if err := checkDisplayName("tensorboard_time_series.display_name", r.GetDisplayName()); err != nil {
				return err
			}
			return st.uniqueDisplayName(tbSeriesKind, apParent(r.GetName()), r.GetName(), r.GetDisplayName())
		})
}

func (t *tensorboardService) DeleteTensorboardTimeSeries(_ context.Context, req *aiplatformpb.DeleteTensorboardTimeSeriesRequest) (*longrunningpb.Operation, error) {
	return t.s.apDelete(tbSeriesKind, req.GetName())
}

// ---- data

// pointType is the value type a point carries.
func pointType(p *aiplatformpb.TimeSeriesDataPoint) aiplatformpb.TensorboardTimeSeries_ValueType {
	switch {
	case p.GetScalar() != nil:
		return aiplatformpb.TensorboardTimeSeries_SCALAR
	case p.GetTensor() != nil:
		return aiplatformpb.TensorboardTimeSeries_TENSOR
	case p.GetBlobs() != nil:
		return aiplatformpb.TensorboardTimeSeries_BLOB_SEQUENCE
	}
	return aiplatformpb.TensorboardTimeSeries_VALUE_TYPE_UNSPECIFIED
}

// writeRun writes one run's data; the caller holds st.mu.
func (st *apStore) writeRun(run string, data []*aiplatformpb.TimeSeriesData) error {
	if _, err := st.lookup(tbRunKind, "tensorboard_run", run); err != nil {
		return err
	}
	total := 0
	for _, d := range data {
		total += len(d.GetValues())
	}
	if total > tbMaxWrite {
		return apierror.InvalidArgument("time_series_data holds %d data points; at most %d can be written in a request", total, tbMaxWrite)
	}
	// Check everything before writing anything.
	series := make([]*aiplatformpb.TensorboardTimeSeries, len(data))
	for i, d := range data {
		name := run + "/timeSeries/" + d.GetTensorboardTimeSeriesId()
		m, ok := st.res[name]
		if !ok {
			return apierror.NotFound("time_series_data[%d]: TensorboardTimeSeries %s not found", i, name)
		}
		ts := m.(*aiplatformpb.TensorboardTimeSeries)
		if vt := d.GetValueType(); vt != aiplatformpb.TensorboardTimeSeries_VALUE_TYPE_UNSPECIFIED && vt != ts.GetValueType() {
			return apierror.InvalidArgument("time_series_data[%d].value_type %v is not the time series' %v", i, vt, ts.GetValueType())
		}
		for j, p := range d.GetValues() {
			if pt := pointType(p); pt != ts.GetValueType() {
				return apierror.InvalidArgument("time_series_data[%d].values[%d] holds a %v value; the time series is %v", i, j, pt, ts.GetValueType())
			}
		}
		series[i] = ts
	}
	for i, d := range data {
		ts := proto.Clone(series[i]).(*aiplatformpb.TensorboardTimeSeries)
		dd := st.dataOf(ts.GetName())
		if dd.Points == nil {
			dd.Points = map[int64]json.RawMessage{}
		}
		md := ts.GetMetadata()
		if md == nil {
			md = &aiplatformpb.TensorboardTimeSeries_Metadata{}
		}
		for _, p := range d.GetValues() {
			p = proto.Clone(p).(*aiplatformpb.TimeSeriesDataPoint)
			if p.WallTime == nil {
				p.WallTime = timestamppb.Now()
			}
			if bs := p.GetBlobs(); bs != nil {
				if dd.Blobs == nil {
					dd.Blobs = map[string][]byte{}
				}
				for k, b := range bs.GetValues() {
					if b.GetId() == "" {
						b.Id = newEtag()
					}
					if len(b.GetData()) > 0 {
						dd.Blobs[b.GetId()] = b.GetData()
					}
					bs.Values[k] = &aiplatformpb.TensorboardBlob{Id: b.GetId()}
				}
				if n := int64(len(bs.GetValues())); n > md.MaxBlobSequenceLength {
					md.MaxBlobSequenceLength = n
				}
			}
			b, err := protojson.Marshal(p)
			if err != nil {
				return apierror.InvalidArgument("%v", err)
			}
			dd.Points[p.GetStep()] = b
			if p.GetStep() > md.MaxStep {
				md.MaxStep = p.GetStep()
			}
			if md.MaxWallTime == nil || p.GetWallTime().AsTime().After(md.MaxWallTime.AsTime()) {
				md.MaxWallTime = p.GetWallTime()
			}
		}
		ts.Metadata = md
		ts.UpdateTime = timestamppb.Now()
		st.res[ts.GetName()] = ts
	}
	return nil
}

func (t *tensorboardService) WriteTensorboardRunData(_ context.Context, req *aiplatformpb.WriteTensorboardRunDataRequest) (*aiplatformpb.WriteTensorboardRunDataResponse, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.writeRun(req.GetTensorboardRun(), req.GetTimeSeriesData()); err != nil {
		return nil, grpcError(err)
	}
	st.save()
	return &aiplatformpb.WriteTensorboardRunDataResponse{}, nil
}

func (t *tensorboardService) WriteTensorboardExperimentData(_ context.Context, req *aiplatformpb.WriteTensorboardExperimentDataRequest) (*aiplatformpb.WriteTensorboardExperimentDataResponse, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.lookup(tbExperimentKind, "tensorboard_experiment", req.GetTensorboardExperiment()); err != nil {
		return nil, grpcError(err)
	}
	total := 0
	for i, r := range req.GetWriteRunDataRequests() {
		if !strings.HasPrefix(r.GetTensorboardRun(), req.GetTensorboardExperiment()+"/runs/") {
			return nil, grpcError(apierror.InvalidArgument("write_run_data_requests[%d].tensorboard_run %q is not a run of %s", i, r.GetTensorboardRun(), req.GetTensorboardExperiment()))
		}
		for _, d := range r.GetTimeSeriesData() {
			total += len(d.GetValues())
		}
	}
	if total > tbMaxWrite {
		return nil, grpcError(apierror.InvalidArgument("write_run_data_requests hold %d data points; at most %d can be written in a request", total, tbMaxWrite))
	}
	for i, r := range req.GetWriteRunDataRequests() {
		if err := st.writeRun(r.GetTensorboardRun(), r.GetTimeSeriesData()); err != nil {
			st.save()
			return nil, grpcError(apPrefix(err, "write_run_data_requests[%d]: ", i))
		}
	}
	st.save()
	return &aiplatformpb.WriteTensorboardExperimentDataResponse{}, nil
}

// points are a series' points, by step; the caller holds st.mu.
func (st *apStore) points(series string) []*aiplatformpb.TimeSeriesDataPoint {
	d := st.data[series]
	if d == nil {
		return nil
	}
	out := make([]*aiplatformpb.TimeSeriesDataPoint, 0, len(d.Points))
	for _, b := range d.Points {
		p := &aiplatformpb.TimeSeriesDataPoint{}
		if protojson.Unmarshal(b, p) == nil {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetStep() < out[j].GetStep() })
	return out
}

var tbPointFilter = []aipfilter.Option{aipfilter.Fields("step", "wall_time"), aipfilter.Alias("wallTime", "wall_time")}

// readSeries is one series' data, at most limit points, chosen at random
// when it holds more; the caller holds st.mu.
func (st *apStore) readSeries(name, filter string, limit int) (*aiplatformpb.TimeSeriesData, error) {
	m, err := st.lookup(tbSeriesKind, "tensorboard_time_series", name)
	if err != nil {
		return nil, err
	}
	ts := m.(*aiplatformpb.TensorboardTimeSeries)
	pts, err := aipfilter.Apply(filter, st.points(name), tbPointFilter...)
	if err != nil {
		return nil, err
	}
	if limit >= 0 && len(pts) > limit {
		pick := rand.Perm(len(pts))[:limit]
		sort.Ints(pick)
		kept := make([]*aiplatformpb.TimeSeriesDataPoint, 0, limit)
		for _, i := range pick {
			kept = append(kept, pts[i])
		}
		pts = kept
	}
	return &aiplatformpb.TimeSeriesData{TensorboardTimeSeriesId: apID(name), ValueType: ts.GetValueType(), Values: pts}, nil
}

func (t *tensorboardService) ReadTensorboardTimeSeriesData(_ context.Context, req *aiplatformpb.ReadTensorboardTimeSeriesDataRequest) (*aiplatformpb.ReadTensorboardTimeSeriesDataResponse, error) {
	limit := int(req.GetMaxDataPoints())
	switch {
	case limit == 0:
		limit = tbDefaultRead
	case limit > tbMaxRead:
		return nil, grpcError(apierror.InvalidArgument("max_data_points %d is greater than %d", limit, tbMaxRead))
	case limit < 0:
		return nil, grpcError(apierror.InvalidArgument("max_data_points must be positive, got %d", limit))
	}
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	d, err := st.readSeries(req.GetTensorboardTimeSeries(), req.GetFilter(), limit)
	if err != nil {
		return nil, grpcError(err)
	}
	return &aiplatformpb.ReadTensorboardTimeSeriesDataResponse{TimeSeriesData: d}, nil
}

func (t *tensorboardService) BatchReadTensorboardTimeSeriesData(_ context.Context, req *aiplatformpb.BatchReadTensorboardTimeSeriesDataRequest) (*aiplatformpb.BatchReadTensorboardTimeSeriesDataResponse, error) {
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.lookup(tensorboardKind, "tensorboard", req.GetTensorboard()); err != nil {
		return nil, grpcError(err)
	}
	out := &aiplatformpb.BatchReadTensorboardTimeSeriesDataResponse{}
	for i, n := range req.GetTimeSeries() {
		if !strings.HasPrefix(n, req.GetTensorboard()+"/") {
			return nil, grpcError(apierror.InvalidArgument("time_series[%d] %q is not in tensorboard %s", i, n, req.GetTensorboard()))
		}
		limit := tbDefaultRead
		if m, ok := st.res[n].(*aiplatformpb.TensorboardTimeSeries); ok && m.GetValueType() != aiplatformpb.TensorboardTimeSeries_SCALAR {
			limit = tbBatchTensor
		}
		d, err := st.readSeries(n, "", limit)
		if err != nil {
			return nil, grpcError(apPrefix(err, "time_series[%d]: ", i))
		}
		out.TimeSeriesData = append(out.TimeSeriesData, d)
	}
	return out, nil
}

func (t *tensorboardService) ExportTensorboardTimeSeriesData(_ context.Context, req *aiplatformpb.ExportTensorboardTimeSeriesDataRequest) (*aiplatformpb.ExportTensorboardTimeSeriesDataResponse, error) {
	size := int(req.GetPageSize())
	switch {
	case size == 0:
		size = 1000
	case size < 0 || size > tbMaxExportPage:
		return nil, grpcError(apierror.InvalidArgument("page_size must be in range 1-%d, got %d", tbMaxExportPage, size))
	}
	st := t.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.lookup(tbSeriesKind, "tensorboard_time_series", req.GetTensorboardTimeSeries()); err != nil {
		return nil, grpcError(err)
	}
	pts, err := aipfilter.Apply(req.GetFilter(), st.points(req.GetTensorboardTimeSeries()), tbPointFilter...)
	if err != nil {
		return nil, grpcError(err)
	}
	if err := aipfilter.SortBy(req.GetOrderBy(), pts, tbPointFilter...); err != nil {
		return nil, grpcError(err)
	}
	items, next, err := aipfilter.Page("export:"+req.GetTensorboardTimeSeries()+"|"+req.GetFilter()+"|"+req.GetOrderBy(), pts, req.GetPageToken(), size)
	if err != nil {
		return nil, grpcError(err)
	}
	return &aiplatformpb.ExportTensorboardTimeSeriesDataResponse{TimeSeriesDataPoints: items, NextPageToken: next}, nil
}

func (t *tensorboardService) ReadTensorboardBlobData(req *aiplatformpb.ReadTensorboardBlobDataRequest, stream aiplatformpb.TensorboardService_ReadTensorboardBlobDataServer) error {
	st := t.s.agentPlatform()
	st.mu.Lock()
	m, err := st.lookup(tbSeriesKind, "time_series", req.GetTimeSeries())
	if err == nil && m.(*aiplatformpb.TensorboardTimeSeries).GetValueType() != aiplatformpb.TensorboardTimeSeries_BLOB_SEQUENCE {
		err = apierror.InvalidArgument("time_series %s is not a BLOB_SEQUENCE time series", req.GetTimeSeries())
	}
	var blobs []*aiplatformpb.TensorboardBlob
	if err == nil {
		d := st.data[req.GetTimeSeries()]
		for _, id := range req.GetBlobIds() {
			b, ok := d.blob(id)
			if !ok {
				err = apierror.NotFound("blob %q of %s not found", id, req.GetTimeSeries())
				break
			}
			blobs = append(blobs, &aiplatformpb.TensorboardBlob{Id: id, Data: b})
		}
	}
	st.mu.Unlock()
	if err != nil {
		return grpcError(err)
	}
	return stream.Send(&aiplatformpb.ReadTensorboardBlobDataResponse{Blobs: blobs})
}

func (d *apData) blob(id string) ([]byte, bool) {
	if d == nil {
		return nil, false
	}
	b, ok := d.Blobs[id]
	return b, ok
}

// apPrefix prefixes err's message, keeping its code.
func apPrefix(err error, format string, a ...any) error {
	e := apierror.From(err)
	c := *e
	c.Message = fmt.Sprintf(format, a...) + e.Message
	return &c
}
