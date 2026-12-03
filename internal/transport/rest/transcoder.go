package rest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"

	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/sysparams"
)

// Transcoder serves gRPC methods as Google's JSON/HTTP API (#591), by the
// google.api.http bindings of their protos, so a service that implements a
// gRPC server has its REST surface without writing one.
//
// Its routes are every google.api.http binding of every service in Packages,
// read from the generated descriptors, then Mixins: the rules a service's
// yaml adds (Locations, IAMPolicy, Operations), which no descriptor of the
// package carries. A request matching a route whose service is registered
// with the Transcoder calls that implementation, the same method gRPC calls;
// a route whose service or method is not registered answers 501
// UNIMPLEMENTED; a path matching no route answers 404.
//
// It is a grpc.ServiceRegistrar: register a server with it as with a
// *grpc.Server, e.g. kmspb.RegisterKeyManagementServiceServer(t, impl), and
// mount it with grpctransport.Server.ServeHTTP to share the gRPC port (h2c).
// The call does not pass through the gRPC server's interceptors, only
// through Interceptor when one is set.
//
// The mapping follows google/api/http.proto: path variables set the request
// fields they name; body "*" is the whole request, body "<field>" that field;
// every other leaf field is a query parameter, named by its JSON or proto
// field path. The query policy is in query.go. Errors are the AIP-193
// envelope, {"error": {"code", "message", "status", "details"}}.
//
// Fields are read on first use, so set them before serving.
type Transcoder struct {
	// Packages are the proto packages whose bindings are served, e.g.
	// "google.cloud.kms.v1".
	Packages []string
	// Mixins are extra bindings, each naming its method in Selector, e.g.
	// "google.iam.v1.IAMPolicy.GetIamPolicy". A selector need not resolve:
	// a binding to a method that exists nowhere answers 501, which says the
	// API has the method where a 404 would say it has not.
	Mixins []*annotations.HttpRule
	// MaxBodyBytes bounds a request body; 0 is MaxRequestBytes.
	MaxBodyBytes int64
	// RefuseBodyConflicts names the methods, by selector, for which a field
	// the path binds that the body also sets to another value is
	// INVALID_ARGUMENT. For any other method the path's value wins. What
	// Google does is UNVERIFIED and may differ by method.
	// Docs re-read 2026-10-17, still unanswered: https://raw.githubusercontent.com/googleapis/googleapis/master/google/api/http.proto
	RefuseBodyConflicts []string
	// SnakeCaseMasks accepts a FieldMask query parameter of snake_case
	// (proto) paths too, such as updateMask=labels,memory_size_gb, which
	// gcloud redis sends and redis.googleapis.com accepts (#1302). Off, a
	// FieldMask parameter is lowerCamelCase paths only, its JSON form.
	SnakeCaseMasks bool
	// Overlay, when set, adds the fields the API's discovery document
	// publishes and its descriptors lack (#1788): request bodies and
	// responses are decoded and encoded through it.
	Overlay *Overlay
	// Interceptor, when set, wraps every call as a gRPC server's unary
	// interceptor does, with the method's full gRPC name in its info: a
	// check that reads the decoded request (IAM enforcement, #1989).
	Interceptor grpc.UnaryServerInterceptor
	// HTTPBody answers a method whose response is google.api.HttpBody
	// with the body's own content type and bytes, as google/api/httpbody.proto
	// says ("The response body ... is the data field"), not the message's
	// JSON form. Off, such a response is encoded as any other message.
	HTTPBody bool
	// EmptyDoubleStar lets a trailing "/**" of a path template match no
	// segment too, as google/api/http.proto defines "**" ("zero or more
	// path segments"): {name=a/*/mode/**} then matches a/x/mode. Off, "**"
	// is one segment or more.
	EmptyDoubleStar bool
	// BySpecificity tries a request's routes by their literal text, the
	// longest first, so a more specific binding wins over a "**" that would
	// also match (.../schemas/**  and .../schemas/types). Off, routes are
	// tried in Routes' order.
	BySpecificity bool

	once     sync.Once
	routes   []Route
	refuse   map[string]bool
	mu       sync.RWMutex
	services map[string]registered // by full service name
}

type registered struct {
	impl    any
	methods map[string]grpc.MethodDesc
}

// Route is one bound HTTP method and path.
type Route struct {
	// RPC is the method it transcodes to, with the short service name, e.g.
	// KeyManagementService/Encrypt or IAMPolicy/GetIamPolicy.
	RPC string
	// Service and MethodName are the full service name and the method, e.g.
	// google.cloud.kms.v1.KeyManagementService and Encrypt.
	Service, MethodName string
	Method              string // HTTP method
	Pattern             string // path template
	Body                string // "", "*" or a request field
	ResponseBody        string

	re   *regexp.Regexp
	vars []string // the field path each capture group sets
	// snakeMasks is Transcoder.SnakeCaseMasks.
	snakeMasks bool
	// overlay is Transcoder.Overlay, whose enums a query parameter's
	// value may name (#2257).
	overlay *Overlay
}

// String names a route for tests and errors.
func (r Route) String() string { return fmt.Sprintf("%s %s (%s)", r.Method, r.Pattern, r.RPC) }

// RegisterService makes impl serve desc's methods over JSON, as
// grpc.Server.RegisterService does over gRPC.
func (t *Transcoder) RegisterService(desc *grpc.ServiceDesc, impl any) {
	if impl != nil && desc.HandlerType != nil {
		ht := reflect.TypeOf(desc.HandlerType).Elem()
		if st := reflect.TypeOf(impl); !st.Implements(ht) {
			panic(fmt.Sprintf("rest: RegisterService: %v does not implement %v", st, ht))
		}
	}
	// Streams are left out: a streaming method has no JSON form here, so it
	// answers 501 as an unregistered one does.
	reg := registered{impl: impl, methods: map[string]grpc.MethodDesc{}}
	for _, m := range desc.Methods {
		reg.methods[m.MethodName] = m
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.services == nil {
		t.services = map[string]registered{}
	}
	if _, dup := t.services[desc.ServiceName]; dup {
		panic(fmt.Sprintf("rest: RegisterService: %s is already registered", desc.ServiceName))
	}
	t.services[desc.ServiceName] = reg
}

// Routes returns every route: the bindings of Packages, sorted by RPC and
// HTTP method, then Mixins in order. A request is served by the first route
// it matches.
func (t *Transcoder) Routes() []Route {
	t.init()
	return append([]Route(nil), t.routes...)
}

func (t *Transcoder) init() {
	t.once.Do(func() {
		t.refuse = map[string]bool{}
		for _, s := range t.RefuseBodyConflicts {
			t.refuse[s] = true
		}
		var out []Route
		for _, pkg := range t.Packages {
			protoregistry.GlobalFiles.RangeFilesByPackage(protoreflect.FullName(pkg), func(f protoreflect.FileDescriptor) bool {
				for i := 0; i < f.Services().Len(); i++ {
					sd := f.Services().Get(i)
					for j := 0; j < sd.Methods().Len(); j++ {
						md := sd.Methods().Get(j)
						rule, _ := proto.GetExtension(md.Options(), annotations.E_Http).(*annotations.HttpRule)
						if rule != nil {
							out = append(out, routesOf(string(sd.FullName()), string(md.Name()), rule)...)
						}
					}
				}
				return true
			})
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].RPC+out[i].Method < out[j].RPC+out[j].Method })
		for _, m := range t.Mixins {
			i := strings.LastIndexByte(m.GetSelector(), '.')
			if i <= 0 {
				panic(fmt.Sprintf("rest: mixin selector %q does not name a method", m.GetSelector()))
			}
			out = append(out, routesOf(m.GetSelector()[:i], m.GetSelector()[i+1:], m)...)
		}
		if t.BySpecificity {
			sort.SliceStable(out, func(i, j int) bool { return literalLen(out[i].Pattern) > literalLen(out[j].Pattern) })
		}
		for i := range out {
			out[i].re, out[i].vars = compileTemplateWith(out[i].Pattern, t.EmptyDoubleStar)
			out[i].snakeMasks = t.SnakeCaseMasks
			out[i].overlay = t.Overlay
		}
		t.routes = out
	})
}

// routesOf is a rule and its additional bindings, which take the rule's
// method but their own body.
func routesOf(service, method string, rule *annotations.HttpRule) []Route {
	short := service
	if i := strings.LastIndexByte(service, '.'); i >= 0 {
		short = service[i+1:]
	}
	var out []Route
	for _, r := range append([]*annotations.HttpRule{rule}, rule.GetAdditionalBindings()...) {
		if m, p := httpOf(r); m != "" {
			out = append(out, Route{RPC: short + "/" + method, Service: service, MethodName: method,
				Method: m, Pattern: p, Body: r.GetBody(), ResponseBody: r.GetResponseBody()})
		}
	}
	return out
}

func httpOf(r *annotations.HttpRule) (string, string) {
	switch p := r.GetPattern().(type) {
	case *annotations.HttpRule_Get:
		return http.MethodGet, p.Get
	case *annotations.HttpRule_Post:
		return http.MethodPost, p.Post
	case *annotations.HttpRule_Patch:
		return http.MethodPatch, p.Patch
	case *annotations.HttpRule_Delete:
		return http.MethodDelete, p.Delete
	case *annotations.HttpRule_Put:
		return http.MethodPut, p.Put
	}
	return "", ""
}

// compileTemplate compiles an HTTP rule path template, matched against the
// escaped path, with a capture group per variable. `*` is one segment and
// `**` one or more; neither crosses the `:verb` that ends a path, so a
// resource ID containing a colon does not match.
func compileTemplate(t string) (*regexp.Regexp, []string) {
	return compileTemplateWith(t, false)
}

// literalLen is the length of a path template's literal text: its
// segments other than "*" and "**", within variables too.
func literalLen(t string) int {
	n := 0
	for _, seg := range strings.FieldsFunc(t, func(r rune) bool { return r == '/' || r == '{' || r == '}' || r == '=' }) {
		if seg != "*" && seg != "**" {
			n += len(seg)
		}
	}
	return n
}

// compileTemplateWith is compileTemplate; emptyStar lets a "/**" match no
// segment (Transcoder.EmptyDoubleStar).
func compileTemplateWith(t string, emptyStar bool) (*regexp.Regexp, []string) {
	var b strings.Builder
	var vars []string
	segments := func(s string) {
		for k, seg := range strings.Split(s, "/") {
			if k > 0 && seg == "**" && emptyStar {
				b.WriteString("(?:/[^:]+)?")
				continue
			}
			if k > 0 {
				b.WriteString("/")
			}
			switch seg {
			case "*":
				b.WriteString("[^/:]+")
			case "**":
				b.WriteString("[^:]+")
			default:
				b.WriteString(regexp.QuoteMeta(seg))
			}
		}
	}
	b.WriteString("^")
	for i := 0; i < len(t); {
		if t[i] != '{' {
			j := strings.IndexByte(t[i:], '{')
			if j < 0 {
				j = len(t) - i
			}
			segments(t[i : i+j])
			i += j
			continue
		}
		end := strings.IndexByte(t[i:], '}')
		if end < 0 {
			panic(fmt.Sprintf("rest: path template %q has an unclosed variable", t))
		}
		end += i
		field, pattern, ok := strings.Cut(t[i+1:end], "=")
		if !ok {
			pattern = "*"
		}
		vars = append(vars, field)
		b.WriteString("(")
		segments(pattern)
		b.WriteString(")")
		i = end + 1
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String()), vars
}

func (t *Transcoder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t.init()
	path := r.URL.EscapedPath()
	for i := range t.routes {
		rt := &t.routes[i]
		if rt.Method != r.Method {
			continue
		}
		m := rt.re.FindStringSubmatch(path)
		if m == nil {
			continue
		}
		t.serve(w, r, rt, m[1:])
		return
	}
	// A resource ID with a colon, such as an Artifact Registry version
	// named by its digest (sha256:...), which gcloud sends unescaped
	// (#1449): with no route matched, the path is matched again with its
	// colons escaped, so `*` takes the ID whole.
	if esc := strings.ReplaceAll(path, ":", "%3A"); esc != path {
		for i := range t.routes {
			rt := &t.routes[i]
			if rt.Method != r.Method {
				continue
			}
			if m := rt.re.FindStringSubmatch(esc); m != nil {
				t.serve(w, r, rt, m[1:])
				return
			}
		}
	}
	// A collection's path with a trailing slash, which Google's front end
	// takes as the path without it: Google Cloud Pipeline Components'
	// Dataproc launchers create every batch with POST
	// .../locations/L/batches/?batchId=ID (dataproc_util.create_batch,
	// 2.23.0, read 2026-12-02), which works on Google Cloud (#2362).
	if trimmed := strings.TrimSuffix(path, "/"); trimmed != path && trimmed != "" {
		for i := range t.routes {
			rt := &t.routes[i]
			if rt.Method != r.Method {
				continue
			}
			if m := rt.re.FindStringSubmatch(trimmed); m != nil {
				t.serve(w, r, rt, m[1:])
				return
			}
		}
	}
	sysparams.MarkHandled(r)
	sysparams.WriteError(w, r, apierror.NotFound("no method is bound to %s %s", r.Method, r.URL.Path))
}

func (t *Transcoder) serve(w http.ResponseWriter, r *http.Request, rt *Route, captures []string) {
	// The system parameters are read first, so an error is written in the
	// format ($.xgafv) and wrapper (callback) they ask for; a malformed
	// one is reported again, in order, by decode.
	sys, _ := sysparams.FromRequest(r)
	sysparams.MarkHandled(r)
	fail := func(err error) { sys.WriteError(w, err) }
	if sys.Alt == "proto" {
		fail = func(err error) { writeProtoError(w, err) }
	}
	t.mu.RLock()
	svc, ok := t.services[rt.Service]
	t.mu.RUnlock()
	md, bound := svc.methods[rt.MethodName]
	switch {
	case !ok || !bound: // a streaming method is not in methods
		fail(apierror.Unimplemented("%s is not implemented over JSON", rt.RPC))
		return
	case rt.ResponseBody != "":
		fail(apierror.Unimplemented("%s: a response_body binding is not implemented over JSON", rt.RPC))
		return
	}
	var q query
	dec := func(in any) error {
		msg, ok := in.(proto.Message)
		if !ok {
			return apierror.Internal(nil, "%s: the request is not a proto message", rt.RPC)
		}
		var err error
		if q, err = t.decode(r, rt, captures, msg); err != nil {
			return err
		}
		// A mask naming a field the response has not is refused before
		// the method runs, as Google refuses it.
		if out := t.output(rt); out != nil {
			return q.sys.Fields.Validate(out)
		}
		return nil
	}
	// The request's credentials reach the method as a gRPC call's do, in
	// its incoming metadata.
	ctx := r.Context()
	if a := r.Header.Get("Authorization"); a != "" {
		ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", a))
	}
	resp, err := md.Handler(svc.impl, ctx, dec, t.Interceptor)
	if err != nil {
		fail(err)
		return
	}
	msg, ok := resp.(proto.Message)
	if !ok {
		fail(apierror.Internal(nil, "%s: the response is not a proto message", rt.RPC))
		return
	}
	if hb, ok := msg.(*httpbody.HttpBody); ok && t.HTTPBody {
		ct := hb.GetContentType()
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(hb.GetData())
		return
	}
	if q.sys.Alt == "proto" {
		// The binary message, pruned to the mask; the clone, since the
		// method may hold what it returned.
		c := proto.Clone(msg)
		q.sys.Fields.PruneProto(c.ProtoReflect())
		b, err := proto.Marshal(c)
		if err != nil {
			fail(apierror.Internal(err, "encode the response"))
			return
		}
		w.Header().Set("Content-Type", ContentTypeProto)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
		return
	}
	b, err := t.Overlay.MarshalOptions(q.marshal(), msg)
	if err != nil {
		fail(apierror.Internal(err, "encode the response"))
		return
	}
	b, ct := q.sys.Body(b, true)
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

// ContentTypeProto is the content type of an alt=proto answer.
const ContentTypeProto = "application/x-protobuf"

// writeProtoError writes err, under alt=proto, as the binary
// google.rpc.Status.
func writeProtoError(w http.ResponseWriter, err error) {
	e := apierror.From(err)
	b, merr := proto.Marshal(e.GRPCStatus().Proto())
	if merr != nil {
		apierror.WriteJSON(w, err)
		return
	}
	w.Header().Set("Content-Type", ContentTypeProto)
	w.WriteHeader(e.HTTPStatus())
	_, _ = w.Write(b)
}

// output is the descriptor of rt's response message, through the Overlay
// when it has the message (so a field it adds can be selected), nil when
// the method is not in the registry.
func (t *Transcoder) output(rt *Route) protoreflect.MessageDescriptor {
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(rt.Service + "." + rt.MethodName))
	if err != nil {
		return nil
	}
	m, ok := d.(protoreflect.MethodDescriptor)
	if !ok {
		return nil
	}
	out := m.Output()
	if t.Overlay != nil {
		if mt, err := t.Overlay.FindMessageByName(out.FullName()); err == nil {
			return mt.Descriptor()
		}
	}
	return out
}

// decode builds the request: the query, then the body, then the path.
func (t *Transcoder) decode(r *http.Request, rt *Route, captures []string, req proto.Message) (query, error) {
	root := req.ProtoReflect()
	q, err := parseQuery(r.URL.RawQuery, r.Header, root, rt)
	if err != nil {
		return q, err
	}
	switch rt.Body {
	case "":
	case "*":
		// The body replaces the message, so what the query set is kept
		// aside and fills what the body leaves unset (queryField).
		fromQuery := proto.Clone(req)
		if err := t.decodeBody(r, req); err != nil {
			return q, err
		}
		fillUnset(root, fromQuery.ProtoReflect())
	default:
		fd, parent, err := resolve(root, rt.Body, true)
		if err != nil {
			return q, err
		}
		if fd.Kind() != protoreflect.MessageKind || fd.IsList() || fd.IsMap() {
			return q, apierror.Unimplemented("%s: a body bound to the non-message field %s is not implemented over JSON", rt.RPC, rt.Body)
		}
		// Mutable, so an empty body is an empty message and not an absent one.
		if err := t.decodeBody(r, parent.Mutable(fd).Message().Interface()); err != nil {
			return q, err
		}
	}
	for i, field := range rt.vars {
		v, err := url.PathUnescape(captures[i])
		if err != nil {
			return q, apierror.InvalidArgument("the path is not validly escaped")
		}
		fd, parent, err := resolve(root, field, true)
		if err != nil {
			return q, err
		}
		val, err := scalar(fd, field, v, func() protoreflect.Value { return parent.NewField(fd) })
		if err != nil {
			return q, err
		}
		if t.refuse[rt.Service+"."+rt.MethodName] && parent.Has(fd) && !parent.Get(fd).Equal(val) {
			leaf := string(fd.Name())
			return q, apierror.InvalidArgument("the %s in the body, %q, differs from the %s in the path, %q", leaf, fmt.Sprint(parent.Get(fd).Interface()), leaf, v)
		}
		parent.Set(fd, val)
	}
	return q, nil
}

// resolve finds the field a proto field path (a.b.c) names, returning it and
// the message holding it, made mutable when create is set.
func resolve(root protoreflect.Message, path string, create bool) (protoreflect.FieldDescriptor, protoreflect.Message, error) {
	m := root
	parts := strings.Split(path, ".")
	for i, p := range parts {
		fd := m.Descriptor().Fields().ByName(protoreflect.Name(p))
		if fd == nil {
			return nil, nil, apierror.Internal(nil, "%s has no field %s", root.Descriptor().FullName(), path)
		}
		if i == len(parts)-1 {
			return fd, m, nil
		}
		if fd.Kind() != protoreflect.MessageKind || fd.IsList() || fd.IsMap() {
			return nil, nil, apierror.Internal(nil, "%s: %s is not a message", root.Descriptor().FullName(), path)
		}
		if create {
			m = m.Mutable(fd).Message()
		} else {
			m = m.Get(fd).Message()
		}
	}
	return nil, nil, apierror.Internal(nil, "empty field path")
}

// decodeBody reads a JSON request into m. Unknown fields are refused; an
// empty body is an empty message; a malformed body is reported without
// quoting it, since protojson's syntax errors can quote input and the input
// may be a secret.
func (t *Transcoder) decodeBody(r *http.Request, m proto.Message) error {
	limit := t.MaxBodyBytes
	if limit <= 0 {
		limit = MaxRequestBytes
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return apierror.InvalidArgument("the request body could not be read")
	}
	if int64(len(b)) > limit {
		return apierror.InvalidArgument("the request body exceeds %d bytes", limit)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	if err := t.Overlay.Unmarshal(b, m); err != nil {
		if snakeMaskBody(b, m, t.Overlay) {
			return nil
		}
		return apierror.InvalidArgument("the request body is not a valid %s", m.ProtoReflect().Descriptor().Name())
	}
	return nil
}

// snakeMaskBody decodes a body whose top-level FieldMask names its paths
// in snake_case ("updateMask": "display_name"), which protojson refuses
// and Google accepts: Terraform's google_service_account sends one
// (#1747). It reports whether that decoded the body into m.
func snakeMaskBody(b []byte, m proto.Message, o *Overlay) bool {
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return false
	}
	fields := m.ProtoReflect().Descriptor().Fields()
	masks := map[protoreflect.FieldDescriptor]string{}
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if fd.Message() == nil || fd.Message().FullName() != "google.protobuf.FieldMask" || fd.IsList() {
			continue
		}
		v, ok := raw[fd.JSONName()]
		var paths string
		if !ok || json.Unmarshal(v, &paths) != nil || !strings.Contains(paths, "_") {
			continue
		}
		masks[fd] = paths
		delete(raw, fd.JSONName())
	}
	if len(masks) == 0 {
		return false
	}
	rest, err := json.Marshal(raw)
	if err != nil || o.Unmarshal(rest, m) != nil {
		return false
	}
	for fd, paths := range masks {
		mask := m.ProtoReflect().Mutable(fd).Message()
		list := mask.Mutable(mask.Descriptor().Fields().ByName("paths")).List()
		for _, p := range strings.Split(paths, ",") {
			if p = strings.TrimSpace(p); p != "" {
				list.Append(protoreflect.ValueOfString(p))
			}
		}
	}
	return true
}

// writeStatusError writes the AIP-193 error envelope: code, message, status
// set to the canonical code name, and the status's details.
func writeStatusError(w http.ResponseWriter, err error) { apierror.WriteJSON(w, err) }
