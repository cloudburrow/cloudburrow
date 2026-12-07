package filestore

import (
	"strings"

	"cloud.google.com/go/filestore/apiv1/filestorepb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	commonpb "google.golang.org/genproto/googleapis/cloud/common"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/anypb"

	betapb "github.com/cloudburrow/cloudburrow/internal/service/filestore/filestorev1beta1pb"
)

// An operation a v1beta1 call starts is v1beta1's (#2623): its metadata's
// api_version is "v1beta1" and its response a google.cloud.filestore.v1beta1
// message, as file.googleapis.com/v1beta1 answers them, though v1's handlers
// run it (the snapshots, backups, restore, revert and promotion are v1's
// code over the same records).

const v1TypePrefix = "type.googleapis.com/google.cloud.filestore.v1."

// v1beta1 marks the operation a v1beta1 call returned as v1beta1's, and
// answers it so.
func (b *BetaServer) v1beta1(op *longrunningpb.Operation, err error) (*longrunningpb.Operation, error) {
	if err != nil || op == nil {
		return op, err
	}
	s := b.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.ops[op.GetName()]; ok {
		rec.beta = true
		s.betaOpLocked(rec.Op)
		_ = s.saveLocked()
		return proto.Clone(rec.Op).(*longrunningpb.Operation), nil
	}
	out := proto.Clone(op).(*longrunningpb.Operation)
	s.betaOpLocked(out)
	return out, nil
}

// betaOpLocked rewrites op in place as v1beta1's: the metadata's
// api_version, and a v1 response as its v1beta1 message. s.mu is held.
func (s *Server) betaOpLocked(op *longrunningpb.Operation) {
	if a := op.GetMetadata(); a != nil {
		md := &commonpb.OperationMetadata{}
		if a.UnmarshalTo(md) == nil && md.GetApiVersion() != "v1beta1" {
			md.ApiVersion = "v1beta1"
			op.Metadata, _ = anypb.New(md)
		}
	}
	res := op.GetResponse()
	if res == nil || !strings.HasPrefix(res.GetTypeUrl(), v1TypePrefix) {
		return
	}
	short := strings.TrimPrefix(res.GetTypeUrl(), v1TypePrefix)
	v1t, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName("google.cloud.filestore.v1." + short))
	if err != nil {
		return
	}
	bt, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName("google.cloud.filestore.v1beta1." + short))
	if err != nil {
		return
	}
	v1 := v1t.New().Interface()
	if res.UnmarshalTo(v1) != nil {
		return
	}
	var out proto.Message
	if in, ok := v1.(*filestorepb.Instance); ok {
		bi := convert(in, &betapb.Instance{})
		if r := s.instances[in.GetName()]; r != nil && r.Multi != nil {
			bi.MultiShareEnabled, bi.CapacityGb, bi.MaxShareCount = true, r.Multi.CapacityGB, r.Multi.MaxShareCount
			bi.MaxCapacityGb, bi.CapacityStepSizeGb = multiMaxGB, multiStepGB
		}
		out = bi
	} else {
		out = convert(v1, bt.New().Interface())
	}
	if a, err := anypb.New(out); err == nil {
		op.Result = &longrunningpb.Operation_Response{Response: a}
	}
}
