package redisadmin

import (
	"context"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	redispb "cloud.google.com/go/redis/apiv1/redispb"
	redisbetapb "cloud.google.com/go/redis/apiv1beta1/redispb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	_ "google.golang.org/genproto/googleapis/cloud/common" // v1beta1 operations' metadata type
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// The Memorystore for Redis instances v1beta1 API (#2433),
// redis.googleapis.com/v1beta1's projects.locations.instances, which
// `gcloud beta redis instances` calls. Google publishes its Go package
// (cloud.google.com/go/redis/apiv1beta1/redispb), whose 11 methods and
// HTTP bindings are v1's under /v1beta1/, and whose messages are v1's
// with the same field numbers, less v1's newer Instance fields
// (customer_managed_key, suspension_reasons, maintenance_version,
// available_maintenance_versions) and OperationMetadata, which v1beta1
// does not define: its operations' metadata is
// google.cloud.common.OperationMetadata, wire-identical to v1's
// (discovery's GoogleCloudCommonOperationMetadata, read 2026-12-03). So
// it is served by the v1 Server over the same instances: each request is
// re-read as v1's, by its wire encoding, and each answer as v1beta1's.
// An operation it starts records api_version v1beta1, and is rendered
// with v1beta1's types wherever it is read, over gRPC too.

const (
	// RedisV1Beta1Package is the v1beta1 proto package.
	RedisV1Beta1Package = "google.cloud.redis.v1beta1"
	redisV1Package      = "google.cloud.redis.v1"
	commonMetadataType  = "google.cloud.common.OperationMetadata"
)

// InstanceV1Beta1Server serves google.cloud.redis.v1beta1.CloudRedis.
type InstanceV1Beta1Server struct {
	redisbetapb.UnimplementedCloudRedisServer
	api *Server
}

// NewInstanceV1Beta1Server returns the v1beta1 instances API of api.
func NewInstanceV1Beta1Server(api *Server) *InstanceV1Beta1Server {
	return &InstanceV1Beta1Server{api: api}
}

// Register adds the service to a gRPC server or to the JSON transcoder.
func (s *InstanceV1Beta1Server) Register(g grpc.ServiceRegistrar) {
	redisbetapb.RegisterCloudRedisServer(g, s)
}

// rewire copies in to out field by field, by name: the two versions'
// messages share their fields' names and numbers, but not every enum
// value's number (Instance.State's FAILING_OVER is 9 in v1, 10 in
// v1beta1), so enums are matched by value name. In a request, a field or
// value out has no counterpart of is INVALID_ARGUMENT, not dropped.
func rewire[T proto.Message](in proto.Message, out T) (T, error) {
	return out, copyByName(in.ProtoReflect(), out.ProtoReflect(), true)
}

// answer is v1's answer in as v1beta1's: the fields v1beta1 does not
// define (an Instance's customer_managed_key, suspension_reasons,
// maintenance_version, available_maintenance_versions) are left out, as
// v1beta1's proto has none of them.
func answer[T proto.Message](in proto.Message, out T) (T, error) {
	return out, copyByName(in.ProtoReflect(), out.ProtoReflect(), false)
}

func copyByName(src, dst protoreflect.Message, strict bool) error {
	var err error
	src.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		g := dst.Descriptor().Fields().ByName(f.Name())
		if g == nil && !strict {
			return true
		}
		if g == nil || g.Kind() != f.Kind() || g.Cardinality() != f.Cardinality() || g.IsMap() != f.IsMap() {
			err = apierror.InvalidArgument("%s is not served by %s", f.FullName(), dst.Descriptor().FullName())
			return false
		}
		switch {
		case f.IsMap():
			m := dst.Mutable(g).Map()
			v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				var c protoreflect.Value
				if c, err = copyValue(f.MapValue(), g.MapValue(), mv, strict, func() protoreflect.Value { return m.NewValue() }); err != nil {
					return false
				}
				m.Set(k, c)
				return true
			})
		case f.IsList():
			l := dst.Mutable(g).List()
			for i := 0; i < v.List().Len() && err == nil; i++ {
				var c protoreflect.Value
				if c, err = copyValue(f, g, v.List().Get(i), strict, l.NewElement); err == nil {
					l.Append(c)
				}
			}
		default:
			var c protoreflect.Value
			if c, err = copyValue(f, g, v, strict, func() protoreflect.Value { return dst.NewField(g) }); err == nil {
				dst.Set(g, c)
			}
		}
		return err == nil
	})
	return err
}

// copyValue is one value of f as g's: a message copied by name, an enum
// by its value's name.
func copyValue(f, g protoreflect.FieldDescriptor, v protoreflect.Value, strict bool, newMsg func() protoreflect.Value) (protoreflect.Value, error) {
	switch f.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if f.Message().FullName() == g.Message().FullName() {
			return v, nil // a shared type (Timestamp, FieldMask, ...)
		}
		n := newMsg()
		return n, copyByName(v.Message(), n.Message(), strict)
	case protoreflect.EnumKind:
		name := f.Enum().Values().ByNumber(v.Enum())
		if name == nil {
			return protoreflect.ValueOfEnum(v.Enum()), nil
		}
		w := g.Enum().Values().ByName(name.Name())
		if w == nil && !strict {
			return protoreflect.ValueOfEnum(0), nil // unspecified
		}
		if w == nil {
			return v, apierror.InvalidArgument("%s %s is not served by %s", f.FullName(), name.Name(), g.Enum().FullName())
		}
		return protoreflect.ValueOfEnum(w.Number()), nil
	}
	return v, nil
}

// lro marks op, which a v1 method started for a v1beta1 call, as
// v1beta1's, and returns it with v1beta1's types.
func (s *InstanceV1Beta1Server) lro(op *longrunningpb.Operation, err error) (*longrunningpb.Operation, error) {
	if err != nil {
		return nil, err
	}
	s.api.markV1Beta1(op.GetName())
	if marked, err := s.api.operation(op.GetName()); err == nil {
		return marked, nil // as it now is, v1beta1's
	}
	return V1Beta1InstanceOperation(op), nil
}

// markV1Beta1 records that the operation name was started through a
// v1beta1 API: its metadata's api_version is v1beta1, as Google's is.
func (s *Server) markV1Beta1(name string) {
	ops := s.Operations()
	if ops == nil || name == "" {
		return
	}
	_ = ops.UpdateMetadata(name, func(md any) any {
		switch m := md.(type) {
		case *redispb.OperationMetadata:
			m = proto.Clone(m).(*redispb.OperationMetadata)
			m.ApiVersion = "v1beta1"
			return m
		case *clusterpb.OperationMetadata:
			m = proto.Clone(m).(*clusterpb.OperationMetadata)
			m.ApiVersion = "v1beta1"
			return m
		}
		return md
	})
}

// v1beta1Typed renders op with v1beta1's types when a v1beta1 call
// started it, so GetOperation, ListOperations and WaitOperation answer
// as Google's do over gRPC, which names no API version.
func v1beta1Typed(op *longrunningpb.Operation, md any) *longrunningpb.Operation {
	switch m := md.(type) {
	case *redispb.OperationMetadata:
		if m.GetApiVersion() == "v1beta1" {
			return V1Beta1InstanceOperation(op)
		}
	case *clusterpb.OperationMetadata:
		if m.GetApiVersion() == "v1beta1" {
			return V1Beta1Operation(op)
		}
	case *memorystorepb.OperationMetadata:
		if m.GetApiVersion() == "v1beta" { // #2467
			return MemorystoreV1BetaOperation(op)
		}
	}
	return op
}

// V1Beta1InstanceOperation is op with its metadata and response naming
// v1beta1's types (google.cloud.common.OperationMetadata, and
// google.cloud.redis.v1beta1's Instance), a copy when it names v1's.
func V1Beta1InstanceOperation(op *longrunningpb.Operation) *longrunningpb.Operation {
	if op == nil {
		return nil
	}
	out := proto.Clone(op).(*longrunningpb.Operation)
	fix := func(a *anypb.Any) {
		if a == nil {
			return
		}
		if a.TypeUrl == "type.googleapis.com/"+redisV1Package+".OperationMetadata" {
			a.TypeUrl = "type.googleapis.com/" + commonMetadataType
			return
		}
		a.TypeUrl = strings.Replace(a.TypeUrl, "/"+redisV1Package+".", "/"+RedisV1Beta1Package+".", 1)
	}
	fix(out.GetMetadata())
	fix(out.GetResponse())
	return out
}

func (s *InstanceV1Beta1Server) ListInstances(ctx context.Context, req *redisbetapb.ListInstancesRequest) (*redisbetapb.ListInstancesResponse, error) {
	in, err := rewire(req, &redispb.ListInstancesRequest{})
	if err != nil {
		return nil, err
	}
	resp, err := s.api.ListInstances(ctx, in)
	if err != nil {
		return nil, err
	}
	return answer(resp, &redisbetapb.ListInstancesResponse{})
}

func (s *InstanceV1Beta1Server) GetInstance(ctx context.Context, req *redisbetapb.GetInstanceRequest) (*redisbetapb.Instance, error) {
	in, err := rewire(req, &redispb.GetInstanceRequest{})
	if err != nil {
		return nil, err
	}
	resp, err := s.api.GetInstance(ctx, in)
	if err != nil {
		return nil, err
	}
	return answer(resp, &redisbetapb.Instance{})
}

func (s *InstanceV1Beta1Server) GetInstanceAuthString(ctx context.Context, req *redisbetapb.GetInstanceAuthStringRequest) (*redisbetapb.InstanceAuthString, error) {
	in, err := rewire(req, &redispb.GetInstanceAuthStringRequest{})
	if err != nil {
		return nil, err
	}
	resp, err := s.api.GetInstanceAuthString(ctx, in)
	if err != nil {
		return nil, err
	}
	return answer(resp, &redisbetapb.InstanceAuthString{})
}

func (s *InstanceV1Beta1Server) CreateInstance(ctx context.Context, req *redisbetapb.CreateInstanceRequest) (*longrunningpb.Operation, error) {
	in, err := rewire(req, &redispb.CreateInstanceRequest{})
	if err != nil {
		return nil, err
	}
	return s.lro(s.api.CreateInstance(ctx, in))
}

func (s *InstanceV1Beta1Server) UpdateInstance(ctx context.Context, req *redisbetapb.UpdateInstanceRequest) (*longrunningpb.Operation, error) {
	in, err := rewire(req, &redispb.UpdateInstanceRequest{})
	if err != nil {
		return nil, err
	}
	return s.lro(s.api.UpdateInstance(ctx, in))
}

func (s *InstanceV1Beta1Server) UpgradeInstance(ctx context.Context, req *redisbetapb.UpgradeInstanceRequest) (*longrunningpb.Operation, error) {
	in, err := rewire(req, &redispb.UpgradeInstanceRequest{})
	if err != nil {
		return nil, err
	}
	return s.lro(s.api.UpgradeInstance(ctx, in))
}

func (s *InstanceV1Beta1Server) ImportInstance(ctx context.Context, req *redisbetapb.ImportInstanceRequest) (*longrunningpb.Operation, error) {
	in, err := rewire(req, &redispb.ImportInstanceRequest{})
	if err != nil {
		return nil, err
	}
	return s.lro(s.api.ImportInstance(ctx, in))
}

func (s *InstanceV1Beta1Server) ExportInstance(ctx context.Context, req *redisbetapb.ExportInstanceRequest) (*longrunningpb.Operation, error) {
	in, err := rewire(req, &redispb.ExportInstanceRequest{})
	if err != nil {
		return nil, err
	}
	return s.lro(s.api.ExportInstance(ctx, in))
}

func (s *InstanceV1Beta1Server) FailoverInstance(ctx context.Context, req *redisbetapb.FailoverInstanceRequest) (*longrunningpb.Operation, error) {
	in, err := rewire(req, &redispb.FailoverInstanceRequest{})
	if err != nil {
		return nil, err
	}
	return s.lro(s.api.FailoverInstance(ctx, in))
}

func (s *InstanceV1Beta1Server) DeleteInstance(ctx context.Context, req *redisbetapb.DeleteInstanceRequest) (*longrunningpb.Operation, error) {
	in, err := rewire(req, &redispb.DeleteInstanceRequest{})
	if err != nil {
		return nil, err
	}
	return s.lro(s.api.DeleteInstance(ctx, in))
}

func (s *InstanceV1Beta1Server) RescheduleMaintenance(ctx context.Context, req *redisbetapb.RescheduleMaintenanceRequest) (*longrunningpb.Operation, error) {
	in, err := rewire(req, &redispb.RescheduleMaintenanceRequest{})
	if err != nil {
		return nil, err
	}
	return s.lro(s.api.RescheduleMaintenance(ctx, in))
}
