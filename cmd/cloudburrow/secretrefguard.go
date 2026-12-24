package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"

	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/service/secrets"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// Having the instance read a secret needs a credential (#3393).
//
// Some services read a Secret Manager payload in this process on a
// caller's behalf: a Cloud Build build's availableSecrets, a Cloud Run
// service's, job's or worker pool's and a Cloud Function's secret
// environment variables and volumes, a Dataform repository's git token,
// SSH key and .npmrc variables, a Datastream connection profile's stored
// password, a Managed Kafka Connect cluster's secret files, a Cloud Build
// repositories connection's tokens, a Workflows workflow's Secret Manager
// connector, and Cloud SQL's executeSql passwordSecretVersion. On Google
// every one of those calls is authenticated, and the creator needs
// permission to name the secret; here, before this, a caller with no
// credential at all could have the instance read any secret for it: a build
// step or a container echoes it, a remote the caller names receives it.
//
// So, as Secret Manager's own payload methods (#3385) and the methods that
// answer credential material (#3386), a create, update or run method that
// makes the instance read a secret needs a bearer credential this instance
// issued (secrets.AuthorizeBearer over metadata.Credentials.BearerAccount),
// or is refused with Google's 401 UNAUTHENTICATED, ahead of everything
// else. A method needs it when:
//
//   - its request references a secret (secretRefs): a secret or version
//     name anywhere in it, a Cloud Run or Cloud Functions secret reference,
//     a build's availableSecrets or secretEnv, or a workflow source that
//     calls Secret Manager; or
//   - the configuration it updates or runs does (the rule's stored
//     resources, read through the service's own JSON API): a running job's,
//     a triggered build's, a repository's whose git remote it reaches, a
//     stream's connection profiles'.
//
// Calls that reference no secret are served to any caller, as before
// (ADR-0004), and resources made before this keep running: nothing is
// checked when an instance restarts them, or a schedule or an event runs
// them. A secret read on behalf of a method guarded here, by a caller
// without a credential, is refused where the read happens too
// (refuseUncredentialedRead): a build whose configuration file in a
// repository names secrets fails rather than reading them.

// secretNameRE finds a Secret Manager secret or version name, global or
// regional, anywhere in a string.
var secretNameRE = regexp.MustCompile(`projects/[^/\s"']+/(?:locations/[^/\s"']+/)?secrets/[^/\s"']+`)

// secretRefKeys are the fields, by normalised name (normKey), whose value,
// when set, references secrets by a name that is not a resource name: Cloud
// Run's and Cloud Functions' secret references and a build's secrets.
var secretRefKeys = map[string]bool{
	"secretkeyref":               true, // Cloud Run v2 and v1 env
	"secretenvironmentvariables": true, // Cloud Functions v1 and v2
	"secretvolumes":              true, // Cloud Functions v1 and v2
	"availablesecrets":           true, // Cloud Build
	"secretenv":                  true, // Cloud Build steps and KMS secrets
}

// normKey is a field name lowered without underscores, so a proto name and
// its JSON name compare equal.
func normKey(k string) string { return strings.ToLower(strings.ReplaceAll(k, "_", "")) }

// keyRefsSecret reports whether a field of this name, set, references a
// secret; message says its value is an object (a volume's secret source,
// Cloud Run's "secret").
func keyRefsSecret(key string, message bool) bool {
	k := normKey(key)
	return secretRefKeys[k] || message && k == "secret"
}

// sourceCallsSecretManager reports a workflow source that calls Secret
// Manager, through a connector or its URL.
func sourceCallsSecretManager(key, v string) bool {
	return normKey(key) == "sourcecontents" && strings.Contains(strings.ToLower(v), "secretmanager")
}

// jsonRefsSecret reports whether a decoded JSON value references a secret.
func jsonRefsSecret(v any, key string) bool {
	switch x := v.(type) {
	case map[string]any:
		if len(x) > 0 && keyRefsSecret(key, true) {
			return true
		}
		for k, e := range x {
			if jsonRefsSecret(e, k) {
				return true
			}
		}
	case []any:
		if len(x) > 0 && keyRefsSecret(key, false) {
			return true
		}
		for _, e := range x {
			if jsonRefsSecret(e, key) {
				return true
			}
		}
	case string:
		if x != "" && keyRefsSecret(key, false) {
			return true
		}
		return secretNameRE.MatchString(x) || sourceCallsSecretManager(key, x)
	}
	return false
}

// protoRefsSecret is jsonRefsSecret over a message.
func protoRefsSecret(m protoreflect.Message) bool {
	found := false
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		name := string(fd.Name())
		isMsg := fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind
		switch {
		case fd.IsList():
			l := v.List()
			if l.Len() > 0 && keyRefsSecret(name, false) {
				found = true
				break
			}
			for i := 0; i < l.Len() && !found; i++ {
				found = isMsg && protoRefsSecret(l.Get(i).Message()) ||
					fd.Kind() == protoreflect.StringKind && secretNameRE.MatchString(l.Get(i).String())
			}
		case fd.IsMap():
			if v.Map().Len() > 0 && keyRefsSecret(name, false) {
				found = true
				break
			}
			v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
				switch fd.MapValue().Kind() {
				case protoreflect.MessageKind:
					found = protoRefsSecret(mv.Message())
				case protoreflect.StringKind:
					found = secretNameRE.MatchString(mv.String())
				}
				return !found
			})
		case isMsg:
			found = keyRefsSecret(name, true) || protoRefsSecret(v.Message())
		case fd.Kind() == protoreflect.StringKind:
			s := v.String()
			found = s != "" && keyRefsSecret(name, false) || secretNameRE.MatchString(s) || sourceCallsSecretManager(name, s)
		}
		return !found
	})
	return found
}

// ---- the caller, for the reads themselves

// secretCallerKey keys a guarded call's verdict in its context.
type secretCallerKey struct{}

// secretCaller is a guarded method's call: the service and method Google's
// 401 names, and whether its caller presented a credential this instance
// issued.
type secretCaller struct {
	service, method string
	credentialed    bool
}

// withSecretCaller marks ctx as a call of a guarded method.
func withSecretCaller(ctx context.Context, c secretCaller) context.Context {
	return context.WithValue(ctx, secretCallerKey{}, c)
}

// refuseUncredentialedRead is Google's 401 when ctx is (or descends from)
// a call of a guarded method by a caller without a credential this
// instance issued, and nil otherwise: a read for a method not guarded
// here, or for no call at all (a schedule, an event, a restart), goes on.
// Every in-process secret read on a caller's behalf asks it first.
func refuseUncredentialedRead(ctx context.Context) error {
	c, ok := ctx.Value(secretCallerKey{}).(secretCaller)
	if !ok || c.credentialed {
		return nil
	}
	return secrets.MissingCredentials(c.service, c.method)
}

// ---- the rules

// secretRule is a guarded method: its request is always looked at, and
// stored names the resources whose stored configuration counts too, as the
// JSON paths to GET them at, from the request's fields by their proto paths.
type secretRule struct {
	stored func(field func(string) string) []string
}

// storedAt is a rule looking at the resource the first set field names,
// served at prefix+name.
func storedAt(prefix string, fields ...string) secretRule {
	return secretRule{stored: func(field func(string) string) []string {
		for _, f := range fields {
			if v := field(f); v != "" {
				return []string{prefix + v}
			}
		}
		return nil
	}}
}

// storedWithin is a rule looking at the resource re finds in the first set
// field (a workspace's repository, a connector's cluster).
func storedWithin(prefix string, re *regexp.Regexp, fields ...string) secretRule {
	return secretRule{stored: func(field func(string) string) []string {
		for _, f := range fields {
			if m := re.FindString(field(f)); m != "" {
				return []string{prefix + m}
			}
		}
		return nil
	}}
}

// secretGuard guards one server's methods, over gRPC and JSON.
type secretGuard struct {
	check secrets.BearerCheck
	// rules by full gRPC method; services maps a method's package to its
	// googleapis.com name.
	rules    map[string]secretRule
	services func(fullMethod string) string
	matcher  *rest.Matcher
	// json are rules for JSON routes no proto binds (Cloud Run's v1 API,
	// Cloud SQL Admin): method is ErrorInfo's name, stored the path to GET.
	json []jsonSecretRoute
	// follow finds resource names whose stored configuration counts when a
	// request or a stored configuration names them (a stream's connection
	// profiles), served at followPrefix+name.
	follow       *regexp.Regexp
	followPrefix string
	// inner is the JSON API inside the guard, where stored configurations
	// are read; until it is set, a rule with stored resources is refused
	// to a caller without a credential.
	inner atomic.Pointer[http.Handler]
}

// jsonSecretRoute is a JSON method no proto binds.
type jsonSecretRoute struct {
	service, method string
	match           func(*http.Request) bool
	// stored is the path whose configuration counts, or "".
	stored func(*http.Request) string
}

// newSecretGuard binds the rules' methods for JSON through their
// services' google.api.http rules.
func newSecretGuard(check secrets.BearerCheck, rules map[string]secretRule, services func(string) string) *secretGuard {
	var names []string
	seen := map[string]bool{}
	for m := range rules {
		svc := strings.TrimPrefix(m[:strings.LastIndexByte(m, '/')], "/")
		if !seen[svc] {
			seen[svc] = true
			names = append(names, svc)
		}
	}
	return &secretGuard{check: check, rules: rules, services: services, matcher: rest.NewMatcher(names, nil)}
}

// errorInfoMethod is a full gRPC method as ErrorInfo names it.
func errorInfoMethod(fullMethod string) string {
	return strings.ReplaceAll(strings.TrimPrefix(fullMethod, "/"), "/", ".")
}

// verdict is whether a caller with these Authorization values presented a
// credential this instance issued.
func (g *secretGuard) credentialed(authorization []string) bool {
	return secrets.AuthorizeBearer(g.check, "", "", authorization) == nil
}

// needs reports whether a call needs a credential: its request, or a stored
// configuration it reaches, references a secret. get reads a JSON path's
// configuration (nil when it cannot be read).
func (g *secretGuard) needs(rule secretRule, refs bool, field func(string) string, follow []string, get func(string) any) bool {
	if refs {
		return true
	}
	var paths []string
	if rule.stored != nil {
		paths = rule.stored(field)
	}
	for _, f := range follow {
		paths = append(paths, g.followPrefix+f)
	}
	seen := map[string]bool{}
	for depth := 0; depth < 3 && len(paths) > 0; depth++ {
		var next []string
		for _, p := range paths {
			if seen[p] {
				continue
			}
			seen[p] = true
			if get == nil {
				// Nothing to read the configuration with: refused rather
				// than served unread.
				return true
			}
			v := get(p)
			if v == nil {
				continue
			}
			if jsonRefsSecret(v, "") {
				return true
			}
			next = append(next, g.followIn(v)...)
		}
		paths = nil
		for _, f := range next {
			paths = append(paths, g.followPrefix+f)
		}
	}
	return false
}

// followIn is every name follow finds in a decoded JSON value.
func (g *secretGuard) followIn(v any) []string {
	if g.follow == nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		case string:
			if m := g.follow.FindString(x); m != "" {
				out = append(out, m)
			}
		}
	}
	walk(v)
	return out
}

// followInProto is followIn over a message's strings.
func (g *secretGuard) followInProto(m protoreflect.Message) []string {
	if g.follow == nil {
		return nil
	}
	var out []string
	var walk func(protoreflect.Message)
	walk = func(m protoreflect.Message) {
		m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			one := func(v protoreflect.Value) {
				switch fd.Kind() {
				case protoreflect.StringKind:
					if s := g.follow.FindString(v.String()); s != "" {
						out = append(out, s)
					}
				case protoreflect.MessageKind, protoreflect.GroupKind:
					walk(v.Message())
				}
			}
			switch {
			case fd.IsList():
				for i := 0; i < v.List().Len(); i++ {
					one(v.List().Get(i))
				}
			case fd.IsMap():
			default:
				one(v)
			}
			return true
		})
	}
	walk(m)
	return out
}

// get reads a JSON path's configuration through the API inside the guard,
// as the caller (its Authorization), decoded; nil when it is not 200.
func (g *secretGuard) get(ctx context.Context, authorization []string) func(string) any {
	inner := g.inner.Load()
	if inner == nil {
		return nil
	}
	return func(path string) any {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		for _, a := range authorization {
			r.Header.Add("Authorization", a)
		}
		rec := httptest.NewRecorder()
		(*inner).ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			return nil
		}
		var v any
		if json.Unmarshal(rec.Body.Bytes(), &v) != nil {
			return nil
		}
		return v
	}
}

// interceptor is the gRPC side of the guard.
func (g *secretGuard) interceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		rule, guarded := g.rules[info.FullMethod]
		if !guarded {
			return handler(ctx, req)
		}
		md, _ := grpcmd.FromIncomingContext(ctx)
		auth := md.Get("authorization")
		service, method := g.services(info.FullMethod), errorInfoMethod(info.FullMethod)
		ok := g.credentialed(auth)
		ctx = withSecretCaller(ctx, secretCaller{service: service, method: method, credentialed: ok})
		if ok {
			return handler(ctx, req)
		}
		m, isProto := req.(proto.Message)
		if !isProto {
			return handler(ctx, req)
		}
		pr := m.ProtoReflect()
		field := func(path string) string { return protoField(pr, path) }
		if g.needs(rule, protoRefsSecret(pr), field, g.followInProto(pr), g.get(ctx, auth)) {
			return nil, secrets.AuthorizeBearer(g.check, service, method, auth)
		}
		return handler(ctx, req)
	}
}

// protoField is a string field's value by its dotted proto path, "" when
// unset.
func protoField(m protoreflect.Message, path string) string {
	parts := strings.Split(path, ".")
	for i, p := range parts {
		fd := m.Descriptor().Fields().ByName(protoreflect.Name(p))
		if fd == nil || fd.IsList() || fd.IsMap() || !m.Has(fd) {
			return ""
		}
		if i == len(parts)-1 {
			if fd.Kind() != protoreflect.StringKind {
				return ""
			}
			return m.Get(fd).String()
		}
		if fd.Kind() != protoreflect.MessageKind {
			return ""
		}
		m = m.Get(fd).Message()
	}
	return ""
}

// lowerCamel is a snake_case proto path's JSON name, segment by segment.
func lowerCamel(path string) []string {
	parts := strings.Split(path, ".")
	for i, p := range parts {
		var b strings.Builder
		up := false
		for _, r := range p {
			if r == '_' {
				up = true
				continue
			}
			if up {
				b.WriteString(strings.ToUpper(string(r)))
				up = false
				continue
			}
			b.WriteRune(r)
		}
		parts[i] = b.String()
	}
	return parts
}

// jsonField is a request field by its proto path: the path's, else the
// body's.
func jsonField(pathFields map[string]string, body any, bodyField string) func(string) string {
	return func(p string) string {
		if v := pathFields[p]; v != "" {
			return v
		}
		// The body is the request, or (Body names it) one field of it.
		rel := p
		if bodyField != "" && bodyField != "*" {
			if !strings.HasPrefix(p, bodyField+".") {
				return ""
			}
			rel = strings.TrimPrefix(p, bodyField+".")
		}
		v := body
		for _, seg := range lowerCamel(rel) {
			m, ok := v.(map[string]any)
			if !ok {
				return ""
			}
			v = m[seg]
		}
		s, _ := v.(string)
		return s
	}
}

// handler is the JSON side of the guard, around next.
func (g *secretGuard) handler(next http.Handler) http.Handler {
	g.inner.Store(&next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		service, method, rule, field, bodyField, stored, matched := g.matchJSON(r)
		if !matched {
			next.ServeHTTP(w, r)
			return
		}
		auth := authorizationValues(r)
		ok := g.credentialed(auth)
		r = r.WithContext(withSecretCaller(r.Context(), secretCaller{service: service, method: method, credentialed: ok}))
		if ok {
			next.ServeHTTP(w, r)
			return
		}
		var body any
		if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
			b, err := io.ReadAll(io.LimitReader(r.Body, maxGuardedBody+1))
			if err != nil {
				apierror.WriteJSON(w, status.Error(codes.InvalidArgument, "the request body could not be read"))
				return
			}
			if len(b) > maxGuardedBody {
				apierror.WriteJSON(w, status.Error(codes.InvalidArgument, "Request payload size exceeds the limit."))
				return
			}
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(b))
			r.ContentLength = int64(len(b))
			_ = json.Unmarshal(b, &body)
		}
		var pathFields map[string]string
		if field != nil {
			pathFields = field
		}
		get := g.get(r.Context(), auth)
		refs := jsonRefsSecret(body, "") || refsInPath(pathFields)
		follow := g.followIn(body)
		if stored != "" {
			rule.stored = func(func(string) string) []string { return []string{stored} }
		}
		if g.needs(rule, refs, jsonField(pathFields, body, bodyField), follow, get) {
			if err := secrets.AuthorizeBearer(g.check, service, method, auth); err != nil {
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://accounts.google.com/"`)
				apierror.WriteJSON(w, err)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// refsInPath reports a path field naming a secret.
func refsInPath(fields map[string]string) bool {
	for _, v := range fields {
		if secretNameRE.MatchString(v) {
			return true
		}
	}
	return false
}

// authorizationValues is a JSON request's Authorization, or its
// access_token or oauth_token parameter as a bearer credential, as
// Google takes them.
func authorizationValues(r *http.Request) []string {
	if v := r.Header.Values("Authorization"); len(v) > 0 {
		return v
	}
	q := r.URL.Query()
	for _, p := range []string{"access_token", "oauth_token"} {
		if t := strings.TrimSpace(q.Get(p)); t != "" {
			return []string{"Bearer " + t}
		}
	}
	return nil
}

// matchJSON finds a JSON request's guarded method: by its proto binding,
// else a route of json.
// jsonName is the guarded JSON method r calls, as ErrorInfo names its API
// and method, or "".
func (g *secretGuard) jsonName(r *http.Request) (service, method string) {
	service, method, _, _, _, _, ok := g.matchJSON(r)
	if !ok {
		return "", ""
	}
	return service, method
}

func (g *secretGuard) matchJSON(r *http.Request) (service, method string, rule secretRule, fields map[string]string, bodyField, stored string, ok bool) {
	for _, jr := range g.json {
		if jr.match(r) {
			s := ""
			if jr.stored != nil {
				s = jr.stored(r)
			}
			return jr.service, jr.method, secretRule{}, nil, "", s, true
		}
	}
	rt, f, found := g.matcher.MatchRoute(r)
	if !found {
		return "", "", secretRule{}, nil, "", "", false
	}
	full := "/" + rt.Service + "/" + rt.MethodName
	rule, guarded := g.rules[full]
	if !guarded {
		return "", "", secretRule{}, nil, "", "", false
	}
	return g.services(full), errorInfoMethod(full), rule, f, rt.Body, "", true
}

// ---- the console

// consoleToken mints the instance's own access token, which the console's
// clients of the methods guarded here present, as Google's console
// presents the signed-in user's (buildConsole sets it); unset sends none.
var consoleToken atomic.Pointer[func() string]

// consoleBearer are the client options that present consoleToken on every
// gRPC call, minted when the call is made.
func consoleBearer() []option.ClientOption {
	tok := consoleToken.Load()
	if tok == nil || *tok == nil {
		return nil
	}
	return []option.ClientOption{option.WithGRPCDialOption(grpc.WithPerRPCCredentials(liveToken(*tok)))}
}

// ---- the services

// googleAPIs maps a gRPC package prefix to its googleapis.com name.
var googleAPIs = []struct{ pkg, api string }{
	{"google.cloud.run.", "run.googleapis.com"},
	{"google.cloud.functions.", "cloudfunctions.googleapis.com"},
	{"google.devtools.cloudbuild.", "cloudbuild.googleapis.com"},
	{"google.cloud.developerconnect.", "developerconnect.googleapis.com"},
	{"google.cloud.dataform.", "dataform.googleapis.com"},
	{"google.cloud.datastream.", "datastream.googleapis.com"},
	{"google.cloud.managedkafka.", "managedkafka.googleapis.com"},
	{"google.cloud.workflows.executions.", "workflowexecutions.googleapis.com"},
	{"google.cloud.workflows.", "workflows.googleapis.com"},
}

// googleAPIOf is a full gRPC method's googleapis.com name.
func googleAPIOf(fullMethod string) string {
	m := strings.TrimPrefix(fullMethod, "/")
	for _, p := range googleAPIs {
		if strings.HasPrefix(m, p.pkg) {
			return p.api
		}
	}
	return ""
}

var (
	buildTriggerName    = regexp.MustCompile(`projects/[^/]+/(?:locations/[^/]+/)?triggers/[^/:]+`)
	dataformRepository  = regexp.MustCompile(`projects/[^/]+/locations/[^/]+/repositories/[^/:]+`)
	datastreamStream    = regexp.MustCompile(`projects/[^/]+/locations/[^/]+/streams/[^/:]+`)
	datastreamProfile   = regexp.MustCompile(`projects/[^/]+/locations/[^/]+/connectionProfiles/[^/:"]+`)
	kafkaConnectCluster = regexp.MustCompile(`projects/[^/]+/locations/[^/]+/connectClusters/[^/:]+`)
	workflowName        = regexp.MustCompile(`projects/[^/]+/locations/[^/]+/workflows/[^/:]+`)
)

// cloudBuildStored is a Cloud Build method's stored trigger or build: by
// its resource name, else its project_id and id.
func cloudBuildStored(collection, idField string, nameFields ...string) secretRule {
	return secretRule{stored: func(field func(string) string) []string {
		for _, f := range nameFields {
			if v := field(f); v != "" {
				return []string{"/v1/" + v}
			}
		}
		if p, id := field("project_id"), field(idField); p != "" && id != "" {
			return []string{"/v1/projects/" + p + "/" + collection + "/" + id}
		}
		return nil
	}}
}

// runSecretRules are the guarded methods served on Cloud Run's port: Cloud
// Run, Cloud Functions, and Cloud Build and its repositories' connections.
func runSecretRules() map[string]secretRule {
	return map[string]secretRule{
		"/google.cloud.run.v2.Services/CreateService":                       {},
		"/google.cloud.run.v2.Services/UpdateService":                       storedAt("/v2/", "service.name"),
		"/google.cloud.run.v2.Jobs/CreateJob":                               {},
		"/google.cloud.run.v2.Jobs/UpdateJob":                               storedAt("/v2/", "job.name"),
		"/google.cloud.run.v2.Jobs/RunJob":                                  storedAt("/v2/", "name"),
		"/google.cloud.run.v2.WorkerPools/CreateWorkerPool":                 {},
		"/google.cloud.run.v2.WorkerPools/UpdateWorkerPool":                 storedAt("/v2/", "worker_pool.name"),
		"/google.cloud.functions.v2.FunctionService/CreateFunction":         {},
		"/google.cloud.functions.v2.FunctionService/UpdateFunction":         storedAt("/v2/", "function.name"),
		"/google.cloud.functions.v1.CloudFunctionsService/CreateFunction":   {},
		"/google.cloud.functions.v1.CloudFunctionsService/UpdateFunction":   storedAt("/v1/", "function.name"),
		"/google.devtools.cloudbuild.v1.CloudBuild/CreateBuild":             {},
		"/google.devtools.cloudbuild.v1.CloudBuild/CreateBuildTrigger":      {},
		"/google.devtools.cloudbuild.v1.CloudBuild/UpdateBuildTrigger":      cloudBuildStored("triggers", "trigger_id", "trigger.resource_name"),
		"/google.devtools.cloudbuild.v1.CloudBuild/RunBuildTrigger":         cloudBuildStored("triggers", "trigger_id", "name"),
		"/google.devtools.cloudbuild.v1.CloudBuild/RetryBuild":              cloudBuildStored("builds", "id", "name"),
		"/google.devtools.cloudbuild.v1.CloudBuild/ApproveBuild":            cloudBuildStored("builds", "id", "name"),
		"/google.devtools.cloudbuild.v2.RepositoryManager/CreateConnection": {},
		"/google.devtools.cloudbuild.v2.RepositoryManager/UpdateConnection": storedAt("/v2/", "connection.name"),
	}
}

// runV1Routes are Cloud Run's v1 (Knative) JSON methods. Their names in
// ErrorInfo are the v1 RPC reference's (google.cloud.run.v1.Services and
// Jobs: CreateService, CreateJob, RunJob; docs read 2026-12-23:
// https://docs.cloud.google.com/run/docs/reference/rpc), Replace* after
// the REST methods replaceService and replaceJob.
func runV1Routes() []jsonSecretRoute {
	self := func(r *http.Request) string { p, _, _ := strings.Cut(r.URL.Path, ":"); return p }
	var out []jsonSecretRoute
	for _, base := range []string{"/apis/serving.knative.dev/v1/namespaces/*", "/v1/projects/*/locations/*"} {
		out = append(out,
			jsonSecretRoute{"run.googleapis.com", "google.cloud.run.v1.Services.CreateService", route(http.MethodPost, base+"/services"), nil},
			jsonSecretRoute{"run.googleapis.com", "google.cloud.run.v1.Services.ReplaceService", route(http.MethodPut, base+"/services/*"), self})
	}
	jobs := "/apis/run.googleapis.com/v1/namespaces/*/jobs"
	return append(out,
		jsonSecretRoute{"run.googleapis.com", "google.cloud.run.v1.Jobs.CreateJob", route(http.MethodPost, jobs), nil},
		jsonSecretRoute{"run.googleapis.com", "google.cloud.run.v1.Jobs.ReplaceJob", route(http.MethodPut, jobs+"/*"), self},
		jsonSecretRoute{"run.googleapis.com", "google.cloud.run.v1.Jobs.RunJob", route(http.MethodPost, jobs+"/*:run"), self})
}

// dataformSecretRules: every Dataform method that writes, compiles or
// reaches a repository's git remote, of both versions, looks at the
// repository, whose git token, SSH key or .npmrc variables it reads; a
// create or update of a repository at its request too.
func dataformSecretRules() map[string]secretRule {
	out := map[string]secretRule{}
	for _, svc := range []string{"google.cloud.dataform.v1.Dataform", "google.cloud.dataform.v1beta1.Dataform"} {
		version := "/v1/"
		if strings.Contains(svc, "v1beta1") {
			version = "/v1beta1/"
		}
		for _, m := range serviceMethods(svc) {
			switch {
			case strings.HasPrefix(m, "Get"), strings.HasPrefix(m, "List"), strings.HasPrefix(m, "Delete"),
				strings.HasPrefix(m, "Cancel"), strings.HasSuffix(m, "IamPolicy"), m == "TestIamPermissions",
				strings.HasPrefix(m, "Query") && m != "QueryRepositoryDirectoryContents", m == "SearchFiles",
				m == "ReadFile", m == "WriteFile", m == "RemoveFile", m == "MoveFile", m == "MakeDirectory",
				m == "RemoveDirectory", m == "MoveDirectory":
				// Reads and edits of the workspace's own files reach no
				// remote.
				continue
			case m == "CreateRepository":
				out["/"+svc+"/"+m] = secretRule{}
			default:
				out["/"+svc+"/"+m] = storedWithin(version, dataformRepository,
					"repository.name", "name", "parent", "workspace", "repository")
			}
		}
	}
	return out
}

// serviceMethods are a gRPC service's method names, from its descriptor.
func serviceMethods(service string) []string {
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service))
	if err != nil {
		return nil
	}
	sd, ok := d.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil
	}
	var out []string
	for i := 0; i < sd.Methods().Len(); i++ {
		out = append(out, string(sd.Methods().Get(i).Name()))
	}
	return out
}

// datastreamSecretRules: a connection profile's stored password; a stream
// reads its profiles' (followed by name).
func datastreamSecretRules() map[string]secretRule {
	const s = "/google.cloud.datastream.v1.Datastream/"
	return map[string]secretRule{
		s + "CreateConnectionProfile":   {},
		s + "UpdateConnectionProfile":   storedAt("/v1/", "connection_profile.name"),
		s + "DiscoverConnectionProfile": storedAt("/v1/", "connection_profile_name"),
		s + "CreateStream":              {},
		s + "UpdateStream":              storedAt("/v1/", "stream.name"),
		s + "RunStream":                 storedAt("/v1/", "name"),
		s + "StartBackfillJob":          storedWithin("/v1/", datastreamStream, "object"),
	}
}

// managedKafkaSecretRules: a Connect cluster's secret files, which its
// connectors read.
func managedKafkaSecretRules() map[string]secretRule {
	const s = "/google.cloud.managedkafka.v1.ManagedKafkaConnect/"
	return map[string]secretRule{
		s + "CreateConnectCluster": {},
		s + "UpdateConnectCluster": storedAt("/v1/", "connect_cluster.name"),
		s + "CreateConnector":      storedAt("/v1/", "parent"),
		s + "UpdateConnector":      storedWithin("/v1/", kafkaConnectCluster, "connector.name"),
	}
}

// workflowsSecretRules: a workflow whose source calls Secret Manager, and
// its executions.
func workflowsSecretRules() map[string]secretRule {
	return map[string]secretRule{
		"/google.cloud.workflows.v1.Workflows/CreateWorkflow":                     {},
		"/google.cloud.workflows.v1.Workflows/UpdateWorkflow":                     storedAt("/v1/", "workflow.name"),
		"/google.cloud.workflows.executions.v1.Executions/CreateExecution":        storedWithin("/v1/", workflowName, "parent"),
		"/google.cloud.workflows.executions.v1.Executions/TriggerPubsubExecution": storedWithin("/v1/", workflowName, "workflow"),
	}
}

// sqlAdminSecretRoutes: executeSql's passwordSecretVersion.
func sqlAdminSecretRoutes() []jsonSecretRoute {
	return []jsonSecretRoute{
		{"sqladmin.googleapis.com", "google.cloud.sql.v1.SqlInstancesService.ExecuteSql",
			route(http.MethodPost, "/v1/projects/*/instances/*/executeSql"), nil},
		{"sqladmin.googleapis.com", "google.cloud.sql.v1beta4.SqlInstancesService.ExecuteSql",
			route(http.MethodPost, "/sql/v1beta4/projects/*/instances/*/executeSql"), nil},
	}
}

// secretGuarded are the services whose methods can have the instance read
// a secret; nil ones are not served.
type secretGuarded struct {
	run          *runService
	dataform     *dataformService
	datastream   *datastreamService
	managedKafka *managedKafkaService
	workflows    *workflowsService
	sqlAdmin     *sqladmin.Server
}

// use installs a guard outermost on each, after the other guards
// (credentialGuarded, ownerActAsGuarded), so a caller is authenticated
// before anything else answers.
func (g secretGuarded) use(check secrets.BearerCheck) {
	install := func(sg *secretGuard, interpose *[]grpc.UnaryServerInterceptor, wrap *func(http.Handler) http.Handler, names *[]func(*http.Request) (string, string)) {
		if interpose != nil {
			*interpose = prepend(sg.interceptor(), *interpose)
		}
		*wrap = outermost(*wrap, sg.handler)
		// The port's own credential check (#3413) answers a tokenless
		// JSON call before this guard sees it: it names the guarded
		// method's API and method in the refusal, as Google does.
		*names = append(*names, sg.jsonName)
	}
	if s := g.run; s != nil {
		sg := newSecretGuard(check, runSecretRules(), googleAPIOf)
		sg.json = runV1Routes()
		install(sg, &s.interpose, &s.wrapJSON, &s.jsonNames)
	}
	if s := g.dataform; s != nil {
		install(newSecretGuard(check, dataformSecretRules(), googleAPIOf), &s.interpose, &s.wrapJSON, &s.jsonNames)
	}
	if s := g.datastream; s != nil {
		sg := newSecretGuard(check, datastreamSecretRules(), googleAPIOf)
		sg.follow, sg.followPrefix = datastreamProfile, "/v1/"
		install(sg, &s.interpose, &s.wrapJSON, &s.jsonNames)
	}
	if s := g.managedKafka; s != nil {
		install(newSecretGuard(check, managedKafkaSecretRules(), googleAPIOf), &s.interpose, &s.wrapJSON, &s.jsonNames)
	}
	if s := g.workflows; s != nil {
		install(newSecretGuard(check, workflowsSecretRules(), googleAPIOf), &s.interpose, &s.wrapJSON, &s.jsonNames)
	}
	if s := g.sqlAdmin; s != nil {
		sg := &secretGuard{check: check, rules: map[string]secretRule{}, services: googleAPIOf,
			matcher: rest.NewMatcher(nil, nil), json: sqlAdminSecretRoutes()}
		s.Wrap = outermost(s.Wrap, sg.handler)
	}
}
