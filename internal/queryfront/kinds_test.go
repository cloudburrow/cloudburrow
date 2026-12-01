package queryfront

import (
	"context"
	"strings"
	"testing"

	pb "cloud.google.com/go/datastore/apiv1/datastorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type fakeNative struct {
	native map[string][]string
	asked  []string
}

func (f *fakeNative) Native(_ context.Context, db string) (bool, error) {
	if _, ok := f.native[db]; ok {
		return true, status.Errorf(codes.FailedPrecondition, "The Cloud Datastore API is not available for Firestore in Native mode database %s.", db)
	}
	return false, nil
}

func (f *fakeNative) Kinds(_ context.Context, db string) ([]string, error) {
	f.asked = append(f.asked, db)
	return f.native[db], nil
}

func kindNames(t *testing.T, resp *pb.RunQueryResponse) string {
	t.Helper()
	var out []string
	for _, r := range resp.GetBatch().GetEntityResults() {
		p := r.GetEntity().GetKey().GetPath()
		if len(p) != 1 || p[0].GetKind() != "__kind__" {
			t.Fatalf("key %v: want one __kind__ element", p)
		}
		out = append(out, p[0].GetName())
	}
	return strings.Join(out, ",")
}

func kindReq(db string, q *pb.Query) *pb.RunQueryRequest {
	if len(q.Kind) == 0 {
		q.Kind = []*pb.KindExpression{{Name: "__kind__"}}
	}
	return &pb.RunQueryRequest{ProjectId: "p", DatabaseId: db, PartitionId: &pb.PartitionId{ProjectId: "p", DatabaseId: db},
		QueryType: &pb.RunQueryRequest_Query{Query: q}}
}

// TestNativeKindQuery (#2256): a Native mode database's `__kind__` query
// lists its kinds, keys only, in key order, with __key__ filters, limit,
// offset and cursors; its other queries get the Native mode refusal, and
// a Datastore mode database's queries are not answered here.
func TestNativeKindQuery(t *testing.T) {
	f := &fakeNative{native: map[string][]string{"projects/p/databases/src": {"messages", "orders", "users"}}}
	d := &Datastore{native: f}
	ctx := context.Background()
	keysOnly := []*pb.Projection{{Property: &pb.PropertyReference{Name: "__key__"}}}

	resp, ok, err := d.nativeRunQuery(ctx, kindReq("src", &pb.Query{Projection: keysOnly}))
	if !ok || err != nil {
		t.Fatalf("kind query: ok %v, %v", ok, err)
	}
	if got := kindNames(t, resp); got != "messages,orders,users" {
		t.Fatalf("kinds %q", got)
	}
	b := resp.GetBatch()
	if b.GetEntityResultType() != pb.EntityResult_KEY_ONLY || b.GetMoreResults() != pb.QueryResultBatch_NO_MORE_RESULTS {
		t.Fatalf("batch %v %v", b.GetEntityResultType(), b.GetMoreResults())
	}
	if k := b.GetEntityResults()[0].GetEntity().GetKey().GetPartitionId(); k.GetProjectId() != "p" || k.GetDatabaseId() != "src" {
		t.Fatalf("partition %v", k)
	}

	// Paged by limit and the end cursor, as DatastoreIO pages.
	resp, _, _ = d.nativeRunQuery(ctx, kindReq("src", &pb.Query{Limit: wrapperspb.Int32(2)}))
	if got := kindNames(t, resp); got != "messages,orders" || resp.GetBatch().GetMoreResults() != pb.QueryResultBatch_MORE_RESULTS_AFTER_LIMIT {
		t.Fatalf("first page %q %v", got, resp.GetBatch().GetMoreResults())
	}
	resp, _, _ = d.nativeRunQuery(ctx, kindReq("src", &pb.Query{Limit: wrapperspb.Int32(2), StartCursor: resp.GetBatch().GetEndCursor()}))
	if got := kindNames(t, resp); got != "users" || resp.GetBatch().GetMoreResults() != pb.QueryResultBatch_NO_MORE_RESULTS {
		t.Fatalf("second page %q %v", got, resp.GetBatch().GetMoreResults())
	}

	// Offset, and a __key__ range.
	resp, _, _ = d.nativeRunQuery(ctx, kindReq("src", &pb.Query{Offset: 1}))
	if got := kindNames(t, resp); got != "orders,users" || resp.GetBatch().GetSkippedResults() != 1 {
		t.Fatalf("offset %q skipped %d", got, resp.GetBatch().GetSkippedResults())
	}
	key := func(name string) *pb.Value {
		return &pb.Value{ValueType: &pb.Value_KeyValue{KeyValue: &pb.Key{Path: []*pb.Key_PathElement{{Kind: "__kind__", IdType: &pb.Key_PathElement_Name{Name: name}}}}}}
	}
	ge := &pb.Filter{FilterType: &pb.Filter_PropertyFilter{PropertyFilter: &pb.PropertyFilter{
		Property: &pb.PropertyReference{Name: "__key__"}, Op: pb.PropertyFilter_GREATER_THAN_OR_EQUAL, Value: key("n")}}}
	resp, _, err = d.nativeRunQuery(ctx, kindReq("src", &pb.Query{Filter: ge}))
	if got := kindNames(t, resp); err != nil || got != "orders,users" {
		t.Fatalf("__key__ >= n: %q %v", got, err)
	}

	// Another namespace has no kinds.
	req := kindReq("src", &pb.Query{})
	req.PartitionId.NamespaceId = "ns"
	if resp, _, err = d.nativeRunQuery(ctx, req); err != nil || len(resp.GetBatch().GetEntityResults()) != 0 {
		t.Fatalf("namespace ns: %v %v", resp, err)
	}

	// Any other query of the database is refused.
	_, ok, err = d.nativeRunQuery(ctx, kindReq("src", &pb.Query{Kind: []*pb.KindExpression{{Name: "users"}}}))
	if !ok || status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "Native mode") {
		t.Fatalf("users query: ok %v, %v", ok, err)
	}
	_, ok, err = d.nativeRunQuery(ctx, kindReq("src", &pb.Query{Kind: []*pb.KindExpression{{Name: "__Stat_Kind__"}}}))
	if !ok || status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("__Stat_Kind__ query: ok %v, %v", ok, err)
	}

	// A Datastore mode or the default database is not answered here.
	for _, db := range []string{"other", "", "(default)"} {
		if _, ok, _ := d.nativeRunQuery(ctx, kindReq(db, &pb.Query{})); ok {
			t.Fatalf("database %q answered as Native mode", db)
		}
	}
	if len(f.asked) == 0 || f.asked[0] != "projects/p/databases/src" {
		t.Fatalf("kinds asked for %v", f.asked)
	}
}
