package vertexai

// The resources of Agent Platform's Tensorboard (tensorboard.go), Feature
// Store (featurestore.go, featureonline.go) and RAG Engine (rag.go) APIs
// (#2402), kept in one store with the instance's state: each resource is
// its proto message, by resource name, and a collection's documented
// rules (its ID pattern, the fields an update may change, what its list
// filters on) are an apKind. Their data, a time series' points, a feature
// view's synced rows and a RAG file's chunks, are kept beside them.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/lro"
)

// apKind is one collection's documented rules.
type apKind struct {
	// title is the resource's name in messages ("Tensorboard"), coll its
	// collection ("tensorboards"), field the request field holding it
	// ("tensorboard").
	title, coll, field string
	// parent is the parent's kind; nil for projects/*/locations/*.
	parent *apKind
	// id is the ID's pattern and idRule its documented wording; genID
	// makes a numeric ID when the request gives none.
	id     *regexp.Regexp
	idRule string
	genID  bool
	// mutable are the fields an update may change.
	mutable []string
	// filter are the fields its list filters and orders on.
	filter []string
	// orderID is the resource ID's name in order_by ("feature_id"), which
	// Feature Store's lists document beside create_time and update_time;
	// it orders by the name, the same within one parent.
	orderID string
}

// apData is a resource's data, kept beside it.
type apData struct {
	// Points are a time series' points, by step.
	Points map[int64]json.RawMessage `json:"points,omitempty"`
	// Blobs are a blob sequence time series' blobs, by ID.
	Blobs map[string][]byte `json:"blobs,omitempty"`
	// Rows are a feature view's synced rows, by entity ID: each feature's
	// value as a FeatureValue's JSON.
	Rows map[string]map[string]json.RawMessage `json:"rows,omitempty"`
	// Chunks are a RAG file's chunks.
	Chunks []ragChunk `json:"chunks,omitempty"`
}

type apStore struct {
	mu   sync.Mutex
	srv  *Server
	file string
	res  map[string]proto.Message
	data map[string]*apData
	// bg is the syncs and imports running; Stop joins them.
	bg sync.WaitGroup
}

func (s *Server) agentPlatform() *apStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ap == nil {
		s.ap = &apStore{srv: s, res: map[string]proto.Message{}, data: map[string]*apData{}}
	}
	if s.ops == nil {
		s.ops = lro.NewStore(nil)
	}
	return s.ap
}

// SetAgentPlatformState keeps the Tensorboard, Feature Store and RAG
// Engine resources (#2402) in file.
func (s *Server) SetAgentPlatformState(file string) {
	st := s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.file = file
	st.load()
}

// waitAgentPlatform joins the running syncs and imports.
func (s *Server) waitAgentPlatform() {
	s.mu.RLock()
	st := s.ap
	s.mu.RUnlock()
	if st != nil {
		st.bg.Wait()
	}
}

type apSaved struct {
	Resources []apSavedRes       `json:"resources"`
	Data      map[string]*apData `json:"data,omitempty"`
}

type apSavedRes struct {
	Type string          `json:"type"`
	Res  json.RawMessage `json:"resource"`
}

func (st *apStore) load() {
	b, err := os.ReadFile(st.file)
	if err != nil {
		return
	}
	var saved apSaved
	if json.Unmarshal(b, &saved) != nil {
		return
	}
	for _, r := range saved.Resources {
		mt, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(r.Type))
		if err != nil {
			continue
		}
		m := mt.New().Interface()
		if protojson.Unmarshal(r.Res, m) == nil {
			st.res[apName(m)] = m
		}
	}
	for n, d := range saved.Data {
		st.data[n] = d
	}
}

// save writes the state file; the caller holds st.mu.
func (st *apStore) save() {
	if st.file == "" {
		return
	}
	out := apSaved{Resources: []apSavedRes{}, Data: st.data}
	for _, n := range sortedNames(st.res) {
		m := st.res[n]
		b, err := protojson.Marshal(m)
		if err != nil {
			continue
		}
		out.Resources = append(out.Resources, apSavedRes{Type: string(m.ProtoReflect().Descriptor().FullName()), Res: b})
	}
	b, err := json.Marshal(out)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(st.file), 0o700)
	tmp := st.file + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, st.file)
	}
}

// dataOf is name's data, made on first use; the caller holds st.mu.
func (st *apStore) dataOf(name string) *apData {
	d := st.data[name]
	if d == nil {
		d = &apData{}
		st.data[name] = d
	}
	return d
}

// ---- reflection helpers

func apField(m protoreflect.Message, name string) protoreflect.FieldDescriptor {
	return m.Descriptor().Fields().ByName(protoreflect.Name(name))
}

func apName(m proto.Message) string {
	r := m.ProtoReflect()
	if fd := apField(r, "name"); fd != nil {
		return r.Get(fd).String()
	}
	return ""
}

func apSetString(m proto.Message, name, v string) {
	r := m.ProtoReflect()
	if fd := apField(r, name); fd != nil {
		r.Set(fd, protoreflect.ValueOfString(v))
	}
}

func apGetString(m proto.Message, name string) string {
	r := m.ProtoReflect()
	if fd := apField(r, name); fd != nil && fd.Kind() == protoreflect.StringKind {
		return r.Get(fd).String()
	}
	return ""
}

func apSetTime(m proto.Message, name string, t time.Time) {
	r := m.ProtoReflect()
	if fd := apField(r, name); fd != nil {
		r.Set(fd, protoreflect.ValueOfMessage(timestamppb.New(t).ProtoReflect()))
	}
}

func apLabels(m proto.Message) map[string]string {
	r := m.ProtoReflect()
	fd := apField(r, "labels")
	if fd == nil {
		return nil
	}
	out := map[string]string{}
	r.Get(fd).Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		out[k.String()] = v.String()
		return true
	})
	return out
}

// ---- generic collection methods; each caller holds st.mu

// parentOf checks name's parent exists and answers it.
func (st *apStore) checkParent(k *apKind, field, parent string) error {
	if k.parent == nil {
		_, _, err := parseParent(field, parent)
		return err
	}
	if _, err := st.lookup(k.parent, field, parent); err != nil {
		return err
	}
	return nil
}

// lookup is name, which must be k's.
func (st *apStore) lookup(k *apKind, field, name string) (proto.Message, error) {
	if !k.nameOK(name) {
		return nil, apierror.InvalidArgument("%s %q is not %s", field, name, k.pattern())
	}
	m, ok := st.res[name]
	if !ok {
		return nil, apierror.NotFound("%s %s not found", k.title, name)
	}
	return m, nil
}

// pattern is k's resource name template.
func (k *apKind) pattern() string {
	if k.parent == nil {
		return "projects/{project}/locations/{location}/" + k.coll + "/{id}"
	}
	return k.parent.pattern() + "/" + k.coll + "/{id}"
}

// nameOK reports whether name has k's shape.
func (k *apKind) nameOK(name string) bool {
	i := strings.LastIndex(name, "/"+k.coll+"/")
	if i < 0 || strings.Contains(name[i+len(k.coll)+2:], "/") || name[i+len(k.coll)+2:] == "" {
		return false
	}
	parent := name[:i]
	if k.parent == nil {
		_, _, err := parseParent("", parent)
		return err == nil
	}
	return k.parent.nameOK(parent)
}

// create stores in as parent's child id (or a generated one).
func (st *apStore) create(k *apKind, parent, id string, in proto.Message) (proto.Message, error) {
	if !in.ProtoReflect().IsValid() {
		return nil, apierror.InvalidArgument("%s is required", k.field)
	}
	if err := st.checkParent(k, "parent", parent); err != nil {
		return nil, err
	}
	if id == "" && k.genID {
		id = numericID()
	}
	if !k.id.MatchString(id) {
		return nil, apierror.InvalidArgument("%s_id %q is invalid: %s", camelToSnake(k.field), id, k.idRule)
	}
	name := parent + "/" + k.coll + "/" + id
	if _, ok := st.res[name]; ok {
		return nil, apierror.AlreadyExists("%s %s already exists", k.title, name)
	}
	m := proto.Clone(in)
	now := time.Now()
	apSetString(m, "name", name)
	apSetTime(m, "create_time", now)
	apSetTime(m, "update_time", now)
	if apField(m.ProtoReflect(), "etag") != nil {
		apSetString(m, "etag", newEtag())
	}
	if err := checkLabels(apLabels(m)); err != nil {
		return nil, err
	}
	st.res[name] = m
	return m, nil
}

// list is parent's k children, filtered on k's fields, ordered and paged.
func apList[T proto.Message](st *apStore, k *apKind, parent, filter, order, token string, size int32) ([]T, string, error) {
	if err := st.checkParent(k, "parent", parent); err != nil {
		return nil, "", err
	}
	var all []T
	for _, n := range sortedNames(st.res) {
		rest, ok := strings.CutPrefix(n, parent+"/"+k.coll+"/")
		if ok && !strings.Contains(rest, "/") {
			if m, ok := proto.Clone(st.res[n]).(T); ok {
				all = append(all, m)
			}
		}
	}
	opts := append([]aipfilter.Option{aipfilter.Fields(k.filter...)}, bothCases(nil, nil)...)
	all, err := aipfilter.Apply(filter, all, opts...)
	if err != nil {
		return nil, "", err
	}
	orderOpts := []aipfilter.Option{aipfilter.Fields(k.filter...)}
	if k.orderID != "" {
		orderOpts = append(orderOpts, aipfilter.Fields(k.orderID), aipfilter.Alias(k.orderID, "name"))
	}
	if err := aipfilter.SortBy(order, all, orderOpts...); err != nil {
		return nil, "", err
	}
	return aipfilter.Page(k.coll+":"+parent+"|"+filter+"|"+order, all, token, pageSize(size))
}

// update applies in's masked fields to the stored resource. An empty mask
// changes every mutable field when emptyAll, and is refused otherwise.
func (st *apStore) update(k *apKind, in proto.Message, mask *fieldmaskpb.FieldMask, emptyAll bool) (proto.Message, error) {
	if !in.ProtoReflect().IsValid() {
		return nil, apierror.InvalidArgument("%s is required", k.field)
	}
	name := apName(in)
	cur, err := st.lookup(k, k.field+".name", name)
	if err != nil {
		return nil, err
	}
	paths := mask.GetPaths()
	if len(paths) == 0 {
		if !emptyAll {
			return nil, apierror.InvalidArgument("update_mask is required")
		}
		paths = k.mutable
	}
	if e := apGetString(in, "etag"); e != "" && e != apGetString(cur, "etag") {
		return nil, apierror.Aborted("%s %s: etag %q does not match its current etag", k.title, name, e)
	}
	c := proto.Clone(cur)
	for _, p := range paths {
		if err := apApply(k, c, in, camelToSnake(p)); err != nil {
			return nil, err
		}
	}
	if err := checkLabels(apLabels(c)); err != nil {
		return nil, err
	}
	apSetTime(c, "update_time", time.Now())
	if apField(c.ProtoReflect(), "etag") != nil {
		apSetString(c, "etag", newEtag())
	}
	return c, nil
}

// apApply copies path (a field, or a dotted path into nested messages)
// from src to dst, if k lets it change.
func apApply(k *apKind, dst, src proto.Message, path string) error {
	ok := false
	for _, m := range k.mutable {
		ok = ok || m == path || strings.HasPrefix(path, m+".")
	}
	if !ok {
		return apierror.InvalidArgument("update_mask: %q is not a field of %s that can be updated; the updatable fields are %s",
			path, k.title, strings.Join(k.mutable, ", "))
	}
	d, s := dst.ProtoReflect(), src.ProtoReflect()
	parts := strings.Split(path, ".")
	for i, p := range parts {
		fd := apField(d, p)
		if fd == nil {
			return apierror.InvalidArgument("update_mask: %q is not a field of %s", path, k.title)
		}
		if i == len(parts)-1 || fd.Message() == nil || fd.IsList() || fd.IsMap() {
			if s.Has(fd) {
				d.Set(fd, s.Get(fd))
			} else {
				d.Clear(fd)
			}
			return nil
		}
		if !s.Has(fd) {
			d.Clear(fd)
			return nil
		}
		d, s = d.Mutable(fd).Message(), s.Get(fd).Message()
	}
	return nil
}

// children are the stored resources under name.
func (st *apStore) children(name string) []string {
	var out []string
	for n := range st.res {
		if strings.HasPrefix(n, name+"/") {
			out = append(out, n)
		}
	}
	return out
}

// drop deletes name and everything under it, with their data.
func (st *apStore) drop(name string) {
	for _, n := range append(st.children(name), name) {
		delete(st.res, n)
		delete(st.data, n)
	}
}

// apID is the last segment of name.
func apID(name string) string { return name[strings.LastIndexByte(name, '/')+1:] }

// apParent is name without its last two segments.
func apParent(name string) string {
	i := strings.LastIndexByte(name, '/')
	if i < 0 {
		return ""
	}
	j := strings.LastIndexByte(name[:i], '/')
	if j < 0 {
		return ""
	}
	return name[:j]
}
