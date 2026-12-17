package datalineage

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"

	lpb "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"
	cmpb "cloud.google.com/go/datacatalog/lineage/configmanagement/apiv1/configmanagementpb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/sysparams"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// Register serves the Lineage service, the Config Management service and
// the Operations mixin datalineage_v1.yaml binds on g, a gRPC server or the
// JSON transcoder.
func (s *Server) Register(g grpc.ServiceRegistrar) {
	lpb.RegisterLineageServer(g, s)
	cmpb.RegisterConfigManagementServiceServer(g, s.ConfigManagement())
	longrunningpb.RegisterOperationsServer(g, &operations{s: s})
}

// ConfigManagement is the Config Management service over s's records.
func (s *Server) ConfigManagement() cmpb.ConfigManagementServiceServer {
	return &configManagement{s: s}
}

// ---- google.longrunning.Operations ----

// operations serves the deletions' operations, each done when returned.
type operations struct {
	longrunningpb.UnimplementedOperationsServer
	s *Server
}

var opRE = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/operations/[^/]+$`)

func (o *operations) GetOperation(_ context.Context, req *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	name, err := o.s.checkName(opRE, "operation", req.GetName())
	if err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	op, ok := o.s.ops[name]
	if !ok {
		return nil, apierror.NotFound("operation %s not found", req.GetName())
	}
	return clone(op), nil
}

func (o *operations) WaitOperation(ctx context.Context, req *longrunningpb.WaitOperationRequest) (*longrunningpb.Operation, error) {
	return o.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: req.GetName()})
}

func (o *operations) ListOperations(_ context.Context, req *longrunningpb.ListOperationsRequest) (*longrunningpb.ListOperationsResponse, error) {
	parent, _, err := o.s.checkParent("name", req.GetName())
	if err != nil {
		return nil, err
	}
	if req.GetFilter() != "" {
		return nil, apierror.Unimplemented("ListOperations filter is not implemented")
	}
	size, err := clampList(req.GetPageSize(), defaultListSize, maxListSize)
	if err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	var keys []string
	for k := range o.s.ops {
		if strings.HasPrefix(k, parent+"/operations/") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	page, next, err := pageOf("operations:"+parent, keys, req.GetPageToken(), size)
	if err != nil {
		return nil, err
	}
	out := &longrunningpb.ListOperationsResponse{NextPageToken: next}
	for _, k := range page {
		out.Operations = append(out.Operations, clone(o.s.ops[k]))
	}
	return out, nil
}

func (o *operations) DeleteOperation(_ context.Context, req *longrunningpb.DeleteOperationRequest) (*emptypb.Empty, error) {
	name, err := o.s.checkName(opRE, "operation", req.GetName())
	if err != nil {
		return nil, err
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	if _, ok := o.s.ops[name]; !ok {
		return nil, apierror.NotFound("operation %s not found", req.GetName())
	}
	delete(o.s.ops, name)
	if err := o.s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return &emptypb.Empty{}, nil
}

// CancelOperation of a done operation does nothing, as AIP-151 has it.
func (o *operations) CancelOperation(ctx context.Context, req *longrunningpb.CancelOperationRequest) (*emptypb.Empty, error) {
	if _, err := o.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: req.GetName()}); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// ---- JSON API ----

// mixins are datalineage_v1.yaml's Operations bindings.
var mixins = []*annotations.HttpRule{
	{Selector: "google.longrunning.Operations.CancelOperation",
		Pattern: &annotations.HttpRule_Post{Post: "/v1/{name=projects/*/locations/*/operations/*}:cancel"}, Body: "*"},
	{Selector: "google.longrunning.Operations.DeleteOperation",
		Pattern: &annotations.HttpRule_Delete{Delete: "/v1/{name=projects/*/locations/*/operations/*}"}},
	{Selector: "google.longrunning.Operations.GetOperation",
		Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}},
	{Selector: "google.longrunning.Operations.ListOperations",
		Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}/operations"}},
}

// Transcoder is the JSON API's configuration, with nothing registered.
func Transcoder() *rest.Transcoder {
	return &rest.Transcoder{Packages: []string{"google.cloud.datacatalog.lineage.v1", "google.cloud.datacatalog.lineage.configmanagement.v1"},
		Mixins: mixins}
}

var streamPathRE = regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/:]+):searchLineageStreaming$`)

// NewRESTHandler is the JSON API over s: the transcoded methods, and
// SearchLineageStreaming, a server stream, written as the JSON array of its
// messages that the REST client reads.
func NewRESTHandler(s *Server) http.Handler {
	t := Transcoder()
	s.Register(t)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := streamPathRE.FindStringSubmatch(r.URL.Path); m != nil && r.Method == http.MethodPost {
			s.serveSearchLineageStreaming(w, r, m[1])
			return
		}
		t.ServeHTTP(w, r)
	})
}

func (s *Server) serveSearchLineageStreaming(w http.ResponseWriter, r *http.Request, parent string) {
	sys, err := sysparams.FromRequest(r)
	sysparams.MarkHandled(r)
	if err != nil {
		sys.WriteError(w, err)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, rest.MaxRequestBytes+1))
	if err != nil {
		sys.WriteError(w, apierror.InvalidArgument("read the request: %v", err))
		return
	}
	req := &lpb.SearchLineageStreamingRequest{}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := protojson.Unmarshal(body, req); err != nil {
			sys.WriteError(w, apierror.InvalidArgument("Invalid JSON payload received. %v", err))
			return
		}
	}
	req.Parent = parent
	if err := sys.Fields.Validate((&lpb.SearchLineageStreamingResponse{}).ProtoReflect().Descriptor()); err != nil {
		sys.WriteError(w, err)
		return
	}
	q, err := s.checkLineageSearch(req, strings.Join(maskPaths(sys.Fields, ""), ","))
	if err != nil {
		sys.WriteError(w, err)
		return
	}
	levels := s.searchLineage(q)
	if len(levels) == 0 {
		levels = [][]*lpb.LineageLink{nil}
	}
	mo := protojson.MarshalOptions{UseEnumNumbers: sys.EnumInt}
	var out bytes.Buffer
	out.WriteByte('[')
	for i, level := range levels {
		msg := &lpb.SearchLineageStreamingResponse{Links: level}
		sys.Fields.PruneProto(msg.ProtoReflect())
		b, err := mo.Marshal(msg)
		if err != nil {
			sys.WriteError(w, apierror.Internal(err, "encode the response"))
			return
		}
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(b)
	}
	out.WriteByte(']')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out.Bytes())
}

// maskPaths are a partial-response mask's selections as dotted paths.
func maskPaths(m sysparams.Mask, prefix string) []string {
	var out []string
	for k, sub := range m {
		if sub == nil {
			out = append(out, prefix+k)
			continue
		}
		out = append(out, maskPaths(sub, prefix+k+".")...)
	}
	sort.Strings(out)
	return out
}
