package managedkafka

// Managed Service for Apache Kafka's schema registry (#2358 round 6):
// google.cloud.managedkafka.schemaregistry.v1.ManagedSchemaRegistry, on
// the Managed Kafka API's port, over gRPC and the JSON API. Its JSON API
// is the Confluent Schema Registry's REST API under the registry's name
// ("The registry implements the Confluent Schema Registry REST API, so it
// works with existing Kafka applications", schema-registry-overview, read
// 2026-12-02): a serializer's schema.registry.url is
// https://managedkafka.googleapis.com/v1/projects/P/locations/L/schemaRegistries/R
// (quickstart-avro), and its requests (POST subjects/S/versions, GET
// schemas/ids/N, ...) are the methods' bindings, whose many answers are
// the Confluent API's own JSON (google.api.HttpBody).
//
// What Google documents (schema-registry-overview, schema-lifecycle,
// create-schema-registry, create-subject-version-one, read 2026-12-02):
//   - a registry's ID starts with a letter and has letters, digits and
//     underscores, at most 63; it always has the default context ".";
//   - a context is a namespace of subjects; subject and context names start
//     with a letter and have letters, digits and - . _ ~ % +; "." names
//     the default context;
//   - AVRO (the default) and PROTOBUF schemas, with references; JSON is not
//     supported;
//   - compatibility NONE, BACKWARD (the default), BACKWARD_TRANSITIVE,
//     FORWARD, FORWARD_TRANSITIVE, FULL and FULL_TRANSITIVE, at the
//     registry and per subject, the subject's overriding;
//   - modes READWRITE (the default for registries and subjects), READONLY
//     and IMPORT; READONLY prevents configuration changes and new schema
//     versions, and new subjects in a READONLY registry; a subject's mode
//     overrides the registry's;
//   - a soft delete of a subject or version before its hard delete;
//   - not supported: config's normalize and alias, READONLY_OVERRIDE,
//     DeleteSchemaMode (UNIMPLEMENTED here).
//
// The registry's state is kept in its own file beside the clusters'.
// Schema IDs are a context's own, from 1. The error codes and wording
// are the Confluent API's messages in Google's error codes: UNVERIFIED,
// Google publishes neither (docs re-read 2026-12-02:
// https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/schema-registry/schema-registry-overview).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	srpb "cloud.google.com/go/managedkafka/schemaregistry/apiv1/schemaregistrypb"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// SchemaRegistryServer serves ManagedSchemaRegistry.
type SchemaRegistryServer struct {
	srpb.UnimplementedManagedSchemaRegistryServer

	state string
	mu    sync.Mutex
	regs  map[string]*srRegistry
}

type srRegistry struct {
	Name          string `json:"name"`
	Compatibility string `json:"compatibility,omitempty"` // "" is BACKWARD
	Mode          string `json:"mode,omitempty"`          // "" is READWRITE
	// Contexts by name, "" the default context ".".
	Contexts map[string]*srContext `json:"contexts"`
}

type srContext struct {
	NextID   int32                 `json:"nextId"`
	Schemas  map[int32]*srStored   `json:"schemas"`
	Subjects map[string]*srSubject `json:"subjects"`
}

type srStored struct {
	Type    string  `json:"type"`
	Payload string  `json:"payload"`
	Refs    []srRef `json:"refs,omitempty"`
	// Key is the schema's identity: its type, its parsed form's hash and
	// its references.
	Key string `json:"key"`
}

type srSubject struct {
	Versions      []*srVersion `json:"versions"`
	Compatibility string       `json:"compatibility,omitempty"`
	Mode          string       `json:"mode,omitempty"`
}

type srVersion struct {
	Version int32 `json:"version"`
	ID      int32 `json:"id"`
	Deleted bool  `json:"deleted,omitempty"`
}

// NewSchemaRegistryServer loads the registries kept in state ("" keeps
// them in memory).
func NewSchemaRegistryServer(state string) (*SchemaRegistryServer, error) {
	s := &SchemaRegistryServer{state: state, regs: map[string]*srRegistry{}}
	if state == "" {
		return s, nil
	}
	b, err := os.ReadFile(state)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var kept struct {
		Registries []*srRegistry `json:"registries"`
	}
	if err := json.Unmarshal(b, &kept); err != nil {
		return nil, fmt.Errorf("the schema registries' state %s: %w", state, err)
	}
	for _, r := range kept.Registries {
		s.regs[r.Name] = r
	}
	return s, nil
}

// Register adds the service to a gRPC server or the JSON transcoder.
func (s *SchemaRegistryServer) Register(g grpc.ServiceRegistrar) {
	srpb.RegisterManagedSchemaRegistryServer(g, s)
}

// ResetProject deletes project's registries ("" every project's).
func (s *SchemaRegistryServer) ResetProject(project string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n := range s.regs {
		if project == "" || strings.HasPrefix(n, "projects/"+project+"/") {
			delete(s.regs, n)
		}
	}
	return s.saveLocked()
}

// Names are the registries, for Cloud Asset Inventory and the console.
func (s *SchemaRegistryServer) Names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.regs))
	for n := range s.regs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (s *SchemaRegistryServer) saveLocked() error {
	if s.state == "" {
		return nil
	}
	var kept struct {
		Registries []*srRegistry `json:"registries"`
	}
	for _, n := range s.namesLocked() {
		kept.Registries = append(kept.Registries, s.regs[n])
	}
	b, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return apierror.Internal(err, "keep the schema registries")
	}
	if err := os.MkdirAll(filepath.Dir(s.state), 0o700); err != nil {
		return apierror.Internal(err, "keep the schema registries")
	}
	tmp := s.state + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return apierror.Internal(err, "keep the schema registries")
	}
	if err := os.Rename(tmp, s.state); err != nil {
		return apierror.Internal(err, "keep the schema registries")
	}
	return nil
}

func (s *SchemaRegistryServer) namesLocked() []string {
	out := make([]string, 0, len(s.regs))
	for n := range s.regs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

var (
	srRegistryIDRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,62}$`)
	srRegistryRE   = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/schemaRegistries/[^/]+)(?:/contexts/([^/]+))?(?:/(.*))?$`)
	srNameRE       = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._~%+-]*$`)
	// srQualifiedRE is a subject named with its context, :.CONTEXT:SUBJECT,
	// as Confluent's clients name one.
	srQualifiedRE = regexp.MustCompile(`^:\.([^:]*):(.*)$`)
)

// srPath is a request's name taken apart: the registry, the context (""
// the default) and what follows them.
type srPath struct {
	reg  *srRegistry
	ctx  string
	rest string
}

// locate finds the registry of name and its context.
func (s *SchemaRegistryServer) locate(name string) (srPath, error) {
	m := srRegistryRE.FindStringSubmatch(name)
	if m == nil {
		return srPath{}, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/schemaRegistries/{schema_registry}[/contexts/{context}]/...", name)
	}
	r, ok := s.regs[m[1]]
	if !ok {
		return srPath{}, apierror.NotFound("Resource '%s' was not found", m[1])
	}
	ctx, err := contextID(m[2])
	if err != nil {
		return srPath{}, err
	}
	return srPath{reg: r, ctx: ctx, rest: m[3]}, nil
}

// contextID is a context's key: "" for the default context, ".", and a
// name without the leading dot Confluent's clients give it.
func contextID(c string) (string, error) {
	c = strings.TrimPrefix(c, ".")
	if c == "" {
		return "", nil
	}
	if !srNameRE.MatchString(c) {
		return "", apierror.InvalidArgument("context %q must start with a letter and contain only letters, numbers and the characters - . _ ~ %% +", c)
	}
	return c, nil
}

// subjectIn is a subject name and its context: a qualified name
// :.CONTEXT:SUBJECT is in its own context.
func subjectIn(ctx, subject string) (string, string, error) {
	if m := srQualifiedRE.FindStringSubmatch(subject); m != nil {
		c, err := contextID(m[1])
		if err != nil {
			return "", "", err
		}
		ctx, subject = c, m[2]
	}
	if !srNameRE.MatchString(subject) {
		return "", "", apierror.InvalidArgument("subject %q must start with a letter and contain only letters, numbers and the characters - . _ ~ %% +", subject)
	}
	return ctx, subject, nil
}

// qualified is a subject's name as a listing of the registry gives it.
func qualified(ctx, subject string) string {
	if ctx == "" {
		return subject
	}
	return ":." + ctx + ":" + subject
}

func (r *srRegistry) context(c string, create bool) *srContext {
	if r.Contexts == nil {
		r.Contexts = map[string]*srContext{}
	}
	x, ok := r.Contexts[c]
	if !ok && (create || c == "") {
		x = &srContext{NextID: 1, Schemas: map[int32]*srStored{}, Subjects: map[string]*srSubject{}}
		r.Contexts[c] = x
	}
	return x
}

func (r *srRegistry) view() *srpb.SchemaRegistry {
	names := []string{""}
	for c := range r.Contexts {
		if c != "" {
			names = append(names, c)
		}
	}
	sort.Strings(names)
	out := &srpb.SchemaRegistry{Name: r.Name}
	for _, c := range names {
		out.Contexts = append(out.Contexts, r.Name+"/contexts/"+contextName(c))
	}
	return out
}

func contextName(c string) string {
	if c == "" {
		return "."
	}
	return c
}

// compat is the subject's compatibility, else the registry's.
func (r *srRegistry) compat(sub *srSubject) string {
	if sub != nil && sub.Compatibility != "" {
		return sub.Compatibility
	}
	if r.Compatibility != "" {
		return r.Compatibility
	}
	return "BACKWARD"
}

// mode is the subject's mode, else the registry's.
func (r *srRegistry) mode(sub *srSubject) string {
	if sub != nil && sub.Mode != "" {
		return sub.Mode
	}
	if r.Mode != "" {
		return r.Mode
	}
	return "READWRITE"
}

func jsonBody(v any) *httpbody.HttpBody {
	b, _ := json.Marshal(v)
	return &httpbody.HttpBody{ContentType: "application/vnd.schemaregistry.v1+json", Data: b}
}

// GetSchemaRegistry answers a registry.
func (s *SchemaRegistryServer) GetSchemaRegistry(_ context.Context, req *srpb.GetSchemaRegistryRequest) (*srpb.SchemaRegistry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.locate(req.GetName())
	if err != nil {
		return nil, err
	}
	if p.rest != "" || strings.Contains(req.GetName(), "/contexts/") {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/schemaRegistries/{schema_registry}", req.GetName())
	}
	return p.reg.view(), nil
}

// ListSchemaRegistries lists a location's registries.
func (s *SchemaRegistryServer) ListSchemaRegistries(_ context.Context, req *srpb.ListSchemaRegistriesRequest) (*srpb.ListSchemaRegistriesResponse, error) {
	m := parentRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}", req.GetParent())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &srpb.ListSchemaRegistriesResponse{}
	for _, n := range s.namesLocked() {
		if strings.HasPrefix(n, req.GetParent()+"/schemaRegistries/") {
			out.SchemaRegistries = append(out.SchemaRegistries, s.regs[n].view())
		}
	}
	return out, nil
}

// CreateSchemaRegistry makes a registry: answered at once, not an
// operation (create-schema-registry's 200 OK with the registry).
func (s *SchemaRegistryServer) CreateSchemaRegistry(_ context.Context, req *srpb.CreateSchemaRegistryRequest) (*srpb.SchemaRegistry, error) {
	m := parentRE.FindStringSubmatch(req.GetParent())
	if m == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}", req.GetParent())
	}
	if !validLocation(m[2]) {
		return nil, apierror.InvalidArgument("location %q is not a region Managed Service for Apache Kafka runs in", m[2])
	}
	id := req.GetSchemaRegistryId()
	if !srRegistryIDRE.MatchString(id) {
		return nil, apierror.InvalidArgument("schema_registry_id %q must start with a letter, contain only letters (a-z, A-Z), numbers (0-9) and underscores (_), and be at most 63 characters long", id)
	}
	name := req.GetParent() + "/schemaRegistries/" + id
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.regs[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	r := &srRegistry{Name: name}
	r.context("", true)
	s.regs[name] = r
	if err := s.saveLocked(); err != nil {
		delete(s.regs, name)
		return nil, err
	}
	return r.view(), nil
}

// DeleteSchemaRegistry deletes a registry and its schemas.
func (s *SchemaRegistryServer) DeleteSchemaRegistry(_ context.Context, req *srpb.DeleteSchemaRegistryRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.locate(req.GetName())
	if err != nil {
		return nil, err
	}
	if p.rest != "" || strings.Contains(req.GetName(), "/contexts/") {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/schemaRegistries/{schema_registry}", req.GetName())
	}
	delete(s.regs, p.reg.Name)
	return &emptypb.Empty{}, s.saveLocked()
}

// GetContext answers a context and its subjects.
func (s *SchemaRegistryServer) GetContext(_ context.Context, req *srpb.GetContextRequest) (*srpb.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.locate(req.GetName())
	if err != nil {
		return nil, err
	}
	if p.rest != "" || !strings.Contains(req.GetName(), "/contexts/") {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/schemaRegistries/{schema_registry}/contexts/{context}", req.GetName())
	}
	x := p.reg.context(p.ctx, false)
	if x == nil {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	out := &srpb.Context{Name: p.reg.Name + "/contexts/" + contextName(p.ctx)}
	for _, n := range liveSubjects(x, false) {
		out.Subjects = append(out.Subjects, n)
	}
	return out, nil
}

// ListContexts answers the registry's contexts, as Confluent's
// GET /contexts does: [".", ".CONTEXT", ...].
func (s *SchemaRegistryServer) ListContexts(_ context.Context, req *srpb.ListContextsRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.locate(req.GetParent())
	if err != nil {
		return nil, err
	}
	names := []string{"."}
	var others []string
	for c := range p.reg.Contexts {
		if c != "" {
			others = append(others, "."+c)
		}
	}
	sort.Strings(others)
	return jsonBody(append(names, others...)), nil
}

// liveSubjects are a context's subjects with a version not deleted, or
// with deleted, every subject with a version.
func liveSubjects(x *srContext, deleted bool) []string {
	var out []string
	for n, sub := range x.Subjects {
		for _, v := range sub.Versions {
			if deleted || !v.Deleted {
				out = append(out, n)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// schemaIDOf is the ID a .../schemas/ids/ID name ends with.
func schemaIDOf(rest, suffix string) (int32, error) {
	r := strings.TrimSuffix(rest, suffix)
	if !strings.HasPrefix(r, "schemas/ids/") {
		return 0, apierror.InvalidArgument("the name must end with schemas/ids/{schema}%s, not %q", suffix, rest)
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(r, "schemas/ids/"), 10, 32)
	if err != nil || n < 0 {
		return 0, apierror.InvalidArgument("schema ID %q is not a number", strings.TrimPrefix(r, "schemas/ids/"))
	}
	return int32(n), nil
}

func schemaTypeName(t srpb.Schema_SchemaType) string {
	if t == srpb.Schema_SCHEMA_TYPE_UNSPECIFIED {
		return srAvro
	}
	return t.String()
}

func schemaTypeOf(t string) srpb.Schema_SchemaType {
	return srpb.Schema_SchemaType(srpb.Schema_SchemaType_value[t])
}

func refsPB(refs []srRef) []*srpb.Schema_SchemaReference {
	var out []*srpb.Schema_SchemaReference
	for _, r := range refs {
		out = append(out, &srpb.Schema_SchemaReference{Name: r.Name, Subject: r.Subject, Version: r.Version})
	}
	return out
}

// usedBy are the subjects and versions of a context whose schema is id.
func usedBy(x *srContext, id int32, deleted bool) []map[string]any {
	var out []map[string]any
	for _, n := range sortedSubjects(x) {
		for _, v := range x.Subjects[n].Versions {
			if v.ID == id && (deleted || !v.Deleted) {
				out = append(out, map[string]any{"subject": n, "version": v.Version})
			}
		}
	}
	return out
}

func sortedSubjects(x *srContext) []string {
	out := make([]string, 0, len(x.Subjects))
	for n := range x.Subjects {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// schemaByID is a context's schema id, which subject (when set) uses.
func (s *SchemaRegistryServer) schemaByID(name, suffix, subject string) (*srStored, srPath, int32, error) {
	p, err := s.locate(name)
	if err != nil {
		return nil, p, 0, err
	}
	id, err := schemaIDOf(p.rest, suffix)
	if err != nil {
		return nil, p, 0, err
	}
	x := p.reg.context(p.ctx, false)
	var st *srStored
	if x != nil {
		st = x.Schemas[id]
	}
	if st == nil {
		return nil, p, 0, apierror.NotFound("Schema %d not found", id)
	}
	if subject != "" {
		if len(usedBy(x, id, true)) == 0 {
			return nil, p, 0, apierror.NotFound("Schema %d not found", id)
		}
		found := false
		for _, u := range usedBy(x, id, true) {
			found = found || u["subject"] == subject
		}
		if !found {
			return nil, p, 0, apierror.NotFound("Schema %d not found in subject '%s'", id, subject)
		}
	}
	return st, p, id, nil
}

// GetSchema answers a schema by its ID.
func (s *SchemaRegistryServer) GetSchema(_ context.Context, req *srpb.GetSchemaRequest) (*srpb.Schema, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, _, _, err := s.schemaByID(req.GetName(), "", req.GetSubject())
	if err != nil {
		return nil, err
	}
	return &srpb.Schema{SchemaType: schemaTypeOf(st.Type), SchemaPayload: st.Payload, References: refsPB(st.Refs)}, nil
}

// GetRawSchema answers a schema's text alone.
func (s *SchemaRegistryServer) GetRawSchema(_ context.Context, req *srpb.GetSchemaRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := strings.TrimSuffix(req.GetName(), "/schema")
	st, _, _, err := s.schemaByID(name, "", req.GetSubject())
	if err != nil {
		return nil, err
	}
	return &httpbody.HttpBody{ContentType: "application/vnd.schemaregistry.v1+json", Data: []byte(st.Payload)}, nil
}

// ListSchemaVersions answers the subject versions whose schema is the ID.
func (s *SchemaRegistryServer) ListSchemaVersions(_ context.Context, req *srpb.ListSchemaVersionsRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := strings.TrimSuffix(req.GetParent(), "/versions")
	_, p, id, err := s.schemaByID(name, "", "")
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, u := range usedBy(p.reg.context(p.ctx, false), id, req.GetDeleted()) {
		if req.Subject == nil || u["subject"] == req.GetSubject() {
			out = append(out, u)
		}
	}
	return jsonBody(out), nil
}

// ListSubjectsBySchemaId answers the subjects whose versions use the ID.
func (s *SchemaRegistryServer) ListSubjectsBySchemaId(_ context.Context, req *srpb.ListSubjectsBySchemaIdRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := strings.TrimSuffix(req.GetParent(), "/subjects")
	_, p, id, err := s.schemaByID(name, "", "")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []string{}
	for _, u := range usedBy(p.reg.context(p.ctx, false), id, req.GetDeleted()) {
		n := u["subject"].(string)
		if !seen[n] && (req.Subject == nil || n == req.GetSubject()) {
			seen[n] = true
			out = append(out, qualified(p.ctx, n))
		}
	}
	return jsonBody(out), nil
}

// ListSchemaTypes answers the schema types the registry takes.
func (s *SchemaRegistryServer) ListSchemaTypes(_ context.Context, req *srpb.ListSchemaTypesRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.locate(req.GetParent()); err != nil {
		return nil, err
	}
	return jsonBody([]string{srAvro, srProtobuf}), nil
}

// ListSubjects answers the registry's or a context's subjects. A
// registry's listing has every context's subjects, those of a context
// other than the default qualified (:.CONTEXT:SUBJECT); subject_prefix
// keeps those starting with it, and an empty one the default context's.
func (s *SchemaRegistryServer) ListSubjects(_ context.Context, req *srpb.ListSubjectsRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.locate(req.GetParent())
	if err != nil {
		return nil, err
	}
	if p.rest != "" {
		return nil, apierror.InvalidArgument("parent %q must be a schema registry or a context", req.GetParent())
	}
	inContext := strings.Contains(req.GetParent(), "/contexts/")
	out := []string{}
	ctxs := []string{p.ctx}
	if !inContext {
		ctxs = nil
		for c := range p.reg.Contexts {
			ctxs = append(ctxs, c)
		}
		sort.Strings(ctxs)
	}
	for _, c := range ctxs {
		x := p.reg.context(c, false)
		if x == nil {
			continue
		}
		for _, n := range liveSubjects(x, req.GetDeleted()) {
			q := qualified(c, n)
			if req.SubjectPrefix != nil && !inContext {
				if pre := req.GetSubjectPrefix(); pre == "" && c != "" || pre != "" && !strings.HasPrefix(q, pre) {
					continue
				}
			}
			out = append(out, q)
		}
	}
	return jsonBody(out), nil
}

// subjectPath is a subjects/S[/...] name's context, subject and what
// follows it.
func (s *SchemaRegistryServer) subjectPath(name string) (srPath, string, string, error) {
	p, err := s.locate(name)
	if err != nil {
		return p, "", "", err
	}
	if !strings.HasPrefix(p.rest, "subjects/") {
		return p, "", "", apierror.InvalidArgument("name %q must name a subject, .../subjects/{subject}", name)
	}
	sub, tail, _ := strings.Cut(strings.TrimPrefix(p.rest, "subjects/"), "/")
	c, sub, err := subjectIn(p.ctx, sub)
	if err != nil {
		return p, "", "", err
	}
	p.ctx = c
	return p, sub, tail, nil
}

func (x *srContext) subject(n string) *srSubject {
	if x == nil {
		return nil
	}
	return x.Subjects[n]
}

// version finds a subject's version, "latest" or -1 its latest, and the
// deleted versions too with deleted.
func (sub *srSubject) version(v string, deleted bool) (*srVersion, error) {
	if v == "latest" || v == "-1" {
		for i := len(sub.Versions) - 1; i >= 0; i-- {
			if deleted || !sub.Versions[i].Deleted {
				return sub.Versions[i], nil
			}
		}
		return nil, apierror.NotFound("Version latest not found.")
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || n < 1 {
		return nil, apierror.InvalidArgument("The specified version '%s' is not a valid version id. Allowed values are between [1, 2^31-1] and the string \"latest\"", v)
	}
	for _, x := range sub.Versions {
		if x.Version == int32(n) && (deleted || !x.Deleted) {
			return x, nil
		}
	}
	return nil, apierror.NotFound("Version %d not found.", n)
}

func subjectNotFound(n string) error { return apierror.NotFound("Subject '%s' not found.", n) }

// liveVersion is a subject's version by its name's tail, versions/V.
func (s *SchemaRegistryServer) liveVersion(name string, deleted bool) (srPath, string, *srSubject, *srVersion, error) {
	p, subName, tail, err := s.subjectPath(name)
	if err != nil {
		return p, "", nil, nil, err
	}
	if !strings.HasPrefix(tail, "versions/") || strings.Contains(strings.TrimPrefix(tail, "versions/"), "/") {
		return p, "", nil, nil, apierror.InvalidArgument("name %q must name a version, .../subjects/{subject}/versions/{version}", name)
	}
	sub := p.reg.context(p.ctx, false).subject(subName)
	if sub == nil || len(liveVersionsOf(sub, deleted)) == 0 {
		return p, "", nil, nil, subjectNotFound(subName)
	}
	v, err := sub.version(strings.TrimPrefix(tail, "versions/"), deleted)
	return p, subName, sub, v, err
}

func liveVersionsOf(sub *srSubject, deleted bool) []*srVersion {
	var out []*srVersion
	for _, v := range sub.Versions {
		if deleted || !v.Deleted {
			out = append(out, v)
		}
	}
	return out
}

func (p srPath) versionView(subName string, v *srVersion) *srpb.SchemaVersion {
	st := p.reg.context(p.ctx, false).Schemas[v.ID]
	out := &srpb.SchemaVersion{Subject: qualified(p.ctx, subName), VersionId: v.Version, SchemaId: v.ID}
	if st != nil {
		out.SchemaType, out.SchemaPayload, out.References = schemaTypeOf(st.Type), st.Payload, refsPB(st.Refs)
	}
	return out
}

// GetVersion answers a subject's version.
func (s *SchemaRegistryServer) GetVersion(_ context.Context, req *srpb.GetVersionRequest) (*srpb.SchemaVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, _, v, err := s.liveVersion(req.GetName(), req.GetDeleted())
	if err != nil {
		return nil, err
	}
	return p.versionView(subName, v), nil
}

// GetRawSchemaVersion answers a version's schema text alone.
func (s *SchemaRegistryServer) GetRawSchemaVersion(_ context.Context, req *srpb.GetVersionRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, _, v, err := s.liveVersion(strings.TrimSuffix(req.GetName(), "/schema"), req.GetDeleted())
	if err != nil {
		return nil, err
	}
	return &httpbody.HttpBody{ContentType: "application/vnd.schemaregistry.v1+json", Data: []byte(p.versionView(subName, v).GetSchemaPayload())}, nil
}

// ListVersions answers a subject's version numbers.
func (s *SchemaRegistryServer) ListVersions(_ context.Context, req *srpb.ListVersionsRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, tail, err := s.subjectPath(strings.TrimSuffix(req.GetParent(), "/versions"))
	if err != nil {
		return nil, err
	}
	if tail != "" {
		return nil, apierror.InvalidArgument("parent %q must name a subject", req.GetParent())
	}
	sub := p.reg.context(p.ctx, false).subject(subName)
	if sub == nil || len(liveVersionsOf(sub, req.GetDeleted())) == 0 {
		return nil, subjectNotFound(subName)
	}
	out := []int32{}
	for _, v := range liveVersionsOf(sub, req.GetDeleted()) {
		out = append(out, v.Version)
	}
	return jsonBody(out), nil
}

// resolveRefs resolves references, their own references first, each
// once.
func (s *SchemaRegistryServer) resolveRefs(p srPath, refs []srRef) ([]srResolvedRef, error) {
	var out []srResolvedRef
	seen := map[string]bool{}
	var walk func(refs []srRef, depth int) error
	walk = func(refs []srRef, depth int) error {
		if depth > 32 {
			return apierror.InvalidArgument("Invalid schema: references are nested too deeply")
		}
		for _, r := range refs {
			c, subName, err := subjectIn(p.ctx, r.Subject)
			if err != nil {
				return err
			}
			sub := p.reg.context(c, false).subject(subName)
			if sub == nil {
				return apierror.InvalidArgument("Invalid schema: the reference %q names subject '%s', which does not exist", r.Name, r.Subject)
			}
			v, err := sub.version(strconv.Itoa(int(r.Version)), false)
			if r.Version == -1 {
				v, err = sub.version("latest", false)
			}
			if err != nil {
				return apierror.InvalidArgument("Invalid schema: the reference %q names version %d of subject '%s', which does not exist", r.Name, r.Version, r.Subject)
			}
			st := p.reg.context(c, false).Schemas[v.ID]
			key := c + "\x00" + subName + "\x00" + strconv.Itoa(int(v.Version))
			if seen[key] {
				continue
			}
			seen[key] = true
			if err := walk(st.Refs, depth+1); err != nil {
				return err
			}
			out = append(out, srResolvedRef{Name: r.Name, Type: st.Type, Payload: st.Payload})
		}
		return nil
	}
	return out, walk(refs, 0)
}

func refsOf(in []*srpb.Schema_SchemaReference) ([]srRef, error) {
	var out []srRef
	for _, r := range in {
		if r.GetName() == "" || r.GetSubject() == "" {
			return nil, apierror.InvalidArgument("Invalid schema: a reference needs a name and a subject")
		}
		out = append(out, srRef{Name: r.GetName(), Subject: r.GetSubject(), Version: r.GetVersion()})
	}
	return out, nil
}

// parseStored parses a stored schema of context c.
func (s *SchemaRegistryServer) parseStored(p srPath, c string, st *srStored) (*srParsed, error) {
	q := p
	q.ctx = c
	refs, err := s.resolveRefs(q, st.Refs)
	if err != nil {
		return nil, err
	}
	return parseSchema(st.Type, st.Payload, refs, false)
}

// schemaKey is a parsed schema's identity with its references.
func schemaKey(ps *srParsed, refs []srRef) string {
	h := sha256.New()
	h.Write([]byte(ps.typ + "\x00" + ps.identity))
	for _, r := range refs {
		fmt.Fprintf(h, "\x00%s\x00%s\x00%d", r.Name, r.Subject, r.Version)
	}
	return ps.typ + ":" + hex.EncodeToString(h.Sum(nil))
}

// candidate parses a request's schema for subject.
func (s *SchemaRegistryServer) candidate(p srPath, typ srpb.Schema_SchemaType, payload string, in []*srpb.Schema_SchemaReference, normalize bool) (*srParsed, []srRef, error) {
	if strings.TrimSpace(payload) == "" {
		return nil, nil, apierror.InvalidArgument("schema is required")
	}
	refs, err := refsOf(in)
	if err != nil {
		return nil, nil, err
	}
	resolved, err := s.resolveRefs(p, refs)
	if err != nil {
		return nil, nil, err
	}
	ps, err := parseSchema(schemaTypeName(typ), payload, resolved, normalize)
	return ps, refs, err
}

// prior are a subject's live versions' schemas, oldest first.
func (s *SchemaRegistryServer) prior(p srPath, sub *srSubject, upTo int32) ([]*srParsed, error) {
	var out []*srParsed
	if sub == nil {
		return nil, nil
	}
	x := p.reg.context(p.ctx, false)
	for _, v := range sub.Versions {
		if v.Deleted || (upTo > 0 && v.Version > upTo) {
			continue
		}
		ps, err := s.parseStored(p, p.ctx, x.Schemas[v.ID])
		if err != nil {
			return nil, apierror.Internal(err, "parse version %d", v.Version)
		}
		out = append(out, ps)
	}
	return out, nil
}

// LookupVersion answers the subject's version whose schema is the
// request's.
func (s *SchemaRegistryServer) LookupVersion(_ context.Context, req *srpb.LookupVersionRequest) (*srpb.SchemaVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, tail, err := s.subjectPath(req.GetParent())
	if err != nil {
		return nil, err
	}
	if tail != "" {
		return nil, apierror.InvalidArgument("parent %q must name a subject", req.GetParent())
	}
	sub := p.reg.context(p.ctx, false).subject(subName)
	if sub == nil || len(liveVersionsOf(sub, req.GetDeleted())) == 0 {
		return nil, subjectNotFound(subName)
	}
	ps, refs, err := s.candidate(p, req.GetSchemaType(), req.GetSchema(), req.GetReferences(), req.GetNormalize())
	if err != nil {
		return nil, err
	}
	key := schemaKey(ps, refs)
	x := p.reg.context(p.ctx, false)
	vs := liveVersionsOf(sub, req.GetDeleted())
	for i := len(vs) - 1; i >= 0; i-- {
		if st := x.Schemas[vs[i].ID]; st != nil && st.Key == key {
			return p.versionView(subName, vs[i]), nil
		}
	}
	return nil, apierror.NotFound("Schema not found")
}

// writable refuses a change while the subject (or else the registry) is
// READONLY.
func writable(r *srRegistry, sub *srSubject, subName string) error {
	if r.mode(sub) == "READONLY" {
		if subName == "" {
			return apierror.FailedPrecondition("The schema registry is in read-only mode")
		}
		return apierror.FailedPrecondition("Subject %s is in read-only mode", subName)
	}
	return nil
}

// CreateVersion registers a schema under a subject: the ID of an equal
// schema already a live version of the subject, or else a new version,
// once the schema is compatible with the subject's earlier ones.
func (s *SchemaRegistryServer) CreateVersion(_ context.Context, req *srpb.CreateVersionRequest) (*srpb.CreateVersionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, tail, err := s.subjectPath(strings.TrimSuffix(req.GetParent(), "/versions"))
	if err != nil {
		return nil, err
	}
	if tail != "" {
		return nil, apierror.InvalidArgument("parent %q must name a subject", req.GetParent())
	}
	x := p.reg.context(p.ctx, false)
	sub := x.subject(subName)
	if err := writable(p.reg, sub, subName); err != nil {
		return nil, err
	}
	ps, refs, err := s.candidate(p, req.GetSchemaType(), req.GetSchema(), req.GetReferences(), req.GetNormalize())
	if err != nil {
		return nil, err
	}
	key := schemaKey(ps, refs)
	if sub != nil {
		for _, v := range sub.Versions {
			if st := x.Schemas[v.ID]; !v.Deleted && st != nil && st.Key == key && (req.Version == nil || req.GetVersion() == v.Version) {
				return &srpb.CreateVersionResponse{Id: v.ID}, nil
			}
		}
	}
	if p.reg.mode(sub) != "IMPORT" {
		prev, err := s.prior(p, sub, 0)
		if err != nil {
			return nil, err
		}
		if msgs := compatible(p.reg.compat(sub), ps, prev); len(msgs) > 0 {
			return nil, apierror.FailedPrecondition("Schema being registered is incompatible with an earlier schema for subject \"%s\", details: [%s]", subName, strings.Join(msgs, "; "))
		}
	}
	if x == nil {
		x = p.reg.context(p.ctx, true)
	}
	payload := req.GetSchema()
	if req.GetNormalize() && ps.typ == srAvro {
		payload = ps.avro.String()
	}
	id := int32(0)
	if req.Id != nil && req.GetId() > 0 {
		id = req.GetId()
		if st, ok := x.Schemas[id]; ok && st.Key != key {
			return nil, apierror.AlreadyExists("Schema ID %d is already used by a different schema", id)
		}
	} else {
		for _, n := range sortedIDs(x) {
			if x.Schemas[n].Key == key {
				id = n
				break
			}
		}
	}
	if id == 0 {
		id = x.NextID
	}
	if id >= x.NextID {
		x.NextID = id + 1
	}
	if _, ok := x.Schemas[id]; !ok {
		x.Schemas[id] = &srStored{Type: ps.typ, Payload: payload, Refs: refs, Key: key}
	}
	if sub == nil {
		sub = &srSubject{}
		x.Subjects[subName] = sub
	}
	next := int32(1)
	for _, v := range sub.Versions {
		if v.Version >= next {
			next = v.Version + 1
		}
	}
	if req.Version != nil && req.GetVersion() > 0 {
		for _, v := range sub.Versions {
			if v.Version == req.GetVersion() {
				return nil, apierror.AlreadyExists("Version %d of subject '%s' already exists", v.Version, subName)
			}
		}
		next = req.GetVersion()
	}
	sub.Versions = append(sub.Versions, &srVersion{Version: next, ID: id})
	sort.Slice(sub.Versions, func(i, j int) bool { return sub.Versions[i].Version < sub.Versions[j].Version })
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return &srpb.CreateVersionResponse{Id: id}, nil
}

func sortedIDs(x *srContext) []int32 {
	out := make([]int32, 0, len(x.Schemas))
	for n := range x.Schemas {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// referenced is whether a live version of the context references
// subject's version v.
func referenced(r *srRegistry, ctx, subName string, v int32) bool {
	for c, x := range r.Contexts {
		for _, sub := range x.Subjects {
			for _, sv := range sub.Versions {
				if sv.Deleted {
					continue
				}
				for _, ref := range x.Schemas[sv.ID].Refs {
					rc, rs, err := subjectIn(c, ref.Subject)
					if err == nil && rc == ctx && rs == subName && (ref.Version == v || ref.Version == -1) {
						return true
					}
				}
			}
		}
	}
	return false
}

// dropUnused deletes the context's schemas no version uses.
func dropUnused(x *srContext) {
	used := map[int32]bool{}
	for _, sub := range x.Subjects {
		for _, v := range sub.Versions {
			used[v.ID] = true
		}
	}
	for id := range x.Schemas {
		if !used[id] {
			delete(x.Schemas, id)
		}
	}
}

// DeleteVersion soft deletes a version, or hard deletes one soft deleted
// already; it answers the version's number.
func (s *SchemaRegistryServer) DeleteVersion(_ context.Context, req *srpb.DeleteVersionRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, sub, v, err := s.liveVersion(req.GetName(), req.GetPermanent())
	if err != nil {
		return nil, err
	}
	if err := writable(p.reg, sub, subName); err != nil {
		return nil, err
	}
	if referenced(p.reg, p.ctx, subName, v.Version) {
		return nil, apierror.FailedPrecondition("One or more references exist to the schema {subject=%s, version=%d}", subName, v.Version)
	}
	switch {
	case req.GetPermanent() && !v.Deleted:
		return nil, apierror.FailedPrecondition("Version %d of subject '%s' must be soft-deleted first", v.Version, subName)
	case req.GetPermanent():
		var keep []*srVersion
		for _, x := range sub.Versions {
			if x != v {
				keep = append(keep, x)
			}
		}
		sub.Versions = keep
		x := p.reg.context(p.ctx, false)
		if len(sub.Versions) == 0 {
			delete(x.Subjects, subName)
		}
		dropUnused(x)
	default:
		v.Deleted = true
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return jsonBody(v.Version), nil
}

// DeleteSubject soft deletes every version of a subject, or hard deletes
// a subject soft deleted already; it answers the versions' numbers.
func (s *SchemaRegistryServer) DeleteSubject(_ context.Context, req *srpb.DeleteSubjectRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, tail, err := s.subjectPath(req.GetName())
	if err != nil {
		return nil, err
	}
	if tail != "" {
		return nil, apierror.InvalidArgument("name %q must name a subject", req.GetName())
	}
	x := p.reg.context(p.ctx, false)
	sub := x.subject(subName)
	if sub == nil || len(sub.Versions) == 0 {
		return nil, subjectNotFound(subName)
	}
	if err := writable(p.reg, sub, subName); err != nil {
		return nil, err
	}
	live := liveVersionsOf(sub, false)
	if !req.GetPermanent() && len(live) == 0 {
		return nil, apierror.NotFound("Subject '%s' was soft deleted. Set permanent=true to delete permanently", subName)
	}
	if req.GetPermanent() && len(live) > 0 {
		return nil, apierror.FailedPrecondition("Subject '%s' was not deleted first before being permanently deleted", subName)
	}
	out := []int32{}
	for _, v := range sub.Versions {
		if referenced(p.reg, p.ctx, subName, v.Version) {
			return nil, apierror.FailedPrecondition("One or more references exist to the schema {subject=%s, version=%d}", subName, v.Version)
		}
	}
	for _, v := range sub.Versions {
		out = append(out, v.Version)
		v.Deleted = true
	}
	if req.GetPermanent() {
		delete(x.Subjects, subName)
		dropUnused(x)
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return jsonBody(out), nil
}

// ListReferencedSchemas answers the IDs of the schemas that reference a
// subject's version.
func (s *SchemaRegistryServer) ListReferencedSchemas(_ context.Context, req *srpb.ListReferencedSchemasRequest) (*httpbody.HttpBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, _, v, err := s.liveVersion(strings.TrimSuffix(req.GetParent(), "/referencedby"), false)
	if err != nil {
		return nil, err
	}
	seen := map[int32]bool{}
	out := []int32{}
	for c, x := range p.reg.Contexts {
		for _, id := range sortedIDs(x) {
			for _, ref := range x.Schemas[id].Refs {
				rc, rs, err := subjectIn(c, ref.Subject)
				if err == nil && rc == p.ctx && rs == subName && ref.Version == v.Version && !seen[id] {
					seen[id] = true
					out = append(out, id)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return jsonBody(out), nil
}

// CheckCompatibility checks a schema against a subject's version, or
// (.../versions) the versions its compatibility level names.
func (s *SchemaRegistryServer) CheckCompatibility(_ context.Context, req *srpb.CheckCompatibilityRequest) (*srpb.CheckCompatibilityResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.locate(req.GetName())
	if err != nil {
		return nil, err
	}
	rest := strings.TrimPrefix(p.rest, "compatibility/")
	if rest == p.rest || !strings.HasPrefix(rest, "subjects/") {
		return nil, apierror.InvalidArgument("name %q must be .../compatibility/subjects/{subject}/versions[/{version}]", req.GetName())
	}
	subPart, tail, _ := strings.Cut(strings.TrimPrefix(rest, "subjects/"), "/")
	c, subName, err := subjectIn(p.ctx, subPart)
	if err != nil {
		return nil, err
	}
	p.ctx = c
	if tail != "versions" && !strings.HasPrefix(tail, "versions/") {
		return nil, apierror.InvalidArgument("name %q must be .../compatibility/subjects/{subject}/versions[/{version}]", req.GetName())
	}
	sub := p.reg.context(p.ctx, false).subject(subName)
	ps, _, err := s.candidate(p, req.GetSchemaType(), req.GetSchema(), req.GetReferences(), false)
	if err != nil {
		return nil, err
	}
	level := p.reg.compat(sub)
	var prev []*srParsed
	if tail == "versions" {
		if prev, err = s.prior(p, sub, 0); err != nil {
			return nil, err
		}
	} else {
		if sub == nil || len(liveVersionsOf(sub, false)) == 0 {
			return nil, subjectNotFound(subName)
		}
		v, err := sub.version(strings.TrimPrefix(tail, "versions/"), false)
		if err != nil {
			return nil, err
		}
		one, err := s.parseStored(p, p.ctx, p.reg.context(p.ctx, false).Schemas[v.ID])
		if err != nil {
			return nil, err
		}
		prev = []*srParsed{one}
		level = strings.TrimSuffix(level, "_TRANSITIVE")
	}
	msgs := compatible(level, ps, prev)
	out := &srpb.CheckCompatibilityResponse{IsCompatible: len(msgs) == 0}
	if req.GetVerbose() {
		out.Messages = msgs
	}
	return out, nil
}

// configPath is a config/[SUBJECT] or mode/[SUBJECT] name's registry and
// subject ("" the registry's own).
func (s *SchemaRegistryServer) configPath(name, kind string) (srPath, string, error) {
	p, err := s.locate(name)
	if err != nil {
		return p, "", err
	}
	if p.rest == kind {
		return p, "", nil
	}
	if !strings.HasPrefix(p.rest, kind+"/") {
		return p, "", apierror.InvalidArgument("name %q must be .../schemaRegistries/{schema_registry}/%s[/{subject}]", name, kind)
	}
	c, subName, err := subjectIn(p.ctx, strings.TrimPrefix(p.rest, kind+"/"))
	if err != nil {
		return p, "", err
	}
	p.ctx = c
	return p, subName, nil
}

func compatPB(c string) *srpb.SchemaConfig_CompatibilityType {
	v := srpb.SchemaConfig_CompatibilityType(srpb.SchemaConfig_CompatibilityType_value[c])
	return &v
}

// GetSchemaConfig answers the registry's or a subject's compatibility.
func (s *SchemaRegistryServer) GetSchemaConfig(_ context.Context, req *srpb.GetSchemaConfigRequest) (*srpb.SchemaConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, err := s.configPath(req.GetName(), "config")
	if err != nil {
		return nil, err
	}
	f := false
	if subName == "" {
		return &srpb.SchemaConfig{Compatibility: compatPB(p.reg.compat(nil)), Normalize: &f}, nil
	}
	sub := p.reg.context(p.ctx, false).subject(subName)
	if sub == nil || sub.Compatibility == "" {
		if req.GetDefaultToGlobal() {
			return &srpb.SchemaConfig{Compatibility: compatPB(p.reg.compat(nil)), Normalize: &f}, nil
		}
		return nil, apierror.NotFound("Subject '%s' does not have subject-level compatibility configured", subName)
	}
	return &srpb.SchemaConfig{Compatibility: compatPB(sub.Compatibility)}, nil
}

// UpdateSchemaConfig sets the registry's or a subject's compatibility.
// normalize is not supported ("Configuration values: Normalize and
// Alias", schema-registry-overview).
func (s *SchemaRegistryServer) UpdateSchemaConfig(_ context.Context, req *srpb.UpdateSchemaConfigRequest) (*srpb.SchemaConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, err := s.configPath(req.GetName(), "config")
	if err != nil {
		return nil, err
	}
	if req.GetNormalize() {
		return nil, apierror.InvalidArgument("normalize is not supported")
	}
	x := p.reg.context(p.ctx, false)
	sub := x.subject(subName)
	if err := writable(p.reg, sub, subName); err != nil {
		return nil, err
	}
	if subName == "" {
		if req.Compatibility == nil {
			return nil, apierror.InvalidArgument("compatibility is required for a schema registry's config")
		}
		p.reg.Compatibility = req.GetCompatibility().String()
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return &srpb.SchemaConfig{Compatibility: compatPB(p.reg.Compatibility)}, nil
	}
	if sub == nil {
		// A subject's config may precede its first version.
		x = p.reg.context(p.ctx, true)
		sub = &srSubject{}
		x.Subjects[subName] = sub
	}
	sub.Compatibility = ""
	if req.Compatibility != nil {
		sub.Compatibility = req.GetCompatibility().String()
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	out := &srpb.SchemaConfig{}
	if sub.Compatibility != "" {
		out.Compatibility = compatPB(sub.Compatibility)
	}
	return out, nil
}

// DeleteSchemaConfig removes a subject's compatibility, which then
// follows the registry's, and answers what it was; the registry's own is
// reset to BACKWARD.
func (s *SchemaRegistryServer) DeleteSchemaConfig(_ context.Context, req *srpb.DeleteSchemaConfigRequest) (*srpb.SchemaConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, err := s.configPath(req.GetName(), "config")
	if err != nil {
		return nil, err
	}
	x := p.reg.context(p.ctx, false)
	sub := x.subject(subName)
	if err := writable(p.reg, sub, subName); err != nil {
		return nil, err
	}
	if subName == "" {
		was := p.reg.compat(nil)
		p.reg.Compatibility = ""
		return &srpb.SchemaConfig{Compatibility: compatPB(was)}, s.saveLocked()
	}
	if sub == nil || sub.Compatibility == "" {
		return nil, apierror.NotFound("Subject '%s' does not have subject-level compatibility configured", subName)
	}
	was := sub.Compatibility
	sub.Compatibility = ""
	if len(sub.Versions) == 0 && sub.Mode == "" {
		delete(x.Subjects, subName)
	}
	return &srpb.SchemaConfig{Compatibility: compatPB(was)}, s.saveLocked()
}

// GetSchemaMode answers the registry's mode, or a subject's (NONE when it
// follows the registry's).
func (s *SchemaRegistryServer) GetSchemaMode(_ context.Context, req *srpb.GetSchemaModeRequest) (*srpb.SchemaMode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, err := s.configPath(req.GetName(), "mode")
	if err != nil {
		return nil, err
	}
	if subName == "" {
		return &srpb.SchemaMode{Mode: srpb.SchemaMode_ModeType(srpb.SchemaMode_ModeType_value[p.reg.mode(nil)])}, nil
	}
	sub := p.reg.context(p.ctx, false).subject(subName)
	if sub == nil || sub.Mode == "" {
		return &srpb.SchemaMode{Mode: srpb.SchemaMode_NONE}, nil
	}
	return &srpb.SchemaMode{Mode: srpb.SchemaMode_ModeType(srpb.SchemaMode_ModeType_value[sub.Mode])}, nil
}

// UpdateSchemaMode sets the registry's or a subject's mode. IMPORT needs
// no schemas registered where it applies.
func (s *SchemaRegistryServer) UpdateSchemaMode(_ context.Context, req *srpb.UpdateSchemaModeRequest) (*srpb.SchemaMode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, subName, err := s.configPath(req.GetName(), "mode")
	if err != nil {
		return nil, err
	}
	mode := req.GetMode()
	if mode == srpb.SchemaMode_NONE {
		return nil, apierror.InvalidArgument("mode is required: READONLY, READWRITE or IMPORT")
	}
	x := p.reg.context(p.ctx, false)
	sub := x.subject(subName)
	if mode == srpb.SchemaMode_IMPORT {
		has := false
		if subName == "" {
			for _, c := range p.reg.Contexts {
				has = has || len(liveSubjects(c, true)) > 0
			}
		} else {
			has = sub != nil && len(sub.Versions) > 0
		}
		if has {
			return nil, apierror.FailedPrecondition("Cannot import since found existing subjects")
		}
	}
	if subName == "" {
		p.reg.Mode = mode.String()
	} else {
		if sub == nil {
			x = p.reg.context(p.ctx, true)
			sub = &srSubject{}
			x.Subjects[subName] = sub
		}
		sub.Mode = mode.String()
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return &srpb.SchemaMode{Mode: mode}, nil
}

// DeleteSchemaMode is not supported ("API methods: ... DeleteSchemaMode",
// schema-registry-overview, read 2026-12-02).
func (s *SchemaRegistryServer) DeleteSchemaMode(context.Context, *srpb.DeleteSchemaModeRequest) (*srpb.SchemaMode, error) {
	return nil, apierror.Unimplemented("DeleteSchemaMode is not supported")
}

// Subjects answers a registry's subjects, versions and schemas, for the
// console: each subject's qualified name with its live versions.
func (s *SchemaRegistryServer) Subjects(name string) (map[string][]*srpb.SchemaVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.locate(name)
	if err != nil {
		return nil, err
	}
	out := map[string][]*srpb.SchemaVersion{}
	for c, x := range p.reg.Contexts {
		q := p
		q.ctx = c
		for _, n := range liveSubjects(x, false) {
			for _, v := range liveVersionsOf(x.Subjects[n], false) {
				out[qualified(c, n)] = append(out[qualified(c, n)], proto.Clone(q.versionView(n, v)).(*srpb.SchemaVersion))
			}
		}
	}
	return out, nil
}

// SchemaRegistryState is the registries' state file beside the
// clusters' state file.
func SchemaRegistryState(clusters string) string {
	if clusters == "" {
		return ""
	}
	return strings.TrimSuffix(clusters, filepath.Ext(clusters)) + "-schemaregistries.json"
}
