//go:build compat

package compat

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	datastream "cloud.google.com/go/datastream/apiv1"
	dspb "cloud.google.com/go/datastream/apiv1/datastreampb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// EnvDatastream is Datastream's endpoint (#3040).
const EnvDatastream = "CLOUDBURROW_TEST_DATASTREAM"

// dsClient is the official Go client (cloud.google.com/go/datastream)
// on the instance's port, gRPC, without credentials.
func dsClient(t *testing.T, h *Harness) *datastream.Client {
	t.Helper()
	c, err := datastream.NewClient(h.Context(), option.WithEndpoint(h.Endpoint(EnvDatastream)), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func dsWantCode(t *testing.T, what string, err error, code codes.Code) {
	t.Helper()
	if status.Code(err) != code {
		t.Fatalf("%s: %v, want %v", what, err, code)
	}
}

// dsStorage is the official Cloud Storage client at the instance's
// Cloud Storage: STORAGE, or the alloydb shard's NOPUBSUB_STORAGE, where
// the Datastream tests run beside Cloud SQL (scripts/compat-shards.sh).
func dsStorage(t *testing.T, h *Harness) *storage.Client {
	t.Helper()
	endpoint := runShardEndpoint(h, envNoPubSubStorage, EnvStorage)
	t.Setenv("STORAGE_EMULATOR_HOST", endpoint)
	c, err := storage.NewClient(h.Context(), storage.WithDisabledClientMetrics(), option.WithoutAuthentication(),
		option.WithEndpoint(endpoint+"/storage/v1/"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dsBigQuery is the official BigQuery client at the instance's BigQuery:
// BIGQUERY, or the alloydb shard's ALLOYDB_BIGQUERY; and its one project.
func dsBigQuery(t *testing.T, h *Harness) (*bigquery.Client, string) {
	t.Helper()
	endpoint := runShardEndpoint(h, envAlloyDBBigQuery, EnvBigQuery)
	project := strings.TrimSpace(os.Getenv(EnvBigQueryProject))
	if project == "" {
		t.Skipf("%s is not set: the emulator serves one project", EnvBigQueryProject)
	}
	c, err := bigquery.NewClient(h.Context(), project, option.WithEndpoint(endpoint), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, project
}

// dsProject is the project the streams run in: BigQuery's, which serves
// one project.
func dsProject(t *testing.T, h *Harness) string {
	t.Helper()
	if p := strings.TrimSpace(os.Getenv(EnvBigQueryProject)); p != "" {
		return p
	}
	return h.Project()
}

// TestDatastreamResources (#3040): the official Go client's connection
// profiles (Cloud Storage, whose bucket is checked, and BigQuery; Oracle
// 501), private connectivity configurations (a /29 peering subnet outside
// Datastream's 100.64.0.0/16, at most five a project) with their routes,
// a stream created with force (NOT_STARTED, automatic backfill), its
// empty objects, static IPs, locations and operations; deletes refused
// while a stream or route needs the resource.
//
// covers: google.cloud.datastream.v1.Datastream/CreateConnectionProfile, google.cloud.datastream.v1.Datastream/GetConnectionProfile, google.cloud.datastream.v1.Datastream/ListConnectionProfiles, google.cloud.datastream.v1.Datastream/UpdateConnectionProfile, google.cloud.datastream.v1.Datastream/DeleteConnectionProfile, google.cloud.datastream.v1.Datastream/CreatePrivateConnection, google.cloud.datastream.v1.Datastream/GetPrivateConnection, google.cloud.datastream.v1.Datastream/ListPrivateConnections, google.cloud.datastream.v1.Datastream/DeletePrivateConnection, google.cloud.datastream.v1.Datastream/CreateRoute, google.cloud.datastream.v1.Datastream/GetRoute, google.cloud.datastream.v1.Datastream/ListRoutes, google.cloud.datastream.v1.Datastream/DeleteRoute, google.cloud.datastream.v1.Datastream/FetchStaticIps, google.cloud.datastream.v1.Datastream/CreateStream, google.cloud.datastream.v1.Datastream/GetStream, google.cloud.datastream.v1.Datastream/ListStreams, google.cloud.datastream.v1.Datastream/UpdateStream, google.cloud.datastream.v1.Datastream/DeleteStream, google.cloud.datastream.v1.Datastream/ListStreamObjects
// unverified: google.cloud.datastream.v1.Datastream/CreatePrivateConnection INVALID_ARGUMENT: the wording of a bad subnet's refusal
// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/datastream/docs/create-a-private-connectivity-configuration.
// unverified: google.cloud.datastream.v1.Datastream/DeleteConnectionProfile FAILED_PRECONDITION: the wording of a used profile's refusal
// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/datastream/docs/delete-a-connection-profile.
func TestDatastreamResources(t *testing.T) {
	h := New(t)
	c := dsClient(t, h)
	sc := dsStorage(t, h)
	project := dsProject(t, h)
	ctx := h.ContextWithin(5 * time.Minute)
	sfx := time.Now().UnixNano() % 1e6
	parent := "projects/" + project + "/locations/us-central1"
	bkt := fmt.Sprintf("ds-res-%d", sfx)
	if err := sc.Bucket(bkt).Create(ctx, h.Project(), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sc.Bucket(bkt).Delete(context.Background()) })

	// A Cloud Storage profile whose bucket is missing is refused.
	_, err := c.CreateConnectionProfile(ctx, &dspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "gcs-missing",
		ConnectionProfile: &dspb.ConnectionProfile{DisplayName: "missing", Profile: &dspb.ConnectionProfile_GcsProfile{GcsProfile: &dspb.GcsProfile{Bucket: bkt + "-nope"}}}})
	dsWantCode(t, "a missing bucket", err, codes.FailedPrecondition)
	op, err := c.CreateConnectionProfile(ctx, &dspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: fmt.Sprintf("gcs-%d", sfx),
		ConnectionProfile: &dspb.ConnectionProfile{DisplayName: "gcs", Profile: &dspb.ConnectionProfile_GcsProfile{GcsProfile: &dspb.GcsProfile{Bucket: bkt, RootPath: "/ds"}}}})
	if err != nil {
		t.Fatal(err)
	}
	gcs, err := op.Wait(ctx)
	if err != nil || gcs.GetGcsProfile().GetBucket() != bkt {
		t.Fatalf("the Cloud Storage profile: %v %v", gcs, err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteConnectionProfile(context.Background(), &dspb.DeleteConnectionProfileRequest{Name: gcs.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	_, err = c.CreateConnectionProfile(ctx, &dspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: "ora", Force: true,
		ConnectionProfile: &dspb.ConnectionProfile{Profile: &dspb.ConnectionProfile_OracleProfile{OracleProfile: &dspb.OracleProfile{Hostname: "h", Username: "u"}}}})
	dsWantCode(t, "an Oracle profile", err, codes.Unimplemented)
	// A MySQL profile, forced: nothing answers at its address.
	op, err = c.CreateConnectionProfile(ctx, &dspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: fmt.Sprintf("my-%d", sfx), Force: true,
		ConnectionProfile: &dspb.ConnectionProfile{DisplayName: "mysql", Profile: &dspb.ConnectionProfile_MysqlProfile{MysqlProfile: &dspb.MysqlProfile{
			Hostname: "127.0.0.1", Port: 1, Username: "ds", Password: "secret"}},
			Connectivity: &dspb.ConnectionProfile_StaticServiceIpConnectivity{StaticServiceIpConnectivity: &dspb.StaticServiceIpConnectivity{}}}})
	if err != nil {
		t.Fatal(err)
	}
	my, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if my.GetMysqlProfile().GetPassword() != "" {
		t.Error("the profile answered its password")
	}
	t.Cleanup(func() {
		if op, err := c.DeleteConnectionProfile(context.Background(), &dspb.DeleteConnectionProfileRequest{Name: my.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	uop, err := c.UpdateConnectionProfile(ctx, &dspb.UpdateConnectionProfileRequest{Force: true,
		ConnectionProfile: &dspb.ConnectionProfile{Name: my.GetName(), DisplayName: "renamed"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := uop.Wait(ctx); err != nil || got.GetDisplayName() != "renamed" {
		t.Fatalf("after update: %v %v", got, err)
	}
	if got, err := c.GetConnectionProfile(ctx, &dspb.GetConnectionProfileRequest{Name: my.GetName()}); err != nil || got.GetMysqlProfile().GetHostname() != "127.0.0.1" {
		t.Fatalf("get: %v %v", got, err)
	}
	n := 0
	for it := c.ListConnectionProfiles(ctx, &dspb.ListConnectionProfilesRequest{Parent: parent}); ; {
		p, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if p.GetName() == my.GetName() || p.GetName() == gcs.GetName() {
			n++
		}
	}
	if n != 2 {
		t.Errorf("list found %d of the 2 profiles", n)
	}

	// Private connectivity.
	pcID := fmt.Sprintf("pc-%d", sfx)
	_, err = c.CreatePrivateConnection(ctx, &dspb.CreatePrivateConnectionRequest{Parent: parent, PrivateConnectionId: pcID,
		PrivateConnection: &dspb.PrivateConnection{DisplayName: "pc", VpcPeeringConfig: &dspb.VpcPeeringConfig{
			Vpc: "projects/" + h.Project() + "/global/networks/default", Subnet: "10.240.0.0/24"}}})
	dsWantCode(t, "a /24 subnet", err, codes.InvalidArgument)
	_, err = c.CreatePrivateConnection(ctx, &dspb.CreatePrivateConnectionRequest{Parent: parent, PrivateConnectionId: pcID,
		PrivateConnection: &dspb.PrivateConnection{DisplayName: "pc", VpcPeeringConfig: &dspb.VpcPeeringConfig{
			Vpc: "projects/" + h.Project() + "/global/networks/default", Subnet: "100.64.1.0/29"}}})
	dsWantCode(t, "a subnet in 100.64.0.0/16", err, codes.InvalidArgument)
	pop, err := c.CreatePrivateConnection(ctx, &dspb.CreatePrivateConnectionRequest{Parent: parent, PrivateConnectionId: pcID, Force: true,
		PrivateConnection: &dspb.PrivateConnection{DisplayName: "pc", VpcPeeringConfig: &dspb.VpcPeeringConfig{
			Vpc: "projects/" + h.Project() + "/global/networks/default", Subnet: fmt.Sprintf("10.241.%d.0/29", sfx%250)}}})
	if err != nil {
		t.Fatal(err)
	}
	pc, err := pop.Wait(ctx)
	if err != nil || pc.GetState() != dspb.PrivateConnection_CREATED {
		t.Fatalf("private connection: %v %v", pc, err)
	}
	t.Cleanup(func() {
		if op, err := c.DeletePrivateConnection(context.Background(), &dspb.DeletePrivateConnectionRequest{Name: pc.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if got, err := c.GetPrivateConnection(ctx, &dspb.GetPrivateConnectionRequest{Name: pc.GetName()}); err != nil || got.GetVpcPeeringConfig().GetSubnet() != pc.GetVpcPeeringConfig().GetSubnet() {
		t.Fatalf("get private connection: %v %v", got, err)
	}
	if _, err := c.ListPrivateConnections(ctx, &dspb.ListPrivateConnectionsRequest{Parent: parent}).Next(); err != nil {
		t.Fatalf("list private connections: %v", err)
	}
	rop, err := c.CreateRoute(ctx, &dspb.CreateRouteRequest{Parent: pc.GetName(), RouteId: "r1",
		Route: &dspb.Route{DisplayName: "db", DestinationAddress: "10.0.0.9", DestinationPort: 5432}})
	if err != nil {
		t.Fatal(err)
	}
	route, err := rop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.GetRoute(ctx, &dspb.GetRouteRequest{Name: route.GetName()}); err != nil || got.GetDestinationPort() != 5432 {
		t.Fatalf("get route: %v %v", got, err)
	}
	if r, err := c.ListRoutes(ctx, &dspb.ListRoutesRequest{Parent: pc.GetName()}).Next(); err != nil || r.GetName() != route.GetName() {
		t.Fatalf("list routes: %v %v", r, err)
	}
	_, err = c.DeletePrivateConnection(ctx, &dspb.DeletePrivateConnectionRequest{Name: pc.GetName()})
	dsWantCode(t, "a private connection with routes", err, codes.FailedPrecondition)
	dop, err := c.DeleteRoute(ctx, &dspb.DeleteRouteRequest{Name: route.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if err := dop.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	if ips, err := c.FetchStaticIps(ctx, &dspb.FetchStaticIpsRequest{Name: parent}).Next(); err != nil || ips == "" {
		t.Errorf("static IPs: %q %v", ips, err)
	}

	// A stream, forced past its source's validation: NOT_STARTED.
	sop, err := c.CreateStream(ctx, &dspb.CreateStreamRequest{Parent: parent, StreamId: fmt.Sprintf("st-%d", sfx), Force: true, Stream: &dspb.Stream{
		DisplayName: "st", SourceConfig: &dspb.SourceConfig{SourceConnectionProfile: my.GetName(),
			SourceStreamConfig: &dspb.SourceConfig_MysqlSourceConfig{MysqlSourceConfig: &dspb.MysqlSourceConfig{}}},
		DestinationConfig: &dspb.DestinationConfig{DestinationConnectionProfile: gcs.GetName(),
			DestinationStreamConfig: &dspb.DestinationConfig_GcsDestinationConfig{GcsDestinationConfig: &dspb.GcsDestinationConfig{
				FileFormat: &dspb.GcsDestinationConfig_JsonFileFormat{JsonFileFormat: &dspb.JsonFileFormat{}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	st, err := sop.Wait(ctx)
	if err != nil || st.GetState() != dspb.Stream_NOT_STARTED {
		t.Fatalf("stream: %v %v", st, err)
	}
	if got, err := c.GetStream(ctx, &dspb.GetStreamRequest{Name: st.GetName()}); err != nil || got.GetBackfillAll() == nil {
		t.Fatalf("get stream: %v %v", got, err)
	}
	if _, err := c.ListStreams(ctx, &dspb.ListStreamsRequest{Parent: parent}).Next(); err != nil {
		t.Fatalf("list streams: %v", err)
	}
	if _, err := c.ListStreamObjects(ctx, &dspb.ListStreamObjectsRequest{Parent: st.GetName()}).Next(); !errors.Is(err, iterator.Done) {
		t.Errorf("a stream that never ran has objects: %v", err)
	}
	_, err = c.DeleteConnectionProfile(ctx, &dspb.DeleteConnectionProfileRequest{Name: my.GetName()})
	dsWantCode(t, "a profile a stream uses", err, codes.FailedPrecondition)
	_, err = c.UpdateStream(ctx, &dspb.UpdateStreamRequest{Stream: &dspb.Stream{Name: st.GetName(), State: dspb.Stream_PAUSED},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}}})
	dsWantCode(t, "pausing a stream that never ran", err, codes.FailedPrecondition)
	// Starting it validates the source, which does not answer: the
	// operation fails with the validation result in its metadata.
	start, err := c.UpdateStream(ctx, &dspb.UpdateStreamRequest{Stream: &dspb.Stream{Name: st.GetName(), State: dspb.Stream_RUNNING},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}}})
	if err == nil {
		_, err = start.Wait(ctx)
	}
	if err == nil {
		t.Fatal("a stream whose source does not answer started")
	}
	dl, err := c.DeleteStream(ctx, &dspb.DeleteStreamRequest{Name: st.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if err := dl.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetStream(ctx, &dspb.GetStreamRequest{Name: st.GetName()})
	dsWantCode(t, "a deleted stream", err, codes.NotFound)
}

// dsSource is a Cloud SQL instance at its private IP on the project's
// default network, and the private connection Datastream reaches it by.
type dsSource struct {
	db        *sql.DB
	privateIP string
	network   string
}

// newDSSource makes a Cloud SQL instance with a private IP (private
// services access on default) of version, with flags.
func newDSSource(t *testing.T, h *Harness, ctx context.Context, version string, mysql bool, suffix string, flags ...*sqladmin.DatabaseFlags) dsSource {
	t.Helper()
	p := h.Project()
	opts := sqlComputeOpts(t, h)
	svc := sqlAdminService(t, h)
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	rng := "ds-psa-" + suffix
	op, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: p, AddressResource: &computepb.Address{
		Name: proto.String(rng), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
		PrefixLength: proto.Int32(24), Network: proto.String("global/networks/default")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	psaConnect(t, sqlComputeEndpoint(h), p, "default", rng)
	name := "ds-" + suffix
	in := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: version, Region: "us-central1",
		RootPassword: pgRootPassword, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", DatabaseFlags: flags,
			IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: true, PrivateNetwork: "projects/" + p + "/global/networks/default", AllocatedIpRange: rng}}})
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: p, Address: rng})
	})
	src := dsSource{network: "projects/" + p + "/global/networks/default"}
	for _, a := range in.IpAddresses {
		if a.Type == "PRIVATE" {
			src.privateIP = a.IpAddress
		}
	}
	if src.privateIP == "" {
		t.Fatalf("the instance's addresses %+v have no PRIVATE one", in.IpAddresses)
	}
	src.db = sqlEngine{mysql: mysql}.root(t, h, in.ConnectionName)
	return src
}

// dsPrivate makes a private connection on the source's network.
func dsPrivate(t *testing.T, ctx context.Context, c *datastream.Client, parent string, src dsSource, id string, third int64) *dspb.PrivateConnection {
	t.Helper()
	op, err := c.CreatePrivateConnection(ctx, &dspb.CreatePrivateConnectionRequest{Parent: parent, PrivateConnectionId: id,
		PrivateConnection: &dspb.PrivateConnection{DisplayName: id, VpcPeeringConfig: &dspb.VpcPeeringConfig{
			Vpc: src.network, Subnet: fmt.Sprintf("10.242.%d.0/29", third%250)}}})
	if err != nil {
		t.Fatal(err)
	}
	pc, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := c.DeletePrivateConnection(context.Background(), &dspb.DeletePrivateConnectionRequest{Name: pc.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	return pc
}

func dsProfile(t *testing.T, ctx context.Context, c *datastream.Client, parent, id string, p *dspb.ConnectionProfile) *dspb.ConnectionProfile {
	t.Helper()
	op, err := c.CreateConnectionProfile(ctx, &dspb.CreateConnectionProfileRequest{Parent: parent, ConnectionProfileId: id, ConnectionProfile: p})
	if err != nil {
		t.Fatalf("create the connection profile %s: %v", id, err)
	}
	got, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteConnectionProfile(context.Background(), &dspb.DeleteConnectionProfileRequest{Name: got.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	return got
}

// dsStream creates a stream (validated) and starts it.
func dsStream(t *testing.T, ctx context.Context, c *datastream.Client, parent, id string, st *dspb.Stream) *dspb.Stream {
	t.Helper()
	op, err := c.CreateStream(ctx, &dspb.CreateStreamRequest{Parent: parent, StreamId: id, Stream: st})
	if err != nil {
		t.Fatalf("create the stream %s: %v", id, err)
	}
	got, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("create the stream %s: %v", id, err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteStream(context.Background(), &dspb.DeleteStreamRequest{Name: got.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	uop, err := c.UpdateStream(ctx, &dspb.UpdateStreamRequest{Stream: &dspb.Stream{Name: got.GetName(), State: dspb.Stream_RUNNING},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}}})
	if err != nil {
		t.Fatalf("start the stream %s: %v", id, err)
	}
	if _, err := uop.Wait(ctx); err != nil {
		t.Fatalf("start the stream %s: %v", id, err)
	}
	dsWaitState(t, ctx, c, got.GetName(), dspb.Stream_RUNNING)
	return got
}

func dsWaitState(t *testing.T, ctx context.Context, c *datastream.Client, name string, want dspb.Stream_State) {
	t.Helper()
	for {
		st, err := c.GetStream(ctx, &dspb.GetStreamRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if st.GetState() == want {
			return
		}
		if ctx.Err() != nil {
			t.Fatalf("the stream %s is %v (errors %v), want %v", name, st.GetState(), st.GetErrors(), want)
		}
		time.Sleep(time.Second)
	}
}

// dsWaitBackfill waits for the object's backfill to complete.
func dsWaitBackfill(t *testing.T, ctx context.Context, c *datastream.Client, stream string, id *dspb.SourceObjectIdentifier) *dspb.StreamObject {
	t.Helper()
	for {
		o, err := c.LookupStreamObject(ctx, &dspb.LookupStreamObjectRequest{Parent: stream, SourceObjectIdentifier: id})
		if err == nil && o.GetBackfillJob().GetState() == dspb.BackfillJob_COMPLETED {
			return o
		}
		if ctx.Err() != nil {
			t.Fatalf("the object's backfill: %v %v", o, err)
		}
		time.Sleep(time.Second)
	}
}

// dsRecord is one event of a Cloud Storage file.
type dsRecord struct {
	ReadMethod string         `json:"read_method"`
	Object     string         `json:"object"`
	Meta       map[string]any `json:"source_metadata"`
	Payload    map[string]any `json:"payload"`
}

// dsRead reads every JSON event under prefix in bucket.
func dsRead(t *testing.T, ctx context.Context, sc *storage.Client, bucket, prefix string) []dsRecord {
	t.Helper()
	var out []dsRecord
	it := sc.Bucket(bucket).Objects(ctx, &storage.Query{Prefix: prefix})
	for {
		a, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(a.Name, ".jsonl") {
			continue
		}
		r, err := sc.Bucket(bucket).Object(a.Name).NewReader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s := bufio.NewScanner(r)
		s.Buffer(make([]byte, 1<<20), 1<<24)
		for s.Scan() {
			var rec dsRecord
			if err := json.Unmarshal(s.Bytes(), &rec); err != nil {
				t.Fatalf("%s: %v", a.Name, err)
			}
			out = append(out, rec)
		}
		_, _ = io.Copy(io.Discard, r)
		_ = r.Close()
	}
	return out
}

// dsWaitRecords reads the bucket until want says the events are there.
func dsWaitRecords(t *testing.T, ctx context.Context, sc *storage.Client, bucket, prefix string, want func([]dsRecord) bool) []dsRecord {
	t.Helper()
	for {
		recs := dsRead(t, ctx, sc, bucket, prefix)
		if want(recs) {
			return recs
		}
		if ctx.Err() != nil {
			t.Fatalf("the events under gs://%s/%s: %+v", bucket, prefix, recs)
		}
		time.Sleep(2 * time.Second)
	}
}

func dsHas(recs []dsRecord, method, change, key string, val any) bool {
	for _, r := range recs {
		if r.ReadMethod == method && fmt.Sprint(r.Meta["change_type"]) == change && fmt.Sprint(r.Payload[key]) == fmt.Sprint(val) {
			return true
		}
	}
	return false
}

// dsBQRows reads a table's rows' (id, item), by id.
func dsBQRows(t *testing.T, ctx context.Context, bq *bigquery.Client, table string) []string {
	t.Helper()
	q := bq.Query("SELECT CAST(id AS STRING) AS id, item FROM `" + table + "` ORDER BY id")
	it, err := q.Read(ctx)
	if err != nil {
		return []string{"error: " + err.Error()}
	}
	var out []string
	for {
		var row struct {
			ID   string              `bigquery:"id"`
			Item bigquery.NullString `bigquery:"item"`
		}
		err := it.Next(&row)
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return []string{"error: " + err.Error()}
		}
		out = append(out, row.ID+"="+row.Item.StringVal)
	}
	sort.Strings(out)
	return out
}

func dsWaitBQ(t *testing.T, ctx context.Context, bq *bigquery.Client, table string, want ...string) {
	t.Helper()
	sort.Strings(want)
	for {
		got := dsBQRows(t, ctx, bq, table)
		if strings.Join(got, ",") == strings.Join(want, ",") {
			return
		}
		if ctx.Err() != nil {
			t.Fatalf("%s = %v, want %v", table, got, want)
		}
		time.Sleep(2 * time.Second)
	}
}

// TestDatastreamCloudSQLPostgres (#3040): a Cloud SQL for PostgreSQL
// instance with cloudsql.logical_decoding on, at its private IP, through
// a private connectivity configuration on its network, as Google's
// "Configure a Cloud SQL for PostgreSQL database" guide prepares it (a
// publication, a pgoutput replication slot). DiscoverConnectionProfile
// reads its schemas, tables and columns. A stream to Cloud Storage (JSON,
// 15-second rotation) backfills the table (postgresql-backfill) and then
// writes its INSERT, UPDATE and DELETE (postgres-cdc-wal) under
// ROOT/PATH/public_orders/yyyy/mm/dd/hh/mm/. A second stream into
// BigQuery (one dataset, merge) makes public_orders match the source,
// with datastream_metadata. A pause drains; RunStream resumes from the
// slot; StartBackfillJob backfills again (MANUAL), StopBackfillJob
// refuses a finished one.
//
// covers: google.cloud.datastream.v1.Datastream/DiscoverConnectionProfile, google.cloud.datastream.v1.Datastream/CreateStream, google.cloud.datastream.v1.Datastream/UpdateStream, google.cloud.datastream.v1.Datastream/RunStream, google.cloud.datastream.v1.Datastream/LookupStreamObject, google.cloud.datastream.v1.Datastream/GetStreamObject, google.cloud.datastream.v1.Datastream/ListStreamObjects, google.cloud.datastream.v1.Datastream/StartBackfillJob, google.cloud.datastream.v1.Datastream/StopBackfillJob
// unverified: google.cloud.datastream.v1.Datastream/CreateStream OK: a Cloud Storage file's name after its folder (Google's pages give it only by example)
// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/datastream/docs/destinations/cloud-storage.
func TestDatastreamCloudSQLPostgres(t *testing.T) {
	h := New(t)
	c := dsClient(t, h)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	h.Endpoint(EnvSQLAdmin)
	sc := dsStorage(t, h)
	bq, bqProject := dsBigQuery(t, h)
	project := dsProject(t, h)
	ctx := h.ContextWithin(14 * time.Minute)
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	parent := "projects/" + project + "/locations/us-central1"

	src := newDSSource(t, h, ctx, "POSTGRES_17", false, "pg-"+sfx, &sqladmin.DatabaseFlags{Name: "cloudsql.logical_decoding", Value: "on"})
	slot := "ds_slot_" + sfx
	eventually(t, "prepare the source", func() error {
		for _, q := range []string{
			`CREATE TABLE IF NOT EXISTS public.orders (id int PRIMARY KEY, item text)`,
			`TRUNCATE public.orders`,
			`INSERT INTO public.orders VALUES (1, 'apple'), (2, 'pear')`,
			`DROP PUBLICATION IF EXISTS ds_pub`,
			`CREATE PUBLICATION ds_pub FOR ALL TABLES`,
			`ALTER USER postgres WITH REPLICATION`,
		} {
			if _, err := src.db.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		return nil
	})
	for _, s := range []string{slot, slot + "_bq"} {
		if _, err := src.db.ExecContext(ctx, `SELECT pg_create_logical_replication_slot($1, 'pgoutput')`, s); err != nil {
			t.Fatal(err)
		}
		s := s
		t.Cleanup(func() {
			_, _ = src.db.ExecContext(context.Background(), `SELECT pg_drop_replication_slot($1) FROM pg_replication_slots WHERE slot_name = $1 AND NOT active`, s)
		})
	}
	var third int64
	fmt.Sscan(sfx, &third)
	pc := dsPrivate(t, ctx, c, parent, src, "pc-pg-"+sfx, third)
	source := dsProfile(t, ctx, c, parent, "pg-"+sfx, &dspb.ConnectionProfile{DisplayName: "pg",
		Profile: &dspb.ConnectionProfile_PostgresqlProfile{PostgresqlProfile: &dspb.PostgresqlProfile{
			Hostname: src.privateIP, Port: 5432, Username: "postgres", Password: pgRootPassword, Database: "postgres"}},
		Connectivity: &dspb.ConnectionProfile_PrivateConnectivity{PrivateConnectivity: &dspb.PrivateConnectivity{PrivateConnection: pc.GetName()}}})

	// Discover: schemas, then public's tables and columns.
	disc, err := c.DiscoverConnectionProfile(ctx, &dspb.DiscoverConnectionProfileRequest{Parent: parent,
		Target:    &dspb.DiscoverConnectionProfileRequest_ConnectionProfileName{ConnectionProfileName: source.GetName()},
		Hierarchy: &dspb.DiscoverConnectionProfileRequest_FullHierarchy{FullHierarchy: true},
		DataObject: &dspb.DiscoverConnectionProfileRequest_PostgresqlRdbms{PostgresqlRdbms: &dspb.PostgresqlRdbms{
			PostgresqlSchemas: []*dspb.PostgresqlSchema{{Schema: "public"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range disc.GetPostgresqlRdbms().GetPostgresqlSchemas() {
		for _, tb := range s.GetPostgresqlTables() {
			if tb.GetTable() == "orders" && len(tb.GetPostgresqlColumns()) == 2 && tb.GetPostgresqlColumns()[0].GetPrimaryKey() {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("discover did not find public.orders(id PRIMARY KEY, item): %v", disc)
	}

	bkt := "ds-pg-" + sfx
	if err := sc.Bucket(bkt).Create(ctx, h.Project(), nil); err != nil {
		t.Fatal(err)
	}
	dest := dsProfile(t, ctx, c, parent, "gcs-pg-"+sfx, &dspb.ConnectionProfile{DisplayName: "gcs",
		Profile: &dspb.ConnectionProfile_GcsProfile{GcsProfile: &dspb.GcsProfile{Bucket: bkt, RootPath: "/root"}}})
	include := &dspb.PostgresqlRdbms{PostgresqlSchemas: []*dspb.PostgresqlSchema{{Schema: "public",
		PostgresqlTables: []*dspb.PostgresqlTable{{Table: "orders"}}}}}
	st := dsStream(t, ctx, c, parent, "pg-gcs-"+sfx, &dspb.Stream{DisplayName: "pg to gcs",
		SourceConfig: &dspb.SourceConfig{SourceConnectionProfile: source.GetName(),
			SourceStreamConfig: &dspb.SourceConfig_PostgresqlSourceConfig{PostgresqlSourceConfig: &dspb.PostgresqlSourceConfig{
				IncludeObjects: include, ReplicationSlot: slot, Publication: "ds_pub"}}},
		DestinationConfig: &dspb.DestinationConfig{DestinationConnectionProfile: dest.GetName(),
			DestinationStreamConfig: &dspb.DestinationConfig_GcsDestinationConfig{GcsDestinationConfig: &dspb.GcsDestinationConfig{
				Path: "/cdc", FileRotationInterval: durationpb.New(15 * time.Second),
				FileFormat: &dspb.GcsDestinationConfig_JsonFileFormat{JsonFileFormat: &dspb.JsonFileFormat{}}}}},
		BackfillStrategy: &dspb.Stream_BackfillAll{BackfillAll: &dspb.Stream_BackfillAllStrategy{}}})
	id := &dspb.SourceObjectIdentifier{SourceIdentifier: &dspb.SourceObjectIdentifier_PostgresqlIdentifier{
		PostgresqlIdentifier: &dspb.SourceObjectIdentifier_PostgresqlObjectIdentifier{Schema: "public", Table: "orders"}}}
	obj := dsWaitBackfill(t, ctx, c, st.GetName(), id)
	if got, err := c.GetStreamObject(ctx, &dspb.GetStreamObjectRequest{Name: obj.GetName()}); err != nil || got.GetDisplayName() != "public.orders" {
		t.Fatalf("get object: %v %v", got, err)
	}
	if o, err := c.ListStreamObjects(ctx, &dspb.ListStreamObjectsRequest{Parent: st.GetName()}).Next(); err != nil || o.GetName() != obj.GetName() {
		t.Fatalf("list objects: %v %v", o, err)
	}
	for _, q := range []string{`INSERT INTO public.orders VALUES (3, 'plum')`, `UPDATE public.orders SET item = 'quince' WHERE id = 2`,
		`DELETE FROM public.orders WHERE id = 1`} {
		if _, err := src.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	prefix := "root/cdc/public_orders/"
	recs := dsWaitRecords(t, ctx, sc, bkt, prefix, func(r []dsRecord) bool {
		return dsHas(r, "postgresql-backfill", "INSERT", "item", "apple") && dsHas(r, "postgresql-backfill", "INSERT", "item", "pear") &&
			dsHas(r, "postgres-cdc-wal", "INSERT", "item", "plum") && dsHas(r, "postgres-cdc-wal", "UPDATE", "item", "quince") &&
			dsHas(r, "postgres-cdc-wal", "DELETE", "id", 1)
	})
	for _, r := range recs {
		if r.Meta["schema"] != "public" || r.Meta["table"] != "orders" {
			t.Errorf("source_metadata %v", r.Meta)
			break
		}
	}

	// Pause: the stream drains and stops; RunStream resumes from the slot.
	pop, err := c.UpdateStream(ctx, &dspb.UpdateStreamRequest{Stream: &dspb.Stream{Name: st.GetName(), State: dspb.Stream_PAUSED},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	dsWaitState(t, ctx, c, st.GetName(), dspb.Stream_PAUSED)
	if _, err := src.db.ExecContext(ctx, `INSERT INTO public.orders VALUES (4, 'fig')`); err != nil {
		t.Fatal(err)
	}
	_, err = c.StartBackfillJob(ctx, &dspb.StartBackfillJobRequest{Object: obj.GetName()})
	dsWantCode(t, "a backfill of a paused stream", err, codes.FailedPrecondition)
	run, err := c.RunStream(ctx, &dspb.RunStreamRequest{Name: st.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	dsWaitState(t, ctx, c, st.GetName(), dspb.Stream_RUNNING)
	dsWaitRecords(t, ctx, sc, bkt, prefix, func(r []dsRecord) bool { return dsHas(r, "postgres-cdc-wal", "INSERT", "item", "fig") })
	_, err = c.StopBackfillJob(ctx, &dspb.StopBackfillJobRequest{Object: obj.GetName()})
	dsWantCode(t, "stopping a finished backfill", err, codes.FailedPrecondition)
	bf, err := c.StartBackfillJob(ctx, &dspb.StartBackfillJobRequest{Object: obj.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if bf.GetObject().GetBackfillJob().GetTrigger() != dspb.BackfillJob_MANUAL {
		t.Errorf("a manual backfill's trigger: %v", bf.GetObject().GetBackfillJob())
	}
	dsWaitBackfill(t, ctx, c, st.GetName(), id)
	dsWaitRecords(t, ctx, sc, bkt, prefix, func(r []dsRecord) bool { return dsHas(r, "postgresql-backfill", "INSERT", "item", "fig") })

	// BigQuery, merge mode: the table matches the source.
	bqDest := dsProfile(t, ctx, c, parent, "bq-pg-"+sfx, &dspb.ConnectionProfile{DisplayName: "bq",
		Profile: &dspb.ConnectionProfile_BigqueryProfile{BigqueryProfile: &dspb.BigQueryProfile{}}})
	dataset := "ds_pg_" + sfx
	if err := bq.Dataset(dataset).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(dataset).DeleteWithContents(context.Background()) })
	dsStream(t, ctx, c, parent, "pg-bq-"+sfx, &dspb.Stream{DisplayName: "pg to bq",
		SourceConfig: &dspb.SourceConfig{SourceConnectionProfile: source.GetName(),
			SourceStreamConfig: &dspb.SourceConfig_PostgresqlSourceConfig{PostgresqlSourceConfig: &dspb.PostgresqlSourceConfig{
				IncludeObjects: include, ReplicationSlot: slot + "_bq", Publication: "ds_pub"}}},
		DestinationConfig: &dspb.DestinationConfig{DestinationConnectionProfile: bqDest.GetName(),
			DestinationStreamConfig: &dspb.DestinationConfig_BigqueryDestinationConfig{BigqueryDestinationConfig: &dspb.BigQueryDestinationConfig{
				DataFreshness: durationpb.New(0),
				DatasetConfig: &dspb.BigQueryDestinationConfig_SingleTargetDataset_{SingleTargetDataset: &dspb.BigQueryDestinationConfig_SingleTargetDataset{
					DatasetId: bqProject + ":" + dataset}},
				WriteMode: &dspb.BigQueryDestinationConfig_Merge_{Merge: &dspb.BigQueryDestinationConfig_Merge{}}}}}})
	table := bqProject + "." + dataset + ".public_orders"
	dsWaitBQ(t, ctx, bq, table, "2=quince", "3=plum", "4=fig")
	for _, q := range []string{`UPDATE public.orders SET item = 'kiwi' WHERE id = 3`, `DELETE FROM public.orders WHERE id = 4`} {
		if _, err := src.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	dsWaitBQ(t, ctx, bq, table, "2=quince", "3=kiwi")
	md, err := bq.Dataset(dataset).Table("public_orders").Metadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hasMeta := false
	for _, f := range md.Schema {
		if f.Name == "datastream_metadata" && f.Type == bigquery.RecordFieldType {
			hasMeta = true
		}
	}
	if !hasMeta || md.TableConstraints == nil || md.TableConstraints.PrimaryKey == nil || strings.Join(md.TableConstraints.PrimaryKey.Columns, ",") != "id" {
		t.Errorf("the table's schema %v, constraints %+v", md.Schema, md.TableConstraints)
	}
}

// TestDatastreamCloudSQLMySQL (#3040): a Cloud SQL for MySQL 8.0
// instance at its private IP (binary log on, ROW, FULL), with a
// replication user granted REPLICATION SLAVE, SELECT and REPLICATION
// CLIENT as Google's guide grants them. A stream to Cloud Storage backfills
// (mysql-backfill-fulldump) and reads the binary log (mysql-cdc-binlog:
// INSERT, UPDATE-INSERT, DELETE, with log_file and log_position); a
// stream into BigQuery datasets per schema, append-only, writes every
// change with its change_type.
//
// covers: google.cloud.datastream.v1.Datastream/CreateConnectionProfile, google.cloud.datastream.v1.Datastream/DiscoverConnectionProfile, google.cloud.datastream.v1.Datastream/CreateStream, google.cloud.datastream.v1.Datastream/UpdateStream, google.cloud.datastream.v1.Datastream/LookupStreamObject
func TestDatastreamCloudSQLMySQL(t *testing.T) {
	h := New(t)
	c := dsClient(t, h)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	h.Endpoint(EnvSQLAdmin)
	sc := dsStorage(t, h)
	bq, bqProject := dsBigQuery(t, h)
	project := dsProject(t, h)
	ctx := h.ContextWithin(14 * time.Minute)
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	parent := "projects/" + project + "/locations/us-central1"

	src := newDSSource(t, h, ctx, "MYSQL_8_0", true, "my-"+sfx)
	eventually(t, "prepare the source", func() error {
		for _, q := range []string{
			"CREATE DATABASE IF NOT EXISTS shop",
			"CREATE TABLE IF NOT EXISTS shop.orders (id INT PRIMARY KEY, item VARCHAR(40))",
			"DELETE FROM shop.orders",
			"INSERT INTO shop.orders VALUES (1, 'apple'), (2, 'pear')",
			"CREATE USER IF NOT EXISTS 'datastream'@'%' IDENTIFIED BY 'Ds-pass1'",
			"GRANT REPLICATION SLAVE, SELECT, REPLICATION CLIENT ON *.* TO 'datastream'@'%'",
		} {
			if _, err := src.db.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		return nil
	})
	var third int64
	fmt.Sscan(sfx, &third)
	pc := dsPrivate(t, ctx, c, parent, src, "pc-my-"+sfx, third+1)
	source := dsProfile(t, ctx, c, parent, "my-"+sfx, &dspb.ConnectionProfile{DisplayName: "mysql",
		Profile: &dspb.ConnectionProfile_MysqlProfile{MysqlProfile: &dspb.MysqlProfile{
			Hostname: src.privateIP, Port: 3306, Username: "datastream", Password: "Ds-pass1"}},
		Connectivity: &dspb.ConnectionProfile_PrivateConnectivity{PrivateConnectivity: &dspb.PrivateConnectivity{PrivateConnection: pc.GetName()}}})
	disc, err := c.DiscoverConnectionProfile(ctx, &dspb.DiscoverConnectionProfileRequest{Parent: parent,
		Target:    &dspb.DiscoverConnectionProfileRequest_ConnectionProfileName{ConnectionProfileName: source.GetName()},
		Hierarchy: &dspb.DiscoverConnectionProfileRequest_HierarchyDepth{HierarchyDepth: 1}})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range disc.GetMysqlRdbms().GetMysqlDatabases() {
		for _, tb := range d.GetMysqlTables() {
			found = found || (d.GetDatabase() == "shop" && tb.GetTable() == "orders")
		}
	}
	if !found {
		t.Fatalf("discover did not find shop.orders: %v", disc)
	}
	include := &dspb.MysqlRdbms{MysqlDatabases: []*dspb.MysqlDatabase{{Database: "shop"}}}

	bkt := "ds-my-" + sfx
	if err := sc.Bucket(bkt).Create(ctx, h.Project(), nil); err != nil {
		t.Fatal(err)
	}
	dest := dsProfile(t, ctx, c, parent, "gcs-my-"+sfx, &dspb.ConnectionProfile{DisplayName: "gcs",
		Profile: &dspb.ConnectionProfile_GcsProfile{GcsProfile: &dspb.GcsProfile{Bucket: bkt}}})
	st := dsStream(t, ctx, c, parent, "my-gcs-"+sfx, &dspb.Stream{DisplayName: "mysql to gcs",
		SourceConfig: &dspb.SourceConfig{SourceConnectionProfile: source.GetName(),
			SourceStreamConfig: &dspb.SourceConfig_MysqlSourceConfig{MysqlSourceConfig: &dspb.MysqlSourceConfig{IncludeObjects: include,
				CdcMethod: &dspb.MysqlSourceConfig_BinaryLogPosition_{BinaryLogPosition: &dspb.MysqlSourceConfig_BinaryLogPosition{}}}}},
		DestinationConfig: &dspb.DestinationConfig{DestinationConnectionProfile: dest.GetName(),
			DestinationStreamConfig: &dspb.DestinationConfig_GcsDestinationConfig{GcsDestinationConfig: &dspb.GcsDestinationConfig{
				Path: "mysql", FileRotationInterval: durationpb.New(15 * time.Second),
				FileFormat: &dspb.GcsDestinationConfig_JsonFileFormat{JsonFileFormat: &dspb.JsonFileFormat{}}}}}})
	id := &dspb.SourceObjectIdentifier{SourceIdentifier: &dspb.SourceObjectIdentifier_MysqlIdentifier{
		MysqlIdentifier: &dspb.SourceObjectIdentifier_MysqlObjectIdentifier{Database: "shop", Table: "orders"}}}
	dsWaitBackfill(t, ctx, c, st.GetName(), id)
	for _, q := range []string{"INSERT INTO shop.orders VALUES (3, 'plum')", "UPDATE shop.orders SET item = 'quince' WHERE id = 2",
		"DELETE FROM shop.orders WHERE id = 1"} {
		if _, err := src.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	recs := dsWaitRecords(t, ctx, sc, bkt, "mysql/shop_orders/", func(r []dsRecord) bool {
		return dsHas(r, "mysql-backfill-fulldump", "INSERT", "item", "apple") && dsHas(r, "mysql-cdc-binlog", "INSERT", "item", "plum") &&
			dsHas(r, "mysql-cdc-binlog", "UPDATE-INSERT", "item", "quince") && dsHas(r, "mysql-cdc-binlog", "DELETE", "id", 1)
	})
	for _, r := range recs {
		if r.ReadMethod == "mysql-cdc-binlog" && (r.Meta["log_file"] == "" || r.Meta["log_file"] == nil || r.Meta["database"] != "shop") {
			t.Errorf("a binary log event's source_metadata %v", r.Meta)
			break
		}
	}

	// BigQuery, a dataset per schema, append-only.
	bqDest := dsProfile(t, ctx, c, parent, "bq-my-"+sfx, &dspb.ConnectionProfile{DisplayName: "bq",
		Profile: &dspb.ConnectionProfile_BigqueryProfile{BigqueryProfile: &dspb.BigQueryProfile{}}})
	prefixDS := "dsmy" + sfx
	t.Cleanup(func() { _ = bq.Dataset(prefixDS + "_shop").DeleteWithContents(context.Background()) })
	dsStream(t, ctx, c, parent, "my-bq-"+sfx, &dspb.Stream{DisplayName: "mysql to bq",
		SourceConfig: &dspb.SourceConfig{SourceConnectionProfile: source.GetName(),
			SourceStreamConfig: &dspb.SourceConfig_MysqlSourceConfig{MysqlSourceConfig: &dspb.MysqlSourceConfig{IncludeObjects: include}}},
		DestinationConfig: &dspb.DestinationConfig{DestinationConnectionProfile: bqDest.GetName(),
			DestinationStreamConfig: &dspb.DestinationConfig_BigqueryDestinationConfig{BigqueryDestinationConfig: &dspb.BigQueryDestinationConfig{
				DatasetConfig: &dspb.BigQueryDestinationConfig_SourceHierarchyDatasets_{SourceHierarchyDatasets: &dspb.BigQueryDestinationConfig_SourceHierarchyDatasets{
					ProjectId:       proto.String(bqProject),
					DatasetTemplate: &dspb.BigQueryDestinationConfig_SourceHierarchyDatasets_DatasetTemplate{Location: "US", DatasetIdPrefix: prefixDS}}},
				WriteMode: &dspb.BigQueryDestinationConfig_AppendOnly_{AppendOnly: &dspb.BigQueryDestinationConfig_AppendOnly{}}}}}})
	if _, err := src.db.ExecContext(ctx, "UPDATE shop.orders SET item = 'kiwi' WHERE id = 3"); err != nil {
		t.Fatal(err)
	}
	table := bqProject + "." + prefixDS + "_shop.orders"
	for {
		q := bq.Query("SELECT datastream_metadata.change_type AS ct, item FROM `" + table + "`")
		it, err := q.Read(ctx)
		got := map[string]bool{}
		if err == nil {
			for {
				var row struct {
					CT   string `bigquery:"ct"`
					Item string `bigquery:"item"`
				}
				if it.Next(&row) != nil {
					break
				}
				got[row.CT+"/"+row.Item] = true
			}
		}
		if got["INSERT/quince"] && got["INSERT/plum"] && got["UPDATE-INSERT/kiwi"] {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("%s: %v %v", table, got, err)
		}
		time.Sleep(2 * time.Second)
	}
}
