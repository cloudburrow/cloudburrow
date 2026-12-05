package redisadmin

import (
	"net/http"

	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// The JSON API shares the gRPC port, as redis.googleapis.com serves both:
// the google.api.http bindings of google.cloud.redis.v1 and, for Redis
// Cluster (#1519), google.cloud.redis.cluster.v1, read from the
// generated descriptors, transcoded to the same Server gRPC calls. A bound
// method the server does not implement answers 501 UNIMPLEMENTED.

// mixins are the Operations bindings redis_v1.yaml adds, which no redispb
// descriptor carries, and the Locations mixin (#1386); redisMixins adds
// them under /v1beta1/ too, as redis_v1beta1.yaml binds them (#2414).
var mixins = []*annotations.HttpRule{
	{Selector: "google.cloud.location.Locations.GetLocation",
		Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}"}},
	{Selector: "google.cloud.location.Locations.ListLocations",
		Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*}/locations"}},
	{Selector: "google.longrunning.Operations.CancelOperation",
		Pattern: &annotations.HttpRule_Post{Post: "/v1/{name=projects/*/locations/*/operations/*}:cancel"}},
	{Selector: "google.longrunning.Operations.DeleteOperation",
		Pattern: &annotations.HttpRule_Delete{Delete: "/v1/{name=projects/*/locations/*/operations/*}"}},
	{Selector: "google.longrunning.Operations.GetOperation",
		Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}},
	{Selector: "google.longrunning.Operations.ListOperations",
		Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}/operations"}},
}

// redisMixins are mixins, then each again under /v1beta1/.
func redisMixins() []*annotations.HttpRule {
	out := append([]*annotations.HttpRule(nil), mixins...)
	for _, m := range mixins {
		b := proto.Clone(m).(*annotations.HttpRule)
		renameRule(b)
		out = append(out, b)
	}
	return out
}

// Transcoder returns the JSON API's configuration, with nothing
// registered: google.cloud.redis.v1 and v1beta1 (#2433), and Redis
// Cluster's v1 and v1beta1 (#2414).
func Transcoder() *rest.Transcoder {
	return &rest.Transcoder{Packages: []string{"google.cloud.redis.v1", RedisV1Beta1Package, "google.cloud.redis.cluster.v1", ClusterV1Beta1Package},
		Mixins: redisMixins(), SnakeCaseMasks: true}
}

// NewRESTHandler returns the JSON API for what register adds, its
// /v1beta1/ answers naming v1beta1's types.
func NewRESTHandler(register func(grpc.ServiceRegistrar)) http.Handler {
	t := Transcoder()
	register(t)
	return v1beta1JSON(t)
}

// NewMemorystoreRESTHandler returns the JSON API of
// google.cloud.memorystore.v1 (#1519) for what register adds, with the
// Operations and Locations mixins, its paths under MemorystoreRESTPrefix:
// memorystore.googleapis.com's paths are the same as redis.googleapis.com's.
// google.cloud.memorystore.v1beta (#2467) is served beside it, under
// /v1beta/, when register adds it (MemorystoreServer.RegisterV1Beta).
func NewMemorystoreRESTHandler(register func(grpc.ServiceRegistrar)) http.Handler {
	t := &rest.Transcoder{Packages: []string{memorystoreV1Package, MemorystoreV1BetaPackage}, Mixins: memorystoreMixins(), SnakeCaseMasks: true}
	register(t)
	return http.StripPrefix(MemorystoreRESTPrefix, memorystoreV1BetaJSON(t))
}
