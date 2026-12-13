package dataform

// CreateWorkspaceLongRunning (v1 and v1beta1, cloud.google.com/go/dataform
// v1.10.0, #2762): "Creates a new Workspace in a given Repository
// asynchronously", the operation's response the Workspace and its metadata
// a CreateWorkspaceMetadata (the LRO's id, the workspace as its target, its
// state, and the request). The workspace is made as CreateWorkspace makes
// it, so the operation is done when it is returned, SUCCEEDED. A request
// CreateWorkspace refuses (a bad ID, a workspace that exists, a remote that
// cannot be fetched) is refused with the same error rather than as a failed
// operation: UNVERIFIED (proto re-read 2026-12-13; Google documents no
// failure mode of the operation).

import (
	"context"
	"strings"

	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	b1pb "cloud.google.com/go/dataform/apiv1beta1/dataformpb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// CreateWorkspaceLongRunning creates a workspace as an operation.
func (s *Server) CreateWorkspaceLongRunning(ctx context.Context, req *dfpb.CreateWorkspaceRequest) (*longrunningpb.Operation, error) {
	m := repositoryRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/*/locations/*/repositories/*", req.GetParent())
	}
	w, err := s.CreateWorkspace(ctx, req)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	md := &dfpb.CreateWorkspaceMetadata{Target: w.GetName(), State: dfpb.CreateWorkspaceMetadata_SUCCEEDED,
		Request: &dfpb.CreateWorkspaceMetadata_CreateWorkspaceRequest{CreateWorkspaceRequest: clone(req)}}
	op, err := s.done(m[1], md, w)
	if err != nil {
		return nil, err
	}
	md.Id = op.GetName()[strings.LastIndex(op.GetName(), "/")+1:]
	if err := setMetadata(op, md); err != nil {
		return nil, err
	}
	s.ops[op.GetName()] = clone(op)
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return op, nil
}

// betaCreateWorkspaceOp is v1's CreateWorkspaceLongRunning operation as
// v1beta1's: the metadata holds the v1beta1 request (its original_branch,
// branch management and depth, which v1's request has not), and the
// response is the v1beta1 Workspace with its output fields.
func (s *Server) betaCreateWorkspaceOp(op *longrunningpb.Operation, req *b1pb.CreateWorkspaceRequest) (*longrunningpb.Operation, error) {
	op = clone(op)
	v1md := &dfpb.CreateWorkspaceMetadata{}
	if err := op.GetMetadata().UnmarshalTo(v1md); err != nil {
		return nil, apierror.Wrap(err)
	}
	md := &b1pb.CreateWorkspaceMetadata{Id: v1md.GetId(), Target: v1md.GetTarget(), State: b1pb.CreateWorkspaceMetadata_State(v1md.GetState()),
		Request: &b1pb.CreateWorkspaceMetadata_CreateWorkspaceRequest{CreateWorkspaceRequest: clone(req)}}
	if err := setMetadata(op, md); err != nil {
		return nil, err
	}
	v1w := &dfpb.Workspace{}
	if err := op.GetResponse().UnmarshalTo(v1w); err != nil {
		return nil, apierror.Wrap(err)
	}
	w := &b1pb.Workspace{}
	if err := reread(v1w, w); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.decorateWorkspace(w)
	a, err := anypb.New(w)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	op.Result = &longrunningpb.Operation_Response{Response: a}
	if _, ok := s.ops[op.GetName()]; ok {
		s.ops[op.GetName()] = clone(op)
	}
	return op, nil
}

func setMetadata(op *longrunningpb.Operation, md proto.Message) error {
	a, err := anypb.New(md)
	if err != nil {
		return apierror.Wrap(err)
	}
	op.Metadata = a
	return nil
}
