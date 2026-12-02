package queryfront

// A Native mode database's `__kind__` query (#2256).
//
// Google's Datastore API refuses a Firestore in Native mode database's
// calls with FAILED_PRECONDITION, and yet answers its kind query: Google's
// Firestore to Firestore template finds a Native mode source database's
// collection groups with a `__kind__` query through DatastoreIO, and its
// integration test runs it against a FIRESTORE_NATIVE database
// (DataflowTemplates' FirestoreToFirestoreIT). The front answers that
// query here from the database's kinds, as the Firestore front lists them
// (the IDs of the collections its documents are in), with the semantics
// of Datastore's kind queries (datastore/docs/concepts/metadataqueries):
// one entity per kind, keyed __kind__/NAME in the call's partition, with
// no properties, in key order, filtered by __key__ comparisons, and paged
// by limit, offset and cursors. A Native mode database has no namespace
// but the default one, so another namespace has no kinds. Every other
// query of the database gets its refusal.

import (
	"bytes"
	"context"
	"sort"
	"time"

	pb "cloud.google.com/go/datastore/apiv1/datastorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// NativeDatabases says which named databases are Native mode ones, and
// lists their kinds.
type NativeDatabases interface {
	// Native answers whether db ("projects/p/databases/d") is a Native
	// mode database, and the refusal its Datastore calls get.
	Native(ctx context.Context, db string) (bool, error)
	// Kinds are the Native mode database's kinds, sorted.
	Kinds(ctx context.Context, db string) ([]string, error)
}

// ServeNativeKinds has the front answer a Native mode database's
// `__kind__` query from n, and refuse its other queries. Call it before
// the front serves.
func (d *Datastore) ServeNativeKinds(n NativeDatabases) { d.native = n }

// kindKind is the reserved kind whose entities are a database's kinds.
const kindKind = "__kind__"

// kindCursor prefixes a kind query's cursors: the key name of the entity
// the cursor is after.
const kindCursor = "cbkind:"

// nativeRunQuery answers req when it names a Native mode database: ok is
// false for any other.
func (d *Datastore) nativeRunQuery(ctx context.Context, req *pb.RunQueryRequest) (*pb.RunQueryResponse, bool, error) {
	if d.native == nil || !NamedDatabase(req.GetDatabaseId()) {
		return nil, false, nil
	}
	project := req.GetProjectId()
	if p := req.GetPartitionId().GetProjectId(); project == "" {
		project = p
	}
	db := "projects/" + project + "/databases/" + req.GetDatabaseId()
	native, refusal := d.native.Native(ctx, db)
	if !native {
		return nil, false, nil
	}
	q := req.GetQuery()
	if q == nil || len(q.GetKind()) != 1 || q.GetKind()[0].GetName() != kindKind ||
		req.GetReadOptions().GetTransaction() != nil || req.GetReadOptions().GetNewTransaction() != nil || req.GetExplainOptions() != nil {
		return nil, true, refusal
	}
	kinds, err := d.native.Kinds(ctx, db)
	if err != nil {
		return nil, true, err
	}
	resp, err := kindQuery(q, req.GetPartitionId(), project, req.GetDatabaseId(), kinds)
	return resp, true, err
}

// kindQuery answers the `__kind__` query q over kinds (sorted), in the
// partition the call names.
func kindQuery(q *pb.Query, part *pb.PartitionId, project, database string, kinds []string) (*pb.RunQueryResponse, error) {
	if len(q.GetOrder()) > 0 {
		for _, o := range q.GetOrder() {
			if o.GetProperty().GetName() != "__key__" || o.GetDirection() == pb.PropertyOrder_DESCENDING {
				return nil, status.Error(codes.InvalidArgument, "a kind query is ordered by __key__ ascending alone")
			}
		}
	}
	keep, err := keyFilter(q.GetFilter())
	if err != nil {
		return nil, err
	}
	ns := part.GetNamespaceId()
	if ns != "" {
		kinds = nil
	}
	start, end := "", ""
	if c := q.GetStartCursor(); len(c) > 0 {
		if !bytes.HasPrefix(c, []byte(kindCursor)) {
			return nil, status.Error(codes.InvalidArgument, "invalid start cursor")
		}
		start = string(c[len(kindCursor):])
	}
	if c := q.GetEndCursor(); len(c) > 0 {
		if !bytes.HasPrefix(c, []byte(kindCursor)) {
			return nil, status.Error(codes.InvalidArgument, "invalid end cursor")
		}
		end = string(c[len(kindCursor):])
	}
	var match []string
	for _, k := range kinds {
		if (start != "" && k <= start) || (end != "" && k > end) || !keep(k) {
			continue
		}
		match = append(match, k)
	}
	sort.Strings(match)
	offset := int(q.GetOffset())
	skipped := min(offset, len(match))
	match = match[skipped:]
	limit := -1
	if q.GetLimit() != nil {
		if limit = int(q.GetLimit().GetValue()); limit < 0 {
			return nil, status.Error(codes.InvalidArgument, "a query's limit cannot be negative")
		}
	}
	more := pb.QueryResultBatch_NO_MORE_RESULTS
	if limit >= 0 && len(match) > limit {
		match, more = match[:limit], pb.QueryResultBatch_MORE_RESULTS_AFTER_LIMIT
	}
	keysOnly := len(q.GetProjection()) == 1 && q.GetProjection()[0].GetProperty().GetName() == "__key__"
	typ := pb.EntityResult_FULL
	if keysOnly {
		typ = pb.EntityResult_KEY_ONLY
	} else if len(q.GetProjection()) > 0 {
		typ = pb.EntityResult_PROJECTION
	}
	now := timestamppb.New(time.Now())
	batch := &pb.QueryResultBatch{SkippedResults: int32(skipped), EntityResultType: typ, MoreResults: more, ReadTime: now}
	last := start
	for _, k := range match {
		last = k
		e := &pb.Entity{Key: &pb.Key{PartitionId: &pb.PartitionId{ProjectId: project, DatabaseId: database, NamespaceId: ns},
			Path: []*pb.Key_PathElement{{Kind: kindKind, IdType: &pb.Key_PathElement_Name{Name: k}}}}}
		batch.EntityResults = append(batch.EntityResults, &pb.EntityResult{Entity: e, Cursor: []byte(kindCursor + k),
			Version: 1, CreateTime: now, UpdateTime: now})
	}
	if skipped > 0 && len(match) == 0 {
		batch.SkippedCursor = []byte(kindCursor + last)
	}
	batch.EndCursor = []byte(kindCursor + last)
	return &pb.RunQueryResponse{Batch: batch}, nil
}

// keyFilter is the predicate a kind query's filter keeps kind names by:
// comparisons of __key__ with a __kind__ key, joined by AND.
func keyFilter(f *pb.Filter) (func(string) bool, error) {
	if f == nil {
		return func(string) bool { return true }, nil
	}
	if c := f.GetCompositeFilter(); c != nil {
		if c.GetOp() != pb.CompositeFilter_AND {
			return nil, status.Error(codes.InvalidArgument, "a kind query's filters are joined by AND")
		}
		var preds []func(string) bool
		for _, sub := range c.GetFilters() {
			p, err := keyFilter(sub)
			if err != nil {
				return nil, err
			}
			preds = append(preds, p)
		}
		return func(k string) bool {
			for _, p := range preds {
				if !p(k) {
					return false
				}
			}
			return true
		}, nil
	}
	pf := f.GetPropertyFilter()
	if pf == nil || pf.GetProperty().GetName() != "__key__" {
		return nil, status.Error(codes.InvalidArgument, "a kind query filters on __key__ alone")
	}
	path := pf.GetValue().GetKeyValue().GetPath()
	if len(path) != 1 || path[0].GetKind() != kindKind {
		return nil, status.Error(codes.InvalidArgument, "a kind query's __key__ filter compares with a __kind__ key")
	}
	v := path[0].GetName()
	switch pf.GetOp() {
	case pb.PropertyFilter_EQUAL:
		return func(k string) bool { return k == v }, nil
	case pb.PropertyFilter_GREATER_THAN:
		return func(k string) bool { return k > v }, nil
	case pb.PropertyFilter_GREATER_THAN_OR_EQUAL:
		return func(k string) bool { return k >= v }, nil
	case pb.PropertyFilter_LESS_THAN:
		return func(k string) bool { return k < v }, nil
	case pb.PropertyFilter_LESS_THAN_OR_EQUAL:
		return func(k string) bool { return k <= v }, nil
	}
	return nil, status.Errorf(codes.InvalidArgument, "a kind query's __key__ filter cannot use %s", pf.GetOp())
}
