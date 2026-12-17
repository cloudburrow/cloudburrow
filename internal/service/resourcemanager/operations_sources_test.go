package resourcemanager

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeOpSource struct {
	longrunningpb.UnimplementedOperationsServer
	tag string
}

func (f fakeOpSource) GetOperation(_ context.Context, req *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	return &longrunningpb.Operation{Name: req.GetName(), Done: true}, nil
}

func (f fakeOpSource) ListOperations(_ context.Context, req *longrunningpb.ListOperationsRequest) (*longrunningpb.ListOperationsResponse, error) {
	return &longrunningpb.ListOperationsResponse{Operations: []*longrunningpb.Operation{{Name: req.GetName() + "/operations/" + f.tag}}}, nil
}

// TestOperationsRoutesToAddedSources (#3041): an operation another API on
// the port owns is answered by that API's Operations; a later AddOperations
// with the same key replaces it; a name no one owns stays NOT_FOUND, and
// ListOperations with no owner UNIMPLEMENTED, as before.
func TestOperationsRoutesToAddedSources(t *testing.T) {
	ctx := context.Background()
	owns := func(name string) bool {
		return strings.HasPrefix(name, "projects/p/locations/l/operations") || name == "projects/p/locations/l"
	}
	AddOperations("test-3041", owns, fakeOpSource{tag: "first"})
	AddOperations("test-3041", owns, fakeOpSource{tag: "second"})
	t.Cleanup(func() { AddOperations("test-3041", func(string) bool { return false }, fakeOpSource{}) })
	var s OperationsServer
	op, err := s.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: "projects/p/locations/l/operations/x"})
	if err != nil || !op.GetDone() {
		t.Fatalf("GetOperation(owned) = %v, %v", op, err)
	}
	l, err := s.ListOperations(ctx, &longrunningpb.ListOperationsRequest{Name: "projects/p/locations/l"})
	if err != nil || len(l.GetOperations()) != 1 || !strings.HasSuffix(l.GetOperations()[0].GetName(), "/second") {
		t.Fatalf("ListOperations(owned) = %v, %v; want the replacing source's", l, err)
	}
	if _, err := s.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: "operations/unknown"}); status.Code(err) != codes.NotFound {
		t.Errorf("GetOperation(unowned) = %v; want NOT_FOUND", err)
	}
	if _, err := s.ListOperations(ctx, &longrunningpb.ListOperationsRequest{Name: "projects/q"}); status.Code(err) != codes.Unimplemented {
		t.Errorf("ListOperations(unowned) = %v; want UNIMPLEMENTED", err)
	}
}
