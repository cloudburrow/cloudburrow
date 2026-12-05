//go:build compat

package compat

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai/matchcontainerpb"
)

// vsStreamIndex makes a STREAM_UPDATE brute-force index of two dimensions
// (with the key, when not "") holding a [1 0] and b [0 1].
func vsStreamIndex(ctx context.Context, t *testing.T, ic *aiplatform.IndexClient, parent, name, key string) *aiplatformpb.Index {
	t.Helper()
	in := &aiplatformpb.Index{DisplayName: name, IndexUpdateMethod: aiplatformpb.Index_STREAM_UPDATE,
		Metadata: vsMetadata(t, map[string]any{"config": map[string]any{"dimensions": 2, "distanceMeasureType": "DOT_PRODUCT_DISTANCE",
			"algorithmConfig": map[string]any{"bruteForceConfig": map[string]any{}}}})}
	if key != "" {
		in.EncryptionSpec = &aiplatformpb.EncryptionSpec{KmsKeyName: key}
	}
	op, err := ic.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: parent, Index: in})
	if err != nil {
		t.Fatalf("CreateIndex %s: %v", name, err)
	}
	ix, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateIndex %s's operation: %v", name, err)
	}
	t.Cleanup(func() {
		if op, err := ic.DeleteIndex(context.Background(), &aiplatformpb.DeleteIndexRequest{Name: ix.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if _, err := ic.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: ix.GetName(), Datapoints: []*aiplatformpb.IndexDatapoint{
		{DatapointId: "a", FeatureVector: []float32{1, 0}}, {DatapointId: "b", FeatureVector: []float32{0, 1}}}}); err != nil {
		t.Fatalf("UpsertDatapoints: %v", err)
	}
	return ix
}

// vsEndpoint makes an index endpoint and deletes it (undeploying first)
// when the test ends.
func vsEndpoint(ctx context.Context, t *testing.T, ec *aiplatform.IndexEndpointClient, parent string, in *aiplatformpb.IndexEndpoint) *aiplatformpb.IndexEndpoint {
	t.Helper()
	op, err := ec.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: parent, IndexEndpoint: in})
	if err != nil {
		t.Fatalf("CreateIndexEndpoint %s: %v", in.GetDisplayName(), err)
	}
	e, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateIndexEndpoint %s's operation: %v", in.GetDisplayName(), err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		if got, err := ec.GetIndexEndpoint(bg, &aiplatformpb.GetIndexEndpointRequest{Name: e.GetName()}); err == nil {
			for _, d := range got.GetDeployedIndexes() {
				if op, err := ec.UndeployIndex(bg, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: e.GetName(), DeployedIndexId: d.GetId()}); err == nil {
					_, _ = op.Wait(bg)
				}
			}
		}
		if op, err := ec.DeleteIndexEndpoint(bg, &aiplatformpb.DeleteIndexEndpointRequest{Name: e.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
	})
	return e
}

func vsDeploy(ctx context.Context, ec *aiplatform.IndexEndpointClient, endpoint string, d *aiplatformpb.DeployedIndex) (*aiplatformpb.DeployedIndex, error) {
	op, err := ec.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: endpoint, DeployedIndex: d})
	if err != nil {
		return nil, err
	}
	resp, err := op.Wait(ctx)
	if err != nil {
		return nil, err
	}
	return resp.GetDeployedIndex(), nil
}

// covers: google.cloud.aiplatform.v1.IndexService/CreateIndex, google.cloud.aiplatform.v1.IndexService/GetIndex, google.cloud.aiplatform.v1.IndexService/UpsertDatapoints, google.cloud.aiplatform.v1.IndexEndpointService/CreateIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeployIndex, google.cloud.aiplatform.v1.MatchService/FindNeighbors, google.cloud.aiplatform.v1.MatchService/ReadIndexDatapoints
//
// TestVectorSearchCMEK (#2364), with the official Go clients and the run
// shard's Cloud KMS: an index and an index endpoint with
// encryption_spec.kms_key_name, a key in us-central1 the Agent Platform
// Service Agent may use. A key in another region is INVALID_ARGUMENT; an
// index deploys only to an endpoint with its key. With the key's version
// enabled the deployment answers FindNeighbors and ReadIndexDatapoints;
// disabled, both and UpsertDatapoints are FAILED_PRECONDITION ("Requests
// that need to access protected data fail with a FAILED_PRECONDITION
// error"), while GetIndex still answers; enabled again, queries answer.
// Measured first: encryption_spec was 501.
func TestVectorSearchCMEK(t *testing.T) {
	h := New(t)
	endpoint := shardEndpoint(h, envRunLocalAI, EnvPrediction)
	shardEndpoint(h, envRunKMS, EnvKMS)
	k := kmsClients(t, h)["grpc"]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	agent := aiServiceAgent(h.Project(), "gcp-sa-aiplatform.iam.gserviceaccount.com")
	key := aiCMEKKey(t, h, k, "us-central1", "vs-cmek-"+suffix, agent)
	other := aiCMEKKey(t, h, k, "us-central1", "vs-cmek-o-"+suffix, agent)
	eu := aiCMEKKey(t, h, k, "europe-west4", "vs-cmek-eu-"+suffix, agent)
	opts := vertexOpts(endpoint)
	ic, err := aiplatform.NewIndexClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer ic.Close()
	ec, err := aiplatform.NewIndexEndpointClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer ec.Close()
	mc, err := aiplatform.NewMatchClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	parent := runParent(h)

	if _, err := ic.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: parent, Index: &aiplatformpb.Index{DisplayName: "eu",
		Metadata:       vsMetadata(t, map[string]any{"config": map[string]any{"dimensions": 2, "algorithmConfig": map[string]any{"bruteForceConfig": map[string]any{}}}}),
		EncryptionSpec: &aiplatformpb.EncryptionSpec{KmsKeyName: eu}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an index with a key in europe-west4 = %v, want InvalidArgument", err)
	}
	ix := vsStreamIndex(ctx, t, ic, parent, "vs-cmek-"+suffix, key)
	if got, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ix.GetName()}); err != nil || got.GetEncryptionSpec().GetKmsKeyName() != key {
		t.Fatalf("GetIndex: %v %v", got.GetEncryptionSpec(), err)
	}
	wrong := vsEndpoint(ctx, t, ec, parent, &aiplatformpb.IndexEndpoint{DisplayName: "vs-cmek-o-" + suffix, PublicEndpointEnabled: true,
		EncryptionSpec: &aiplatformpb.EncryptionSpec{KmsKeyName: other}})
	if _, err := vsDeploy(ctx, ec, wrong.GetName(), &aiplatformpb.DeployedIndex{Id: "wrong_" + suffix, Index: ix.GetName()}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("deploy to an endpoint with another key = %v, want InvalidArgument", err)
	}
	e := vsEndpoint(ctx, t, ec, parent, &aiplatformpb.IndexEndpoint{DisplayName: "vs-cmek-" + suffix, PublicEndpointEnabled: true,
		EncryptionSpec: &aiplatformpb.EncryptionSpec{KmsKeyName: key}})
	if e.GetEncryptionSpec().GetKmsKeyName() != key {
		t.Errorf("the endpoint's encryption_spec = %v", e.GetEncryptionSpec())
	}
	id := "cmek_" + suffix
	if _, err := vsDeploy(ctx, ec, e.GetName(), &aiplatformpb.DeployedIndex{Id: id, Index: ix.GetName()}); err != nil {
		t.Fatalf("DeployIndex: %v", err)
	}
	find := func() error {
		resp, err := mc.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: id,
			Queries: []*aiplatformpb.FindNeighborsRequest_Query{{Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{0, 1}}}}})
		if err == nil && strings.Join(vsIDsOf(resp.GetNearestNeighbors()[0]), ",") != "b,a" {
			return fmt.Errorf("neighbours %v", vsIDsOf(resp.GetNearestNeighbors()[0]))
		}
		return err
	}
	read := func() error {
		_, err := mc.ReadIndexDatapoints(ctx, &aiplatformpb.ReadIndexDatapointsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: id, Ids: []string{"a"}})
		return err
	}
	if err := find(); err != nil {
		t.Fatalf("FindNeighbors with the key enabled: %v", err)
	}
	if err := read(); err != nil {
		t.Errorf("ReadIndexDatapoints with the key enabled: %v", err)
	}
	version := key + "/cryptoKeyVersions/1"
	setVersionState(t, h, k, version, kmspb.CryptoKeyVersion_DISABLED)
	t.Cleanup(func() { setVersionState(t, h, k, version, kmspb.CryptoKeyVersion_ENABLED) })
	if err := keyEventually(func() error {
		if err := find(); status.Code(err) != codes.FailedPrecondition {
			return fmt.Errorf("FindNeighbors = %v", err)
		}
		return nil
	}); err != nil {
		t.Errorf("with the version disabled: %v, want FailedPrecondition", err)
	}
	if err := read(); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("ReadIndexDatapoints with the version disabled = %v, want FailedPrecondition", err)
	}
	if _, err := ic.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: ix.GetName(),
		Datapoints: []*aiplatformpb.IndexDatapoint{{DatapointId: "c", FeatureVector: []float32{1, 1}}}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("UpsertDatapoints with the version disabled = %v, want FailedPrecondition", err)
	}
	if got, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ix.GetName()}); err != nil || got.GetIndexStats().GetVectorsCount() != 2 {
		t.Errorf("GetIndex with the version disabled: %v %v", got.GetIndexStats(), err)
	}
	setVersionState(t, h, k, version, kmspb.CryptoKeyVersion_ENABLED)
	if err := keyEventually(find); err != nil {
		t.Errorf("FindNeighbors with the version enabled again: %v", err)
	}
}

// vsGRPCFrame is msg as a gRPC message on the wire: uncompressed, its
// length big-endian.
func vsGRPCFrame(t *testing.T, msg proto.Message) string {
	t.Helper()
	b, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	frame := make([]byte, 5, 5+len(b))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(b)))
	return base64.StdEncoding.EncodeToString(append(frame, b...))
}

// covers: google.cloud.aiplatform.v1.IndexEndpointService/CreateIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/GetIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeployIndex, google.cloud.aiplatform.v1.IndexEndpointService/UndeployIndex, google.cloud.aiplatform.v1.MatchService/FindNeighbors
//
// TestVectorSearchPrivateEndpointsFromAVM (#2364), with the official Go
// clients (aiplatform/apiv1, compute/apiv1, networkconnectivity/apiv1) and
// a VM on the run shard's Compute Engine: three index endpoints of the
// default network's project, each with a deployment of one streaming
// index, are queried from the VM with MatchService.Match
// (google.cloud.aiplatform.container.v1, the Python SDK's
// match_service.proto, which Google's grpc_cli example calls) on port
// 10000:
//
//   - VPC Network Peering: network as projects/{project number}/global/
//     networks/default, deployed with reserved_ip_ranges naming the
//     network's private services access range and a deployment group, at
//     its match_grpc_address in that range;
//   - Private Service Connect, by hand: project_allowlist naming the
//     project; a forwarding rule targeting the deployment's
//     service_attachment is ACCEPTED, and the VM queries its address;
//   - Private Service Connect automation: a service connection policy of
//     class gcp-vertexai on the network, psc_automation_configs naming the
//     project and network; the deployment reports a psc_automated_endpoint
//     whose match_address the VM queries.
//
// Each answers the VM b then a for [0 1]. FindNeighbors at the API is
// FAILED_PRECONDITION for the VPC endpoint (its queries are the network's).
func TestVectorSearchPrivateEndpointsFromAVM(t *testing.T) {
	h := New(t)
	endpoint := shardEndpoint(h, envRunLocalAI, EnvPrediction)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_COMPUTE", EnvCompute)
	copts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	number := strconv.FormatInt(resource.ProjectNumber(p), 10)
	const region, zone = "us-central1", "us-central1-a"
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	opts := vertexOpts(endpoint)
	ic, err := aiplatform.NewIndexClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer ic.Close()
	ec, err := aiplatform.NewIndexEndpointClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer ec.Close()
	mc, err := aiplatform.NewMatchClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	gaddrs, _ := computeapi.NewGlobalAddressesRESTClient(ctx, copts...)
	rules, _ := computeapi.NewForwardingRulesRESTClient(ctx, copts...)
	insts, err := computeapi.NewInstancesRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	parent := runParent(h)
	network := "projects/" + number + "/global/networks/default"

	// The network's private services access range.
	rng := "ct-vs-psa-" + suffix
	op, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: p, AddressResource: &computepb.Address{
		Name: proto.String(rng), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
		PrefixLength: proto.Int32(24), Network: proto.String("global/networks/default")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: p, Address: rng})
	})
	// The range is peered only once Service Networking connects it, as
	// `gcloud services vpc-peerings connect` does (#2482).
	psaConnect(t, h.Endpoint(EnvCompute), p, "default", rng)
	ra, err := gaddrs.Get(ctx, &computepb.GetGlobalAddressRequest{Project: p, Address: rng})
	if err != nil {
		t.Fatal(err)
	}

	ix := vsStreamIndex(ctx, t, ic, parent, "vs-priv-"+suffix, "")

	// VPC Network Peering.
	if _, err := ec.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: parent, IndexEndpoint: &aiplatformpb.IndexEndpoint{
		DisplayName: "missing", Network: "projects/" + number + "/global/networks/no-such-" + suffix}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an endpoint on a network that does not exist = %v, want InvalidArgument", err)
	}
	vpc := vsEndpoint(ctx, t, ec, parent, &aiplatformpb.IndexEndpoint{DisplayName: "vs-vpc-" + suffix, Network: network})
	if vpc.GetNetwork() != network || vpc.GetPublicEndpointDomainName() != "" {
		t.Errorf("the VPC endpoint: network %q, domain %q", vpc.GetNetwork(), vpc.GetPublicEndpointDomainName())
	}
	if _, err := vsDeploy(ctx, ec, vpc.GetName(), &aiplatformpb.DeployedIndex{Id: "bad_" + suffix, Index: ix.GetName(),
		PscAutomationConfigs: []*aiplatformpb.PSCAutomationConfig{{ProjectId: p, Network: network}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("psc_automation_configs on a VPC endpoint = %v, want InvalidArgument", err)
	}
	vpcID := "vpc_" + suffix
	vd, err := vsDeploy(ctx, ec, vpc.GetName(), &aiplatformpb.DeployedIndex{Id: vpcID, Index: ix.GetName(), ReservedIpRanges: []string{rng}, DeploymentGroup: "prod"})
	if err != nil {
		t.Fatalf("DeployIndex to the VPC endpoint: %v", err)
	}
	vpcIP := vd.GetPrivateEndpoints().GetMatchGrpcAddress()
	if !strings.HasPrefix(vpcIP, strings.TrimSuffix(ra.GetAddress(), ".0")+".") || vd.GetDeploymentGroup() != "prod" {
		t.Errorf("the VPC deployment: match_grpc_address %q (range %s/24), group %q", vpcIP, ra.GetAddress(), vd.GetDeploymentGroup())
	}
	if _, err := mc.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: vpc.GetName(), DeployedIndexId: vpcID,
		Queries: []*aiplatformpb.FindNeighborsRequest_Query{{Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{0, 1}}}}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("FindNeighbors at the API on the VPC endpoint = %v, want FailedPrecondition", err)
	}

	// Private Service Connect by hand.
	psc := vsEndpoint(ctx, t, ec, parent, &aiplatformpb.IndexEndpoint{DisplayName: "vs-psc-" + suffix,
		PrivateServiceConnectConfig: &aiplatformpb.PrivateServiceConnectConfig{EnablePrivateServiceConnect: true, ProjectAllowlist: []string{p}}})
	pscID := "psc_" + suffix
	pd, err := vsDeploy(ctx, ec, psc.GetName(), &aiplatformpb.DeployedIndex{Id: pscID, Index: ix.GetName()})
	if err != nil {
		t.Fatalf("DeployIndex to the PSC endpoint: %v", err)
	}
	att := pd.GetPrivateEndpoints().GetServiceAttachment()
	if !strings.Contains(att, "/regions/"+region+"/serviceAttachments/") {
		t.Fatalf("the PSC deployment's service_attachment = %q", att)
	}
	fr := "ct-vs-psc-" + suffix
	op, err = rules.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String(fr), Network: proto.String("global/networks/default"), Target: proto.String(att)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := rules.Delete(context.Background(), &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: fr}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	rule, err := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: fr})
	if err != nil || rule.GetPscConnectionStatus() != "ACCEPTED" {
		t.Fatalf("the forwarding rule: %v %v; want ACCEPTED", rule, err)
	}
	pscIP := rule.GetIPAddress()

	// Private Service Connect automation.
	nc := ncClient(t, h)
	pop, err := nc.CreateServiceConnectionPolicy(ctx, &ncpb.CreateServiceConnectionPolicyRequest{Parent: "projects/" + p + "/locations/" + region,
		ServiceConnectionPolicyId: "ct-vs-" + suffix, ServiceConnectionPolicy: &ncpb.ServiceConnectionPolicy{Network: "projects/" + p + "/global/networks/default",
			ServiceClass: "gcp-vertexai", PscConfig: &ncpb.ServiceConnectionPolicy_PscConfig{
				Subnetworks: []string{"projects/" + p + "/regions/" + region + "/subnetworks/default"}}}})
	if err != nil {
		t.Fatalf("CreateServiceConnectionPolicy: %v", err)
	}
	pol, err := pop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := nc.DeleteServiceConnectionPolicy(context.Background(), &ncpb.DeleteServiceConnectionPolicyRequest{Name: pol.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	auto := vsEndpoint(ctx, t, ec, parent, &aiplatformpb.IndexEndpoint{DisplayName: "vs-auto-" + suffix,
		PrivateServiceConnectConfig: &aiplatformpb.PrivateServiceConnectConfig{EnablePrivateServiceConnect: true, ProjectAllowlist: []string{p}}})
	autoID := "auto_" + suffix
	if _, err := vsDeploy(ctx, ec, auto.GetName(), &aiplatformpb.DeployedIndex{Id: autoID, Index: ix.GetName(),
		PscAutomationConfigs: []*aiplatformpb.PSCAutomationConfig{{ProjectId: p, Network: network}}}); err != nil {
		t.Fatalf("DeployIndex with psc_automation_configs: %v", err)
	}
	var autoIP string
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		got, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: auto.GetName()})
		if err != nil {
			t.Fatal(err)
		}
		if a := got.GetDeployedIndexes()[0].GetPrivateEndpoints().GetPscAutomatedEndpoints(); len(a) == 1 && a[0].GetMatchAddress() != "" {
			autoIP = a[0].GetMatchAddress()
			if a[0].GetProjectId() != p || a[0].GetNetwork() != network {
				t.Errorf("the automated endpoint %v", a[0])
			}
			break
		}
	}
	if autoIP == "" {
		t.Fatal("the deployment reports no psc_automated_endpoints")
	}

	// The VM queries each address.
	call := func(tag, ip, deployed string) string {
		return fmt.Sprintf("echo %s | base64 -d > /tmp/%s.req\nfor i in $(seq 1 40); do\n"+
			"  if curl -s --max-time 5 --http2-prior-knowledge -H 'content-type: application/grpc' -H 'te: trailers' --data-binary @/tmp/%s.req "+
			"-o /tmp/%s.resp http://%s:10000/google.cloud.aiplatform.container.v1.MatchService/Match && [ -s /tmp/%s.resp ]; then break; fi; sleep 2\ndone\n"+
			"echo \"%s-RESP $(base64 -w0 /tmp/%s.resp 2>/dev/null)\"\n",
			vsGRPCFrame(t, &matchcontainerpb.MatchRequest{DeployedIndexId: deployed, FloatVal: []float32{0, 1}, NumNeighbors: 5}),
			tag, tag, tag, ip, tag, tag, tag)
	}
	script := "#!/bin/bash\n" + call("VPC", vpcIP, vpcID) + call("PSC", pscIP, pscID) + call("AUTO", autoIP, autoID) +
		"nft list chain inet cloudburrow private-services 2>&1 | sed 's/^/NFT: /'\necho VS-DONE\n"
	vm := "ct-vs-vm-" + suffix
	op, err = insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vm),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
		Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String(script)}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	var serial string
	var next int64
	for deadline := time.Now().Add(8 * time.Minute); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		out, err := insts.GetSerialPortOutput(ctx, &computepb.GetSerialPortOutputInstanceRequest{Project: p, Zone: zone, Instance: vm, Start: proto.Int64(next)})
		if err == nil {
			serial += out.GetContents()
			next = out.GetNext()
			if strings.Contains(serial, "VS-DONE") {
				break
			}
		}
	}
	for _, c := range []struct{ tag, ip string }{{"VPC", vpcIP}, {"PSC", pscIP}, {"AUTO", autoIP}} {
		m := regexp.MustCompile(c.tag + `-RESP ([A-Za-z0-9+/=]*)`).FindStringSubmatch(serial)
		var ids []string
		if m != nil {
			if b, err := base64.StdEncoding.DecodeString(m[1]); err == nil && len(b) > 5 {
				r := &matchcontainerpb.MatchResponse{}
				if err := proto.Unmarshal(b[5:], r); err == nil {
					for _, n := range r.GetNeighbor() {
						ids = append(ids, n.GetId())
					}
				}
			}
		}
		if strings.Join(ids, ",") != "b,a" {
			tail := serial
			if len(tail) > 3000 {
				tail = tail[len(tail)-3000:]
			}
			t.Errorf("Match from the VM over %s at %s:10000 = %v, want [b a]: ...%s", c.tag, c.ip, ids, tail)
		}
	}
	if op, err := ec.UndeployIndex(ctx, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: auto.GetName(), DeployedIndexId: autoID}); err != nil {
		t.Errorf("UndeployIndex: %v", err)
	} else if _, err := op.Wait(ctx); err != nil {
		t.Errorf("UndeployIndex's operation: %v", err)
	}
}

// covers: google.cloud.aiplatform.v1.IndexEndpointService/CreateIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/GetIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeployIndex, google.cloud.aiplatform.v1.IndexEndpointService/UndeployIndex, google.cloud.aiplatform.v1.IndexEndpointService/DeleteIndexEndpoint
//
// TestGcloudAIVectorSearchPrivateEndpoints (#2364): `gcloud ai
// index-endpoints create --network` (the default network by project
// number) and `--enable-private-service-connect --project-allowlist`,
// `deploy-index --reserved-ip-ranges --deployment-group` to the first and
// `deploy-index` to the second, `describe` (the match_grpc_address in the
// range, the service attachment), `undeploy-index` and `delete`, through
// the configuration `cloudburrow gcloud-setup` writes, with egress to
// Google blocked.
func TestGcloudAIVectorSearchPrivateEndpoints(t *testing.T) {
	h := New(t)
	endpoint := shardEndpoint(h, envRunLocalAI, EnvPrediction)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_COMPUTE", EnvCompute)
	copts := computeOpts(t, h)
	g := newGcloudSession(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	p := g.project
	number := strconv.FormatInt(resource.ProjectNumber(p), 10)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	rng := "ct-vsg-" + suffix
	op, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: p, AddressResource: &computepb.Address{
		Name: proto.String(rng), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
		PrefixLength: proto.Int32(24), Network: proto.String("global/networks/default")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: p, Address: rng})
	})
	// The range is peered only once Service Networking connects it, as
	// `gcloud services vpc-peerings connect` does (#2482).
	psaConnect(t, h.Endpoint(EnvCompute), p, "default", rng)
	ra, _ := gaddrs.Get(ctx, &computepb.GetGlobalAddressRequest{Project: p, Address: rng})
	ic, err := aiplatform.NewIndexClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer ic.Close()
	ix := vsStreamIndex(ctx, t, ic, "projects/"+p+"/locations/us-central1", "gcloud-vs-priv-"+suffix, "")
	ixID := ix.GetName()[strings.LastIndex(ix.GetName(), "/")+1:]
	loc := []string{"--region", "us-central1", "--project", p, "--quiet"}
	run := func(args ...string) string {
		t.Helper()
		out, err := g.run(nil, append(append([]string{"ai"}, args...), loc...)...)
		if err != nil {
			t.Fatalf("gcloud ai %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	idOf := func(name string) string {
		f := strings.Fields(strings.TrimSpace(run("index-endpoints", "list", "--filter", "displayName="+name, "--format", "value(name.basename())")))
		if len(f) == 0 {
			t.Fatalf("index-endpoints list does not list %s", name)
		}
		return f[len(f)-1]
	}
	vname, pname := "gcloud-vs-vpc-"+suffix, "gcloud-vs-psc-"+suffix
	run("index-endpoints", "create", "--display-name", vname, "--network", "projects/"+number+"/global/networks/default")
	vid := idOf(vname)
	defer g.run(nil, append([]string{"ai", "index-endpoints", "delete", vid}, loc...)...)
	run("index-endpoints", "create", "--display-name", pname, "--enable-private-service-connect", "--project-allowlist", p)
	pid := idOf(pname)
	defer g.run(nil, append([]string{"ai", "index-endpoints", "delete", pid}, loc...)...)
	vdep, pdep := "gcloud_vpc_"+suffix, "gcloud_psc_"+suffix
	run("index-endpoints", "deploy-index", vid, "--deployed-index-id", vdep, "--display-name", "vpc", "--index", ixID,
		"--reserved-ip-ranges", rng, "--deployment-group", "prod")
	run("index-endpoints", "deploy-index", pid, "--deployed-index-id", pdep, "--display-name", "psc", "--index", ixID)
	out := run("index-endpoints", "describe", vid, "--format",
		"value(network,deployedIndexes[0].privateEndpoints.matchGrpcAddress,deployedIndexes[0].deploymentGroup,deployedIndexes[0].reservedIpRanges)")
	if !strings.Contains(out, "projects/"+number+"/global/networks/default") || !strings.Contains(out, strings.TrimSuffix(ra.GetAddress(), ".0")+".") ||
		!strings.Contains(out, "prod") || !strings.Contains(out, rng) {
		t.Errorf("describe the VPC endpoint: %s", out)
	}
	out = run("index-endpoints", "describe", pid, "--format",
		"value(privateServiceConnectConfig.enablePrivateServiceConnect,privateServiceConnectConfig.projectAllowlist,deployedIndexes[0].privateEndpoints.serviceAttachment)")
	if !strings.Contains(out, "True") || !strings.Contains(out, p) || !strings.Contains(out, "/serviceAttachments/") {
		t.Errorf("describe the PSC endpoint: %s", out)
	}
	run("index-endpoints", "undeploy-index", vid, "--deployed-index-id", vdep)
	run("index-endpoints", "undeploy-index", pid, "--deployed-index-id", pdep)
	run("index-endpoints", "delete", vid)
	run("index-endpoints", "delete", pid)
}

// covers: google.cloud.aiplatform.v1.IndexService/CreateIndex, google.cloud.aiplatform.v1.IndexService/GetIndex, google.cloud.aiplatform.v1.IndexService/DeleteIndex, google.cloud.aiplatform.v1.IndexEndpointService/CreateIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/GetIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeleteIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeployIndex, google.cloud.aiplatform.v1.IndexEndpointService/UndeployIndex
//
// TestTerraformVertexAIVectorSearchPrivate (#2364): with the official
// hashicorp/google provider through `cloudburrow terraform`, a
// google_vertex_ai_index and google_vertex_ai_index_endpoint with
// encryption_spec (a Cloud KMS key the Agent Platform Service Agent may
// use), an endpoint on the default network (network, by project number)
// and one with private_service_connect_config, and a
// google_vertex_ai_index_endpoint_deployed_index with reserved_ip_ranges
// and deployment_group on the network endpoint: applied, read back through
// the official clients, planned clean and destroyed.
func TestTerraformVertexAIVectorSearchPrivate(t *testing.T) {
	h := New(t)
	endpoint := shardEndpoint(h, envRunLocalAI, EnvPrediction)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_COMPUTE", EnvCompute)
	shardEndpoint(h, envRunKMS, EnvKMS)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	copts := computeOpts(t, h)
	gcs := dataformStorage(t, h)
	k := kmsClients(t, h)["grpc"]
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	m := newTFModule(t)
	p := m.project
	number := strconv.FormatInt(resource.ProjectNumber(p), 10)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	key := aiCMEKKey(t, h, k, "us-central1", "vs-tf-"+suffix, aiServiceAgent(p, "gcp-sa-aiplatform.iam.gserviceaccount.com"))
	bucket := "vs-tfp-" + suffix
	dataformBucket(ctx, t, gcs, p, bucket)
	dsPutObject(t, ctx, gcs, bucket, "emb/a.json", `{"id": "1", "embedding": [1, 0]}`+"\n"+`{"id": "2", "embedding": [0, 1]}`+"\n")
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	rng := "ct-vstf-" + suffix
	op, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: p, AddressResource: &computepb.Address{
		Name: proto.String(rng), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
		PrefixLength: proto.Int32(24), Network: proto.String("global/networks/default")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: p, Address: rng})
	})
	// The range is peered only once Service Networking connects it, as
	// `gcloud services vpc-peerings connect` does (#2482).
	psaConnect(t, h.Endpoint(EnvCompute), p, "default", rng)
	deployed := "tf_vpc_" + suffix
	m.write(fmt.Sprintf(`
resource "google_vertex_ai_index" "i" {
  project             = %[1]q
  region              = "us-central1"
  display_name        = "tf-vs-priv-%[2]s"
  index_update_method = "BATCH_UPDATE"
  encryption_spec {
    kms_key_name = %[3]q
  }
  metadata {
    contents_delta_uri = "gs://%[4]s/emb"
    config {
      dimensions            = 2
      distance_measure_type = "DOT_PRODUCT_DISTANCE"
      algorithm_config {
        brute_force_config {}
      }
    }
  }
}

resource "google_vertex_ai_index_endpoint" "vpc" {
  project      = %[1]q
  region       = "us-central1"
  display_name = "tf-vs-vpc-%[2]s"
  network      = "projects/%[5]s/global/networks/default"
  encryption_spec {
    kms_key_name = %[3]q
  }
}

resource "google_vertex_ai_index_endpoint" "psc" {
  project      = %[1]q
  region       = "us-central1"
  display_name = "tf-vs-psc-%[2]s"
  private_service_connect_config {
    enable_private_service_connect = true
    project_allowlist              = [%[1]q]
  }
}

resource "google_vertex_ai_index_endpoint_deployed_index" "d" {
  index_endpoint     = google_vertex_ai_index_endpoint.vpc.id
  index              = google_vertex_ai_index.i.id
  deployed_index_id  = %[6]q
  display_name       = "tf vpc"
  reserved_ip_ranges = [%[7]q]
  deployment_group   = "prod"
}

output "index" {
  value = google_vertex_ai_index.i.id
}

output "vpc" {
  value = google_vertex_ai_index_endpoint.vpc.id
}

output "psc" {
  value = google_vertex_ai_index_endpoint.psc.id
}

output "address" {
  value = google_vertex_ai_index_endpoint_deployed_index.d.private_endpoints[0].match_grpc_address
}
`, p, suffix, key, bucket, number, deployed, rng))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	ic, err := aiplatform.NewIndexClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer ic.Close()
	ec, err := aiplatform.NewIndexEndpointClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer ec.Close()
	out := func(name string) string {
		return strings.Trim(strings.TrimSpace(m.stdout("output", "-no-color", name)), `"`)
	}
	trim := func(s string) string { return strings.TrimPrefix(s, "//aiplatform.googleapis.com/") }
	ix, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: trim(out("index"))})
	if err != nil || ix.GetEncryptionSpec().GetKmsKeyName() != key || ix.GetIndexStats().GetVectorsCount() != 2 {
		t.Errorf("the index: %v %v", ix, err)
	}
	vpcName := trim(out("vpc"))
	vpc, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: vpcName})
	if err != nil || vpc.GetNetwork() != "projects/"+number+"/global/networks/default" || len(vpc.GetDeployedIndexes()) != 1 ||
		vpc.GetDeployedIndexes()[0].GetDeploymentGroup() != "prod" || vpc.GetDeployedIndexes()[0].GetPrivateEndpoints().GetMatchGrpcAddress() != out("address") {
		t.Errorf("the VPC endpoint: %v %v (address output %q)", vpc, err, out("address"))
	}
	psc, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: trim(out("psc"))})
	if err != nil || !psc.GetPrivateServiceConnectConfig().GetEnablePrivateServiceConnect() || len(psc.GetPrivateServiceConnectConfig().GetProjectAllowlist()) != 1 {
		t.Errorf("the PSC endpoint: %v %v", psc, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: vpcName}); status.Code(err) != codes.NotFound {
		t.Errorf("the VPC endpoint survived destroy: %v", err)
	}
}
