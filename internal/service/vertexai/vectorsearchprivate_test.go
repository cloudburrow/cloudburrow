package vertexai

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/kms"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai/matchcontainerpb"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// fakeNets is Compute Engine's networks: the default network of p1, with
// the ranges given.
type fakeNets struct{ ranges map[string]*net.IPNet }

func (f fakeNets) ResolveNetwork(ref, _ string) (string, bool) {
	m := vsNetworkRE.FindStringSubmatch(ref)
	if m == nil || m[2] != "default" {
		return "", false
	}
	if m[1] == "p1" || m[1] == strconv.FormatInt(resource.ProjectNumber("p1"), 10) {
		return "projects/p1/global/networks/default", true
	}
	return "", false
}

func (f fakeNets) AllocatedRange(network, name string) (*net.IPNet, bool) {
	r, ok := f.ranges[name]
	return r, ok && network == "projects/p1/global/networks/default"
}

func (f fakeNets) AllocatedRanges(network string) map[string]*net.IPNet {
	if network != "projects/p1/global/networks/default" {
		return nil
	}
	return f.ranges
}

// fakeAuto is the automation: every consumer gets an endpoint, but on the
// network "nopolicy".
type fakeAuto struct {
	mu   sync.Mutex
	sets map[string][]VectorConsumer
}

func (f *fakeAuto) SetPSCAutomation(att, _, _ string, cs []VectorConsumer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sets == nil {
		f.sets = map[string][]VectorConsumer{}
	}
	f.sets[att] = cs
	return nil
}

func (f *fakeAuto) PSCAutomation(att string) []VectorAutoEndpoint {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []VectorAutoEndpoint
	for i, c := range f.sets[att] {
		out = append(out, VectorAutoEndpoint{Network: c.Network, Project: c.Project, IP: "10.9.0." + strconv.Itoa(10+i), Status: "ACTIVE",
			NetworkStatus: "VALID", ForwardingRule: "projects/" + c.Project + "/regions/us-central1/forwardingRules/auto" + strconv.Itoa(i)})
	}
	return out
}

func cidr(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func createEndpoint(t *testing.T, s *Server, es *indexEndpointService, in *aiplatformpb.IndexEndpoint) *aiplatformpb.IndexEndpoint {
	t.Helper()
	op, err := es.CreateIndexEndpoint(context.Background(), &aiplatformpb.CreateIndexEndpointRequest{Parent: vsParentName, IndexEndpoint: in})
	if err != nil {
		t.Fatal(err)
	}
	e := &aiplatformpb.IndexEndpoint{}
	if err := vsWait(t, s, op).GetResponse().UnmarshalTo(e); err != nil {
		t.Fatal(err)
	}
	return e
}

// streamIndex is a STREAM_UPDATE brute-force index of two dimensions with
// datapoints a [1 0] (kind x, crowding 7) and b [0 1] (kind y).
func streamIndex(t *testing.T, s *Server, is *indexService, key string) *aiplatformpb.Index {
	t.Helper()
	ctx := context.Background()
	in := &aiplatformpb.Index{DisplayName: "private", IndexUpdateMethod: aiplatformpb.Index_STREAM_UPDATE, Metadata: vsMeta(t, "", bruteCfg(2, vsDotProduct))}
	if key != "" {
		in.EncryptionSpec = &aiplatformpb.EncryptionSpec{KmsKeyName: key}
	}
	op, err := is.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: vsParentName, Index: in})
	if err != nil {
		t.Fatal(err)
	}
	ix := opIndex(t, vsWait(t, s, op))
	if _, err := is.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: ix.GetName(), Datapoints: []*aiplatformpb.IndexDatapoint{
		{DatapointId: "a", FeatureVector: []float32{1, 0}, Restricts: []*aiplatformpb.IndexDatapoint_Restriction{{Namespace: "kind", AllowList: []string{"x"}}},
			CrowdingTag: &aiplatformpb.IndexDatapoint_CrowdingTag{CrowdingAttribute: "7"}},
		{DatapointId: "b", FeatureVector: []float32{0, 1}, Restricts: []*aiplatformpb.IndexDatapoint_Restriction{{Namespace: "kind", AllowList: []string{"y"}}}},
	}}); err != nil {
		t.Fatal(err)
	}
	return ix
}

func deploy(t *testing.T, s *Server, es *indexEndpointService, e, ix string, d *aiplatformpb.DeployedIndex) (*aiplatformpb.DeployedIndex, error) {
	t.Helper()
	d.Index = ix
	op, err := es.DeployIndex(context.Background(), &aiplatformpb.DeployIndexRequest{IndexEndpoint: e, DeployedIndex: d})
	if err != nil {
		return nil, err
	}
	resp := &aiplatformpb.DeployIndexResponse{}
	if err := vsWait(t, s, op).GetResponse().UnmarshalTo(resp); err != nil {
		t.Fatal(err)
	}
	return resp.GetDeployedIndex(), nil
}

// matchClient dials the endpoint's private listener, as a VM's connection
// to its address reaches it.
func matchClient(t *testing.T, addr string) matchcontainerpb.MatchServiceClient {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), apiauthtest.DialOption())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return matchcontainerpb.NewMatchServiceClient(conn)
}

func neighborIDs(r *matchcontainerpb.MatchResponse) string {
	var ids []string
	for _, n := range r.GetNeighbor() {
		ids = append(ids, n.GetId())
	}
	return strings.Join(ids, ",")
}

// A VPC endpoint (#2364): the network by project number, an address from
// the network's private services access range, the container MatchService
// at the endpoint's listener, the regional API refused, and the deployment
// rules.
func TestVectorSearchVPCEndpoint(t *testing.T) {
	ctx := context.Background()
	s, _, is, es, ms := newVSServer(t)
	nets := fakeNets{ranges: map[string]*net.IPNet{}}
	s.SetVectorNetworks(nets, nil)
	network := "projects/" + strconv.FormatInt(resource.ProjectNumber("p1"), 10) + "/global/networks/default"
	if _, err := es.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: vsParentName,
		IndexEndpoint: &aiplatformpb.IndexEndpoint{DisplayName: "x", Network: "projects/1/global/networks/other"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an unknown network: %v", err)
	}
	e := createEndpoint(t, s, es, &aiplatformpb.IndexEndpoint{DisplayName: "vpc", Network: network})
	if e.GetPublicEndpointDomainName() != "" || e.GetNetwork() != network {
		t.Errorf("endpoint %v", e)
	}
	ix := streamIndex(t, s, is, "")
	if _, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "nope"}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a network without private services access: %v", err)
	}
	nets.ranges["psa"] = cidr(t, "10.20.0.0/24")
	nets.ranges["psa2"] = cidr(t, "10.30.0.0/24")
	if _, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "x", ReservedIpRanges: []string{"missing"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a reserved range not allocated: %v", err)
	}
	if _, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "x", DeploymentGroup: strings.Repeat("g", 65)}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a long deployment group: %v", err)
	}
	d, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "vpc1", ReservedIpRanges: []string{"psa2"}, DeploymentGroup: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	ip := d.GetPrivateEndpoints().GetMatchGrpcAddress()
	if ip != "10.30.0.254" || d.GetDeploymentGroup() != "prod" {
		t.Fatalf("deployed %v", d)
	}
	if _, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "vpc2", ReservedIpRanges: []string{"psa"}, DeploymentGroup: "prod"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a group with other ranges: %v", err)
	}
	d2, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "vpc2", ReservedIpRanges: []string{"psa2"}, DeploymentGroup: "prod"})
	if err != nil || d2.GetPrivateEndpoints().GetMatchGrpcAddress() != "10.30.0.253" {
		t.Fatalf("a second deployment in the group: %v %v", d2, err)
	}
	for i := 0; i < 4; i++ {
		if _, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "g" + strconv.Itoa(i), DeploymentGroup: "grp" + strconv.Itoa(i)}); err != nil {
			t.Fatalf("group %d: %v", i, err)
		}
	}
	if _, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "g9", DeploymentGroup: "grp9"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a sixth deployment group: %v", err)
	}
	eps := s.VectorPrivateEndpoints("projects/p1/global/networks/default")
	if len(eps) != 6 || eps[0].Listener == "" {
		t.Fatalf("private endpoints %v", eps)
	}
	if users := s.VectorNetworkUsers("projects/p1/global/networks/default"); len(users) != 1 || !strings.Contains(users[0], e.GetName()) {
		t.Errorf("network users %v", users)
	}
	var listener string
	for _, p := range eps {
		if p.IP == ip {
			listener = p.Listener
		}
	}
	c := matchClient(t, listener)
	r, err := c.Match(ctx, &matchcontainerpb.MatchRequest{DeployedIndexId: "vpc1", FloatVal: []float32{1, 0.1}, NumNeighbors: 5, EmbeddingEnabled: true})
	if err != nil || neighborIDs(r) != "a,b" || r.GetNeighbor()[0].GetDistance() != 1 || r.GetNeighbor()[0].GetCrowdingAttribute() != 7 ||
		len(r.GetEmbeddings()) != 2 || r.GetEmbeddings()[0].GetRestricts()[0].GetAllowTokens()[0] != "x" {
		t.Fatalf("Match: %v %v", r, err)
	}
	r, err = c.Match(ctx, &matchcontainerpb.MatchRequest{DeployedIndexId: "vpc1", FloatVal: []float32{1, 0}, Restricts: []*matchcontainerpb.Namespace{{Name: "kind", AllowTokens: []string{"y"}}}})
	if err != nil || neighborIDs(r) != "b" {
		t.Errorf("Match with a restrict: %v %v", r, err)
	}
	r, err = c.Match(ctx, &matchcontainerpb.MatchRequest{DeployedIndexId: "vpc1", EmbeddingId: "b"})
	if err != nil || neighborIDs(r) != "b,a" {
		t.Errorf("Match by embedding_id: %v %v", r, err)
	}
	b, err := c.BatchMatch(ctx, &matchcontainerpb.BatchMatchRequest{Requests: []*matchcontainerpb.BatchMatchRequest_BatchMatchRequestPerIndex{
		{DeployedIndexId: "vpc2", Requests: []*matchcontainerpb.MatchRequest{{FloatVal: []float32{0, 1}}, {FloatVal: []float32{1, 0}, NumNeighbors: 1}}},
		{DeployedIndexId: "missing", Requests: []*matchcontainerpb.MatchRequest{{FloatVal: []float32{0, 1}}}},
	}})
	if err != nil || len(b.GetResponses()) != 2 || neighborIDs(b.GetResponses()[0].GetResponses()[0]) != "b,a" || neighborIDs(b.GetResponses()[0].GetResponses()[1]) != "a" ||
		b.GetResponses()[1].GetStatus().GetCode() != int32(codes.NotFound) {
		t.Errorf("BatchMatch: %v %v", b, err)
	}
	g, err := c.BatchGetEmbeddings(ctx, &matchcontainerpb.BatchGetEmbeddingsRequest{DeployedIndexId: "vpc1", Id: []string{"b", "zz"}})
	if err != nil || len(g.GetEmbeddings()) != 1 || g.GetEmbeddings()[0].GetFloatVal()[1] != 1 {
		t.Errorf("BatchGetEmbeddings: %v %v", g, err)
	}
	if _, err := ms.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "vpc1",
		Queries: []*aiplatformpb.FindNeighborsRequest_Query{{Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{1, 0}}}}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("FindNeighbors at the API on a VPC endpoint: %v", err)
	}
	// Restart: the deployments, their addresses and a listener come back.
	s2 := NewServer(nil)
	s2.SetVectorSearch(nil, s.vectors().file)
	s2.SetVectorNetworks(nets, nil)
	t.Cleanup(s2.stopVectorPlanes)
	eps2 := s2.VectorPrivateEndpoints("projects/p1/global/networks/default")
	if len(eps2) != 6 {
		t.Fatalf("after a restart: %v", eps2)
	}
	r, err = matchClient(t, eps2[0].Listener).Match(ctx, &matchcontainerpb.MatchRequest{DeployedIndexId: "vpc1", FloatVal: []float32{0, 1}})
	if err != nil || neighborIDs(r) != "b,a" {
		t.Errorf("Match after a restart: %v %v", r, err)
	}
	for _, id := range []string{"vpc1", "vpc2", "g0", "g1", "g2", "g3"} {
		if _, err := es.UndeployIndex(ctx, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: e.GetName(), DeployedIndexId: id}); err != nil {
			t.Fatal(err)
		}
	}
	if eps := s.VectorPrivateEndpoints("projects/p1/global/networks/default"); len(eps) != 0 {
		t.Errorf("after undeploying: %v", eps)
	}
	if _, err := c.Match(ctx, &matchcontainerpb.MatchRequest{DeployedIndexId: "vpc1", FloatVal: []float32{1, 0}}); err == nil {
		t.Error("the listener still answers after the last undeployment")
	}
}

// A Private Service Connect endpoint (#2364): a service attachment per
// deployment, accepted for the allow list's projects, and automation's
// endpoints.
func TestVectorSearchPSCEndpoint(t *testing.T) {
	ctx := context.Background()
	s, _, is, es, ms := newVSServer(t)
	auto := &fakeAuto{}
	s.SetVectorNetworks(fakeNets{}, auto)
	if _, err := es.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: vsParentName, IndexEndpoint: &aiplatformpb.IndexEndpoint{
		DisplayName: "x", PrivateServiceConnectConfig: &aiplatformpb.PrivateServiceConnectConfig{EnablePrivateServiceConnect: true,
			PscAutomationConfigs: []*aiplatformpb.PSCAutomationConfig{{ProjectId: "p1", Network: "projects/p1/global/networks/default"}}}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("endpoint-level automation: %v", err)
	}
	e := createEndpoint(t, s, es, &aiplatformpb.IndexEndpoint{DisplayName: "psc",
		PrivateServiceConnectConfig: &aiplatformpb.PrivateServiceConnectConfig{EnablePrivateServiceConnect: true, ProjectAllowlist: []string{"p1"}}})
	ix := streamIndex(t, s, is, "")
	if _, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "x", ReservedIpRanges: []string{"r"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("reserved ranges on a PSC endpoint: %v", err)
	}
	if _, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "x", PscAutomationConfigs: []*aiplatformpb.PSCAutomationConfig{
		{ProjectId: "p1", Network: "projects/p1/global/networks/default"}, {ProjectId: "p1", Network: "projects/p1/global/networks/default"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("one project and network twice: %v", err)
	}
	d, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "psc1", PscAutomationConfigs: []*aiplatformpb.PSCAutomationConfig{
		{ProjectId: "p1", Network: "projects/p1/global/networks/default"}}})
	if err != nil {
		t.Fatal(err)
	}
	att := d.GetPrivateEndpoints().GetServiceAttachment()
	if !strings.HasPrefix(att, "projects/") || !strings.Contains(att, "/regions/us-central1/serviceAttachments/") {
		t.Fatalf("service attachment %q", att)
	}
	auto.mu.Lock()
	consumers := auto.sets[att]
	auto.mu.Unlock()
	if len(consumers) != 1 || consumers[0].Network != "projects/p1/global/networks/default" || consumers[0].Project != "p1" {
		t.Errorf("automation asked for %v", consumers)
	}
	got, err := es.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: e.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	gd := got.GetDeployedIndexes()[0]
	if a := gd.GetPrivateEndpoints().GetPscAutomatedEndpoints(); len(a) != 1 || a[0].GetMatchAddress() != "10.9.0.10" ||
		gd.GetPscAutomationConfigs()[0].GetState() != aiplatformpb.PSCAutomationState_PSC_AUTOMATION_STATE_SUCCESSFUL {
		t.Errorf("automated endpoints %v", gd)
	}
	ep, accepted, ok := s.VectorServiceAttachment(att, "p1")
	if !ok || !accepted || ep.Listener == "" {
		t.Fatalf("attachment for p1: %v %v %v", ep, accepted, ok)
	}
	if _, accepted, ok := s.VectorServiceAttachment(att, "other"); !ok || accepted {
		t.Errorf("a project off the allow list: %v %v", accepted, ok)
	}
	r, err := matchClient(t, ep.Listener).Match(ctx, &matchcontainerpb.MatchRequest{DeployedIndexId: "psc1", FloatVal: []float32{0, 1}, NumNeighbors: 1})
	if err != nil || neighborIDs(r) != "b" {
		t.Errorf("Match through the attachment: %v %v", r, err)
	}
	if _, err := ms.ReadIndexDatapoints(ctx, &aiplatformpb.ReadIndexDatapointsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "psc1", Ids: []string{"a"}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("ReadIndexDatapoints at the API on a PSC endpoint: %v", err)
	}
	if _, err := es.UndeployIndex(ctx, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "psc1"}); err != nil {
		t.Fatal(err)
	}
	auto.mu.Lock()
	left := auto.sets[att]
	auto.mu.Unlock()
	if len(left) != 0 {
		t.Errorf("the automated endpoints outlived the deployment: %v", left)
	}
	if _, _, ok := s.VectorServiceAttachment(att, "p1"); ok {
		t.Error("the attachment outlived the deployment")
	}
}

// Customer-managed keys (#2364): an index and an endpoint with a key of
// their region; a query is FAILED_PRECONDITION while the key's version is
// disabled; the datapoints are never written in the clear, and open after
// a restart once the key is enabled.
func TestVectorSearchCMEK(t *testing.T) {
	ctx := context.Background()
	k := kms.NewServer(store.NewMemory())
	key := testKey(t, k, "us-central1", "vs")
	other := testKey(t, k, "us-central1", "vs2")
	eu := testKey(t, k, "europe-west4", "vs-eu")
	s, _, is, es, ms := newVSServer(t)
	in := &aiplatformpb.Index{DisplayName: "x", Metadata: vsMeta(t, "", bruteCfg(2, vsDotProduct)), EncryptionSpec: &aiplatformpb.EncryptionSpec{KmsKeyName: key}}
	if _, err := is.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: vsParentName, Index: in}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a key without Cloud KMS: %v", err)
	}
	useKMS(s, k)
	in.EncryptionSpec.KmsKeyName = eu
	if _, err := is.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: vsParentName, Index: in}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a key in another region: %v", err)
	}
	ix := streamIndex(t, s, is, key)
	if ix.GetEncryptionSpec().GetKmsKeyName() != key {
		t.Errorf("encryption_spec %v", ix.GetEncryptionSpec())
	}
	plain := publicEndpoint(t, s, es)
	if _, err := deploy(t, s, es, plain.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "x"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("to an endpoint without the key: %v", err)
	}
	wrong := createEndpoint(t, s, es, &aiplatformpb.IndexEndpoint{DisplayName: "o", PublicEndpointEnabled: true, EncryptionSpec: &aiplatformpb.EncryptionSpec{KmsKeyName: other}})
	if _, err := deploy(t, s, es, wrong.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "x"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("to an endpoint with another key: %v", err)
	}
	e := createEndpoint(t, s, es, &aiplatformpb.IndexEndpoint{DisplayName: "k", PublicEndpointEnabled: true, EncryptionSpec: &aiplatformpb.EncryptionSpec{KmsKeyName: key}})
	if _, err := deploy(t, s, es, e.GetName(), ix.GetName(), &aiplatformpb.DeployedIndex{Id: "enc"}); err != nil {
		t.Fatal(err)
	}
	query := func() error {
		_, err := ms.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "enc",
			Queries: []*aiplatformpb.FindNeighborsRequest_Query{{Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{1, 0}}}}})
		return err
	}
	if err := query(); err != nil {
		t.Fatalf("a query with the key enabled: %v", err)
	}
	b, err := readFile(s.vectors().file)
	if err != nil || strings.Contains(b, `"featureVector"`) || !strings.Contains(b, "sealedDatapoints") {
		t.Fatalf("the state file holds the datapoints in the clear (%v)", err)
	}
	setKeyState(t, k, key, kmspb.CryptoKeyVersion_DISABLED)
	if err := query(); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a query with the version disabled: %v", err)
	}
	if _, err := is.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: ix.GetName(),
		Datapoints: []*aiplatformpb.IndexDatapoint{{DatapointId: "c", FeatureVector: []float32{1, 1}}}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("an upsert with the version disabled: %v", err)
	}
	if got, err := is.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ix.GetName()}); err != nil || got.GetIndexStats().GetVectorsCount() != 2 {
		t.Errorf("GetIndex with the version disabled: %v %v", got, err)
	}
	// Restart with the version disabled: the datapoints stay sealed; once
	// it is enabled, they open.
	s2 := NewServer(nil)
	useKMS(s2, k)
	s2.SetVectorSearch(nil, s.vectors().file)
	ms2 := &matchService{s: s2}
	q2 := func() (*aiplatformpb.FindNeighborsResponse, error) {
		return ms2.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "enc",
			Queries: []*aiplatformpb.FindNeighborsRequest_Query{{Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{0, 1}}}}})
	}
	if _, err := q2(); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("after a restart, disabled: %v", err)
	}
	if got, err := (&indexService{s: s2}).GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ix.GetName()}); err != nil || got.GetIndexStats().GetVectorsCount() != 2 {
		t.Errorf("GetIndex after a restart, sealed: %v %v", got, err)
	}
	setKeyState(t, k, key, kmspb.CryptoKeyVersion_ENABLED)
	r, err := q2()
	if err != nil || len(r.GetNearestNeighbors()[0].GetNeighbors()) != 2 || r.GetNearestNeighbors()[0].GetNeighbors()[0].GetDatapoint().GetDatapointId() != "b" {
		t.Errorf("after a restart, enabled: %v %v", r, err)
	}
	if _, err := es.UndeployIndex(ctx, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "enc"}); err != nil {
		t.Errorf("undeploy: %v", err)
	}
}

func readFile(name string) (string, error) {
	b, err := os.ReadFile(filepath.Clean(name))
	return string(b), err
}
