package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	kmspb "cloud.google.com/go/kms/apiv1/kmspb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// The sources each served service feeds Cloud Asset Inventory's
// inventory (#2361): a project's resources as the service holds them now,
// in its REST representation, by the asset types and full resource names
// https://docs.cloud.google.com/asset-inventory/docs/supported-asset-types
// and .../resource-name-format document (read 2026-12-01). Round 1:
// Compute Engine, Cloud Storage, Pub/Sub, BigQuery, IAM, Cloud SQL,
// Kubernetes Engine, Cloud Run and Cloud KMS; Resource Manager's own
// (projects, folders, the organization, tag keys and values) are the
// hierarchy's (assetinventory.go). The asset types no source reports
// yet are in docs/gaps.md.

// assetDeps are the services the sources read.
type assetDeps struct {
	out     *assetOutputs
	e       *iameval.Enforcer
	reg     func() *resourcemanager.Registry
	compute *computeService
	gke     *gkeService
	run     *runService
	kms     *kmsService
	sql     func() *sqladmin.Server
	// local is a served API's REST base, by its gcloud property
	// (localAPIs), for the round 2 sources (assetsources2.go).
	local func(api string) string
	// cfg is the instance's configuration, for a REST source gcloud-setup
	// writes no override for (Dataform, assetsources3.go).
	cfg *config.Config
	// live is `up`'s bound addresses (localAPIs' live), for the ports
	// cfg configures as 0 (#2366 round 5, terraformAttrBase).
	live func() map[string]string
	// k8s are the Kubernetes Engine clusters' watches (#2395,
	// assetk8s.go), made with the sources.
	k8s *k8sAssetCache
}

const discoveryBase = "https://www.googleapis.com/discovery/v1/apis/"

func discoveryURI(api, version string) string { return discoveryBase + api + "/" + version + "/rest" }

// toMap is v's JSON as a map: a proto by protojson, anything else by
// encoding/json.
func toMap(v any) map[string]any {
	var b []byte
	var err error
	if m, ok := v.(proto.Message); ok {
		b, err = protojson.Marshal(m)
	} else {
		b, err = json.Marshal(v)
	}
	if err != nil {
		return nil
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

// policyOf is a resource's own policy, as its service's getter reads it.
func (d assetDeps) policyOf(ctx context.Context, host, name string) *iampolicy.Stored {
	if d.e == nil {
		return nil
	}
	if get := d.e.Policies[host]; get != nil {
		return get(ctx, name)
	}
	return nil
}

// locationOf is the segment after /locations/ in a name.
func assetLocation(name string) string {
	_, rest, ok := strings.Cut(name, "/locations/")
	if !ok {
		return ""
	}
	loc, _, _ := strings.Cut(rest, "/")
	return loc
}

func registerAssetSources(r *assetinv.Registry, d assetDeps) {
	if d.gke != nil && d.k8s == nil {
		d.k8s = newK8sAssetCache()
	}
	if d.compute != nil {
		r.Register(assetinv.Source{Service: "compute.googleapis.com", Types: computeAssetTypes(), List: d.computeAssets})
	}
	if d.out != nil && d.out.storage != nil {
		r.Register(assetinv.Source{Service: "storage.googleapis.com", Types: []string{"storage.googleapis.com/Bucket"}, List: d.storageAssets})
	}
	if d.out != nil {
		r.Register(assetinv.Source{Service: "pubsub.googleapis.com", Types: []string{"pubsub.googleapis.com/Topic",
			"pubsub.googleapis.com/Subscription", "pubsub.googleapis.com/Snapshot", "pubsub.googleapis.com/Schema"}, List: d.pubsubAssets})
		r.Register(assetinv.Source{Service: "bigquery.googleapis.com", Types: []string{"bigquery.googleapis.com/Dataset",
			"bigquery.googleapis.com/Table", "bigquery.googleapis.com/Routine", "bigquery.googleapis.com/Model",
			"bigquery.googleapis.com/RowAccessPolicy"}, List: d.bigqueryAssets})
	}
	r.Register(assetinv.Source{Service: "iam.googleapis.com", Types: []string{"iam.googleapis.com/ServiceAccount", "iam.googleapis.com/Role"},
		List: d.iamAssets})
	if d.sql != nil {
		r.Register(assetinv.Source{Service: "sqladmin.googleapis.com", Types: []string{"sqladmin.googleapis.com/Instance",
			"sqladmin.googleapis.com/BackupRun", "sqladmin.googleapis.com/Backup"}, List: d.sqlAssets})
	}
	if d.gke != nil {
		r.Register(assetinv.Source{Service: "container.googleapis.com", Types: []string{"container.googleapis.com/Cluster",
			"container.googleapis.com/NodePool"}, ListErr: d.gkeAssets})
		// The clusters' Kubernetes objects (#2395, assetk8s.go).
		r.Register(assetinv.Source{Service: "container.googleapis.com", Types: k8sAssetTypes(), ListWant: d.k8sAssets})
	}
	if d.run != nil {
		r.Register(assetinv.Source{Service: "run.googleapis.com", Types: []string{"run.googleapis.com/Service",
			"run.googleapis.com/Revision", "run.googleapis.com/Job"}, List: d.runAssets})
	}
	if d.kms != nil {
		r.Register(assetinv.Source{Service: "cloudkms.googleapis.com", Types: []string{"cloudkms.googleapis.com/KeyRing",
			"cloudkms.googleapis.com/CryptoKey", "cloudkms.googleapis.com/CryptoKeyVersion", "cloudkms.googleapis.com/ImportJob",
			"cloudkms.googleapis.com/EkmConnection"}, List: d.kmsAssets})
	}
	registerRESTAssetSources(r, d)
	registerContainerAssetSources(r, d)
}

// ---- Compute Engine ----

// computeCollections are the collections' asset types; a global or
// regional collection whose type differs by scope is keyed scope/name.
var computeCollections = map[string]string{
	"networks": "Network", "subnetworks": "Subnetwork", "firewalls": "Firewall", "routes": "Route", "routers": "Router",
	"instances": "Instance", "disks": "Disk", "regions/disks": "RegionDisk", "snapshots": "Snapshot", "images": "Image",
	"addresses": "Address", "global/addresses": "GlobalAddress", "forwardingRules": "ForwardingRule",
	"global/forwardingRules": "GlobalForwardingRule", "backendServices": "BackendService",
	"regions/backendServices": "RegionBackendService", "backendBuckets": "BackendBucket", "healthChecks": "HealthCheck",
	"httpHealthChecks": "HttpHealthCheck", "httpsHealthChecks": "HttpsHealthCheck", "urlMaps": "UrlMap",
	"targetHttpProxies": "TargetHttpProxy", "targetHttpsProxies": "TargetHttpsProxy", "targetSslProxies": "TargetSslProxy",
	"targetTcpProxies": "TargetTcpProxy", "targetGrpcProxies": "TargetGrpcProxy", "targetInstances": "TargetInstance",
	"targetPools": "TargetPool", "sslCertificates": "SslCertificate", "sslPolicies": "SslPolicy",
	"securityPolicies": "SecurityPolicy", "instanceTemplates": "InstanceTemplate", "instanceGroups": "InstanceGroup",
	"instanceGroupManagers": "InstanceGroupManager", "autoscalers": "Autoscaler", "machineImages": "MachineImage",
	"networkEndpointGroups": "NetworkEndpointGroup", "serviceAttachments": "ServiceAttachment",
	"networkAttachments": "NetworkAttachment", "resourcePolicies": "ResourcePolicy", "vpnGateways": "VpnGateway",
	"targetVpnGateways": "TargetVpnGateway", "vpnTunnels": "VpnTunnel", "externalVpnGateways": "ExternalVpnGateway",
	"interconnects": "Interconnect", "interconnectAttachments": "InterconnectAttachment", "reservations": "Reservation",
	"nodeGroups": "NodeGroup", "nodeTemplates": "NodeTemplate", "packetMirrorings": "PacketMirroring",
	"instantSnapshots": "InstantSnapshot", "storagePools": "StoragePool",
	// A project's global and regional network firewall policies; a
	// folder's and the organization's are their containers' (#2366).
	"firewallPolicies": "FirewallPolicy",
}

// computeDiscoveryNames are the API's schema names where the type's is
// not one.
var computeDiscoveryNames = map[string]string{"RegionDisk": "Disk", "GlobalAddress": "Address",
	"GlobalForwardingRule": "ForwardingRule", "RegionBackendService": "BackendService"}

func computeAssetTypes() []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range computeCollections {
		if !seen[t] {
			seen[t] = true
			out = append(out, "compute.googleapis.com/"+t)
		}
	}
	return out
}

const computeGoogleBase = "https://www.googleapis.com/compute/v1/"

func computeFull(link string) string {
	if rel, ok := strings.CutPrefix(link, computeGoogleBase); ok {
		return "//compute.googleapis.com/" + rel
	}
	if i := strings.Index(link, "/compute/v1/"); i >= 0 {
		return "//compute.googleapis.com/" + link[i+len("/compute/v1/"):]
	}
	return ""
}

func (d assetDeps) computeAssets(_ context.Context, project string) []assetinv.Resource {
	api := d.compute.API()
	if api == nil {
		return nil
	}
	var out []assetinv.Resource
	members := map[string][]string{}
	for _, x := range api.AssetResources(project) {
		if len(x.Members) > 0 {
			members["//compute.googleapis.com/"+x.Rel] = x.Members
		}
		scope := "zones"
		if x.Location == "global" {
			scope = "global"
		} else if strings.Contains(x.Rel, "/regions/") {
			scope = "regions"
		}
		kind := computeCollections[scope+"/"+x.Collection]
		if kind == "" {
			kind = computeCollections[x.Collection]
		}
		if kind == "" {
			continue
		}
		disc := computeDiscoveryNames[kind]
		if disc == "" {
			disc = kind
		}
		r := assetinv.Resource{Name: "//compute.googleapis.com/" + x.Rel, AssetType: "compute.googleapis.com/" + kind,
			Location: x.Location, Data: x.Data, Version: "v1", DiscoveryName: disc, DiscoveryURI: discoveryURI("compute", "v1"),
			ResourceURL: computeGoogleBase + x.Rel, IAMPolicy: x.Policy}
		switch kind {
		case "Instance":
			r.Related = map[string][]assetinv.Related{}
			if disks, ok := x.Data["disks"].([]any); ok {
				for _, dk := range disks {
					if m, ok := dk.(map[string]any); ok {
						if n := computeFull(astr(m["source"])); n != "" {
							r.Related["COMPUTE_INSTANCE_USE_DISK"] = append(r.Related["COMPUTE_INSTANCE_USE_DISK"],
								assetinv.Related{AssetType: "compute.googleapis.com/Disk", Name: n})
						}
					}
				}
			}
			r.Additional = instanceAttributes(x.Data)
			if x.GKECluster != "" {
				// A Kubernetes Engine node's instance (#2395).
				r.Related["COMPUTE_INSTANCE_TO_K8S_NODE"] = []assetinv.Related{{AssetType: "k8s.io/Node",
					Name: "//container.googleapis.com/" + x.GKECluster + "/k8s/nodes/" + lastSegment(x.Rel)}}
			}
		case "Disk":
			if users, ok := x.Data["users"].([]any); ok {
				r.Related = map[string][]assetinv.Related{}
				for _, u := range users {
					if n := computeFull(astr(u)); n != "" {
						r.Related["COMPUTE_DISK_USED_BY_INSTANCE"] = append(r.Related["COMPUTE_DISK_USED_BY_INSTANCE"],
							assetinv.Related{AssetType: "compute.googleapis.com/Instance", Name: n})
					}
				}
			}
		}
		out = append(out, r)
	}
	relateCompute(out, members)
	return out
}

// instanceAttributes are an instance's searchable attributes, as
// Google's supported asset types page lists them: its machine type and
// its internal and external IPs.
func instanceAttributes(d map[string]any) map[string]any {
	attrs := map[string]any{}
	if mt := astr(d["machineType"]); mt != "" {
		attrs["machineType"] = mt[strings.LastIndex(mt, "/")+1:]
	}
	var internal, external []any
	if nics, ok := d["networkInterfaces"].([]any); ok {
		for _, n := range nics {
			m, _ := n.(map[string]any)
			if ip := astr(m["networkIP"]); ip != "" {
				internal = append(internal, ip)
			}
			if acs, ok := m["accessConfigs"].([]any); ok {
				for _, ac := range acs {
					am, _ := ac.(map[string]any)
					if ip := astr(am["natIP"]); ip != "" {
						external = append(external, ip)
					}
				}
			}
		}
	}
	if len(internal) > 0 {
		attrs["internalIPs"] = internal
	}
	if len(external) > 0 {
		attrs["externalIPs"] = external
	}
	return attrs
}

func astr(v any) string {
	s, _ := v.(string)
	return s
}

// ---- Cloud Storage ----

func (d assetDeps) storageAssets(ctx context.Context, project string) []assetinv.Resource {
	base := d.out.storage()
	if base == "" {
		return nil
	}
	var out []assetinv.Resource
	token := ""
	for i := 0; i < 100; i++ {
		u := base + "/storage/v1/b?maxResults=1000&projection=full&project=" + url.QueryEscape(project)
		if token != "" {
			u += "&pageToken=" + url.QueryEscape(token)
		}
		var page struct {
			Items         []map[string]any `json:"items"`
			NextPageToken string           `json:"nextPageToken"`
		}
		if !assetGetJSON(ctx, u, &page) {
			break
		}
		for _, b := range page.Items {
			name := astr(b["name"])
			// Google's own links, as its assets have them.
			b["selfLink"] = "https://www.googleapis.com/storage/v1/b/" + name
			out = append(out, assetinv.Resource{Name: "//storage.googleapis.com/" + name, AssetType: "storage.googleapis.com/Bucket",
				Location: strings.ToLower(astr(b["location"])), Data: b, Version: "v1", DiscoveryName: "Bucket",
				DiscoveryURI: discoveryURI("storage", "v1"), ResourceURL: "https://www.googleapis.com/storage/v1/b/" + name,
				IAMPolicy: d.out.storagePolicy(ctx, "projects/_/buckets/"+name)})
		}
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	// A bucket a backend bucket serves (STORAGE_BUCKET_TO_COMPUTE_BACKEND_BUCKET).
	if api := d.compute.API(); api != nil && len(out) > 0 {
		bbs := map[string]string{}
		for _, x := range api.AssetResources(project) {
			if x.Collection == "backendBuckets" {
				if b := astr(x.Data["bucketName"]); b != "" {
					bbs["//compute.googleapis.com/"+x.Rel] = b
				}
			}
		}
		relateBucketsToBackendBuckets(out, bbs)
	}
	return out
}

// ---- Pub/Sub ----

func (d assetDeps) pubsubAssets(ctx context.Context, project string) []assetinv.Resource {
	addr := d.out.remoteAddr("pubsub")
	if addr == "" {
		return nil
	}
	c, err := d.out.conn(addr)
	if err != nil {
		return nil
	}
	parent := "projects/" + project
	pub, sub, sch := pubsubpb.NewPublisherClient(c), pubsubpb.NewSubscriberClient(c), pubsubpb.NewSchemaServiceClient(c)
	var out []assetinv.Resource
	mk := func(kind, name string, msg proto.Message) assetinv.Resource {
		return assetinv.Resource{Name: "//pubsub.googleapis.com/" + name, AssetType: "pubsub.googleapis.com/" + kind,
			Data: toMap(msg), Version: "v1", DiscoveryName: kind, DiscoveryURI: discoveryURI("pubsub", "v1"),
			IAMPolicy: iamPolicyOver(ctx, d.out, addr, name)}
	}
	subsOf := map[string][]assetinv.Related{}
	var topics []assetinv.Resource
	for tok, i := "", 0; i < 1000; i++ {
		r, err := pub.ListTopics(ctx, &pubsubpb.ListTopicsRequest{Project: parent, PageSize: 1000, PageToken: tok})
		if err != nil {
			break
		}
		for _, t := range r.GetTopics() {
			topics = append(topics, mk("Topic", t.GetName(), t))
		}
		if tok = r.GetNextPageToken(); tok == "" {
			break
		}
	}
	for tok, i := "", 0; i < 1000; i++ {
		r, err := sub.ListSubscriptions(ctx, &pubsubpb.ListSubscriptionsRequest{Project: parent, PageSize: 1000, PageToken: tok})
		if err != nil {
			break
		}
		for _, s := range r.GetSubscriptions() {
			res := mk("Subscription", s.GetName(), s)
			if t := s.GetTopic(); t != "" && t != "_deleted-topic_" {
				res.Related = map[string][]assetinv.Related{"PUBSUB_SUBSCRIPTION_TO_TOPIC": {{AssetType: "pubsub.googleapis.com/Topic", Name: "//pubsub.googleapis.com/" + t}}}
				subsOf[t] = append(subsOf[t], assetinv.Related{AssetType: "pubsub.googleapis.com/Subscription", Name: res.Name})
			}
			out = append(out, res)
		}
		if tok = r.GetNextPageToken(); tok == "" {
			break
		}
	}
	for _, t := range topics {
		if rs := subsOf[strings.TrimPrefix(t.Name, "//pubsub.googleapis.com/")]; len(rs) > 0 {
			t.Related = map[string][]assetinv.Related{"PUBSUB_TOPIC_TO_SUBSCRIPTION": rs}
		}
		out = append(out, t)
	}
	for tok, i := "", 0; i < 1000; i++ {
		r, err := sub.ListSnapshots(ctx, &pubsubpb.ListSnapshotsRequest{Project: parent, PageSize: 1000, PageToken: tok})
		if err != nil {
			break
		}
		for _, s := range r.GetSnapshots() {
			out = append(out, mk("Snapshot", s.GetName(), s))
		}
		if tok = r.GetNextPageToken(); tok == "" {
			break
		}
	}
	for tok, i := "", 0; i < 1000; i++ {
		r, err := sch.ListSchemas(ctx, &pubsubpb.ListSchemasRequest{Parent: parent, PageSize: 1000, PageToken: tok, View: pubsubpb.SchemaView_FULL})
		if err != nil {
			break
		}
		for _, s := range r.GetSchemas() {
			out = append(out, mk("Schema", s.GetName(), s))
		}
		if tok = r.GetNextPageToken(); tok == "" {
			break
		}
	}
	return out
}

// ---- BigQuery ----

func (d assetDeps) bigqueryAssets(ctx context.Context, project string) []assetinv.Resource {
	addr := d.out.remoteAddr("bigquery")
	if addr == "" {
		return nil
	}
	p := url.PathEscape(project)
	var list struct {
		Datasets []struct {
			DatasetReference struct{ DatasetID string } `json:"datasetReference"`
		} `json:"datasets"`
	}
	if bigqueryREST(ctx, addr, http.MethodGet, "projects/"+p+"/datasets?all=true&maxResults=1000", nil, &list) != nil {
		return nil
	}
	var out []assetinv.Resource
	mk := func(kind, name, loc string, data map[string]any) assetinv.Resource {
		r := assetinv.Resource{Name: "//bigquery.googleapis.com/" + name, AssetType: "bigquery.googleapis.com/" + kind,
			Location: loc, Data: data, Version: "v2", DiscoveryName: kind, DiscoveryURI: discoveryURI("bigquery", "v2"),
			IAMPolicy: bigqueryAssetPolicyAt(ctx, d.out, addr, name)}
		r.CreateTime = epochMillis(data["creationTime"])
		r.UpdateTime = epochMillis(data["lastModifiedTime"])
		return r
	}
	for _, ds := range list.Datasets {
		id := ds.DatasetReference.DatasetID
		if strings.HasPrefix(id, queryDatasetPrefix) {
			continue // a queryAssets call's own tables, while it runs
		}
		var data map[string]any
		if bigqueryREST(ctx, addr, http.MethodGet, "projects/"+p+"/datasets/"+url.PathEscape(id), nil, &data) != nil {
			continue
		}
		loc := strings.ToLower(astr(data["location"]))
		dsName := "projects/" + project + "/datasets/" + id
		out = append(out, mk("Dataset", dsName, loc, data))
		var tables struct {
			Tables []struct {
				TableReference struct{ TableID string } `json:"tableReference"`
			} `json:"tables"`
		}
		if bigqueryREST(ctx, addr, http.MethodGet, "projects/"+p+"/datasets/"+url.PathEscape(id)+"/tables?maxResults=1000", nil, &tables) == nil {
			for _, t := range tables.Tables {
				var td map[string]any
				if bigqueryREST(ctx, addr, http.MethodGet, "projects/"+p+"/datasets/"+url.PathEscape(id)+"/tables/"+url.PathEscape(t.TableReference.TableID), nil, &td) != nil {
					continue
				}
				tName := dsName + "/tables/" + t.TableReference.TableID
				r := mk("Table", tName, loc, td)
				r.Parent, r.ParentType = "//bigquery.googleapis.com/"+dsName, "bigquery.googleapis.com/Dataset"
				out = append(out, r)
				// Its row access policies (#2366), each with its grantees
				// as its policy, as getIamPolicy reads them.
				var rap struct {
					RowAccessPolicies []map[string]any `json:"rowAccessPolicies"`
				}
				if bigqueryREST(ctx, addr, http.MethodGet, "projects/"+p+"/datasets/"+url.PathEscape(id)+"/tables/"+url.PathEscape(t.TableReference.TableID)+"/rowAccessPolicies", nil, &rap) == nil {
					for _, rp := range rap.RowAccessPolicies {
						ref, _ := rp["rowAccessPolicyReference"].(map[string]any)
						pr := mk("RowAccessPolicy", tName+"/rowAccessPolicies/"+astr(ref["policyId"]), loc, rp)
						pr.Parent, pr.ParentType = "//bigquery.googleapis.com/"+tName, "bigquery.googleapis.com/Table"
						out = append(out, pr)
					}
				}
			}
		}
		var models struct {
			Models []map[string]any `json:"models"`
		}
		if bigqueryREST(ctx, addr, http.MethodGet, "projects/"+p+"/datasets/"+url.PathEscape(id)+"/models?maxResults=1000", nil, &models) == nil {
			for _, m := range models.Models {
				ref, _ := m["modelReference"].(map[string]any)
				r := mk("Model", dsName+"/models/"+astr(ref["modelId"]), loc, m)
				r.IAMPolicy = nil // a model keeps no policy of its own
				r.Parent, r.ParentType = "//bigquery.googleapis.com/"+dsName, "bigquery.googleapis.com/Dataset"
				out = append(out, r)
			}
		}
		var routines struct {
			Routines []map[string]any `json:"routines"`
		}
		if bigqueryREST(ctx, addr, http.MethodGet, "projects/"+p+"/datasets/"+url.PathEscape(id)+"/routines?maxResults=1000", nil, &routines) == nil {
			for _, rt := range routines.Routines {
				ref, _ := rt["routineReference"].(map[string]any)
				r := mk("Routine", dsName+"/routines/"+astr(ref["routineId"]), loc, rt)
				r.Parent, r.ParentType = "//bigquery.googleapis.com/"+dsName, "bigquery.googleapis.com/Dataset"
				out = append(out, r)
			}
		}
	}
	return out
}

func bigqueryAssetPolicyAt(ctx context.Context, o *assetOutputs, addr, name string) *iampolicy.Stored {
	return bigqueryAssetPolicy(ctx, o, addr, name)
}

// ---- IAM ----

func (d assetDeps) iamAssets(_ context.Context, project string) []assetinv.Resource {
	reg := d.reg()
	if reg == nil {
		return nil
	}
	src := registrySource{reg: d.reg}
	var out []assetinv.Resource
	for tok := ""; ; {
		resp, err := reg.ListServiceAccounts(&adminpb.ListServiceAccountsRequest{Name: "projects/" + project, PageSize: 100, PageToken: tok})
		if err != nil {
			break
		}
		for _, sa := range resp.GetAccounts() {
			rel := "projects/" + project + "/serviceAccounts/" + sa.GetEmail()
			r := assetinv.Resource{Name: "//iam.googleapis.com/" + rel, AssetType: "iam.googleapis.com/ServiceAccount",
				Location: "global", Data: toMap(sa), Version: "v1", DiscoveryName: "ServiceAccount", DiscoveryURI: discoveryURI("iam", "v1"),
				IAMPolicy: src.Policy(rel)}
			if sa.GetDisabled() {
				r.State = "DISABLED"
			} else {
				r.State = "ENABLED"
			}
			out = append(out, r)
		}
		if tok = resp.GetNextPageToken(); tok == "" {
			break
		}
	}
	for tok := ""; ; {
		resp, err := reg.ListRoles(&adminpb.ListRolesRequest{Parent: "projects/" + project, View: adminpb.RoleView_FULL, PageSize: 1000, PageToken: tok})
		if err != nil {
			break
		}
		for _, role := range resp.GetRoles() {
			out = append(out, assetinv.Resource{Name: "//iam.googleapis.com/" + role.GetName(), AssetType: "iam.googleapis.com/Role",
				Location: "global", Data: toMap(role), Version: "v1", DiscoveryName: "Role", DiscoveryURI: discoveryURI("iam", "v1"),
				DisplayName: role.GetTitle(), State: role.GetStage().String()})
		}
		if tok = resp.GetNextPageToken(); tok == "" {
			break
		}
	}
	return out
}

// ---- Cloud SQL ----

// sqlGet is a Cloud SQL Admin API v1beta4 GET, in process, with Google's
// own links in its answer.
func sqlGet(s *sqladmin.Server, path string, out any) bool {
	return sqlGetAt(s, "sql/v1beta4/"+path, out)
}

// sqlGetAt is sqlGet of a path under the API's root: the v1 Backups
// API's projects/P/backups is not under sql/ (#2366 round 6).
func sqlGetAt(s *sqladmin.Server, path string, out any) bool {
	req := httptest.NewRequest(http.MethodGet, "https://sqladmin.googleapis.com/"+path, nil)
	req.Host = "sqladmin.googleapis.com"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		return false
	}
	b := strings.ReplaceAll(w.Body.String(), "http://sqladmin.googleapis.com/", "https://sqladmin.googleapis.com/")
	return json.Unmarshal([]byte(b), out) == nil
}

func (d assetDeps) sqlAssets(_ context.Context, project string) []assetinv.Resource {
	s := d.sql()
	if s == nil {
		return nil
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if !sqlGet(s, "projects/"+url.PathEscape(project)+"/instances", &list) {
		return nil
	}
	var out []assetinv.Resource
	// The project's backups (the Backups API, v1): on-demand, automated
	// and final, each projects/P/backups/B, named under the project's ID
	// in //cloudsql.googleapis.com as Google's format names a Backup.
	var backups struct {
		Backups       []map[string]any `json:"backups"`
		NextPageToken string           `json:"nextPageToken"`
	}
	for page, tok := 0, ""; page < 100; page++ {
		backups.Backups, backups.NextPageToken = nil, ""
		path := "v1/projects/" + url.PathEscape(project) + "/backups?pageSize=1000"
		if tok != "" {
			path += "&pageToken=" + url.QueryEscape(tok)
		}
		if !sqlGetAt(s, path, &backups) {
			break
		}
		for _, b := range backups.Backups {
			name := astr(b["name"])
			if name == "" {
				continue
			}
			out = append(out, assetinv.Resource{Name: "//cloudsql.googleapis.com/" + name, AssetType: "sqladmin.googleapis.com/Backup",
				Location: astr(b["location"]), Data: b, Version: "v1", DiscoveryName: "Backup", DiscoveryURI: discoveryURI("sqladmin", "v1"),
				ResourceURL: "https://sqladmin.googleapis.com/v1/" + name})
		}
		if tok = backups.NextPageToken; tok == "" {
			break
		}
	}
	for _, inst := range list.Items {
		name := astr(inst["name"])
		rel := "projects/" + project + "/instances/" + name
		// An instance's labels are its settings.userLabels.
		var labels map[string]string
		if st, ok := inst["settings"].(map[string]any); ok {
			if ul, ok := st["userLabels"].(map[string]any); ok {
				labels = map[string]string{}
				for k, v := range ul {
					labels[k] = astr(v)
				}
			}
		}
		out = append(out, assetinv.Resource{Name: "//cloudsql.googleapis.com/" + rel, AssetType: "sqladmin.googleapis.com/Instance",
			Location: astr(inst["region"]), Data: inst, Version: "v1beta4", DiscoveryName: "DatabaseInstance", Labels: labels,
			DiscoveryURI: discoveryURI("sqladmin", "v1beta4"), ResourceURL: "https://sqladmin.googleapis.com/sql/v1beta4/" + rel})
		var runs struct {
			Items []map[string]any `json:"items"`
		}
		if sqlGet(s, "projects/"+url.PathEscape(project)+"/instances/"+url.PathEscape(name)+"/backupRuns?maxResults=1000", &runs) {
			for _, br := range runs.Items {
				id := ""
				switch v := br["id"].(type) {
				case string:
					id = v
				case float64:
					id = strconv.FormatInt(int64(v), 10)
				}
				out = append(out, assetinv.Resource{Name: "//cloudsql.googleapis.com/" + rel + "/backupRuns/" + id,
					AssetType: "sqladmin.googleapis.com/BackupRun", Location: astr(inst["region"]), Data: br, Version: "v1beta4",
					DiscoveryName: "BackupRun", DiscoveryURI: discoveryURI("sqladmin", "v1beta4"),
					Parent: "//cloudsql.googleapis.com/" + rel, ParentType: "sqladmin.googleapis.com/Instance"})
			}
		}
	}
	return out
}

// epochMillis is BigQuery's epoch-milliseconds string as a time.
func epochMillis(v any) time.Time {
	ms, err := strconv.ParseInt(astr(v), 10, 64)
	if err != nil || ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// ---- Kubernetes Engine ----

// gkeAssets are the project's clusters and node pools. A cluster relates
// to its Kubernetes objects (#2395): a cluster whose objects cannot be
// read yet fails the listing, so its relationships are not recorded as
// ended.
func (d assetDeps) gkeAssets(ctx context.Context, project string) ([]assetinv.Resource, error) {
	api := d.gke.API()
	if api == nil {
		return nil, nil
	}
	resp, err := api.ListClusters(ctx, &containerpb.ListClustersRequest{Parent: "projects/" + project + "/locations/-"})
	if err != nil {
		return nil, err
	}
	var out []assetinv.Resource
	var errs []error
	for _, c := range resp.GetClusters() {
		rel := "projects/" + project + "/locations/" + c.GetLocation() + "/clusters/" + c.GetName()
		cr := assetinv.Resource{Name: "//container.googleapis.com/" + rel, AssetType: "container.googleapis.com/Cluster",
			Location: c.GetLocation(), Data: toMap(c), Version: "v1", DiscoveryName: "Cluster", DiscoveryURI: discoveryURI("container", "v1"),
			Labels: c.GetResourceLabels(), State: c.GetStatus().String(), Related: map[string][]assetinv.Related{}}
		for _, np := range c.GetNodePools() {
			npName := cr.Name + "/nodePools/" + np.GetName()
			cr.Related["GKE_CLUSTER_TO_NODE_POOL"] = append(cr.Related["GKE_CLUSTER_TO_NODE_POOL"],
				assetinv.Related{AssetType: "container.googleapis.com/NodePool", Name: npName})
			out = append(out, assetinv.Resource{Name: npName, AssetType: "container.googleapis.com/NodePool", Location: c.GetLocation(),
				Data: toMap(np), Version: "v1", DiscoveryName: "NodePool", DiscoveryURI: discoveryURI("container", "v1"),
				Parent: cr.Name, ParentType: "container.googleapis.com/Cluster", State: np.GetStatus().String(),
				Related: map[string][]assetinv.Related{"GKE_NODE_POOL_TO_CLUSTER": {{AssetType: "container.googleapis.com/Cluster", Name: cr.Name}}}})
		}
		if len(c.GetResourceLabels()) == 0 {
			cr.Labels = nil
		}
		k8s, err := d.k8sClusterRelated(ctx, project, c)
		if err != nil {
			errs = append(errs, err)
		}
		for rel, xs := range k8s {
			cr.Related[rel] = xs
		}
		out = append(out, cr)
	}
	return out, errors.Join(errs...)
}

// ---- Cloud Run ----

func (d assetDeps) runAssets(ctx context.Context, project string) []assetinv.Resource {
	a := d.run.adapter.Load()
	if a == nil {
		return nil
	}
	services, revisions, jobs := a.AssetObjects(ctx, project)
	var out []assetinv.Resource
	for _, s := range services {
		out = append(out, assetinv.Resource{Name: "//run.googleapis.com/" + s.Name, AssetType: "run.googleapis.com/Service",
			Location: assetLocation(s.Name), Data: toMap(s.Data), Version: "v1", DiscoveryName: "Service",
			DiscoveryURI: discoveryURI("run", "v1"), IAMPolicy: d.policyOf(ctx, iameval.Run.Name, s.Name)})
	}
	for _, r := range revisions {
		out = append(out, assetinv.Resource{Name: "//run.googleapis.com/" + r.Name, AssetType: "run.googleapis.com/Revision",
			Location: assetLocation(r.Name), Data: toMap(r.Data), Version: "v1", DiscoveryName: "Revision",
			DiscoveryURI: discoveryURI("run", "v1")})
	}
	for _, j := range jobs {
		out = append(out, assetinv.Resource{Name: "//run.googleapis.com/" + j.Name, AssetType: "run.googleapis.com/Job",
			Location: assetLocation(j.Name), Data: toMap(j.Data), Version: "v2", DiscoveryName: "Job",
			DiscoveryURI: discoveryURI("run", "v2"), IAMPolicy: d.policyOf(ctx, iameval.Run.Name, j.Name)})
	}
	return out
}

// ---- Cloud KMS ----

func (d assetDeps) kmsAssets(ctx context.Context, project string) []assetinv.Resource {
	api := d.kms.API()
	if api == nil {
		return nil
	}
	mk := func(kind, name string, msg proto.Message, parent, parentType string) assetinv.Resource {
		return assetinv.Resource{Name: "//cloudkms.googleapis.com/" + name, AssetType: "cloudkms.googleapis.com/" + kind,
			Location: assetLocation(name), Data: toMap(msg), Version: "v1", DiscoveryName: kind, DiscoveryURI: discoveryURI("cloudkms", "v1"),
			Parent: parent, ParentType: parentType, IAMPolicy: d.policyOf(ctx, iameval.KMS.Name, name)}
	}
	var out []assetinv.Resource
	rings, _ := api.KeyRingsInProject(project)
	for _, ring := range rings {
		out = append(out, mk("KeyRing", ring.GetName(), ring, "", ""))
		ringFull := "//cloudkms.googleapis.com/" + ring.GetName()
		keys, err := api.ListCryptoKeys(ctx, &kmspb.ListCryptoKeysRequest{Parent: ring.GetName(), PageSize: 1000})
		if err == nil {
			for _, k := range keys.GetCryptoKeys() {
				kr := mk("CryptoKey", k.GetName(), k, ringFull, "cloudkms.googleapis.com/KeyRing")
				if k.GetPrimary() != nil {
					kr.State = k.GetPrimary().GetState().String()
				}
				out = append(out, kr)
				vers, err := api.ListCryptoKeyVersions(ctx, &kmspb.ListCryptoKeyVersionsRequest{Parent: k.GetName(), PageSize: 1000})
				if err != nil {
					continue
				}
				for _, v := range vers.GetCryptoKeyVersions() {
					vr := mk("CryptoKeyVersion", v.GetName(), v, "//cloudkms.googleapis.com/"+k.GetName(), "cloudkms.googleapis.com/CryptoKey")
					vr.IAMPolicy = nil // a version keeps no policy of its own
					out = append(out, vr)
				}
			}
		}
		jobs, err := api.ListImportJobs(ctx, &kmspb.ListImportJobsRequest{Parent: ring.GetName(), PageSize: 1000})
		if err == nil {
			for _, j := range jobs.GetImportJobs() {
				out = append(out, mk("ImportJob", j.GetName(), j, ringFull, "cloudkms.googleapis.com/KeyRing"))
			}
		}
	}
	conns, _ := api.EkmConnectionsInProject(project)
	for _, c := range conns {
		out = append(out, mk("EkmConnection", c.GetName(), c, "", ""))
	}
	return out
}
