package workstations

import (
	"context"
	"net/http"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/workstations/apiv1/workstationspb"
	"google.golang.org/genproto/googleapis/api/annotations"
	locationpb "google.golang.org/genproto/googleapis/cloud/location"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/locations"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// Register serves the API and its Operations, Locations and IAMPolicy
// mixins on g, a gRPC server or the JSON transcoder.
func (s *Server) Register(g grpc.ServiceRegistrar) {
	pb.RegisterWorkstationsServer(g, s)
	longrunningpb.RegisterOperationsServer(g, &operations{s: s})
	locations.Register(g, &locationsServer{})
	iampb.RegisterIAMPolicyServer(g, &iamServer{s: s})
}

// ---- google.longrunning.Operations ----

type operations struct {
	longrunningpb.UnimplementedOperationsServer
	s *Server
}

func (o *operations) GetOperation(_ context.Context, req *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	if opRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/operations/{operation}", req.GetName())
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	op, ok := o.s.ops[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Operation '%s' was not found", req.GetName())
	}
	return clone(op), nil
}

func (o *operations) WaitOperation(ctx context.Context, req *longrunningpb.WaitOperationRequest) (*longrunningpb.Operation, error) {
	wait := time.Minute
	if d := req.GetTimeout(); d != nil && d.AsDuration() > 0 {
		wait = d.AsDuration()
	}
	deadline := time.Now().Add(wait)
	for {
		op, err := o.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: req.GetName()})
		if err != nil || op.GetDone() || time.Now().After(deadline) {
			return op, err
		}
		select {
		case <-ctx.Done():
			return op, nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (o *operations) ListOperations(_ context.Context, req *longrunningpb.ListOperationsRequest) (*longrunningpb.ListOperationsResponse, error) {
	if _, _, err := checkParent(req.GetName()); err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	var all []*longrunningpb.Operation
	for _, k := range sortedKeys(o.s.ops, req.GetName()+"/operations/") {
		all = append(all, clone(o.s.ops[k]))
	}
	o.s.mu.Unlock()
	out, next, err := listPage("ws-ops:"+req.GetName(), req.GetFilter(), all, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &longrunningpb.ListOperationsResponse{Operations: out, NextPageToken: next}, nil
}

func (o *operations) DeleteOperation(_ context.Context, req *longrunningpb.DeleteOperationRequest) (*emptypb.Empty, error) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if _, ok := o.s.ops[req.GetName()]; !ok {
		return nil, apierror.NotFound("Operation '%s' was not found", req.GetName())
	}
	delete(o.s.ops, req.GetName())
	return &emptypb.Empty{}, apierror.Wrap(o.s.save())
}

// CancelOperation marks a running operation's requested_cancellation; a
// start that is cancelled stops its workstation
// (UNVERIFIED, re-read 2026-12-23: https://docs.cloud.google.com/workstations/docs/reference/rest/v1 does not say
// which of its operations stop).
func (o *operations) CancelOperation(_ context.Context, req *longrunningpb.CancelOperationRequest) (*emptypb.Empty, error) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	op, ok := o.s.ops[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Operation '%s' was not found", req.GetName())
	}
	if op.GetDone() {
		return &emptypb.Empty{}, nil
	}
	var md pb.OperationMetadata
	if op.GetMetadata() != nil && op.GetMetadata().UnmarshalTo(&md) == nil {
		md.RequestedCancellation = true
		if a, err := anypb.New(&md); err == nil {
			op.Metadata = a
		}
		if md.GetVerb() == "start" {
			if c := o.s.cancels[md.GetTarget()]; c != nil {
				c()
			}
		}
	}
	return &emptypb.Empty{}, apierror.Wrap(o.s.save())
}

// ---- google.cloud.location.Locations ----

type locationsServer struct {
	locationpb.UnimplementedLocationsServer
}

func (l *locationsServer) ListLocations(_ context.Context, req *locationpb.ListLocationsRequest) (*locationpb.ListLocationsResponse, error) {
	if !projectRE.MatchString(req.GetName()) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}", req.GetName())
	}
	mk := func(id string) *locationpb.Location {
		return &locationpb.Location{Name: req.GetName() + "/locations/" + id, LocationId: id}
	}
	ids, err := aipfilter.LocationIDs(req.GetFilter(), Locations(), func(id string) (*locationpb.Location, error) { return mk(id), nil })
	if err != nil {
		return nil, err
	}
	page, next, err := aipfilter.Page("ws-locations:"+req.GetName(), ids, req.GetPageToken(), int(req.GetPageSize()))
	if err != nil {
		return nil, apierror.InvalidArgument("invalid page_token")
	}
	out := &locationpb.ListLocationsResponse{NextPageToken: next}
	for _, id := range page {
		out.Locations = append(out.Locations, mk(id))
	}
	return out, nil
}

func (l *locationsServer) GetLocation(_ context.Context, req *locationpb.GetLocationRequest) (*locationpb.Location, error) {
	m := parentRE.FindStringSubmatch(req.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}", req.GetName())
	}
	if !validLocation(m[2]) {
		return nil, apierror.NotFound("Location '%s' was not found", req.GetName())
	}
	return &locationpb.Location{Name: req.GetName(), LocationId: m[2]}, nil
}

// ---- google.iam.v1.IAMPolicy ----

// iamServer keeps a policy on each workstation configuration and
// workstation, the two resources workstations_v1.yaml binds IAMPolicy to,
// enforced as the rest of the instance's are (ADR-0006).
type iamServer struct {
	iampb.UnimplementedIAMPolicyServer
	s *Server
}

// IAMPolicy is the IAM mixin, for the console and IAM enforcement.
func (s *Server) IAMPolicy() iampb.IAMPolicyServer { return &iamServer{s: s} }

func (i *iamServer) resource(name string) error {
	switch {
	case configRE.MatchString(name):
		_, err := i.s.configLocked(name)
		return err
	case wsRE.MatchString(name):
		_, err := i.s.wsLocked(name)
		return err
	}
	return apierror.InvalidArgument("resource %q is not a workstation configuration or workstation", name)
}

func (i *iamServer) GetIamPolicy(_ context.Context, req *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	i.s.mu.Lock()
	defer i.s.mu.Unlock()
	if err := i.resource(req.GetResource()); err != nil {
		return nil, err
	}
	out, err := iampolicy.Get(i.s.policies[req.GetResource()], req.GetOptions())
	return out, apierror.Wrap(err)
}

func (i *iamServer) SetIamPolicy(_ context.Context, req *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	i.s.mu.Lock()
	defer i.s.mu.Unlock()
	if err := i.resource(req.GetResource()); err != nil {
		return nil, err
	}
	next, err := iampolicy.SetConditional(i.s.policies[req.GetResource()], req)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	i.s.policies[req.GetResource()] = &next
	if err := i.s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return next.Proto(), nil
}

func (i *iamServer) TestIamPermissions(_ context.Context, req *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	i.s.mu.Lock()
	defer i.s.mu.Unlock()
	if err := i.resource(req.GetResource()); err != nil {
		return nil, err
	}
	return iampolicy.Permissions(req), nil
}

// ---- JSON API ----

// mixins are the bindings workstations_v1.yaml adds (Locations,
// Operations, and IAMPolicy on workstation configurations and
// workstations), and workstations.suspend, which the REST reference lists
// and workstationspb v1.10.1 has no method for: it resolves to nothing and
// so answers 501.
func mixins() []*annotations.HttpRule {
	out := []*annotations.HttpRule{
		{Selector: "google.cloud.location.Locations.GetLocation",
			Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}"}},
		{Selector: "google.cloud.location.Locations.ListLocations",
			Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*}/locations"}},
		{Selector: "google.longrunning.Operations.CancelOperation",
			Pattern: &annotations.HttpRule_Post{Post: "/v1/{name=projects/*/locations/*/operations/*}:cancel"}, Body: "*"},
		{Selector: "google.longrunning.Operations.DeleteOperation",
			Pattern: &annotations.HttpRule_Delete{Delete: "/v1/{name=projects/*/locations/*/operations/*}"}},
		{Selector: "google.longrunning.Operations.GetOperation",
			Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}},
		{Selector: "google.longrunning.Operations.ListOperations",
			Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}/operations"}},
		{Selector: "google.cloud.workstations.v1.Unserved.SuspendWorkstation",
			Pattern: &annotations.HttpRule_Post{Post: "/v1/{name=projects/*/locations/*/workstationClusters/*/workstationConfigs/*/workstations/*}:suspend"}, Body: "*"},
	}
	for _, coll := range []string{"workstationClusters/*/workstationConfigs/*", "workstationClusters/*/workstationConfigs/*/workstations/*"} {
		r := "/v1/{resource=projects/*/locations/*/" + coll + "}"
		const sel = "google.iam.v1.IAMPolicy."
		out = append(out,
			&annotations.HttpRule{Selector: sel + "GetIamPolicy", Pattern: &annotations.HttpRule_Get{Get: r + ":getIamPolicy"}},
			&annotations.HttpRule{Selector: sel + "SetIamPolicy", Pattern: &annotations.HttpRule_Post{Post: r + ":setIamPolicy"}, Body: "*"},
			&annotations.HttpRule{Selector: sel + "TestIamPermissions", Pattern: &annotations.HttpRule_Post{Post: r + ":testIamPermissions"}, Body: "*"})
	}
	return out
}

// Mixins are the JSON API's extra bindings.
func Mixins() []*annotations.HttpRule { return mixins() }

// Transcoder is the JSON API's configuration, with nothing registered.
func Transcoder() *rest.Transcoder {
	return &rest.Transcoder{Packages: []string{Package}, Mixins: mixins(), SnakeCaseMasks: true, BySpecificity: true}
}

// Routes is every bound route.
func Routes() []rest.Route { return Transcoder().Routes() }

// NewRESTHandler is the JSON API over s.
func NewRESTHandler(s *Server) http.Handler {
	t := Transcoder()
	s.Register(t)
	return t
}

// Operation is the operation named name, for the console.
func (s *Server) Operation(name string) (*longrunningpb.Operation, error) {
	return (&operations{s: s}).GetOperation(context.Background(), &longrunningpb.GetOperationRequest{Name: name})
}
