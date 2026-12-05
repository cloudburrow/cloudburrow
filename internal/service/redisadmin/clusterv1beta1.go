package redisadmin

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
)

// The Redis Cluster v1beta1 API (#2414), redis.googleapis.com/v1beta1's
// projects.locations.clusters, backupCollections, aclPolicies and the
// rest, which `gcloud beta redis clusters` calls. Google's
// google/cloud/redis/cluster/v1beta1/cloud_redis_cluster.proto is the v1
// proto with its package renamed: the same 30 methods, messages, field
// numbers and google.api.http bindings under /v1beta1/ (googleapis master,
// read 2026-12-03; its discovery documents' schemas match too), and no Go
// package of it is published (cloud.google.com/go/redis v1.29.0 has
// cluster/apiv1 only). So it is served as v1 is, by the same
// ClusterServer and over the same clusters: its descriptor is v1's,
// renamed, registered for the JSON transcoder, the IAM matcher and gRPC
// reflection, and its gRPC service is v1's handlers under the v1beta1
// name, whose messages are wire-identical. Its operations name v1beta1's
// types (google.cloud.redis.cluster.v1beta1.OperationMetadata), as an
// operation of that API does.

const (
	// ClusterV1Beta1Package is the v1beta1 proto package.
	ClusterV1Beta1Package = "google.cloud.redis.cluster.v1beta1"
	// ClusterV1Beta1Service is its service's full name.
	ClusterV1Beta1Service = ClusterV1Beta1Package + ".CloudRedisCluster"

	clusterV1Package   = "google.cloud.redis.cluster.v1"
	clusterV1Beta1File = "google/cloud/redis/cluster/v1beta1/cloud_redis_cluster.proto"
)

func init() {
	if err := registerClusterV1Beta1(); err != nil {
		panic(err)
	}
}

// registerClusterV1Beta1 registers the v1beta1 file descriptor and its
// message types, unless something registered them already.
func registerClusterV1Beta1() error {
	if _, err := protoregistry.GlobalFiles.FindFileByPath(clusterV1Beta1File); err == nil {
		return nil
	}
	fdp := ClusterV1Beta1FileProto()
	fd, err := protodesc.NewFile(fdp, protoregistry.GlobalFiles)
	if err != nil {
		return fmt.Errorf("redisadmin: the v1beta1 cluster descriptor: %w", err)
	}
	if err := protoregistry.GlobalFiles.RegisterFile(fd); err != nil {
		return fmt.Errorf("redisadmin: register the v1beta1 cluster descriptor: %w", err)
	}
	return registerTypes(fd.Messages())
}

// registerTypes registers every message, as dynamic types, so an Any of
// one (an operation's metadata) encodes to JSON.
func registerTypes(ms protoreflect.MessageDescriptors) error {
	for i := 0; i < ms.Len(); i++ {
		md := ms.Get(i)
		if md.IsMapEntry() {
			continue
		}
		if _, err := protoregistry.GlobalTypes.FindMessageByName(md.FullName()); err != nil {
			if err := protoregistry.GlobalTypes.RegisterMessage(dynamicpb.NewMessageType(md)); err != nil {
				return err
			}
		}
		if err := registerTypes(md.Messages()); err != nil {
			return err
		}
	}
	for i := 0; i < ms.Len(); i++ {
		if err := registerEnums(ms.Get(i).Enums()); err != nil {
			return err
		}
	}
	return nil
}

func registerEnums(es protoreflect.EnumDescriptors) error {
	for i := 0; i < es.Len(); i++ {
		if _, err := protoregistry.GlobalTypes.FindEnumByName(es.Get(i).FullName()); err != nil {
			if err := protoregistry.GlobalTypes.RegisterEnum(dynamicpb.NewEnumType(es.Get(i))); err != nil {
				return err
			}
		}
	}
	return nil
}

// ClusterV1Beta1FileProto is v1's file descriptor renamed to v1beta1: its
// name, package, type references, HTTP paths and operation types.
func ClusterV1Beta1FileProto() *descriptorpb.FileDescriptorProto {
	fdp := protodesc.ToFileDescriptorProto(clusterpb.File_google_cloud_redis_cluster_v1_cloud_redis_cluster_proto)
	fdp.Name = proto.String(clusterV1Beta1File)
	fdp.Package = proto.String(ClusterV1Beta1Package)
	if o := fdp.GetOptions(); o != nil {
		o.GoPackage = proto.String("cloud.google.com/go/redis/cluster/apiv1beta1/clusterpb;clusterpb")
		if o.JavaPackage != nil {
			o.JavaPackage = proto.String(strings.Replace(o.GetJavaPackage(), ".v1", ".v1beta1", 1))
		}
		if o.CsharpNamespace != nil {
			o.CsharpNamespace = proto.String(strings.Replace(o.GetCsharpNamespace(), ".V1", ".V1Beta1", 1))
		}
		if o.PhpNamespace != nil {
			o.PhpNamespace = proto.String(strings.Replace(o.GetPhpNamespace(), `\V1`, `\V1beta1`, 1))
		}
		if o.RubyPackage != nil {
			o.RubyPackage = proto.String(strings.Replace(o.GetRubyPackage(), "::V1", "::V1beta1", 1))
		}
	}
	for _, m := range fdp.MessageType {
		renameMessage(m)
	}
	for _, s := range fdp.Service {
		for _, m := range s.Method {
			m.InputType = proto.String(v1beta1Type(m.GetInputType()))
			m.OutputType = proto.String(v1beta1Type(m.GetOutputType()))
			renameMethodOptions(m)
		}
	}
	return fdp
}

// v1beta1Type is a type reference renamed, when it is v1's.
func v1beta1Type(t string) string {
	if strings.HasPrefix(t, "."+clusterV1Package+".") {
		return "." + ClusterV1Beta1Package + "." + strings.TrimPrefix(t, "."+clusterV1Package+".")
	}
	if strings.HasPrefix(t, clusterV1Package+".") {
		return ClusterV1Beta1Package + "." + strings.TrimPrefix(t, clusterV1Package+".")
	}
	return t
}

func renameMessage(m *descriptorpb.DescriptorProto) {
	for _, f := range m.Field {
		if f.TypeName != nil {
			f.TypeName = proto.String(v1beta1Type(f.GetTypeName()))
		}
	}
	for _, n := range m.NestedType {
		renameMessage(n)
	}
}

// renameMethodOptions moves a method's HTTP bindings under /v1beta1/ and
// names v1beta1's types in its long-running operation info.
func renameMethodOptions(m *descriptorpb.MethodDescriptorProto) {
	if m.Options == nil {
		return
	}
	opts := proto.Clone(m.Options).(*descriptorpb.MethodOptions)
	if rule, ok := proto.GetExtension(opts, annotations.E_Http).(*annotations.HttpRule); ok && rule != nil {
		rule = proto.Clone(rule).(*annotations.HttpRule)
		renameRule(rule)
		for _, b := range rule.GetAdditionalBindings() {
			renameRule(b)
		}
		proto.SetExtension(opts, annotations.E_Http, rule)
	}
	if info, ok := proto.GetExtension(opts, longrunningpb.E_OperationInfo).(*longrunningpb.OperationInfo); ok && info != nil {
		info = proto.Clone(info).(*longrunningpb.OperationInfo)
		info.ResponseType = v1beta1Type(info.GetResponseType())
		info.MetadataType = v1beta1Type(info.GetMetadataType())
		proto.SetExtension(opts, longrunningpb.E_OperationInfo, info)
	}
	m.Options = opts
}

func renameRule(r *annotations.HttpRule) {
	if r.Selector != "" {
		r.Selector = v1beta1Type(r.Selector)
	}
	fix := func(p string) string { return "/v1beta1/" + strings.TrimPrefix(p, "/v1/") }
	switch p := r.GetPattern().(type) {
	case *annotations.HttpRule_Get:
		p.Get = fix(p.Get)
	case *annotations.HttpRule_Post:
		p.Post = fix(p.Post)
	case *annotations.HttpRule_Patch:
		p.Patch = fix(p.Patch)
	case *annotations.HttpRule_Delete:
		p.Delete = fix(p.Delete)
	case *annotations.HttpRule_Put:
		p.Put = fix(p.Put)
	}
}

// RegisterV1Beta1 adds the v1beta1 service, v1's handlers under its name,
// to a gRPC server or to the JSON transcoder. An interceptor sees the
// v1beta1 method's name, and a returned operation names v1beta1's types.
func (s *ClusterServer) RegisterV1Beta1(g grpc.ServiceRegistrar) {
	v1 := clusterpb.CloudRedisCluster_ServiceDesc
	d := grpc.ServiceDesc{ServiceName: ClusterV1Beta1Service, HandlerType: v1.HandlerType,
		Streams: v1.Streams, Metadata: clusterV1Beta1File}
	for _, m := range v1.Methods {
		d.Methods = append(d.Methods, grpc.MethodDesc{MethodName: m.MethodName, Handler: v1beta1Handler(m)})
	}
	g.RegisterService(&d, s)
}

func v1beta1Handler(m grpc.MethodDesc) grpc.MethodHandler {
	full := "/" + ClusterV1Beta1Service + "/" + m.MethodName
	return func(srv any, ctx context.Context, dec func(any) error, ic grpc.UnaryServerInterceptor) (any, error) {
		var wrapped grpc.UnaryServerInterceptor
		if ic != nil {
			wrapped = func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
				i := *info
				i.FullMethod = full
				return ic(ctx, req, &i, h)
			}
		}
		resp, err := m.Handler(srv, ctx, dec, wrapped)
		if op, ok := resp.(*longrunningpb.Operation); ok && err == nil {
			// Recorded as v1beta1's (#2433), so the Operations service
			// renders it with v1beta1's types over gRPC too.
			srv.(*ClusterServer).api.markV1Beta1(op.GetName())
			return V1Beta1Operation(op), nil
		}
		return resp, err
	}
}

// V1Beta1Operation is op with its metadata and response naming v1beta1's
// types, a copy when it names v1's.
func V1Beta1Operation(op *longrunningpb.Operation) *longrunningpb.Operation {
	if op == nil {
		return nil
	}
	out := proto.Clone(op).(*longrunningpb.Operation)
	fix := func(a *anypb.Any) {
		if a != nil {
			a.TypeUrl = strings.Replace(a.TypeUrl, "/"+clusterV1Package+".", "/"+ClusterV1Beta1Package+".", 1)
		}
	}
	fix(out.GetMetadata())
	fix(out.GetResponse())
	return out
}

// v1beta1JSON makes the JSON API's /v1beta1/ answers name v1beta1's
// types: the operations the shared Operations mixin returns, whose
// method cannot tell the two APIs apart over gRPC, are told apart here by
// the path.
func v1beta1JSON(next http.Handler) http.Handler {
	from := []byte(`"type.googleapis.com/` + clusterV1Package + `.`)
	to := []byte(`"type.googleapis.com/` + ClusterV1Beta1Package + `.`)
	// The instances API's (#2433): v1beta1 has no OperationMetadata of
	// its own, but google.cloud.common's.
	instMD := []byte(`"type.googleapis.com/` + redisV1Package + `.OperationMetadata"`)
	commonMD := []byte(`"type.googleapis.com/` + commonMetadataType + `"`)
	instFrom := []byte(`"type.googleapis.com/` + redisV1Package + `.`)
	instTo := []byte(`"type.googleapis.com/` + RedisV1Beta1Package + `.`)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1beta1/") {
			next.ServeHTTP(w, r)
			return
		}
		rec := &bufferedResponse{header: http.Header{}, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		for k, vs := range rec.header {
			w.Header()[k] = vs
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(rec.code)
		body := bytes.ReplaceAll(rec.body.Bytes(), from, to)
		body = bytes.ReplaceAll(body, instMD, commonMD)
		_, _ = w.Write(bytes.ReplaceAll(body, instFrom, instTo))
	})
}
