package vertexai

// The Tensorboard, Feature Store and RAG Engine services' registration
// (#2402): over gRPC, and over REST through apTranscoder, in v1 and, as the
// Python SDK's preview modules and gcloud's beta track call them, v1beta1,
// which serves what v1 serves (bridgeBeta).

import (
	"context"
	"net/http"
	"strings"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// registerAgentPlatform registers the services on srv (a *grpc.Server or
// the REST transcoder), each in v1 and v1beta1.
func (s *Server) registerAgentPlatform(srv grpc.ServiceRegistrar) {
	for _, r := range []struct {
		desc *grpc.ServiceDesc
		impl any
	}{
		{&aiplatformpb.TensorboardService_ServiceDesc, &tensorboardService{s: s}},
		{&aiplatformpb.FeatureRegistryService_ServiceDesc, &featureRegistryService{s: s}},
		{&aiplatformpb.FeatureOnlineStoreAdminService_ServiceDesc, &featureOnlineAdminService{s: s}},
		{&aiplatformpb.FeatureOnlineStoreService_ServiceDesc, &featureOnlineService{s: s}},
		{&aiplatformpb.VertexRagDataService_ServiceDesc, &ragDataService{s: s}},
		{&aiplatformpb.VertexRagService_ServiceDesc, &ragService{s: s}},
	} {
		srv.RegisterService(r.desc, r.impl)
		bridgeBeta(srv, r.desc, r.impl)
	}
}

// bridgeBeta registers v1beta1's twin of the v1 service desc, each unary
// method converting its request to v1 through the JSON mapping (toV1:
// a v1beta1-only field is refused by name), calling v1's handler and
// converting the answer back. Streaming methods are left out.
func bridgeBeta(srv grpc.ServiceRegistrar, desc *grpc.ServiceDesc, impl any) {
	betaName := strings.Replace(desc.ServiceName, ".v1.", ".v1beta1.", 1)
	bd, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(betaName))
	if err != nil {
		return
	}
	bsd := bd.(protoreflect.ServiceDescriptor)
	// Any implementation serves it: the handlers call v1's.
	out := &grpc.ServiceDesc{ServiceName: betaName, HandlerType: (*any)(nil), Metadata: bsd.ParentFile().Path()}
	for _, m := range desc.Methods {
		bm := bsd.Methods().ByName(protoreflect.Name(m.MethodName))
		if bm == nil {
			continue
		}
		in, err := protoregistry.GlobalTypes.FindMessageByName(bm.Input().FullName())
		if err != nil {
			continue
		}
		res, err := protoregistry.GlobalTypes.FindMessageByName(bm.Output().FullName())
		if err != nil {
			continue
		}
		h := m.Handler
		out.Methods = append(out.Methods, grpc.MethodDesc{MethodName: m.MethodName,
			Handler: func(srv any, ctx context.Context, dec func(any) error, ic grpc.UnaryServerInterceptor) (any, error) {
				breq := in.New().Interface()
				if err := dec(breq); err != nil {
					return nil, err
				}
				v, err := h(srv, ctx, func(v any) error { return toV1(breq, v.(proto.Message)) }, ic)
				if err != nil {
					return nil, err
				}
				vm, ok := v.(proto.Message)
				if !ok || vm.ProtoReflect().Descriptor().FullName() == res.Descriptor().FullName() {
					return v, nil
				}
				bresp := res.New().Interface()
				if err := fromV1(vm, bresp); err != nil {
					return nil, grpcError(err)
				}
				return bresp, nil
			}})
	}
	srv.RegisterService(out, impl)
}

// agentPlatformREST is the transcoder of the services above and their
// operations, as gcloud (v1, v1beta1) and the Python SDK (/ui) poll them.
func (s *Server) agentPlatformREST() *rest.Transcoder {
	s.apRESTOnce.Do(func() {
		t := &rest.Transcoder{Packages: []string{"google.cloud.aiplatform.v1", "google.cloud.aiplatform.v1beta1"}, SnakeCaseMasks: true}
		for _, v := range []string{"v1", "v1beta1", "ui"} {
			for _, depth := range []string{"*", "*/*", "*/*/*/*", "*/*/*/*/*/*", "*/*/*/*/*/*/*/*"} {
				t.Mixins = append(t.Mixins, opRule("/"+v+"/{name=projects/*/locations/*/"+depth+"/operations/*}"))
			}
		}
		s.registerAgentPlatform(t)
		longrunningpb.RegisterOperationsServer(t, &operations{s: s})
		s.agentPlatform()
		s.apTranscoder = t
	})
	return s.apTranscoder
}

// apCollections are the top-level collections the services above own.
var apCollections = map[string]bool{"tensorboards": true, "featureGroups": true, "featureOnlineStores": true,
	"ragCorpora": true, "ragEngineConfig": true}

// apLocationVerbs are the location-level custom methods they own.
var apLocationVerbs = map[string]bool{"retrieveContexts": true, "augmentPrompt": true, "corroborateContent": true}

// apPath reports whether p is one of the services' REST paths.
func apPath(method, p string) bool {
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if len(parts) < 4 || parts[1] != "projects" || parts[3] != "locations" {
		return false
	}
	switch parts[0] {
	case "v1", "v1beta1":
	case "ui":
		if method != http.MethodGet || !strings.Contains(p, "/operations/") {
			return false
		}
	default:
		return false
	}
	if len(parts) == 5 {
		_, verb, ok := strings.Cut(parts[4], ":")
		return ok && apLocationVerbs[verb]
	}
	if len(parts) < 6 {
		return false
	}
	coll, _, _ := strings.Cut(parts[5], ":")
	return apCollections[coll]
}

var (
	_ aiplatformpb.TensorboardServiceServer             = (*tensorboardService)(nil)
	_ aiplatformpb.FeatureRegistryServiceServer         = (*featureRegistryService)(nil)
	_ aiplatformpb.FeatureOnlineStoreAdminServiceServer = (*featureOnlineAdminService)(nil)
	_ aiplatformpb.FeatureOnlineStoreServiceServer      = (*featureOnlineService)(nil)
	_ aiplatformpb.VertexRagDataServiceServer           = (*ragDataService)(nil)
	_ aiplatformpb.VertexRagServiceServer               = (*ragService)(nil)
)
