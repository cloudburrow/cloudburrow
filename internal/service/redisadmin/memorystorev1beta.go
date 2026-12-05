package redisadmin

import (
	"bytes"
	"context"
	"net/http"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	memorystorebetapb "cloud.google.com/go/memorystore/apiv1beta/memorystorepb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// Memorystore for Valkey's v1beta API (#2467), memorystore.googleapis.com/
// v1beta, which `gcloud beta memorystore` calls. Google publishes its Go
// package (cloud.google.com/go/memorystore/apiv1beta/memorystorepb, v1.7.0
// here), whose google.cloud.memorystore.v1beta.Memorystore has v1's 32
// methods, and whose messages are v1's: the same names, field numbers and
// enum values (the generated code differs only in the package's name), and
// the same google.api.http bindings under /v1beta/. Its Instance has the
// maintenance-version fields too (maintenance_version, effective_ and
// available_maintenance_versions, simulate_maintenance_event). So it is
// served as v1 is, by the same MemorystoreServer over the same instances:
// its gRPC service is v1's handlers under the v1beta name, the messages
// being wire-identical, and its JSON API is the transcoder's reading of the
// published v1beta descriptor, decoded into v1's messages, whose JSON names
// are the same. An operation a v1beta call starts records api_version
// v1beta and names v1beta's types (google.cloud.memorystore.v1beta.
// OperationMetadata and Instance), over gRPC and JSON, as Google's does.

const (
	// MemorystoreV1BetaPackage is the v1beta proto package.
	MemorystoreV1BetaPackage = "google.cloud.memorystore.v1beta"
	// MemorystoreV1BetaService is its service's full name.
	MemorystoreV1BetaService = MemorystoreV1BetaPackage + ".Memorystore"

	memorystoreV1Package = "google.cloud.memorystore.v1"
)

// RegisterV1Beta adds the v1beta service, v1's handlers under its name, to
// a gRPC server or to the JSON transcoder. An interceptor sees the v1beta
// method's name, and a returned operation names v1beta's types.
func (s *MemorystoreServer) RegisterV1Beta(g grpc.ServiceRegistrar) {
	v1 := memorystorepb.Memorystore_ServiceDesc
	beta := memorystorebetapb.Memorystore_ServiceDesc
	d := grpc.ServiceDesc{ServiceName: beta.ServiceName, HandlerType: v1.HandlerType, Streams: v1.Streams, Metadata: beta.Metadata}
	for _, m := range v1.Methods {
		d.Methods = append(d.Methods, grpc.MethodDesc{MethodName: m.MethodName, Handler: memorystoreV1BetaHandler(m)})
	}
	g.RegisterService(&d, s)
}

func memorystoreV1BetaHandler(m grpc.MethodDesc) grpc.MethodHandler {
	full := "/" + MemorystoreV1BetaService + "/" + m.MethodName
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
			// Recorded as v1beta's, so the Operations service renders it
			// with v1beta's types over gRPC too.
			api := srv.(*MemorystoreServer).api
			api.markMemorystoreV1Beta(op.GetName())
			if marked, err := api.operation(op.GetName()); err == nil {
				return marked, nil
			}
			return MemorystoreV1BetaOperation(op), nil
		}
		return resp, err
	}
}

// markMemorystoreV1Beta records that the operation name was started
// through the v1beta API: its metadata's api_version is v1beta.
func (s *Server) markMemorystoreV1Beta(name string) {
	ops := s.Operations()
	if ops == nil || name == "" {
		return
	}
	_ = ops.UpdateMetadata(name, func(md any) any {
		if m, ok := md.(*memorystorepb.OperationMetadata); ok {
			m = proto.Clone(m).(*memorystorepb.OperationMetadata)
			m.ApiVersion = "v1beta"
			return m
		}
		return md
	})
}

// MemorystoreV1BetaOperation is op with its metadata and response naming
// v1beta's types, a copy when it names v1's.
func MemorystoreV1BetaOperation(op *longrunningpb.Operation) *longrunningpb.Operation {
	if op == nil {
		return nil
	}
	out := proto.Clone(op).(*longrunningpb.Operation)
	fix := func(a *anypb.Any) {
		if a != nil {
			a.TypeUrl = strings.Replace(a.TypeUrl, "/"+memorystoreV1Package+".", "/"+MemorystoreV1BetaPackage+".", 1)
		}
	}
	fix(out.GetMetadata())
	fix(out.GetResponse())
	return out
}

// memorystoreMixins are mixins, then each again under /v1beta/, as
// memorystore_v1beta.yaml binds the Operations and Locations mixins.
func memorystoreMixins() []*annotations.HttpRule {
	out := append([]*annotations.HttpRule(nil), mixins...)
	for _, m := range mixins {
		b := proto.Clone(m).(*annotations.HttpRule)
		fix := func(p string) string { return "/v1beta/" + strings.TrimPrefix(p, "/v1/") }
		switch p := b.GetPattern().(type) {
		case *annotations.HttpRule_Get:
			p.Get = fix(p.Get)
		case *annotations.HttpRule_Post:
			p.Post = fix(p.Post)
		case *annotations.HttpRule_Delete:
			p.Delete = fix(p.Delete)
		}
		out = append(out, b)
	}
	return out
}

// memorystoreV1BetaJSON makes the JSON API's /v1beta/ answers name
// v1beta's types: the operations the shared Operations mixin returns,
// whose method cannot tell the two APIs apart, are told apart here by the
// path.
func memorystoreV1BetaJSON(next http.Handler) http.Handler {
	from := []byte(`"type.googleapis.com/` + memorystoreV1Package + `.`)
	to := []byte(`"type.googleapis.com/` + MemorystoreV1BetaPackage + `.`)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1beta/") {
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
		_, _ = w.Write(bytes.ReplaceAll(rec.body.Bytes(), from, to))
	})
}
