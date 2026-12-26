package main

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"cloud.google.com/go/workstations/apiv1/workstationspb"
	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
	"github.com/cloudburrow/cloudburrow/internal/service/workstations"
	grpctransport "github.com/cloudburrow/cloudburrow/internal/transport/grpc"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// TestWorkstationsAndKafkaConnectPortsNeedACredential (#3386, #3393, #3413):
// over a real port, with the guards `up` installs, GenerateAccessToken and a
// CreateConnectCluster that names secrets are UNAUTHENTICATED without a
// credential (CREDENTIALS_MISSING, the API and method named) and with one
// the instance did not issue, and reach the API with the instance's. The
// compat tests that check the same through the official clients
// (TestWorkstationTokenNeedsCredential,
// TestManagedKafkaConnectSecretsNeedCredential3393) skipped in every CI
// shard for as long as they existed.
func TestWorkstationsAndKafkaConnectPortsNeedACredential(t *testing.T) {
	token := apiauthtest.Token()
	check := func(tok string) bool { return tok == token }
	ws, kafka := &workstationsService{}, &managedKafkaService{}
	credentialGuarded{workstations: ws}.use(check)
	secretGuarded{managedKafka: kafka}.use(check)

	wsAPI, err := workstations.NewServer("", workstations.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wsAPI.Close)
	kafkaAPI, err := managedkafka.NewServer(managedkafka.Options{})
	if err != nil {
		t.Fatal(err)
	}
	dial := func(interpose []grpc.UnaryServerInterceptor, register func(*grpc.Server)) *grpc.ClientConn {
		t.Helper()
		srv := grpctransport.New("127.0.0.1:0")
		for _, i := range interpose {
			srv.Interpose(i)
		}
		if err := srv.Register(register); err != nil {
			t.Fatal(err)
		}
		if err := srv.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = srv.Stop(context.Background()) })
		conn, err := grpc.NewClient("passthrough:///"+srv.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	wsClient := workstationspb.NewWorkstationsClient(dial(ws.interpose, func(g *grpc.Server) { wsAPI.Register(g) }))
	connect := managedkafkapb.NewManagedKafkaConnectClient(dial(kafka.interpose, func(g *grpc.Server) { kafkaAPI.Register(g) }))
	const parent = "projects/p/locations/us-central1"

	for _, tc := range []struct {
		service, method string
		call            func(context.Context) error
	}{
		{"workstations.googleapis.com", "google.cloud.workstations.v1.Workstations.GenerateAccessToken", func(ctx context.Context) error {
			_, err := wsClient.GenerateAccessToken(ctx, &workstationspb.GenerateAccessTokenRequest{
				Workstation: parent + "/workstationClusters/none/workstationConfigs/none/workstations/none"})
			return err
		}},
		{"managedkafka.googleapis.com", "google.cloud.managedkafka.v1.ManagedKafkaConnect.CreateConnectCluster", func(ctx context.Context) error {
			_, err := connect.CreateConnectCluster(ctx, &managedkafkapb.CreateConnectClusterRequest{Parent: parent, ConnectClusterId: "c",
				ConnectCluster: &managedkafkapb.ConnectCluster{KafkaCluster: parent + "/clusters/none",
					PlatformConfig: &managedkafkapb.ConnectCluster_GcpConfig{GcpConfig: &managedkafkapb.ConnectGcpConfig{
						SecretPaths: []string{"projects/p/secrets/none/versions/1"}}},
					CapacityConfig: &managedkafkapb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30}}})
			return err
		}},
	} {
		with := func(tok string) context.Context {
			return grpcmd.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+tok)
		}
		err := tc.call(t.Context())
		st := status.Convert(err)
		named := false
		for _, d := range st.Details() {
			ei, ok := d.(*errdetails.ErrorInfo)
			named = named || ok && ei.GetReason() == "CREDENTIALS_MISSING" && ei.GetDomain() == "googleapis.com" &&
				ei.GetMetadata()["service"] == tc.service && ei.GetMetadata()["method"] == tc.method
		}
		if st.Code() != codes.Unauthenticated || !strings.HasPrefix(st.Message(), "Request is missing required authentication credential.") || !named {
			t.Errorf("%s without a credential = %v, details %v; want CREDENTIALS_MISSING naming it", tc.method, err, st.Details())
		}
		err = tc.call(with("ya29.not-issued-here"))
		if st := status.Convert(err); st.Code() != codes.Unauthenticated || !strings.HasPrefix(st.Message(), "Request had invalid authentication credentials.") {
			t.Errorf("%s with a foreign token = %v; want UNAUTHENTICATED", tc.method, err)
		}
		if err := tc.call(with(token)); err == nil || status.Code(err) == codes.Unauthenticated {
			t.Errorf("%s with the instance's token = %v; want the API's own refusal", tc.method, err)
		} else {
			t.Logf("%s with the instance's token: %v", tc.method, err)
		}
	}
}
