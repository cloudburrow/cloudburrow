package main

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	runclient "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/anypb"
)

// runCreateOps answers CreateService with an operation that is done on its
// fourth GetOperation.
type runCreateOps struct {
	runpb.UnimplementedServicesServer
	longrunningpb.UnimplementedOperationsServer
	mu    sync.Mutex
	polls []time.Time
}

func (s *runCreateOps) CreateService(_ context.Context, req *runpb.CreateServiceRequest) (*longrunningpb.Operation, error) {
	return &longrunningpb.Operation{Name: req.GetParent() + "/operations/made"}, nil
}

func (s *runCreateOps) GetOperation(_ context.Context, req *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.polls = append(s.polls, time.Now())
	op := &longrunningpb.Operation{Name: req.GetName()}
	if len(s.polls) >= 4 {
		res, err := anypb.New(&runpb.Service{Name: "projects/p/locations/l/services/made"})
		if err != nil {
			return nil, err
		}
		op.Done, op.Result = true, &longrunningpb.Operation_Response{Response: res}
	}
	return op, nil
}

// The deploy page's create sees its operation done within a poll of its
// end (#2621): the client library's Wait would have paused 1, 2 and 4 s
// before the fourth poll.
func TestConsoleRunCreatePollsPromptly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := &runCreateOps{}
	g := grpc.NewServer()
	runpb.RegisterServicesServer(g, s)
	longrunningpb.RegisterOperationsServer(g, s)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(g.Stop)
	c, err := runclient.NewServicesClient(ctx, option.WithEndpoint(ln.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: "projects/p/locations/l", ServiceId: "made", Service: &runpb.Service{}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	svc, err := waitRunCreate(ctx, op)
	if err != nil || svc.GetName() != "projects/p/locations/l/services/made" {
		t.Fatalf("waitRunCreate = %v, %v", svc, err)
	}
	if d := time.Since(start); d > 4*runCreatePoll {
		t.Errorf("the operation was seen done after %s, %d polls; want within %s", d, len(s.polls), 4*runCreatePoll)
	}
}
