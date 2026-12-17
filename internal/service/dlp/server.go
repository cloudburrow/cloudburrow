// Package dlp serves Sensitive Data Protection's DLP API v2
// (dlp.googleapis.com, #2571): inspection templates and de-identification
// templates, and the content methods that use them (content:inspect,
// content:deidentify, content:reidentify) on text and on tables, with the
// built-in infoTypes Detectors lists, custom regular expression and word
// list infoTypes, inspection rule sets and every primitive transformation
// but image redaction. Google's Dataflow template
// Stream_DLP_GCS_Text_to_BigQuery_Flex calls DeidentifyContent with a
// de-identification template and, optionally, an inspection template.
//
// Read from Google's public docs on 2026-12-16:
// https://docs.cloud.google.com/sensitive-data-protection/docs/reference/rest/v2/projects.content/deidentify,
// .../projects.deidentifyTemplates, .../projects.inspectTemplates,
// .../InspectConfig, .../infoTypes/list and
// https://docs.cloud.google.com/sensitive-data-protection/docs/infotypes-reference.
//
// Not served (501): image redaction (RedactImage and image items), DLP
// jobs, job triggers, stored infoTypes, discovery configurations,
// connections and data profiles.
package dlp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/dlp/apiv2/dlppb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/paging"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// Service is the API's name.
const Service = "dlp.googleapis.com"

// Package is the API's proto package, whose HTTP bindings are transcoded.
const Package = "google.privacy.dlp.v2"

// keyPrefix prefixes the store keys of the templates.
const keyPrefix = "dlp/"

// Unwrapper decrypts a KMS-wrapped data key (CryptoKey.kms_wrapped) with
// the named Cloud KMS key, as Cloud KMS's Decrypt does.
type Unwrapper func(ctx context.Context, cryptoKeyName string, wrapped []byte) ([]byte, error)

// Server is the DLP API.
type Server struct {
	pb.UnimplementedDlpServiceServer
	st  store.Store
	now func() time.Time
	// Unwrap decrypts kms_wrapped keys; nil refuses them.
	Unwrap Unwrapper

	mu sync.Mutex
}

// NewServer keeps the templates in st.
func NewServer(st store.Store) *Server {
	return &Server{st: st, now: time.Now}
}

// Register registers the gRPC service.
func (s *Server) Register(g *grpc.Server) { pb.RegisterDlpServiceServer(g, s) }

// Desc is the gRPC service's description.
func Desc() *grpc.ServiceDesc { return &pb.DlpService_ServiceDesc }

// kinds of template, as their resource names spell them.
const (
	deidKind    = "deidentifyTemplates"
	inspectKind = "inspectTemplates"
)

// templateID is a template ID's form: "[a-zA-Z\d-_]+", at most 100
// characters (the create methods' templateId).
var templateID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)

// parent is a parsed parent: projects/P or organizations/O, with or
// without /locations/L.
type parent struct {
	container string // projects/P or organizations/O
	location  string // "" when the parent names none
}

func (p parent) String() string {
	if p.location == "" {
		return p.container
	}
	return p.container + "/locations/" + p.location
}

// loc is the location the parent's resources live in: global when it
// names none.
func (p parent) loc() string {
	if p.location == "" {
		return "global"
	}
	return p.location
}

func parseParent(s string) (parent, error) {
	parts := strings.Split(s, "/")
	if len(parts) != 2 && len(parts) != 4 {
		return parent{}, status.Errorf(codes.InvalidArgument, "Invalid parent %q: it must be projects/PROJECT_ID, organizations/ORG_ID, or either followed by /locations/LOCATION_ID.", s)
	}
	if (parts[0] != "projects" && parts[0] != "organizations") || parts[1] == "" {
		return parent{}, status.Errorf(codes.InvalidArgument, "Invalid parent %q: it must be projects/PROJECT_ID, organizations/ORG_ID, or either followed by /locations/LOCATION_ID.", s)
	}
	p := parent{container: parts[0] + "/" + parts[1]}
	if len(parts) == 4 {
		if parts[2] != "locations" || parts[3] == "" {
			return parent{}, status.Errorf(codes.InvalidArgument, "Invalid parent %q: it must be projects/PROJECT_ID, organizations/ORG_ID, or either followed by /locations/LOCATION_ID.", s)
		}
		p.location = parts[3]
	}
	return p, nil
}

// parseName splits a template's name into its parent and ID.
func parseName(name, kind string) (parent, string, error) {
	i := strings.LastIndex(name, "/"+kind+"/")
	if i < 0 {
		return parent{}, "", status.Errorf(codes.InvalidArgument, "Invalid template name %q: it must be PARENT/%s/TEMPLATE_ID.", name, kind)
	}
	p, err := parseParent(name[:i])
	if err != nil {
		return parent{}, "", err
	}
	id := name[i+len(kind)+2:]
	if !templateID.MatchString(id) {
		return parent{}, "", status.Errorf(codes.InvalidArgument, "Invalid template name %q: the template ID must match [a-zA-Z\\d-_]+ and be at most 100 characters.", name)
	}
	return p, id, nil
}

// key is a template's store key: projects/P/deidentifyTemplates/x and
// projects/P/locations/global/deidentifyTemplates/x are the same template.
func key(kind string, p parent, id string) string {
	return keyPrefix + kind + "/" + p.container + "/" + p.loc() + "/" + id
}

func listPrefix(kind string, p parent) string {
	return keyPrefix + kind + "/" + p.container + "/" + p.loc() + "/"
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// template is either kind, as stored.
type template interface {
	proto.Message
	GetName() string
	GetCreateTime() *timestamppb.Timestamp
	GetUpdateTime() *timestamppb.Timestamp
	GetDisplayName() string
}

func (s *Server) load(k string, into proto.Message) error {
	b, err := s.st.Get(k)
	if err != nil {
		return err
	}
	return protojson.Unmarshal(b, into)
}

func (s *Server) save(k string, m proto.Message) error {
	b, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	return s.st.Put(k, b)
}

func notFound(kind, name string) error {
	what := "DeidentifyTemplate"
	if kind == inspectKind {
		what = "InspectTemplate"
	}
	return status.Errorf(codes.NotFound, "%s %s not found.", what, name)
}

// create stores t, named from parent and the requested ID.
func (s *Server) create(kind, parentName, id string, t template, setName func(string), setTimes func(c, u *timestamppb.Timestamp)) error {
	p, err := parseParent(parentName)
	if err != nil {
		return err
	}
	if id == "" {
		id = newID()
	} else if !templateID.MatchString(id) {
		return status.Errorf(codes.InvalidArgument, "Invalid template_id %q: it must match [a-zA-Z\\d-_]+ and be at most 100 characters.", id)
	}
	name := p.String() + "/" + kind + "/" + id
	k := key(kind, p, id)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.st.Get(k); err == nil {
		return status.Errorf(codes.AlreadyExists, "Template %s already exists.", name)
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	now := timestamppb.New(s.now().UTC())
	setName(name)
	setTimes(now, now)
	return s.save(k, t)
}

// get loads the template a name names into t.
func (s *Server) get(kind, name string, t proto.Message) error {
	p, id, err := parseName(name, kind)
	if err != nil {
		return err
	}
	if err := s.load(key(kind, p, id), t); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return notFound(kind, name)
		}
		return err
	}
	return nil
}

func (s *Server) remove(kind, name string) error {
	p, id, err := parseName(name, kind)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.st.Delete(key(kind, p, id)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return notFound(kind, name)
		}
		return err
	}
	return nil
}

// list returns the templates under parent, ordered and paged.
func list[T template](s *Server, kind, parentName, orderBy, token string, size int32, fresh func() T) ([]T, string, error) {
	p, err := parseParent(parentName)
	if err != nil {
		return nil, "", err
	}
	keys, err := s.st.List(listPrefix(kind, p))
	if err != nil {
		return nil, "", err
	}
	var all []T
	for _, k := range keys {
		t := fresh()
		if err := s.load(k, t); err != nil {
			return nil, "", err
		}
		all = append(all, t)
	}
	less, err := orderFunc[T](orderBy)
	if err != nil {
		return nil, "", err
	}
	sort.SliceStable(all, func(i, j int) bool { return less(all[i], all[j]) })
	if size < 0 {
		return nil, "", status.Error(codes.InvalidArgument, "page_size must not be negative.")
	}
	n := int(size)
	if n == 0 || n > 1000 {
		n = 1000
	}
	scope := parentName + "|" + orderBy
	after, err := paging.DecodeToken(scope, token)
	if err != nil {
		return nil, "", status.Errorf(codes.InvalidArgument, "Invalid page_token: %v", err)
	}
	start := 0
	if after != "" {
		if start, err = strconv.Atoi(after); err != nil || start < 0 {
			return nil, "", status.Error(codes.InvalidArgument, "Invalid page_token.")
		}
	}
	start = min(start, len(all))
	end := min(start+n, len(all))
	next := ""
	if end < len(all) {
		next = paging.EncodeToken(scope, strconv.Itoa(end))
	}
	return all[start:end], next, nil
}

// orderFunc parses order_by: a comma-separated list of create_time,
// update_time, name and display_name, each optionally followed by asc or
// desc. The default is by name.
func orderFunc[T template](orderBy string) (func(a, b T) bool, error) {
	type key struct {
		field string
		desc  bool
	}
	var keys []key
	for _, part := range strings.Split(orderBy, ",") {
		f := strings.Fields(part)
		if len(f) == 0 {
			continue
		}
		k := key{field: f[0]}
		if len(f) > 2 || (len(f) == 2 && f[1] != "asc" && f[1] != "desc") {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid order_by %q.", orderBy)
		}
		k.desc = len(f) == 2 && f[1] == "desc"
		switch k.field {
		case "create_time", "update_time", "name", "display_name":
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Invalid order_by field %q: supported fields are create_time, update_time, name and display_name.", k.field)
		}
		keys = append(keys, k)
	}
	keys = append(keys, key{field: "name"})
	return func(a, b T) bool {
		for _, k := range keys {
			c := 0
			switch k.field {
			case "create_time":
				c = a.GetCreateTime().AsTime().Compare(b.GetCreateTime().AsTime())
			case "update_time":
				c = a.GetUpdateTime().AsTime().Compare(b.GetUpdateTime().AsTime())
			case "name":
				c = strings.Compare(a.GetName(), b.GetName())
			case "display_name":
				c = strings.Compare(a.GetDisplayName(), b.GetDisplayName())
			}
			if k.desc {
				c = -c
			}
			if c != 0 {
				return c < 0
			}
		}
		return false
	}, nil
}

// ResetProject deletes a project's templates, or every template when
// project is "".
func (s *Server) ResetProject(project string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for _, kind := range []string{deidKind, inspectKind} {
		prefix := keyPrefix + kind + "/"
		if project != "" {
			prefix += "projects/" + project + "/"
		}
		ks, err := s.st.List(prefix)
		if err != nil {
			return err
		}
		keys = append(keys, ks...)
	}
	for _, k := range keys {
		if err := s.st.Delete(k); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// --- De-identification templates.

func (s *Server) CreateDeidentifyTemplate(_ context.Context, req *pb.CreateDeidentifyTemplateRequest) (*pb.DeidentifyTemplate, error) {
	t := proto.Clone(req.GetDeidentifyTemplate()).(*pb.DeidentifyTemplate)
	if t == nil || t.GetDeidentifyConfig() == nil {
		return nil, status.Error(codes.InvalidArgument, "deidentify_template.deidentify_config is required.")
	}
	if err := validateDeidentifyConfig(t.GetDeidentifyConfig(), false); err != nil {
		return nil, err
	}
	err := s.create(deidKind, req.GetParent(), req.GetTemplateId(), t, func(n string) { t.Name = n },
		func(c, u *timestamppb.Timestamp) { t.CreateTime, t.UpdateTime = c, u })
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (s *Server) GetDeidentifyTemplate(_ context.Context, req *pb.GetDeidentifyTemplateRequest) (*pb.DeidentifyTemplate, error) {
	t := &pb.DeidentifyTemplate{}
	if err := s.get(deidKind, req.GetName(), t); err != nil {
		return nil, err
	}
	return t, nil
}

func (s *Server) ListDeidentifyTemplates(_ context.Context, req *pb.ListDeidentifyTemplatesRequest) (*pb.ListDeidentifyTemplatesResponse, error) {
	ts, next, err := list(s, deidKind, req.GetParent(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func() *pb.DeidentifyTemplate { return &pb.DeidentifyTemplate{} })
	if err != nil {
		return nil, err
	}
	return &pb.ListDeidentifyTemplatesResponse{DeidentifyTemplates: ts, NextPageToken: next}, nil
}

func (s *Server) UpdateDeidentifyTemplate(_ context.Context, req *pb.UpdateDeidentifyTemplateRequest) (*pb.DeidentifyTemplate, error) {
	p, id, err := parseName(req.GetName(), deidKind)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &pb.DeidentifyTemplate{}
	k := key(deidKind, p, id)
	if err := s.load(k, t); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFound(deidKind, req.GetName())
		}
		return nil, err
	}
	in := req.GetDeidentifyTemplate()
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"display_name", "description", "deidentify_config"}
	}
	for _, path := range paths {
		switch path {
		case "display_name", "displayName":
			t.DisplayName = in.GetDisplayName()
		case "description":
			t.Description = in.GetDescription()
		case "deidentify_config", "deidentifyConfig":
			if in.GetDeidentifyConfig() == nil {
				return nil, status.Error(codes.InvalidArgument, "deidentify_template.deidentify_config is required.")
			}
			if err := validateDeidentifyConfig(in.GetDeidentifyConfig(), false); err != nil {
				return nil, err
			}
			t.DeidentifyConfig = in.GetDeidentifyConfig()
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Invalid update_mask path %q: supported paths are display_name, description and deidentify_config.", path)
		}
	}
	t.UpdateTime = timestamppb.New(s.now().UTC())
	if err := s.save(k, t); err != nil {
		return nil, err
	}
	return t, nil
}

func (s *Server) DeleteDeidentifyTemplate(_ context.Context, req *pb.DeleteDeidentifyTemplateRequest) (*emptypb.Empty, error) {
	if err := s.remove(deidKind, req.GetName()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// --- Inspection templates.

func (s *Server) CreateInspectTemplate(_ context.Context, req *pb.CreateInspectTemplateRequest) (*pb.InspectTemplate, error) {
	t := proto.Clone(req.GetInspectTemplate()).(*pb.InspectTemplate)
	if t == nil {
		return nil, status.Error(codes.InvalidArgument, "inspect_template is required.")
	}
	if _, err := compileInspect(t.GetInspectConfig()); err != nil {
		return nil, err
	}
	err := s.create(inspectKind, req.GetParent(), req.GetTemplateId(), t, func(n string) { t.Name = n },
		func(c, u *timestamppb.Timestamp) { t.CreateTime, t.UpdateTime = c, u })
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (s *Server) GetInspectTemplate(_ context.Context, req *pb.GetInspectTemplateRequest) (*pb.InspectTemplate, error) {
	t := &pb.InspectTemplate{}
	if err := s.get(inspectKind, req.GetName(), t); err != nil {
		return nil, err
	}
	return t, nil
}

func (s *Server) ListInspectTemplates(_ context.Context, req *pb.ListInspectTemplatesRequest) (*pb.ListInspectTemplatesResponse, error) {
	ts, next, err := list(s, inspectKind, req.GetParent(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func() *pb.InspectTemplate { return &pb.InspectTemplate{} })
	if err != nil {
		return nil, err
	}
	return &pb.ListInspectTemplatesResponse{InspectTemplates: ts, NextPageToken: next}, nil
}

func (s *Server) UpdateInspectTemplate(_ context.Context, req *pb.UpdateInspectTemplateRequest) (*pb.InspectTemplate, error) {
	p, id, err := parseName(req.GetName(), inspectKind)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &pb.InspectTemplate{}
	k := key(inspectKind, p, id)
	if err := s.load(k, t); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFound(inspectKind, req.GetName())
		}
		return nil, err
	}
	in := req.GetInspectTemplate()
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"display_name", "description", "inspect_config"}
	}
	for _, path := range paths {
		switch path {
		case "display_name", "displayName":
			t.DisplayName = in.GetDisplayName()
		case "description":
			t.Description = in.GetDescription()
		case "inspect_config", "inspectConfig":
			if _, err := compileInspect(in.GetInspectConfig()); err != nil {
				return nil, err
			}
			t.InspectConfig = in.GetInspectConfig()
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Invalid update_mask path %q: supported paths are display_name, description and inspect_config.", path)
		}
	}
	t.UpdateTime = timestamppb.New(s.now().UTC())
	if err := s.save(k, t); err != nil {
		return nil, err
	}
	return t, nil
}

func (s *Server) DeleteInspectTemplate(_ context.Context, req *pb.DeleteInspectTemplateRequest) (*emptypb.Empty, error) {
	if err := s.remove(inspectKind, req.GetName()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// --- Not served here.

func (s *Server) RedactImage(context.Context, *pb.RedactImageRequest) (*pb.RedactImageResponse, error) {
	return nil, status.Error(codes.Unimplemented, "RedactImage is not implemented by CloudBurrow (#3042): image redaction needs optical character recognition and object detection.")
}

// Templates are every template of a kind under a project, for the console.
func (s *Server) DeidentifyTemplates(project string) ([]*pb.DeidentifyTemplate, error) {
	var out []*pb.DeidentifyTemplate
	keys, err := s.st.List(keyPrefix + deidKind + "/projects/" + project + "/")
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		t := &pb.DeidentifyTemplate{}
		if err := s.load(k, t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// InspectTemplates are a project's inspection templates, for the console.
func (s *Server) InspectTemplates(project string) ([]*pb.InspectTemplate, error) {
	var out []*pb.InspectTemplate
	keys, err := s.st.List(keyPrefix + inspectKind + "/projects/" + project + "/")
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		t := &pb.InspectTemplate{}
		if err := s.load(k, t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// errorf is an INVALID_ARGUMENT error.
func errorf(format string, args ...any) error {
	return status.Error(codes.InvalidArgument, fmt.Sprintf(format, args...))
}
