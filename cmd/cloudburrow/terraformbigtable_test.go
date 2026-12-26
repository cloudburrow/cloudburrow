package main

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// TestTerraformBigtableFrontAddsTheRunsCredential (#3413): the provider's
// Bigtable clients, in emulator mode, send no credential; through the
// run's front each call reaches the Bigtable port with the credential the
// provider was given, and a credentials file whose token_uri is not this
// instance's is refused before any call.
func TestTerraformBigtableFrontAddsTheRunsCredential(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []string, 1)
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, ss grpc.ServerStream) error {
		md, _ := metadata.FromIncomingContext(ss.Context())
		got <- md.Get("authorization")
		return status.Error(codes.NotFound, "probe")
	}))
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)

	cfg := config.Config{BindAddress: "127.0.0.1"}
	addr, stop, err := startTerraformBigtableFront(cfg, ln.Addr().String(), terraformAuth{accessToken: "ya29.the-runs"}, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = conn.Invoke(ctx, "/google.bigtable.admin.v2.BigtableTableAdmin/ListTables", &emptypb.Empty{}, &emptypb.Empty{})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("the call through the front = %v; want the port's NotFound", err)
	}
	if a := <-got; len(a) != 1 || a[0] != "Bearer ya29.the-runs" {
		t.Errorf("the port saw authorization %q; want the run's token alone", a)
	}

	foreign := t.TempDir() + "/key.json"
	if err := os.WriteFile(foreign, []byte(`{"type":"service_account","token_uri":"https://oauth2.googleapis.com/token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := startTerraformBigtableFront(cfg, ln.Addr().String(), terraformAuth{credentials: foreign}, t.Logf); err == nil {
		t.Error("a credentials file naming Google's token endpoint was used")
	}
}
