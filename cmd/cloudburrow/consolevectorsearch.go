package main

// Agent Platform Vector Search's console pages (#2360): Deploy and use >
// Vector Search, its Indexes and Index endpoints tabs, in Google's layout
// (https://docs.cloud.google.com/vertex-ai/docs/vector-search/create-manage-index,
// .../deploy-index-public, .../update-rebuild-index, read 2026-12-01):
//
//   - "go to Vector Search", "Click Create new index": Display name,
//     Description, Region (the page's Region menu), the Cloud Storage
//     folder of the embeddings, Algorithm type (tree-AH or brute force),
//     Dimensions, Approximate neighbors count, Update method (Batch or
//     Streaming), Shard size, and the Distance measure type and Feature
//     norm type;
//   - "Click Create new endpoint": Name, Description, Region and Access
//     (Standard, a public endpoint; Private (VPC network peering) and
//     Private Service Connect, which CloudBurrow refuses: no such network
//     reaches this machine);
//   - an index's page, its Deploy to endpoint (deployed index name,
//     endpoint, machine type, replicas), its Update (a new Cloud Storage
//     folder, or Complete overwrite) for a batch index, and a streaming
//     index's Upsert datapoints and Remove datapoints ("The console removes
//     at most 20 IDs at a time");
//   - an endpoint's page, its deployed indexes, Undeploy, and Query and Read
//     datapoints, which send FindNeighbors and ReadIndexDatapoints to the
//     deployed index (CloudBurrow's: Google's console has no query form, and
//     the UI parity rule wants every served method reachable).
//
// UNVERIFIED (re-read 2026-12-01, not documented on the pages above): the
// lists' columns and the pages' field and tab names.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

func (v vertexAPI) indexes(ctx context.Context) (*aiplatform.IndexClient, error) {
	if v.at() == "" {
		return nil, errors.New("the local AI endpoint is not running")
	}
	return aiplatform.NewIndexClient(ctx, v.opts()...)
}

func (v vertexAPI) indexEndpoints(ctx context.Context) (*aiplatform.IndexEndpointClient, error) {
	if v.at() == "" {
		return nil, errors.New("the local AI endpoint is not running")
	}
	return aiplatform.NewIndexEndpointClient(ctx, v.opts()...)
}

func (v vertexAPI) match(ctx context.Context) (*aiplatform.MatchClient, error) {
	if v.at() == "" {
		return nil, errors.New("the local AI endpoint is not running")
	}
	return aiplatform.NewMatchClient(ctx, v.opts()...)
}

var (
	vsMeasures      = []string{"DOT_PRODUCT_DISTANCE", "COSINE_DISTANCE", "SQUARED_L2_DISTANCE", "L1_DISTANCE"}
	vsMeasureLabels = map[string]string{"DOT_PRODUCT_DISTANCE": "Dot product", "COSINE_DISTANCE": "Cosine",
		"SQUARED_L2_DISTANCE": "Squared L2", "L1_DISTANCE": "L1 (Manhattan)"}
	vsShardLabels = map[string]string{"SHARD_SIZE_SMALL": "Small (2 GiB a shard)", "SHARD_SIZE_MEDIUM": "Medium (20 GiB a shard)",
		"SHARD_SIZE_LARGE": "Large (50 GiB a shard)"}
	vsGCSFolder = `^(gs://[a-z0-9][\-a-z0-9._]+(/\S*)?)?$`
)

// vsConfigOf reads an index's metadata.config.
func vsIndexConfig(ix *aiplatformpb.Index) map[string]*structpb.Value {
	return ix.GetMetadata().GetStructValue().GetFields()["config"].GetStructValue().GetFields()
}

func vsAlgorithm(cfg map[string]*structpb.Value) string {
	if _, ok := cfg["algorithmConfig"].GetStructValue().GetFields()["bruteForceConfig"]; ok {
		return "Brute force"
	}
	return "Tree-AH"
}

func vsUpdateMethod(ix *aiplatformpb.Index) string {
	if ix.GetIndexUpdateMethod() == aiplatformpb.Index_STREAM_UPDATE {
		return "Streaming"
	}
	return "Batch"
}

func numberText(v *structpb.Value) string {
	if v == nil {
		return "—"
	}
	if s := v.GetStringValue(); s != "" {
		return s
	}
	return strconv.FormatFloat(v.GetNumberValue(), 'f', -1, 64)
}

type vectorIndexesProvider struct{ api vertexAPI }

func (vectorIndexesProvider) ID() string           { return "vertex-vector-search-indexes" }
func (vectorIndexesProvider) Title() string        { return "Vector Search" }
func (vectorIndexesProvider) ScopeKey() string     { return colabRegionKey }
func (vectorIndexesProvider) CreateTitle() string  { return "Create new index" }
func (vectorIndexesProvider) CreateSubmit() string { return "Create" }
func (vectorIndexesProvider) CreateLayout() string { return console.CreateLayoutPage }

func (p vectorIndexesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	l := console.Listing{Columns: []string{"Name", "Update method", "Dimensions", "Algorithm", "Vectors", "Deployed", "Last updated"},
		NameColumn: "ID", Noun: "indexes", Scope: colabScope(ctx),
		Note: "An index is searched exactly here (tree-AH as brute force), so its answers hold every true nearest neighbour."}
	if project == "" {
		l.Prompt = "Indexes are listed per project. Choose one in the toolbar."
		return l, nil
	}
	c, err := p.api.indexes(ctx)
	if err != nil {
		return l, err
	}
	defer func() { _ = c.Close() }()
	for it := c.ListIndexes(ctx, &aiplatformpb.ListIndexesRequest{Parent: colabParent(ctx, project)}); ; {
		ix, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return l, err
		}
		cfg := vsIndexConfig(ix)
		l.Items = append(l.Items, console.Resource{Name: vertexLast(ix.GetName()), Fields: map[string]string{
			"Name": dashIfEmpty(ix.GetDisplayName()), "Update method": vsUpdateMethod(ix), "Dimensions": numberText(cfg["dimensions"]),
			"Algorithm": vsAlgorithm(cfg), "Vectors": strconv.FormatInt(ix.GetIndexStats().GetVectorsCount(), 10),
			"Deployed": strconv.Itoa(len(ix.GetDeployedIndexes())), "Last updated": optVertexTime(ix.GetUpdateTime())}})
	}
	l.Total = len(l.Items)
	l.RowsOpenable = true
	return l, nil
}

func (vectorIndexesProvider) CreateForm() (string, []console.Field) {
	const s1, s2 = "Index", "Configuration"
	return "Create new index", []console.Field{
		{Name: "displayName", Label: "Display name", Type: "text", Required: true, Section: s1, Pattern: `^.{1,128}$`},
		{Name: "description", Label: "Description", Type: "text", Section: s1},
		{Name: "contentsDeltaUri", Label: "Cloud Storage folder", Type: "text", Section: s1, Pattern: vsGCSFolder,
			Help: "gs://BUCKET/FOLDER holding the embeddings: .json, .csv or .avro files, and a delete folder of IDs. Leave empty for an empty index."},
		{Name: "algorithm", Label: "Algorithm type", Type: "radio", Section: s2, Options: []string{"treeAh", "bruteForce"}, Default: "treeAh",
			OptionLabels: map[string]string{"treeAh": "Tree-AH", "bruteForce": "Brute force"}},
		{Name: "dimensions", Label: "Dimensions", Type: "number", Required: true, Section: s2, Pattern: `^[1-9][0-9]*$`},
		{Name: "approximateNeighborsCount", Label: "Approximate neighbors count", Type: "number", Section: s2, ShowWhen: "algorithm=treeAh",
			Default: "150", Pattern: `^[1-9][0-9]*$`},
		{Name: "updateMethod", Label: "Update method", Type: "radio", Section: s2, Options: []string{"BATCH_UPDATE", "STREAM_UPDATE"}, Default: "BATCH_UPDATE",
			OptionLabels: map[string]string{"BATCH_UPDATE": "Batch", "STREAM_UPDATE": "Streaming"}},
		{Name: "shardSize", Label: "Shard size", Type: "select", Section: s2, Options: []string{"SHARD_SIZE_SMALL", "SHARD_SIZE_MEDIUM", "SHARD_SIZE_LARGE"},
			OptionLabels: vsShardLabels, Default: "SHARD_SIZE_MEDIUM"},
		{Name: "distanceMeasureType", Label: "Distance measure type", Type: "select", Section: s2, Options: vsMeasures, OptionLabels: vsMeasureLabels,
			Default: "DOT_PRODUCT_DISTANCE"},
		{Name: "featureNormType", Label: "Feature norm type", Type: "select", Section: s2, Options: []string{"NONE", "UNIT_L2_NORM"}, Default: "NONE",
			OptionLabels: map[string]string{"NONE": "None", "UNIT_L2_NORM": "Unit L2 norm"}},
		vsEncryptionField("Encryption"), vsKeyField("Encryption"),
	}
}

// vsEncryptionField and vsKeyField are the create forms' Encryption choice
// (#2364): a Google-managed key, or a Cloud KMS key in the resource's
// region, which its index endpoint must share.
func vsEncryptionField(section string) console.Field {
	return console.Field{Name: "encryption", Label: "Encryption", Type: "radio", Section: section, Options: []string{"google", "cmek"}, Default: "google",
		OptionLabels: map[string]string{"google": "Google-managed encryption key", "cmek": "Cloud KMS key"}}
}

func vsKeyField(section string) console.Field {
	return console.Field{Name: "kmsKeyName", Label: "Cloud KMS key", Type: "text", Section: section, ShowWhen: "encryption=cmek",
		Pattern: `^(projects/[^\/]+/locations/[^\/]+/keyRings/[^\/]+/cryptoKeys/[^\/]+)?$`,
		Help:    "projects/PROJECT/locations/REGION/keyRings/RING/cryptoKeys/KEY, in this region. An index deploys only to an endpoint with the same key."}
}

// vsEncryptionOf is the create forms' encryption_spec, nil for a
// Google-managed key.
func vsEncryptionOf(values map[string]string) (*aiplatformpb.EncryptionSpec, error) {
	if values["encryption"] != "cmek" {
		return nil, nil
	}
	k := strings.TrimSpace(values["kmsKeyName"])
	if k == "" {
		return nil, errors.New("Cloud KMS key is required for a customer-managed key")
	}
	return &aiplatformpb.EncryptionSpec{KmsKeyName: k}, nil
}

// vsSplit is a comma- or space-separated form value.
func vsSplit(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' })
}

// vectorIndexOf is the create form's index.
func vectorIndexOf(values map[string]string) (*aiplatformpb.Index, error) {
	name := strings.TrimSpace(values["displayName"])
	if name == "" {
		return nil, errors.New("Display name is required")
	}
	dims, err := strconv.Atoi(strings.TrimSpace(values["dimensions"]))
	if err != nil || dims < 1 {
		return nil, errors.New("Dimensions must be a positive number")
	}
	cfg := map[string]any{"dimensions": dims}
	for _, k := range []string{"shardSize", "distanceMeasureType", "featureNormType"} {
		if v := values[k]; v != "" {
			cfg[k] = v
		}
	}
	if values["algorithm"] == "bruteForce" {
		cfg["algorithmConfig"] = map[string]any{"bruteForceConfig": map[string]any{}}
	} else {
		n, err := strconv.Atoi(strings.TrimSpace(values["approximateNeighborsCount"]))
		if err != nil || n < 1 {
			return nil, errors.New("Approximate neighbors count must be a positive number for the tree-AH algorithm")
		}
		cfg["approximateNeighborsCount"] = n
		cfg["algorithmConfig"] = map[string]any{"treeAhConfig": map[string]any{}}
	}
	md := map[string]any{"config": cfg}
	if u := strings.TrimSpace(values["contentsDeltaUri"]); u != "" {
		md["contentsDeltaUri"] = u
	}
	v, err := structpb.NewValue(md)
	if err != nil {
		return nil, err
	}
	ix := &aiplatformpb.Index{DisplayName: name, Description: strings.TrimSpace(values["description"]), Metadata: v,
		IndexUpdateMethod: aiplatformpb.Index_BATCH_UPDATE}
	if values["updateMethod"] == "STREAM_UPDATE" {
		ix.IndexUpdateMethod = aiplatformpb.Index_STREAM_UPDATE
	}
	if ix.EncryptionSpec, err = vsEncryptionOf(values); err != nil {
		return nil, err
	}
	return ix, nil
}

func (p vectorIndexesProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if project == "" {
		return "", errors.New("choose a project before creating an index")
	}
	ix, err := vectorIndexOf(values)
	if err != nil {
		return "", err
	}
	c, err := p.api.indexes(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	op, err := c.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: colabParent(ctx, project), Index: ix})
	if err != nil {
		return "", err
	}
	out, err := op.Wait(ctx)
	if err != nil {
		return "", err
	}
	return vertexLast(out.GetName()), nil
}

func (p vectorIndexesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	c, err := p.api.indexes(ctx)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	defer func() { _ = c.Close() }()
	ix, err := c.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: colabParent(ctx, project) + "/indexes/" + path[0]})
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	cfg := vsIndexConfig(ix)
	str := func(k, def string) string {
		if s := cfg[k].GetStringValue(); s != "" {
			return s
		}
		return def
	}
	props := []console.Property{
		{Label: "Name", Value: dashIfEmpty(ix.GetDisplayName())},
		{Label: "ID", Value: vertexLast(ix.GetName()), Copy: ix.GetName()},
		{Label: "Region", Value: vertexLocation(ix.GetName())},
		{Label: "Description", Value: dashIfEmpty(ix.GetDescription())},
		{Label: "Update method", Value: vsUpdateMethod(ix)},
		{Label: "Algorithm type", Value: vsAlgorithm(cfg)},
		{Label: "Dimensions", Value: numberText(cfg["dimensions"])},
		{Label: "Approximate neighbors count", Value: numberText(cfg["approximateNeighborsCount"])},
		{Label: "Distance measure type", Value: vsMeasureLabels[str("distanceMeasureType", "DOT_PRODUCT_DISTANCE")]},
		{Label: "Feature norm type", Value: str("featureNormType", "NONE")},
		{Label: "Shard size", Value: dashIfEmpty(vsShardLabels[str("shardSize", "")])},
		{Label: "Dense vectors", Value: strconv.FormatInt(ix.GetIndexStats().GetVectorsCount(), 10)},
		{Label: "Sparse vectors", Value: strconv.FormatInt(ix.GetIndexStats().GetSparseVectorsCount(), 10)},
		{Label: "Created", Value: optVertexTime(ix.GetCreateTime())},
		{Label: "Last updated", Value: optVertexTime(ix.GetUpdateTime())},
		{Label: "Labels", Value: pipelineLabels(ix.GetLabels())},
		{Label: "Encryption", Value: vsKeyText(ix.GetEncryptionSpec())},
	}
	deployed := console.Listing{Columns: []string{"Endpoint", "Display name"}, NameColumn: "Deployed index", Noun: "deployments"}
	for _, d := range ix.GetDeployedIndexes() {
		deployed.Items = append(deployed.Items, console.Resource{Name: d.GetDeployedIndexId(), Fields: map[string]string{
			"Endpoint": vertexLast(d.GetIndexEndpoint()), "Display name": dashIfEmpty(d.GetDisplayName())}})
	}
	deployed.Total = len(deployed.Items)
	return console.Detail{Title: dashIfEmpty(ix.GetDisplayName()), Sections: []console.Section{
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Index", Properties: props}}},
		{ID: "deployed", Label: "Deployed indexes", Listing: deployed},
	}, Actions: p.DetailActions(ctx, project, path)}, nil
}

// DetailActions are Deploy to endpoint, and Update for a batch index or
// Upsert datapoints and Remove datapoints for a streaming one.
func (p vectorIndexesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 || project == "" {
		return nil
	}
	c, err := p.api.indexes(ctx)
	if err != nil {
		return nil
	}
	defer func() { _ = c.Close() }()
	ix, err := c.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: colabParent(ctx, project) + "/indexes/" + path[0]})
	if err != nil {
		return nil
	}
	var endpoints []string
	labels := map[string]string{}
	if ec, err := p.api.indexEndpoints(ctx); err == nil {
		for it := ec.ListIndexEndpoints(ctx, &aiplatformpb.ListIndexEndpointsRequest{Parent: colabParent(ctx, project)}); ; {
			e, err := it.Next()
			if err != nil {
				break
			}
			endpoints = append(endpoints, vertexLast(e.GetName()))
			labels[vertexLast(e.GetName())] = e.GetDisplayName() + " (" + vertexLast(e.GetName()) + ")"
		}
		_ = ec.Close()
	}
	deploy := console.Action{ID: "deploy", Label: "Deploy to endpoint", Title: "Deploy index", Submit: "Deploy", Fields: []console.Field{
		{Name: "deployedIndexId", Label: "Deployed index name", Type: "text", Required: true, Pattern: `^[A-Za-z][A-Za-z0-9_]{0,127}$`,
			Help: "Starts with a letter; letters, numbers and underscores, unique in the project."},
		{Name: "displayName", Label: "Display name", Type: "text"},
		{Name: "endpoint", Label: "Endpoint", Type: "select", Required: true, Options: endpoints, OptionLabels: labels,
			Help: "An index endpoint in this region; Create new endpoint on the Index endpoints tab makes one."},
		{Name: "machineType", Label: "Machine type", Type: "select", Options: []string{"", "e2-standard-2", "e2-standard-16", "e2-highmem-16", "n1-standard-16", "n1-standard-32"},
			OptionLabels: map[string]string{"": "Automatic"}},
		{Name: "minReplicas", Label: "Minimum replicas", Type: "number", Default: "2", Pattern: `^[1-9][0-9]*$`},
		{Name: "maxReplicas", Label: "Maximum replicas", Type: "number", Pattern: `^([1-9][0-9]*)?$`},
		{Name: "reservedIpRanges", Label: "Reserved IP ranges", Type: "text", Section: "Private endpoint options",
			Help: "For an endpoint on a VPC network: names of the network's private services access ranges, separated by commas. Empty uses any of them."},
		{Name: "deploymentGroup", Label: "Deployment group", Type: "text", Section: "Private endpoint options", Pattern: `^.{0,64}$`,
			Help: "For an endpoint on a VPC network: up to 5 groups besides default; a group's deployments share its reserved IP ranges."},
		{Name: "pscAutomation", Label: "Private Service Connect automation", Type: "textarea", Section: "Private endpoint options",
			Help: "For a Private Service Connect endpoint: one PROJECT_ID projects/PROJECT_NUMBER/global/networks/NETWORK a line. The network needs a service connection policy of class gcp-vertexai."},
	}}
	acts := []console.Action{deploy}
	if ix.GetIndexUpdateMethod() == aiplatformpb.Index_STREAM_UPDATE {
		acts = append(acts,
			console.Action{ID: "upsert", Label: "Upsert datapoints", Title: "Upsert datapoints", Submit: "Upsert", Fields: []console.Field{
				{Name: "datapoints", Label: "Datapoints", Type: "textarea", Required: true,
					Help: `One JSON datapoint a line, as the API takes it: {"datapointId": "1", "featureVector": [0.1, 0.2], "restricts": [{"namespace": "color", "allowList": ["red"]}]}`}}},
			console.Action{ID: "remove", Label: "Remove datapoints", Title: "Remove datapoints", Submit: "Remove", Fields: []console.Field{
				{Name: "ids", Label: "Datapoint IDs", Type: "text", Required: true, Help: "Up to 20 IDs, separated by commas."}}})
	} else {
		acts = append(acts, console.Action{ID: "update", Label: "Update", Title: "Update index", Submit: "Update", Fields: []console.Field{
			{Name: "contentsDeltaUri", Label: "Cloud Storage folder", Type: "text", Required: true, Pattern: vsGCSFolder,
				Help: "gs://BUCKET/FOLDER of the new embeddings, and a delete folder of IDs to remove."},
			{Name: "completeOverwrite", Label: "Complete overwrite", Type: "checkbox", Help: "Replace every datapoint with the folder's."}}})
	}
	return acts
}

func (p vectorIndexesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 1 {
		return fmt.Errorf("unknown action %q", action)
	}
	name := colabParent(ctx, project) + "/indexes/" + path[0]
	switch action {
	case "deploy":
		ec, err := p.api.indexEndpoints(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = ec.Close() }()
		d := &aiplatformpb.DeployedIndex{Id: strings.TrimSpace(values["deployedIndexId"]), Index: name, DisplayName: strings.TrimSpace(values["displayName"])}
		minR, _ := strconv.Atoi(values["minReplicas"])
		maxR, _ := strconv.Atoi(values["maxReplicas"])
		if mt := values["machineType"]; mt != "" {
			if minR < 1 {
				minR = 1
			}
			d.DedicatedResources = &aiplatformpb.DedicatedResources{MachineSpec: &aiplatformpb.MachineSpec{MachineType: mt},
				MinReplicaCount: int32(minR), MaxReplicaCount: int32(maxR)}
		} else {
			d.AutomaticResources = &aiplatformpb.AutomaticResources{MinReplicaCount: int32(minR), MaxReplicaCount: int32(maxR)}
		}
		d.ReservedIpRanges = vsSplit(values["reservedIpRanges"])
		d.DeploymentGroup = strings.TrimSpace(values["deploymentGroup"])
		for i, line := range strings.Split(values["pscAutomation"], "\n") {
			f := strings.Fields(line)
			if len(f) == 0 {
				continue
			}
			if len(f) != 2 {
				return fmt.Errorf("Private Service Connect automation line %d: want PROJECT_ID and a network", i+1)
			}
			d.PscAutomationConfigs = append(d.PscAutomationConfigs, &aiplatformpb.PSCAutomationConfig{ProjectId: f[0], Network: f[1]})
		}
		op, err := ec.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: colabParent(ctx, project) + "/indexEndpoints/" + values["endpoint"],
			DeployedIndex: d})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	c, err := p.api.indexes(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	switch action {
	case "update":
		md, err := structpb.NewValue(map[string]any{"contentsDeltaUri": strings.TrimSpace(values["contentsDeltaUri"]),
			"isCompleteOverwrite": values["completeOverwrite"] == "true"})
		if err != nil {
			return err
		}
		op, err := c.UpdateIndex(ctx, &aiplatformpb.UpdateIndexRequest{Index: &aiplatformpb.Index{Name: name, Metadata: md},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"metadata"}}})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	case "upsert":
		var dps []*aiplatformpb.IndexDatapoint
		for i, line := range strings.Split(values["datapoints"], "\n") {
			if line = strings.TrimSpace(line); line == "" {
				continue
			}
			dp := &aiplatformpb.IndexDatapoint{}
			if err := protojson.Unmarshal([]byte(line), dp); err != nil {
				return fmt.Errorf("line %d is not a datapoint: %v", i+1, err)
			}
			dps = append(dps, dp)
		}
		_, err := c.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: name, Datapoints: dps})
		return err
	case "remove":
		var ids []string
		for _, id := range strings.Split(values["ids"], ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
		if len(ids) > 20 {
			return fmt.Errorf("%d IDs: the console removes at most 20 at a time", len(ids))
		}
		_, err := c.RemoveDatapoints(ctx, &aiplatformpb.RemoveDatapointsRequest{Index: name, DatapointIds: ids})
		return err
	}
	return fmt.Errorf("unknown action %q", action)
}

func (p vectorIndexesProvider) Delete(ctx context.Context, project, name string) error {
	c, err := p.api.indexes(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	op, err := c.DeleteIndex(ctx, &aiplatformpb.DeleteIndexRequest{Name: colabParent(ctx, project) + "/indexes/" + name})
	if err != nil {
		return err
	}
	return op.Wait(ctx)
}

// ---- Index endpoints

type vectorEndpointsProvider struct{ api vertexAPI }

func (vectorEndpointsProvider) ID() string           { return "vertex-vector-search-endpoints" }
func (vectorEndpointsProvider) Title() string        { return "Vector Search" }
func (vectorEndpointsProvider) ScopeKey() string     { return colabRegionKey }
func (vectorEndpointsProvider) CreateTitle() string  { return "Create new endpoint" }
func (vectorEndpointsProvider) CreateSubmit() string { return "Create" }

// vsKeyText is a resource's encryption, as the console shows it.
func vsKeyText(spec *aiplatformpb.EncryptionSpec) string {
	if k := spec.GetKmsKeyName(); k != "" {
		return "Cloud KMS key " + k
	}
	return "Google-managed"
}

// vsPrivateText is where a private deployment is queried: its VPC
// address, its service attachment and its automated endpoints' addresses.
func vsPrivateText(d *aiplatformpb.DeployedIndex) string {
	pe := d.GetPrivateEndpoints()
	var out []string
	if a := pe.GetMatchGrpcAddress(); a != "" {
		out = append(out, a+":10000")
	}
	if a := pe.GetServiceAttachment(); a != "" {
		out = append(out, "attachment "+a)
	}
	for _, a := range pe.GetPscAutomatedEndpoints() {
		out = append(out, a.GetMatchAddress()+":10000 ("+a.GetNetwork()+")")
	}
	return dashIfEmpty(strings.Join(out, "; "))
}

func vsAccess(e *aiplatformpb.IndexEndpoint) string {
	switch {
	case e.GetPublicEndpointEnabled():
		return "Standard (public)"
	case e.GetNetwork() != "":
		return "Private (VPC)"
	}
	return "Private Service Connect"
}

func (p vectorEndpointsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	l := console.Listing{Columns: []string{"Name", "Access", "Deployed indexes", "Public endpoint domain", "Last updated"},
		NameColumn: "ID", Noun: "index endpoints", Scope: colabScope(ctx),
		Note: "A public endpoint's domain has Google's form; its queries are answered on this instance's Agent Platform endpoint. " +
			"A private endpoint's are answered in its network, on port 10000 of each deployed index's address."}
	if project == "" {
		l.Prompt = "Index endpoints are listed per project. Choose one in the toolbar."
		return l, nil
	}
	c, err := p.api.indexEndpoints(ctx)
	if err != nil {
		return l, err
	}
	defer func() { _ = c.Close() }()
	for it := c.ListIndexEndpoints(ctx, &aiplatformpb.ListIndexEndpointsRequest{Parent: colabParent(ctx, project)}); ; {
		e, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return l, err
		}
		l.Items = append(l.Items, console.Resource{Name: vertexLast(e.GetName()), Fields: map[string]string{
			"Name": dashIfEmpty(e.GetDisplayName()), "Access": vsAccess(e), "Deployed indexes": strconv.Itoa(len(e.GetDeployedIndexes())),
			"Public endpoint domain": dashIfEmpty(e.GetPublicEndpointDomainName()), "Last updated": optVertexTime(e.GetUpdateTime())}})
	}
	l.Total = len(l.Items)
	l.RowsOpenable = true
	return l, nil
}

func (vectorEndpointsProvider) CreateForm() (string, []console.Field) {
	return "Create new endpoint", []console.Field{
		{Name: "displayName", Label: "Name", Type: "text", Required: true, Pattern: `^.{1,128}$`},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "access", Label: "Access", Type: "radio", Options: []string{"public", "vpc", "psc"}, Default: "public",
			OptionLabels: map[string]string{"public": "Standard", "vpc": "Private (VPC network peering)", "psc": "Private Service Connect"},
			Help: "A private endpoint is queried from its network's VMs at each deployed index's address, port 10000 " +
				"(google.cloud.aiplatform.container.v1.MatchService)."},
		{Name: "network", Label: "Network", Type: "text", ShowWhen: "access=vpc",
			Help: "projects/PROJECT_NUMBER/global/networks/NETWORK, a network with private services access configured."},
		{Name: "projectAllowlist", Label: "Project allowlist", Type: "text", ShowWhen: "access=psc",
			Help: "Projects whose Private Service Connect endpoints may connect, separated by commas."},
		vsEncryptionField(""), vsKeyField(""),
	}
}

func (p vectorEndpointsProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if project == "" {
		return "", errors.New("choose a project before creating an endpoint")
	}
	e := &aiplatformpb.IndexEndpoint{DisplayName: strings.TrimSpace(values["displayName"]), Description: strings.TrimSpace(values["description"])}
	switch values["access"] {
	case "vpc":
		e.Network = strings.TrimSpace(values["network"])
	case "psc":
		e.PrivateServiceConnectConfig = &aiplatformpb.PrivateServiceConnectConfig{EnablePrivateServiceConnect: true,
			ProjectAllowlist: vsSplit(values["projectAllowlist"])}
	default:
		e.PublicEndpointEnabled = true
	}
	var err error
	if e.EncryptionSpec, err = vsEncryptionOf(values); err != nil {
		return "", err
	}
	c, err := p.api.indexEndpoints(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	op, err := c.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: colabParent(ctx, project), IndexEndpoint: e})
	if err != nil {
		return "", err
	}
	out, err := op.Wait(ctx)
	if err != nil {
		return "", err
	}
	return vertexLast(out.GetName()), nil
}

func (p vectorEndpointsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	c, err := p.api.indexEndpoints(ctx)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	defer func() { _ = c.Close() }()
	e, err := c.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: colabParent(ctx, project) + "/indexEndpoints/" + path[0]})
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	props := []console.Property{
		{Label: "Name", Value: dashIfEmpty(e.GetDisplayName())},
		{Label: "ID", Value: vertexLast(e.GetName()), Copy: e.GetName()},
		{Label: "Region", Value: vertexLocation(e.GetName())},
		{Label: "Description", Value: dashIfEmpty(e.GetDescription())},
		{Label: "Access", Value: vsAccess(e)},
		{Label: "Public endpoint domain", Value: dashIfEmpty(e.GetPublicEndpointDomainName()), Copy: e.GetPublicEndpointDomainName()},
		{Label: "Network", Value: dashIfEmpty(e.GetNetwork()), Copy: e.GetNetwork()},
		{Label: "Project allowlist", Value: dashIfEmpty(strings.Join(e.GetPrivateServiceConnectConfig().GetProjectAllowlist(), ", "))},
		{Label: "Encryption", Value: vsKeyText(e.GetEncryptionSpec())},
		{Label: "Created", Value: optVertexTime(e.GetCreateTime())},
		{Label: "Last updated", Value: optVertexTime(e.GetUpdateTime())},
		{Label: "Labels", Value: pipelineLabels(e.GetLabels())},
	}
	deployed := console.Listing{Columns: []string{"Display name", "Index", "Replicas", "Private endpoint", "Deployment group", "Synced"},
		NameColumn: "Deployed index", Noun: "deployed indexes"}
	for _, d := range e.GetDeployedIndexes() {
		rep := fmt.Sprintf("%d–%d (automatic)", d.GetAutomaticResources().GetMinReplicaCount(), d.GetAutomaticResources().GetMaxReplicaCount())
		if dr := d.GetDedicatedResources(); dr != nil {
			rep = fmt.Sprintf("%d–%d %s", dr.GetMinReplicaCount(), dr.GetMaxReplicaCount(), dr.GetMachineSpec().GetMachineType())
		}
		deployed.Items = append(deployed.Items, console.Resource{Name: d.GetId(), Fields: map[string]string{
			"Display name": dashIfEmpty(d.GetDisplayName()), "Index": vertexLast(d.GetIndex()),
			"Replicas": rep, "Private endpoint": vsPrivateText(d), "Deployment group": dashIfEmpty(d.GetDeploymentGroup()),
			"Synced": optVertexTime(d.GetIndexSyncTime())}})
	}
	deployed.Total = len(deployed.Items)
	return console.Detail{Title: dashIfEmpty(e.GetDisplayName()), Sections: []console.Section{
		{ID: "deployed", Label: "Deployed indexes", Listing: deployed},
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Index endpoint", Properties: props}}},
	}, Actions: p.DetailActions(ctx, project, path)}, nil
}

// DetailActions are Query and Read datapoints on a deployed index, and
// Undeploy.
func (p vectorEndpointsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 || project == "" {
		return nil
	}
	c, err := p.api.indexEndpoints(ctx)
	if err != nil {
		return nil
	}
	defer func() { _ = c.Close() }()
	e, err := c.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: colabParent(ctx, project) + "/indexEndpoints/" + path[0]})
	if err != nil || len(e.GetDeployedIndexes()) == 0 {
		return nil
	}
	var ids []string
	if !e.GetPublicEndpointEnabled() {
		// A private endpoint's queries are its network's (port 10000 of a
		// deployed index's address), not the API's: only Undeploy here.
		for _, d := range e.GetDeployedIndexes() {
			ids = append(ids, d.GetId())
		}
		return []console.Action{{ID: "undeploy", Label: "Undeploy", Title: "Undeploy index", Submit: "Undeploy", Fields: []console.Field{
			{Name: "deployedIndexId", Label: "Deployed index", Type: "select", Required: true, Options: ids, Default: ids[0]}}}}
	}
	for _, d := range e.GetDeployedIndexes() {
		ids = append(ids, d.GetId())
	}
	which := console.Field{Name: "deployedIndexId", Label: "Deployed index", Type: "select", Required: true, Options: ids, Default: ids[0]}
	return []console.Action{
		{ID: "query", Label: "Query", Title: "Query a deployed index", Submit: "Search", Fields: []console.Field{which,
			{Name: "vector", Label: "Query vector", Type: "text", Help: "Comma-separated numbers, as many as the index's dimensions."},
			{Name: "datapointId", Label: "Or the ID of a datapoint to search near", Type: "text"},
			{Name: "neighborCount", Label: "Neighbor count", Type: "number", Default: "10", Pattern: `^[1-9][0-9]*$`},
			{Name: "restricts", Label: "Restricts", Type: "text",
				Help: "namespace=token, namespace=!token (deny), separated by commas: tokens of one namespace are OR, namespaces AND."},
			{Name: "perCrowding", Label: "Per crowding attribute neighbor count", Type: "number", Pattern: `^([0-9]*)$`}}},
		{ID: "read", Label: "Read datapoints", Title: "Read datapoints", Submit: "Read", Fields: []console.Field{which,
			{Name: "ids", Label: "Datapoint IDs", Type: "text", Required: true, Help: "Separated by commas."}}},
		{ID: "undeploy", Label: "Undeploy", Title: "Undeploy index", Submit: "Undeploy", Fields: []console.Field{which}},
	}
}

func (p vectorEndpointsProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	_, err := p.ActAtResult(ctx, project, path, action, values)
	return err
}

// vsRestricts reads the query form's restricts: namespace=token and
// namespace=!token, comma-separated.
func vsRestricts(s string) ([]*aiplatformpb.IndexDatapoint_Restriction, error) {
	by := map[string]*aiplatformpb.IndexDatapoint_Restriction{}
	var order []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		ns, tok, ok := strings.Cut(f, "=")
		if !ok || ns == "" || tok == "" {
			return nil, fmt.Errorf("restrict %q is not namespace=token", f)
		}
		r, ok := by[ns]
		if !ok {
			r = &aiplatformpb.IndexDatapoint_Restriction{Namespace: ns}
			by[ns] = r
			order = append(order, ns)
		}
		if d, deny := strings.CutPrefix(tok, "!"); deny {
			r.DenyList = append(r.DenyList, d)
		} else {
			r.AllowList = append(r.AllowList, tok)
		}
	}
	var out []*aiplatformpb.IndexDatapoint_Restriction
	for _, n := range order {
		out = append(out, by[n])
	}
	return out, nil
}

func (p vectorEndpointsProvider) ActAtResult(ctx context.Context, project string, path []string, action string, values map[string]string) (*console.Listing, error) {
	if len(path) != 1 {
		return nil, fmt.Errorf("unknown action %q", action)
	}
	name := colabParent(ctx, project) + "/indexEndpoints/" + path[0]
	switch action {
	case "undeploy":
		c, err := p.api.indexEndpoints(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = c.Close() }()
		op, err := c.UndeployIndex(ctx, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: name, DeployedIndexId: values["deployedIndexId"]})
		if err != nil {
			return nil, err
		}
		_, err = op.Wait(ctx)
		return nil, err
	case "query", "read":
	default:
		return nil, fmt.Errorf("unknown action %q", action)
	}
	m, err := p.api.match(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = m.Close() }()
	if action == "read" {
		var ids []string
		for _, id := range strings.Split(values["ids"], ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
		resp, err := m.ReadIndexDatapoints(ctx, &aiplatformpb.ReadIndexDatapointsRequest{IndexEndpoint: name, DeployedIndexId: values["deployedIndexId"], Ids: ids})
		if err != nil {
			return nil, err
		}
		l := &console.Listing{Columns: []string{"Datapoint", "Datapoint JSON"}, NameColumn: "ID", Noun: "datapoints"}
		for _, dp := range resp.GetDatapoints() {
			b, _ := protojson.Marshal(dp)
			l.Items = append(l.Items, console.Resource{Name: dp.GetDatapointId(), Fields: map[string]string{"Datapoint": dp.GetDatapointId(), "Datapoint JSON": string(b)}})
		}
		l.Total = len(l.Items)
		return l, nil
	}
	dp := &aiplatformpb.IndexDatapoint{DatapointId: strings.TrimSpace(values["datapointId"])}
	for _, f := range strings.Split(values["vector"], ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		x, err := strconv.ParseFloat(f, 32)
		if err != nil {
			return nil, fmt.Errorf("query vector value %q is not a number", f)
		}
		dp.FeatureVector = append(dp.FeatureVector, float32(x))
	}
	if dp.DatapointId == "" {
		dp.DatapointId = "query"
	}
	rs, err := vsRestricts(values["restricts"])
	if err != nil {
		return nil, err
	}
	dp.Restricts = rs
	n, _ := strconv.Atoi(values["neighborCount"])
	per, _ := strconv.Atoi(values["perCrowding"])
	resp, err := m.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: name, DeployedIndexId: values["deployedIndexId"],
		Queries: []*aiplatformpb.FindNeighborsRequest_Query{{Datapoint: dp, NeighborCount: int32(n), PerCrowdingAttributeNeighborCount: int32(per)}}})
	if err != nil {
		return nil, err
	}
	l := &console.Listing{Columns: []string{"Rank", "Datapoint", "Distance", "Crowding tag"}, NameColumn: "ID", Noun: "neighbors"}
	for _, nn := range resp.GetNearestNeighbors() {
		for i, nb := range nn.GetNeighbors() {
			l.Items = append(l.Items, console.Resource{Name: nb.GetDatapoint().GetDatapointId(), Fields: map[string]string{
				"Rank": strconv.Itoa(i + 1), "Datapoint": nb.GetDatapoint().GetDatapointId(),
				"Distance":     strconv.FormatFloat(nb.GetDistance(), 'g', 6, 64),
				"Crowding tag": dashIfEmpty(nb.GetDatapoint().GetCrowdingTag().GetCrowdingAttribute())}})
		}
	}
	l.Total = len(l.Items)
	return l, nil
}

func (p vectorEndpointsProvider) Delete(ctx context.Context, project, name string) error {
	c, err := p.api.indexEndpoints(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	op, err := c.DeleteIndexEndpoint(ctx, &aiplatformpb.DeleteIndexEndpointRequest{Name: colabParent(ctx, project) + "/indexEndpoints/" + name})
	if err != nil {
		return err
	}
	return op.Wait(ctx)
}
