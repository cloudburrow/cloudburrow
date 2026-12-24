package vertexai

import (
	"context"
	"net"
	"path/filepath"
	"testing"

	aiplatformbeta "cloud.google.com/go/aiplatform/apiv1beta1"
	betapb "cloud.google.com/go/aiplatform/apiv1beta1/aiplatformpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// TestBetaBridgeOperations2623 (#2623): a v1beta1 method bridged to v1
// (bridgeBeta) that starts an operation answers its metadata and response
// as v1beta1 messages, when it returns and when the operation is read
// again, so the official v1beta1 client's Wait unpacks them. Before, they
// were v1's and Wait failed with "mismatched message type".
func TestBetaBridgeOperations2623(t *testing.T) {
	s := NewServer(nil)
	s.SetAgentPlatformState(filepath.Join(t.TempDir(), "ap.json"))
	srv := grpc.NewServer()
	s.registerAgentPlatform(srv)
	longrunningpb.RegisterOperationsServer(srv, &operations{s: s})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	ctx := context.Background()
	c, err := aiplatformbeta.NewTensorboardClient(ctx, option.WithEndpoint(lis.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())), option.WithGRPCDialOption(apiauthtest.DialOption()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	op, err := c.CreateTensorboard(ctx, &betapb.CreateTensorboardRequest{Parent: "projects/p/locations/us-central1",
		Tensorboard: &betapb.Tensorboard{DisplayName: "tb"}})
	if err != nil {
		t.Fatalf("CreateTensorboard: %v", err)
	}
	tb, err := op.Wait(ctx)
	if err != nil || tb.GetDisplayName() != "tb" {
		t.Fatalf("CreateTensorboard's operation: %v %v", tb, err)
	}
	if m, err := op.Metadata(); err != nil || m.GetGenericMetadata().GetCreateTime() == nil {
		t.Errorf("the operation's metadata: %v %v", m, err)
	}
	// Polled again by name, as a client that did not see it done does.
	again := c.CreateTensorboardOperation(op.Name())
	if tb2, err := again.Wait(ctx); err != nil || tb2.GetName() != tb.GetName() {
		t.Errorf("the operation read again: %v %v", tb2, err)
	}
	got, err := (&operations{s: s}).GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: op.Name()})
	if err != nil || got.GetResponse().GetTypeUrl() != "type.googleapis.com/google.cloud.aiplatform.v1beta1.Tensorboard" {
		t.Errorf("GetOperation's response type = %q, %v", got.GetResponse().GetTypeUrl(), err)
	}
}
