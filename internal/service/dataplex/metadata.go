package dataplex

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

// Schema names: a field's is letters, numbers and underscores starting
// with a letter or an underscore, at most 767 characters; a partition
// field's the same, at most 256; an entity has at most 20 partition keys
// (Schema's comments).
var (
	fieldNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,766}$`)
	partFieldRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,255}$`)
)

const maxPartitionFields = 20

// metadataServer is MetadataService, on the same Server.
type metadataServer struct {
	pb.UnimplementedMetadataServiceServer
	s *Server
}

func (s *Server) parseEntity(name string) (ref, error) {
	m := entityRE.FindStringSubmatch(name)
	if m == nil {
		return ref{}, invalid("Invalid entity name %q: it must be projects/PROJECT/locations/LOCATION/lakes/LAKE/zones/ZONE/entities/ENTITY.", name)
	}
	p, err := s.project(m[1])
	if err != nil {
		return ref{}, err
	}
	return ref{project: p, location: m[2], lake: m[3], zone: m[4], leaf: m[5]}, nil
}

func (s *Server) getEntity(r ref, name string) (*pb.Entity, error) {
	e := &pb.Entity{}
	if err := s.load(r.entityKey(), e); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFound("Entity", name)
		}
		return nil, err
	}
	return e, nil
}

// etag is a hash of what an entity holds but its etag.
func etag(m proto.Message) string {
	c := proto.Clone(m)
	if e, ok := c.(*pb.Entity); ok {
		e.Etag = ""
	}
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// formatOf infers StorageFormat.format from the mime type, as the field's
// comment says ("The value is inferred from mime type"), from the list
// mime_type's comment gives.
func formatOf(mime string) pb.StorageFormat_Format {
	// An Iceberg table's mime type is its files' with +iceberg
	// (application/x-parquet+iceberg): its format is theirs (UNVERIFIED).
	// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
	m := strings.TrimSuffix(strings.ToLower(mime), "+iceberg")
	switch {
	case m == "application/x-parquet":
		return pb.StorageFormat_PARQUET
	case m == "application/x-avro":
		return pb.StorageFormat_AVRO
	case m == "application/x-orc":
		return pb.StorageFormat_ORC
	case m == "application/x-tfrecord":
		return pb.StorageFormat_TFRECORD
	case m == "application/json":
		return pb.StorageFormat_JSON
	case m == "text/csv":
		return pb.StorageFormat_CSV
	case strings.HasPrefix(m, "text/"):
		return pb.StorageFormat_TEXT
	case strings.HasPrefix(m, "image/"):
		return pb.StorageFormat_IMAGE
	case strings.HasPrefix(m, "video/"):
		return pb.StorageFormat_VIDEO
	case strings.HasPrefix(m, "audio/"):
		return pb.StorageFormat_AUDIO
	case strings.HasPrefix(m, "application/"):
		return pb.StorageFormat_OTHER
	}
	return pb.StorageFormat_UNKNOWN
}

// compatibility is an entity's Hive Metastore and BigQuery compatibility:
// a table in a format each can read (UNVERIFIED: the reasons' wording;
// BigQuery external tables read CSV, JSON, Avro, Parquet and ORC).
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func compatibility(e *pb.Entity) *pb.Entity_CompatibilityStatus {
	ok := func(reason string) *pb.Entity_CompatibilityStatus_Compatibility {
		if reason == "" {
			return &pb.Entity_CompatibilityStatus_Compatibility{Compatible: true}
		}
		return &pb.Entity_CompatibilityStatus_Compatibility{Reason: reason}
	}
	if e.GetType() != pb.Entity_TABLE {
		return &pb.Entity_CompatibilityStatus{HiveMetastore: ok("Only tables are published."), Bigquery: ok("Only tables are published.")}
	}
	if e.GetSystem() == pb.StorageSystem_BIGQUERY {
		return &pb.Entity_CompatibilityStatus{HiveMetastore: ok("BigQuery tables are not published to Hive Metastore."), Bigquery: ok("")}
	}
	switch e.GetFormat().GetFormat() {
	case pb.StorageFormat_CSV, pb.StorageFormat_JSON, pb.StorageFormat_AVRO, pb.StorageFormat_PARQUET, pb.StorageFormat_ORC:
		return &pb.Entity_CompatibilityStatus{HiveMetastore: ok(""), Bigquery: ok("")}
	}
	reason := fmt.Sprintf("The format %s is not supported.", e.GetFormat().GetFormat())
	return &pb.Entity_CompatibilityStatus{HiveMetastore: ok(reason), Bigquery: ok(reason)}
}

// validEntity checks what CreateEntity and UpdateEntity require of an
// entity, given the asset it names.
func validEntity(e *pb.Entity) error {
	if !entityID.MatchString(e.GetId()) {
		return invalid("Invalid entity id %q: it must contain only letters (a-z, A-Z), numbers (0-9), and underscores, and consist of 256 or fewer characters.", e.GetId())
	}
	if len([]rune(e.GetDisplayName())) > maxDisplayName {
		return invalid("entity.display_name must be shorter than or equal to %d characters.", maxDisplayName)
	}
	if len([]rune(e.GetDescription())) > maxDescription {
		return invalid("entity.description must be shorter than or equal to %d characters.", maxDescription)
	}
	if e.GetType() == pb.Entity_TYPE_UNSPECIFIED {
		return invalid("entity.type is required: TABLE or FILESET.")
	}
	if e.GetAsset() == "" {
		return invalid("entity.asset is required.")
	}
	if e.GetDataPath() == "" {
		return invalid("entity.data_path is required.")
	}
	switch e.GetSystem() {
	case pb.StorageSystem_CLOUD_STORAGE:
		if !strings.HasPrefix(e.GetDataPath(), "gs://") {
			return invalid("Invalid entity.data_path %q: Cloud Storage data is a gs:// path.", e.GetDataPath())
		}
		if e.GetFormat() == nil || e.GetFormat().GetMimeType() == "" {
			return invalid("entity.format.mime_type is required.")
		}
		if !mimeRE.MatchString(e.GetFormat().GetMimeType()) {
			return invalid("Invalid entity.format.mime_type %q: it must match the pattern {type}/{subtype}.", e.GetFormat().GetMimeType())
		}
	case pb.StorageSystem_BIGQUERY:
		if !strings.HasPrefix(e.GetDataPath(), "projects/") || !strings.Contains(e.GetDataPath(), "/datasets/") || !strings.Contains(e.GetDataPath(), "/tables/") {
			return invalid("Invalid entity.data_path %q: BigQuery data is projects/project_id/datasets/dataset_id/tables/table_id.", e.GetDataPath())
		}
	default:
		return invalid("entity.system is required: CLOUD_STORAGE or BIGQUERY.")
	}
	if e.GetSchema() == nil {
		return invalid("entity.schema is required.")
	}
	return validSchema(e.GetSchema())
}

func validSchema(sc *pb.Schema) error {
	seen := map[string]bool{}
	var walk func(prefix string, fs []*pb.Schema_SchemaField) error
	walk = func(prefix string, fs []*pb.Schema_SchemaField) error {
		names := map[string]bool{}
		for _, f := range fs {
			if !fieldNameRE.MatchString(f.GetName()) {
				return invalid("Invalid schema field name %q: it contains only letters, numbers and underscores, starts with a letter or an underscore, and is at most 767 characters.", prefix+f.GetName())
			}
			low := strings.ToLower(f.GetName())
			if names[low] {
				return invalid("Duplicate schema field %q.", prefix+f.GetName())
			}
			names[low] = true
			if f.GetType() == pb.Schema_TYPE_UNSPECIFIED {
				return invalid("Schema field %q needs a type.", prefix+f.GetName())
			}
			if f.GetType() == pb.Schema_RECORD {
				if err := walk(prefix+f.GetName()+".", f.GetFields()); err != nil {
					return err
				}
			} else if len(f.GetFields()) > 0 {
				return invalid("Schema field %q has nested fields but is not a RECORD.", prefix+f.GetName())
			}
			if prefix == "" {
				seen[low] = true
			}
		}
		return nil
	}
	if err := walk("", sc.GetFields()); err != nil {
		return err
	}
	if len(sc.GetPartitionFields()) > maxPartitionFields {
		return invalid("A schema has at most %d partition fields.", maxPartitionFields)
	}
	for _, f := range sc.GetPartitionFields() {
		if !partFieldRE.MatchString(f.GetName()) {
			return invalid("Invalid partition field name %q: it contains only letters, numbers and underscores, starts with a letter or an underscore, and is at most 256 characters.", f.GetName())
		}
		if f.GetType() == pb.Schema_TYPE_UNSPECIFIED {
			return invalid("Partition field %q needs a type.", f.GetName())
		}
		if seen[strings.ToLower(f.GetName())] {
			return invalid("Partition field %q is also a schema field.", f.GetName())
		}
		seen[strings.ToLower(f.GetName())] = true
	}
	return nil
}

// entityView is a stored entity as GetEntity's view, or a list, answers
// it: a list (BASIC) and BASIC leave out the schema.
func entityView(e *pb.Entity, view pb.GetEntityRequest_EntityView) *pb.Entity {
	e = proto.Clone(e).(*pb.Entity)
	if view == pb.GetEntityRequest_ENTITY_VIEW_UNSPECIFIED || view == pb.GetEntityRequest_BASIC {
		e.Schema = nil
	}
	return e
}

// entities are the zone's entities, keyed by store key.
func (s *Server) entities(r ref) ([]string, []*pb.Entity, error) {
	ks, err := s.keys(keyPrefix + "entity/" + r.zoneTail() + "/")
	if err != nil {
		return nil, nil, err
	}
	var out []*pb.Entity
	for _, k := range ks {
		e := &pb.Entity{}
		if err := s.load(k, e); err != nil {
			return nil, nil, err
		}
		out = append(out, e)
	}
	return ks, out, nil
}

// entityAsset checks e's asset is one of the zone's: "The entity must be
// with in the same zone with the asset." It accepts the asset's ID or its
// full name (entities made before September 2021 hold full names, as the
// templates' DefaultDataplexClient notes), and returns the asset.
func (s *Server) entityAsset(zr ref, zoneName, asset string) (*pb.Asset, error) {
	id := asset
	if strings.Contains(asset, "/") {
		m := assetRE.FindStringSubmatch(asset)
		if m == nil || !strings.HasPrefix(asset, zoneName+"/assets/") {
			return nil, invalid("Invalid entity.asset %q: the asset must be in the entity's zone %s.", asset, zoneName)
		}
		id = m[5]
	}
	r := zr
	r.leaf = id
	a, err := s.getAsset(r, zoneName+"/assets/"+id)
	if status.Code(err) == codes.NotFound {
		return nil, invalid("Invalid entity.asset %q: the zone %s has no such asset.", asset, zoneName)
	}
	return a, err
}

func checkSystem(e *pb.Entity, a *pb.Asset) error {
	want := pb.StorageSystem_CLOUD_STORAGE
	if a.GetResourceSpec().GetType() == pb.Asset_ResourceSpec_BIGQUERY_DATASET {
		want = pb.StorageSystem_BIGQUERY
	}
	if e.GetSystem() != want {
		return invalid("entity.system %s does not match the asset %s, a %s.", e.GetSystem(), a.GetName(), a.GetResourceSpec().GetType())
	}
	return nil
}

func (m metadataServer) CreateEntity(_ context.Context, req *pb.CreateEntityRequest) (*pb.Entity, error) {
	s := m.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	zr, err := s.parseZone(req.GetParent())
	if err != nil {
		return nil, err
	}
	if _, err := s.getZone(zr, req.GetParent()); err != nil {
		return nil, err
	}
	e := proto.Clone(req.GetEntity()).(*pb.Entity)
	if e == nil {
		return nil, invalid("entity is required.")
	}
	if err := validEntity(e); err != nil {
		return nil, err
	}
	a, err := s.entityAsset(zr, req.GetParent(), e.GetAsset())
	if err != nil {
		return nil, err
	}
	if err := checkSystem(e, a); err != nil {
		return nil, err
	}
	_, existing, err := s.entities(zr)
	if err != nil {
		return nil, err
	}
	for _, x := range existing {
		if x.GetId() == e.GetId() {
			return nil, status.Errorf(codes.AlreadyExists, "Entity with id %s already exists in zone %s.", e.GetId(), req.GetParent())
		}
	}
	r := zr
	r.leaf = e.GetId()
	if ok, err := s.exists(r.entityKey()); err != nil {
		return nil, err
	} else if ok {
		return nil, status.Errorf(codes.AlreadyExists, "Entity %s/entities/%s already exists.", req.GetParent(), e.GetId())
	}
	if req.GetValidateOnly() {
		return e, nil
	}
	now := s.ts()
	e.Name, e.Uid, e.CreateTime, e.UpdateTime = req.GetParent()+"/entities/"+e.GetId(), newUID(), now, now
	e.CatalogEntry = ""
	if e.Format == nil {
		e.Format = &pb.StorageFormat{}
	}
	e.Format.Format = formatOf(e.GetFormat().GetMimeType())
	if e.GetSystem() == pb.StorageSystem_BIGQUERY && e.GetFormat().GetMimeType() == "" {
		e.Format.Format = pb.StorageFormat_FORMAT_UNSPECIFIED
	}
	e.Compatibility = compatibility(e)
	e.Access = &pb.StorageAccess{Read: pb.StorageAccess_DIRECT}
	if a.GetResourceSpec().GetReadAccessMode() == pb.Asset_ResourceSpec_MANAGED {
		e.Access.Read = pb.StorageAccess_MANAGED
	}
	e.Etag = etag(e)
	if err := s.save(r.entityKey(), e); err != nil {
		return nil, err
	}
	return e, nil
}

func (m metadataServer) UpdateEntity(_ context.Context, req *pb.UpdateEntityRequest) (*pb.Entity, error) {
	s := m.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	in := proto.Clone(req.GetEntity()).(*pb.Entity)
	if in == nil {
		return nil, invalid("entity is required.")
	}
	r, err := s.parseEntity(in.GetName())
	if err != nil {
		return nil, err
	}
	cur, err := s.getEntity(r, in.GetName())
	if err != nil {
		return nil, err
	}
	if in.GetEtag() == "" {
		return nil, invalid("entity.etag is required to update an entity.")
	}
	if in.GetEtag() != cur.GetEtag() {
		// UNVERIFIED: the code of a stale etag.
		// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
		return nil, status.Errorf(codes.Aborted, "The etag %s of entity %s is out of date.", in.GetEtag(), in.GetName())
	}
	// Immutable: type, asset, data_path and system, which an update
	// ignores ("Only supports full resource update"; the metadata guide:
	// immutable fields are ignored).
	in.Type, in.Asset, in.DataPath, in.System = cur.GetType(), cur.GetAsset(), cur.GetDataPath(), cur.GetSystem()
	if err := validEntity(in); err != nil {
		return nil, err
	}
	if n, c := len(in.GetSchema().GetPartitionFields()), len(cur.GetSchema().GetPartitionFields()); n != c {
		return nil, invalid("The number of the partition fields %d is inconsistent with the current count %d.", n, c)
	}
	if in.GetId() != cur.GetId() {
		_, existing, err := s.entities(r)
		if err != nil {
			return nil, err
		}
		for _, x := range existing {
			if x.GetId() == in.GetId() {
				return nil, status.Errorf(codes.AlreadyExists, "Entity with id %s already exists.", in.GetId())
			}
		}
	}
	if req.GetValidateOnly() {
		return in, nil
	}
	next := proto.Clone(cur).(*pb.Entity)
	next.Id, next.DisplayName, next.Description = in.GetId(), in.GetDisplayName(), in.GetDescription()
	next.DataPathPattern = in.GetDataPathPattern()
	next.Schema = in.GetSchema()
	if next.GetSystem() == pb.StorageSystem_CLOUD_STORAGE {
		next.Format = in.GetFormat()
		next.Format.Format = formatOf(next.GetFormat().GetMimeType())
	}
	next.Compatibility = compatibility(next)
	next.UpdateTime = s.ts()
	next.Etag = etag(next)
	if err := s.save(r.entityKey(), next); err != nil {
		return nil, err
	}
	return next, nil
}

// sameAsset compares an asset ID with an asset ID or full name.
func sameAsset(a, b string) bool {
	short := func(x string) string { return x[strings.LastIndex(x, "/")+1:] }
	return short(a) == short(b)
}

func (m metadataServer) DeleteEntity(_ context.Context, req *pb.DeleteEntityRequest) (*emptypb.Empty, error) {
	s := m.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseEntity(req.GetName())
	if err != nil {
		return nil, err
	}
	cur, err := s.getEntity(r, req.GetName())
	if err != nil {
		return nil, err
	}
	if req.GetEtag() == "" {
		return nil, invalid("etag is required to delete an entity.")
	}
	if req.GetEtag() != cur.GetEtag() {
		return nil, status.Errorf(codes.Aborted, "The etag %s of entity %s is out of date.", req.GetEtag(), req.GetName())
	}
	if err := s.deletePartitions(r); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, s.del(r.entityKey())
}

// deleteEntities deletes the zone's entities of asset (every entity when
// asset is ""), with their partitions.
func (s *Server) deleteEntities(zr ref, asset string) error {
	ks, es, err := s.entities(zr)
	if err != nil {
		return err
	}
	for i, e := range es {
		if asset != "" && !sameAsset(e.GetAsset(), asset) {
			continue
		}
		r := zr
		r.leaf = ks[i][strings.LastIndex(ks[i], "/")+1:]
		if err := s.deletePartitions(r); err != nil {
			return err
		}
		if err := s.del(ks[i]); err != nil {
			return err
		}
	}
	return nil
}

func (m metadataServer) GetEntity(_ context.Context, req *pb.GetEntityRequest) (*pb.Entity, error) {
	s := m.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseEntity(req.GetName())
	if err != nil {
		return nil, err
	}
	e, err := s.getEntity(r, req.GetName())
	if err != nil {
		return nil, err
	}
	return entityView(e, req.GetView()), nil
}

func (m metadataServer) ListEntities(_ context.Context, req *pb.ListEntitiesRequest) (*pb.ListEntitiesResponse, error) {
	s := m.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	zr, err := s.parseZone(req.GetParent())
	if err != nil {
		return nil, err
	}
	if _, err := s.getZone(zr, req.GetParent()); err != nil {
		return nil, err
	}
	match, err := entityFilter(req.GetFilter())
	if err != nil {
		return nil, err
	}
	_, all, err := s.entities(zr)
	if err != nil {
		return nil, err
	}
	var keep []*pb.Entity
	for _, e := range all {
		switch req.GetView() {
		case pb.ListEntitiesRequest_TABLES:
			if e.GetType() != pb.Entity_TABLE {
				continue
			}
		case pb.ListEntitiesRequest_FILESETS:
			if e.GetType() != pb.Entity_FILESET {
				continue
			}
		}
		if match(e) {
			keep = append(keep, entityView(e, pb.GetEntityRequest_BASIC))
		}
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].GetName() < keep[j].GetName() })
	idx := make([]string, len(keep))
	for i := range keep {
		idx[i] = strconv.Itoa(i)
	}
	page, next, err := pageOf(req.GetParent()+"|entities|"+req.GetView().String()+"|"+req.GetFilter(), idx, req.GetPageToken(), req.GetPageSize(), defaultPage, maxPage)
	if err != nil {
		return nil, err
	}
	resp := &pb.ListEntitiesResponse{NextPageToken: next}
	for _, i := range page {
		n, _ := strconv.Atoi(i)
		resp.Entities = append(resp.Entities, keep[n])
	}
	return resp, nil
}

// entityFilter parses ListEntities's filter: conjunctions (AND) of id=,
// asset=, data_path=, hive_compatible= and bigquery_compatible=, each
// value bare or double-quoted, as the reference lists them.
func entityFilter(filter string) (func(*pb.Entity) bool, error) {
	type term struct{ key, value string }
	var terms []term
	for _, part := range splitAnd(filter) {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return nil, invalid("Invalid filter %q: each term is KEY=VALUE, joined by AND; the keys are id, asset, data_path, hive_compatible and bigquery_compatible.", filter)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if uq, err := strconv.Unquote(v); err == nil && strings.HasPrefix(v, `"`) {
			v = uq
		}
		switch k {
		case "id", "asset", "data_path":
		case "hive_compatible", "bigquery_compatible":
			if v != "true" && v != "false" {
				return nil, invalid("Invalid filter %q: %s is true or false.", filter, k)
			}
		default:
			return nil, invalid("Invalid filter %q: unknown key %q; the keys are id, asset, data_path, hive_compatible and bigquery_compatible.", filter, k)
		}
		terms = append(terms, term{k, v})
	}
	return func(e *pb.Entity) bool {
		for _, t := range terms {
			switch t.key {
			case "id":
				if e.GetId() != t.value {
					return false
				}
			case "asset":
				if !sameAsset(e.GetAsset(), t.value) {
					return false
				}
			case "data_path":
				if e.GetDataPath() != t.value {
					return false
				}
			case "hive_compatible":
				if e.GetCompatibility().GetHiveMetastore().GetCompatible() != (t.value == "true") {
					return false
				}
			case "bigquery_compatible":
				if e.GetCompatibility().GetBigquery().GetCompatible() != (t.value == "true") {
					return false
				}
			}
		}
		return true
	}, nil
}

// splitAnd splits on AND outside double quotes.
func splitAnd(s string) []string {
	var out []string
	var cur strings.Builder
	for _, w := range tokenize(s) {
		if w == "AND" {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		if cur.Len() > 0 {
			cur.WriteByte(' ')
		}
		cur.WriteString(w)
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, cur.String())
	}
	return out
}

// tokenize splits on spaces outside double quotes.
func tokenize(s string) []string {
	var out []string
	var cur strings.Builder
	inQ, esc := false, false
	for _, r := range s {
		switch {
		case esc:
			esc = false
		case r == '\\' && inQ:
			esc = true
		case r == '"':
			inQ = !inQ
		case r == ' ' && !inQ:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// --- Partitions.

// storedPartition is a partition with the order it was created in, which
// ListPartitions sorts by ("sorted first by creation time, then by
// lexicographic order").
type storedPartition struct {
	Seq       int64           `json:"seq"`
	Partition json.RawMessage `json:"partition"`
}

func partitionKeyPrefix(r ref) string {
	return keyPrefix + "partition/" + r.zoneTail() + "/" + r.leaf + "/"
}

// partitionKey keys a partition by its values: their JSON array in
// unpadded URL-safe base64, a single key segment whatever the values hold
// (the store refuses an escaped "/" in a key).
func partitionKey(r ref, values []string) string {
	b, _ := json.Marshal(values)
	return partitionKeyPrefix(r) + base64.RawURLEncoding.EncodeToString(b)
}

// partitionName is a partition's name: its entity's, /partitions/, and its
// values joined by "/", each escaped as a URL path segment (the name
// "retains the encoded format").
func partitionName(entity string, values []string) string {
	esc := make([]string, len(values))
	for i, v := range values {
		esc[i] = url.PathEscape(v)
	}
	return entity + "/partitions/" + strings.Join(esc, "/")
}

func (s *Server) partitions(r ref) ([]storedPartition, []*pb.Partition, error) {
	ks, err := s.keys(partitionKeyPrefix(r))
	if err != nil {
		return nil, nil, err
	}
	var sp []storedPartition
	var ps []*pb.Partition
	for _, k := range ks {
		b, err := s.st.Get(k)
		if err != nil {
			return nil, nil, err
		}
		var x storedPartition
		if err := json.Unmarshal(b, &x); err != nil {
			return nil, nil, err
		}
		p := &pb.Partition{}
		if err := protojson.Unmarshal(x.Partition, p); err != nil {
			return nil, nil, err
		}
		sp = append(sp, x)
		ps = append(ps, p)
	}
	return sp, ps, nil
}

func (s *Server) deletePartitions(r ref) error {
	ks, err := s.keys(partitionKeyPrefix(r))
	if err != nil {
		return err
	}
	for _, k := range ks {
		if err := s.del(k); err != nil {
			return err
		}
	}
	return nil
}

func (m metadataServer) CreatePartition(_ context.Context, req *pb.CreatePartitionRequest) (*pb.Partition, error) {
	s := m.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseEntity(req.GetParent())
	if err != nil {
		return nil, err
	}
	e, err := s.getEntity(r, req.GetParent())
	if err != nil {
		return nil, err
	}
	p := proto.Clone(req.GetPartition()).(*pb.Partition)
	if p == nil || len(p.GetValues()) == 0 {
		return nil, invalid("partition.values is required.")
	}
	if n := len(e.GetSchema().GetPartitionFields()); len(p.GetValues()) != n {
		return nil, invalid("The partition has %d value(s); its entity %s has %d partition field(s).", len(p.GetValues()), req.GetParent(), n)
	}
	for _, v := range p.GetValues() {
		if v == "" {
			return nil, invalid("A partition value cannot be empty.")
		}
	}
	if p.GetLocation() == "" {
		return nil, invalid("partition.location is required.")
	}
	if e.GetSystem() == pb.StorageSystem_CLOUD_STORAGE && !strings.HasPrefix(p.GetLocation(), "gs://") {
		return nil, invalid("Invalid partition.location %q: Cloud Storage data is a gs:// path.", p.GetLocation())
	}
	k := partitionKey(r, p.GetValues())
	p.Name = partitionName(e.GetName(), p.GetValues())
	if ok, err := s.exists(k); err != nil {
		return nil, err
	} else if ok {
		// An HTTP 400 whose message says "already exists", which Google's
		// templates' createOrUpdatePartition relies on (the code itself,
		// INVALID_ARGUMENT or FAILED_PRECONDITION, is UNVERIFIED).
		// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
		return nil, status.Errorf(codes.InvalidArgument, "Partition %s already exists.", p.GetName())
	}
	if req.GetValidateOnly() {
		return p, nil
	}
	p.Etag = ""
	raw, err := protojson.Marshal(p)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(storedPartition{Seq: s.seqNext(r), Partition: raw})
	if err != nil {
		return nil, err
	}
	if err := s.st.Put(k, b); err != nil {
		return nil, err
	}
	return p, nil
}

// seqNext is one more than the highest sequence of the entity's
// partitions.
func (s *Server) seqNext(r ref) int64 {
	sp, _, err := s.partitions(r)
	if err != nil {
		return 0
	}
	var hi int64
	for _, x := range sp {
		hi = max(hi, x.Seq)
	}
	return hi + 1
}

// partitionByName finds the partition a name names: its values may be
// encoded once or twice in the URL, so each segment is unescaped until it
// no longer changes, as written (UNVERIFIED beyond the reference's
// double-encoding example).
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func (s *Server) partitionByName(name string) (ref, string, error) {
	mm := partRE.FindStringSubmatch(name)
	if mm == nil {
		return ref{}, "", invalid("Invalid partition name %q: it must be ENTITY/partitions/VALUE[/VALUE...].", name)
	}
	r, err := s.parseEntity(mm[1])
	if err != nil {
		return ref{}, "", err
	}
	segs := strings.Split(mm[2], "/")
	vals := make([]string, len(segs))
	for i, seg := range segs {
		v := seg
		for range 2 {
			u, err := url.PathUnescape(v)
			if err != nil || u == v {
				break
			}
			v = u
		}
		vals[i] = v
	}
	return r, partitionKey(r, vals), nil
}

func (m metadataServer) DeletePartition(_ context.Context, req *pb.DeletePartitionRequest) (*emptypb.Empty, error) {
	s := m.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, k, err := s.partitionByName(req.GetName())
	if err != nil {
		return nil, err
	}
	if _, err := s.getEntity(r, entityRE.FindString(req.GetName()[:strings.Index(req.GetName(), "/partitions/")])); err != nil {
		return nil, err
	}
	if ok, err := s.exists(k); err != nil {
		return nil, err
	} else if !ok {
		return nil, notFound("Partition", req.GetName())
	}
	return &emptypb.Empty{}, s.del(k)
}

func (m metadataServer) GetPartition(_ context.Context, req *pb.GetPartitionRequest) (*pb.Partition, error) {
	s := m.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, k, err := s.partitionByName(req.GetName())
	if err != nil {
		return nil, err
	}
	if _, err := s.getEntity(r, entityRE.FindString(req.GetName()[:strings.Index(req.GetName(), "/partitions/")])); err != nil {
		return nil, err
	}
	b, err := s.st.Get(k)
	if errors.Is(err, store.ErrNotFound) {
		return nil, notFound("Partition", req.GetName())
	} else if err != nil {
		return nil, err
	}
	var x storedPartition
	if err := json.Unmarshal(b, &x); err != nil {
		return nil, err
	}
	p := &pb.Partition{}
	return p, protojson.Unmarshal(x.Partition, p)
}

func (m metadataServer) ListPartitions(_ context.Context, req *pb.ListPartitionsRequest) (*pb.ListPartitionsResponse, error) {
	s := m.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	r, err := s.parseEntity(req.GetParent())
	if err != nil {
		return nil, err
	}
	e, err := s.getEntity(r, req.GetParent())
	if err != nil {
		return nil, err
	}
	match, err := partitionFilter(req.GetFilter(), e.GetSchema().GetPartitionFields())
	if err != nil {
		return nil, err
	}
	sp, ps, err := s.partitions(r)
	if err != nil {
		return nil, err
	}
	type row struct {
		seq int64
		p   *pb.Partition
	}
	var rows []row
	for i, p := range ps {
		if match(p) {
			rows = append(rows, row{sp[i].Seq, p})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].seq != rows[j].seq {
			return rows[i].seq < rows[j].seq
		}
		return rows[i].p.GetName() < rows[j].p.GetName()
	})
	idx := make([]string, len(rows))
	for i := range rows {
		idx[i] = strconv.Itoa(i)
	}
	page, next, err := pageOf(req.GetParent()+"|partitions|"+req.GetFilter(), idx, req.GetPageToken(), req.GetPageSize(), defaultPage, maxPage)
	if err != nil {
		return nil, err
	}
	resp := &pb.ListPartitionsResponse{NextPageToken: next}
	for _, i := range page {
		n, _ := strconv.Atoi(i)
		resp.Partitions = append(resp.Partitions, rows[n].p)
	}
	return resp, nil
}
