package vertexai

// Agent Platform Vector Search (#2360): v1 IndexService (indexes, their
// batch imports from Cloud Storage and stream updates), IndexEndpointService
// (index endpoints, and deploying an index to one) and MatchService
// (FindNeighbors and ReadIndexDatapoints on a deployed index), over gRPC and
// REST. vectorsearchengine.go searches, vectorsearchimport.go reads the
// contentsDeltaUri files, and the documented behaviour each follows is
// written beside it.
//
// An index endpoint is public, on a VPC network or with Private Service
// Connect (vectorsearchprivate.go, #2364); a private one is queried in its
// network through the container MatchService (vectorsearchmatch.go). A
// public endpoint's publicEndpointDomainName has Google's form; its queries
// are answered on this endpoint, where the SDKs send them (the Python SDK's
// find_neighbors with aiplatform.init's api_endpoint). Customer-managed
// keys are vectorsearchcmek.go's.

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cmek"
	"github.com/cloudburrow/cloudburrow/internal/lro"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// VectorObjects is the instance's Cloud Storage, as an index's batch
// import reads it.
type VectorObjects interface {
	ReadObject(ctx context.Context, bucket, object string, generation int64) ([]byte, error)
	// ListObjects are the object names under prefix.
	ListObjects(ctx context.Context, bucket, prefix string) ([]string, error)
}

// vsMetadataSchema is every index's metadata_schema_uri.
const vsMetadataSchema = "gs://google-cloud-aiplatform/schema/matchingengine/metadata/nearest_neighbor_search_1.0.0.yaml"

// The documented limits (vectorsearch.md lists each with its source).
const (
	vsMaxDisplayName   = 128
	vsMaxNeighbors     = 10000 // UNVERIFIED (re-read 2026-12-01), see vectorsearch.md
	vsMaxReadIDs       = 1000  // ReadIndexDatapoints: "A maximum of 1000 datapoints can be retrieved in a batch"
	vsMaxUpsert        = 1000  // UNVERIFIED (re-read 2026-12-01), see vectorsearch.md
	vsMaxDeployedIDLen = 128
	vsMaxDeployed      = 20 // "A maximum of 20 indexes can be deployed on a single endpoint"
	vsMaxFiles         = 5000
)

var vsDeployedIDRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)

// vsIndex is an index and its datapoints.
type vsIndex struct {
	ix     *aiplatformpb.Index
	space  vsSpace
	points map[string]*vsPoint
	// busy is the running operation that imports into it, "" for none.
	busy string
	// probe is set for an index with a customer-managed key
	// (vectorsearchcmek.go): opening it checks the key. sealed is its
	// datapoints as the state file keeps them, sealedSum what they were
	// when sealed, and locked marks an index loaded with them sealed,
	// until its key opens them.
	probe     *cmek.Sealed
	sealed    *cmek.Sealed
	sealedSum [32]byte
	locked    bool
}

type vsStore struct {
	mu        sync.Mutex
	srv       *Server
	file      string
	objects   VectorObjects
	indexes   map[string]*vsIndex
	endpoints map[string]*aiplatformpb.IndexEndpoint
	// probes are the endpoints' with a customer-managed key, by name.
	probes map[string]cmek.Sealed
	// nets and auto are Compute Engine's networks and the Network
	// Connectivity API's automation, for the private endpoints
	// (vectorsearchprivate.go); nil without Compute Engine.
	nets VectorNetworks
	auto VectorAutomation
	// planes are the private endpoints' listeners, by index endpoint.
	planes map[string]*vsPlane
	// bg is the imports running; Stop joins them before the state file's
	// owner is done with it.
	bg sync.WaitGroup
	// epoch counts the resets, and resets is each reset project's last
	// ("" every project's): an index whose create began before it is
	// not added (#2405).
	epoch  uint64
	resets map[string]uint64
}

func (s *Server) vectors() *vsStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vs == nil {
		s.vs = &vsStore{srv: s, indexes: map[string]*vsIndex{}, endpoints: map[string]*aiplatformpb.IndexEndpoint{},
			probes: map[string]cmek.Sealed{}, planes: map[string]*vsPlane{}}
	}
	if s.ops == nil {
		s.ops = lro.NewStore(nil)
	}
	return s.vs
}

// SetVectorSearch keeps Vector Search's indexes and index endpoints in
// file, and reads batch imports from objects (nil: no Cloud Storage, and
// an import is refused).
func (s *Server) SetVectorSearch(objects VectorObjects, file string) {
	st := s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.objects, st.file = objects, file
	st.load()
	st.syncPlanesLocked()
}

// waitVectorSearch joins the running imports until ctx ends.
func (s *Server) waitVectorSearch(ctx context.Context) {
	s.mu.RLock()
	st := s.vs
	s.mu.RUnlock()
	if st == nil {
		return
	}
	done := make(chan struct{})
	go func() { st.bg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// vsSavedIndex is an index as the state file keeps it: with a
// customer-managed key, its datapoints sealed (Sealed) and its probe,
// never in the clear.
type vsSavedIndex struct {
	Index      json.RawMessage   `json:"index"`
	Datapoints []json.RawMessage `json:"datapoints,omitempty"`
	Sealed     *cmek.Sealed      `json:"sealedDatapoints,omitempty"`
	Probe      *cmek.Sealed      `json:"keyProbe,omitempty"`
}

type vsSaved struct {
	Indexes   []vsSavedIndex    `json:"indexes"`
	Endpoints []json.RawMessage `json:"indexEndpoints"`
	// Probes are the endpoints' with a customer-managed key.
	Probes map[string]cmek.Sealed `json:"endpointKeyProbes,omitempty"`
}

func (st *vsStore) load() {
	b, err := os.ReadFile(st.file)
	if err != nil {
		return
	}
	var saved vsSaved
	if json.Unmarshal(b, &saved) != nil {
		return
	}
	for _, e := range saved.Indexes {
		ix := &aiplatformpb.Index{}
		if protojson.Unmarshal(e.Index, ix) != nil {
			continue
		}
		sp, _, err := vsConfigOf(ix)
		if err != nil {
			continue
		}
		v := &vsIndex{ix: ix, space: sp, points: map[string]*vsPoint{}}
		for _, d := range e.Datapoints {
			dp := &aiplatformpb.IndexDatapoint{}
			if protojson.Unmarshal(d, dp) == nil {
				v.points[dp.GetDatapointId()] = newVSPoint(sp, dp)
			}
		}
		if e.Probe != nil {
			// Its datapoints stay sealed until its key opens them.
			v.probe, v.sealed, v.locked = e.Probe, e.Sealed, true
		}
		st.indexes[ix.GetName()] = v
	}
	for _, e := range saved.Endpoints {
		ie := &aiplatformpb.IndexEndpoint{}
		if protojson.Unmarshal(e, ie) == nil {
			st.endpoints[ie.GetName()] = ie
		}
	}
	for n, p := range saved.Probes {
		st.probes[n] = p
	}
}

// save writes the state file; the caller holds st.mu.
func (st *vsStore) save() {
	if st.file == "" {
		return
	}
	out := vsSaved{Indexes: []vsSavedIndex{}, Endpoints: []json.RawMessage{}, Probes: st.probes}
	for _, n := range sortedNames(st.indexes) {
		v := st.indexes[n]
		kept := proto.Clone(v.ix).(*aiplatformpb.Index)
		// The stats, which an index loaded with its datapoints sealed
		// answers until they are opened.
		kept.IndexStats = st.view(v).GetIndexStats()
		b, err := protojson.Marshal(kept)
		if err != nil {
			continue
		}
		si := vsSavedIndex{Index: b}
		var points []json.RawMessage
		for _, id := range sortedNames(v.points) {
			if d, err := protojson.Marshal(v.points[id].dp); err == nil {
				points = append(points, d)
			}
		}
		switch {
		case v.probe == nil:
			si.Datapoints = points
		case v.locked:
			si.Probe, si.Sealed = v.probe, v.sealed
		default:
			enc, _ := json.Marshal(points)
			st.srv.vsSealPoints(v, enc)
			si.Probe, si.Sealed = v.probe, v.sealed
		}
		out.Indexes = append(out.Indexes, si)
	}
	for _, n := range sortedNames(st.endpoints) {
		if b, err := protojson.Marshal(st.endpoints[n]); err == nil {
			out.Endpoints = append(out.Endpoints, b)
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(st.file), 0o700)
	tmp := st.file + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, st.file)
	}
}

// ---- index configuration

// vsConfig is an index's metadata, as the nearest_neighbor_search_1.0.0
// schema has it.
type vsConfig struct {
	contentsDeltaURI  string
	completeOverwrite bool
}

// structField is the first of names a Struct sets; a JSON null, as
// Terraform's provider sends for a block it leaves out, is not set.
func structField(s *structpb.Struct, names ...string) *structpb.Value {
	for _, n := range names {
		if v, ok := s.GetFields()[n]; ok && v.GetKind() != nil {
			if _, null := v.GetKind().(*structpb.Value_NullValue); null {
				continue
			}
			return v
		}
	}
	return nil
}

// vsConfigOf reads and checks an index's metadata.config: its space, and
// the import its metadata asks for.
func vsConfigOf(ix *aiplatformpb.Index) (vsSpace, vsConfig, error) {
	md := ix.GetMetadata().GetStructValue()
	if md == nil {
		return vsSpace{}, vsConfig{}, apierror.InvalidArgument("index.metadata is required: it holds the index's config (nearest_neighbor_search_1.0.0.yaml)")
	}
	var c vsConfig
	if v := structField(md, "contentsDeltaUri", "contents_delta_uri"); v != nil {
		c.contentsDeltaURI = strings.TrimSpace(v.GetStringValue())
	}
	if v := structField(md, "isCompleteOverwrite", "is_complete_overwrite"); v != nil {
		c.completeOverwrite = v.GetBoolValue()
	}
	cfg := structField(md, "config").GetStructValue()
	if cfg == nil {
		return vsSpace{}, c, apierror.InvalidArgument("index.metadata.config is required")
	}
	var sp vsSpace
	dims := structField(cfg, "dimensions")
	if dims == nil {
		return sp, c, apierror.InvalidArgument("index.metadata.config.dimensions is required")
	}
	d := dims.GetNumberValue()
	if s := dims.GetStringValue(); s != "" {
		if _, err := fmt.Sscan(s, &d); err != nil {
			return sp, c, apierror.InvalidArgument("index.metadata.config.dimensions %q is not a number", s)
		}
	}
	if d < 1 || d != float64(int(d)) {
		return sp, c, apierror.InvalidArgument("index.metadata.config.dimensions must be a positive integer, got %v", d)
	}
	sp.dims = int(d)
	sp.measure = vsDotProduct
	if v := structField(cfg, "distanceMeasureType", "distance_measure_type"); v != nil && v.GetStringValue() != "" {
		sp.measure = v.GetStringValue()
	}
	switch sp.measure {
	case vsDotProduct, vsCosine, vsSquaredL2, vsL1:
	default:
		return sp, c, apierror.InvalidArgument("index.metadata.config.distanceMeasureType %q is not one of DOT_PRODUCT_DISTANCE, COSINE_DISTANCE, "+
			"SQUARED_L2_DISTANCE and L1_DISTANCE", sp.measure)
	}
	if v := structField(cfg, "featureNormType", "feature_norm_type"); v != nil && v.GetStringValue() != "" {
		switch v.GetStringValue() {
		case vsUnitL2Norm:
			sp.unitL2 = true
		case vsNoNorm:
		default:
			return sp, c, apierror.InvalidArgument("index.metadata.config.featureNormType %q is not one of UNIT_L2_NORM and NONE", v.GetStringValue())
		}
	}
	if v := structField(cfg, "shardSize", "shard_size"); v != nil && v.GetStringValue() != "" {
		switch v.GetStringValue() {
		case "SHARD_SIZE_SMALL", "SHARD_SIZE_MEDIUM", "SHARD_SIZE_LARGE":
		default:
			return sp, c, apierror.InvalidArgument("index.metadata.config.shardSize %q is not one of SHARD_SIZE_SMALL, SHARD_SIZE_MEDIUM and SHARD_SIZE_LARGE",
				v.GetStringValue())
		}
	}
	algoV := structField(cfg, "algorithmConfig", "algorithm_config")
	if algoV == nil {
		return sp, c, apierror.InvalidArgument("index.metadata.config.algorithmConfig is required: treeAhConfig or bruteForceConfig (an empty object)")
	}
	algo := algoV.GetStructValue()
	treeAH := structField(algo, "treeAhConfig", "tree_ah_config")
	brute := structField(algo, "bruteForceConfig", "brute_force_config")
	if treeAH != nil && brute != nil {
		return sp, c, apierror.InvalidArgument("index.metadata.config.algorithmConfig sets both treeAhConfig and bruteForceConfig; it takes one")
	}
	if brute == nil {
		// tree-AH, the default: approximateNeighborsCount is required.
		if v := structField(cfg, "approximateNeighborsCount", "approximate_neighbors_count"); v == nil || v.GetNumberValue() < 1 {
			return sp, c, apierror.InvalidArgument("index.metadata.config.approximateNeighborsCount is required by the tree-AH algorithm and must be positive")
		}
		t := treeAH.GetStructValue()
		if v := structField(t, "leafNodeEmbeddingCount", "leaf_node_embedding_count"); v != nil {
			n := v.GetNumberValue()
			if s := v.GetStringValue(); s != "" {
				_, _ = fmt.Sscan(s, &n)
			}
			if n < 1 {
				return sp, c, apierror.InvalidArgument("index.metadata.config.algorithmConfig.treeAhConfig.leafNodeEmbeddingCount must be positive")
			}
		}
		if v := structField(t, "leafNodesToSearchPercent", "leaf_nodes_to_search_percent"); v != nil {
			if p := v.GetNumberValue(); p < 1 || p > 100 {
				return sp, c, apierror.InvalidArgument("index.metadata.config.algorithmConfig.treeAhConfig.leafNodesToSearchPercent must be in range 1-100, inclusive, got %v", p)
			}
		}
		if v := structField(t, "fractionLeafNodesToSearch", "fraction_leaf_nodes_to_search"); v != nil {
			if f := v.GetNumberValue(); f <= 0 || f >= 1 {
				return sp, c, apierror.InvalidArgument("index.metadata.config.algorithmConfig.treeAhConfig.fractionLeafNodesToSearch must be in (0.0, 1.0), exclusive, got %v", f)
			}
		}
	}
	return sp, c, nil
}

// ---- names

func vsParent(parent string) (string, string, error) { return parseParent("parent", parent) }

// index is the index name names, by its project's ID or its number: a
// Google API takes either in a resource name, and Google's
// Bigtable_Change_Streams_to_Vector_Search template (#2569) takes only
// projects/NUMBER/locations/REGION/indexes/ID.
func (st *vsStore) index(name string) (*vsIndex, error) {
	project, location, id, err := parseChild("name", "indexes", name)
	if err != nil {
		return nil, err
	}
	if v, ok := st.indexes[name]; ok {
		return v, nil
	}
	if isDigits(project) {
		for n, v := range st.indexes {
			p, l, i, _ := parseChild("name", "indexes", n)
			if l == location && i == id && strconv.FormatInt(resource.ProjectNumber(p), 10) == project {
				return v, nil
			}
		}
	}
	return nil, apierror.NotFound("Index `%s` is not found.", name)
}

// isDigits is whether s is a non-empty string of ASCII digits.
func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

func (st *vsStore) endpoint(name string) (*aiplatformpb.IndexEndpoint, error) {
	if _, _, _, err := parseChild("index_endpoint", "indexEndpoints", name); err != nil {
		return nil, err
	}
	e, ok := st.endpoints[name]
	if !ok {
		return nil, apierror.NotFound("IndexEndpoint `%s` is not found.", name)
	}
	return e, nil
}

// view is an index as the API returns it: its stats and deployments now.
func (st *vsStore) view(v *vsIndex) *aiplatformpb.Index {
	out := proto.Clone(v.ix).(*aiplatformpb.Index)
	if !v.locked {
		var dense, sparse int64
		for _, p := range v.points {
			if p.dense != nil {
				dense++
			}
			if p.sparse != nil {
				sparse++
			}
		}
		out.IndexStats = &aiplatformpb.IndexStats{VectorsCount: dense, SparseVectorsCount: sparse, ShardsCount: 1}
	}
	out.DeployedIndexes = nil
	for _, n := range sortedNames(st.endpoints) {
		for _, d := range st.endpoints[n].GetDeployedIndexes() {
			if d.GetIndex() == v.ix.GetName() {
				out.DeployedIndexes = append(out.DeployedIndexes, &aiplatformpb.DeployedIndexRef{IndexEndpoint: n,
					DeployedIndexId: d.GetId(), DisplayName: d.GetDisplayName()})
			}
		}
	}
	return out
}

// ---- IndexService

type indexService struct {
	aiplatformpb.UnimplementedIndexServiceServer
	s *Server
}

type indexEndpointService struct {
	aiplatformpb.UnimplementedIndexEndpointServiceServer
	s *Server
}

type matchService struct {
	aiplatformpb.UnimplementedMatchServiceServer
	s *Server
}

func (s *Server) registerVectorSearch(srv grpc.ServiceRegistrar) {
	aiplatformpb.RegisterIndexServiceServer(srv, &indexService{s: s})
	aiplatformpb.RegisterIndexEndpointServiceServer(srv, &indexEndpointService{s: s})
	aiplatformpb.RegisterMatchServiceServer(srv, &matchService{s: s})
}

func (is *indexService) CreateIndex(ctx context.Context, req *aiplatformpb.CreateIndexRequest) (*longrunningpb.Operation, error) {
	project, location, err := vsParent(req.GetParent())
	if err != nil {
		return nil, grpcError(err)
	}
	in := req.GetIndex()
	if in == nil {
		return nil, grpcError(apierror.InvalidArgument("index is required"))
	}
	if err := checkDisplayName("index.display_name", in.GetDisplayName()); err != nil {
		return nil, grpcError(err)
	}
	if err := checkLabels(in.GetLabels()); err != nil {
		return nil, grpcError(err)
	}
	if u := in.GetMetadataSchemaUri(); u != "" && u != vsMetadataSchema {
		return nil, grpcError(apierror.InvalidArgument("index.metadata_schema_uri %q is not %s", u, vsMetadataSchema))
	}
	sp, cfg, err := vsConfigOf(in)
	if err != nil {
		return nil, grpcError(err)
	}
	switch in.GetIndexUpdateMethod() {
	case aiplatformpb.Index_INDEX_UPDATE_METHOD_UNSPECIFIED, aiplatformpb.Index_BATCH_UPDATE, aiplatformpb.Index_STREAM_UPDATE:
	default:
		return nil, grpcError(apierror.InvalidArgument("index.index_update_method %v is not supported", in.GetIndexUpdateMethod()))
	}
	st := is.s.vectors()
	if cfg.contentsDeltaURI != "" {
		if err := vsCheckURI(cfg.contentsDeltaURI); err != nil {
			return nil, grpcError(err)
		}
		st.mu.Lock()
		objects := st.objects
		st.mu.Unlock()
		if objects == nil {
			return nil, grpcError(apierror.FailedPrecondition("index.metadata.contentsDeltaUri is read from Cloud Storage, which this instance does not serve " +
				"(start with --services including storage)"))
		}
	}
	now := time.Now()
	ix := proto.Clone(in).(*aiplatformpb.Index)
	ix.Name = req.GetParent() + "/indexes/" + numericID()
	var probe *cmek.Sealed
	if key := vsKeyOf(in.GetEncryptionSpec()); key != "" {
		p, err := is.s.vsCheckKey(ctx, "index.encryption_spec.kms_key_name", ix.GetName(), project, location, key)
		if err != nil {
			return nil, grpcError(err)
		}
		probe = &p
	}
	ix.MetadataSchemaUri = vsMetadataSchema
	if ix.IndexUpdateMethod == aiplatformpb.Index_INDEX_UPDATE_METHOD_UNSPECIFIED {
		ix.IndexUpdateMethod = aiplatformpb.Index_BATCH_UPDATE
	}
	ix.CreateTime, ix.UpdateTime = timestamppb.New(now), timestamppb.New(now)
	ix.Etag, ix.DeployedIndexes, ix.IndexStats = newEtag(), nil, nil
	ix.SatisfiesPzs, ix.SatisfiesPzi = false, false
	// The import's delta URI is the request's, not the index's state
	// (Google returns metadata without it after the import, UNVERIFIED, re-read 2026-12-01).
	v := &vsIndex{ix: ix, space: sp, points: map[string]*vsPoint{}, probe: probe}
	op := is.s.newOp(ix.GetName())
	st.mu.Lock()
	epoch := st.epoch
	st.mu.Unlock()
	meta := &aiplatformpb.CreateIndexOperationMetadata{GenericMetadata: genericMeta(now, now)}
	_ = is.s.ops.SetMetadata(op, meta)
	st.bg.Add(1)
	go func() {
		defer st.bg.Done()
		var stats *aiplatformpb.NearestNeighborSearchOperationMetadata
		if cfg.contentsDeltaURI != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()
			var err error
			stats, err = st.importInto(ctx, v, cfg, true)
			if stats != nil {
				// A copy: the stored metadata may be being read (opView).
				m := proto.Clone(meta).(*aiplatformpb.CreateIndexOperationMetadata)
				m.NearestNeighborSearchOperationMetadata = stats
				m.GenericMetadata = genericMeta(now, time.Now())
				_ = is.s.ops.SetMetadata(op, m)
			}
			if err != nil {
				_ = is.s.ops.Fail(op, err)
				return
			}
		}
		st.mu.Lock()
		if st.resetSince(project, epoch) {
			// Its project was reset meanwhile (#2405).
			st.mu.Unlock()
			_ = is.s.ops.Fail(op, apierror.Aborted("the project was reset while the index was being created"))
			return
		}
		st.indexes[ix.GetName()] = v
		st.save()
		out := st.view(v)
		st.mu.Unlock()
		_ = is.s.ops.Succeed(op, out)
	}()
	return is.s.opView(op)
}

func (is *indexService) GetIndex(_ context.Context, req *aiplatformpb.GetIndexRequest) (*aiplatformpb.Index, error) {
	st := is.s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.index(req.GetName())
	if err != nil {
		return nil, grpcError(err)
	}
	return st.view(v), nil
}

var (
	vsIndexFilter = append([]aipfilter.Option{
		aipfilter.Fields("display_name", "create_time", "update_time", "labels"),
	}, bothCases(nil, nil)...)
)

func (is *indexService) ListIndexes(_ context.Context, req *aiplatformpb.ListIndexesRequest) (*aiplatformpb.ListIndexesResponse, error) {
	if _, _, err := vsParent(req.GetParent()); err != nil {
		return nil, grpcError(err)
	}
	st := is.s.vectors()
	st.mu.Lock()
	var all []*aiplatformpb.Index
	for _, n := range sortedNames(st.indexes) {
		if strings.HasPrefix(n, req.GetParent()+"/indexes/") {
			all = append(all, st.view(st.indexes[n]))
		}
	}
	st.mu.Unlock()
	all, err := aipfilter.Apply(req.GetFilter(), all, vsIndexFilter...)
	if err != nil {
		return nil, grpcError(err)
	}
	items, next, err := aipfilter.Page("indexes:"+req.GetParent()+"|"+req.GetFilter(), all, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, grpcError(err)
	}
	return &aiplatformpb.ListIndexesResponse{Indexes: items, NextPageToken: next}, nil
}

// UpdateIndex updates display_name, description and labels, and with
// metadata (a new contentsDeltaUri) imports into the index: incrementally,
// or replacing every datapoint with isCompleteOverwrite. The index's
// config cannot change.
func (is *indexService) UpdateIndex(ctx context.Context, req *aiplatformpb.UpdateIndexRequest) (*longrunningpb.Operation, error) {
	in := req.GetIndex()
	st := is.s.vectors()
	st.mu.Lock()
	v, err := st.index(in.GetName())
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		// No mask: the contents when the request carries a
		// contentsDeltaUri, else the other updatable fields.
		paths = []string{"display_name", "description", "labels"}
		if md := in.GetMetadata().GetStructValue(); md != nil && structField(md, "contentsDeltaUri", "contents_delta_uri") != nil {
			paths = []string{"metadata"}
		}
	}
	next := proto.Clone(v.ix).(*aiplatformpb.Index)
	var cfg *vsConfig
	for _, p := range paths {
		switch p {
		case "display_name", "displayName":
			if err := checkDisplayName("index.display_name", in.GetDisplayName()); err != nil {
				st.mu.Unlock()
				return nil, grpcError(err)
			}
			next.DisplayName = in.GetDisplayName()
		case "description":
			next.Description = in.GetDescription()
		case "labels":
			if err := checkLabels(in.GetLabels()); err != nil {
				st.mu.Unlock()
				return nil, grpcError(err)
			}
			next.Labels = in.GetLabels()
		case "metadata":
			if in.GetMetadata() == nil {
				break
			}
			merged := proto.Clone(in).(*aiplatformpb.Index)
			md := merged.GetMetadata().GetStructValue()
			if c := structField(md, "config"); md != nil && len(c.GetStructValue().GetFields()) == 0 {
				md.Fields["config"] = structField(v.ix.GetMetadata().GetStructValue(), "config")
			}
			sp, c, err := vsConfigOf(merged)
			if err != nil {
				st.mu.Unlock()
				return nil, grpcError(err)
			}
			if sp != v.space || !proto.Equal(structField(md, "config"), structField(v.ix.GetMetadata().GetStructValue(), "config")) {
				st.mu.Unlock()
				return nil, grpcError(apierror.InvalidArgument("index.metadata.config cannot be updated; only contentsDeltaUri and isCompleteOverwrite can"))
			}
			if c.contentsDeltaURI == "" {
				st.mu.Unlock()
				return nil, grpcError(apierror.InvalidArgument("index.metadata.contentsDeltaUri is required to update an index's contents"))
			}
			if err := vsCheckURI(c.contentsDeltaURI); err != nil {
				st.mu.Unlock()
				return nil, grpcError(err)
			}
			if st.objects == nil {
				st.mu.Unlock()
				return nil, grpcError(apierror.FailedPrecondition("index.metadata.contentsDeltaUri is read from Cloud Storage, which this instance does not serve " +
					"(start with --services including storage)"))
			}
			cfg = &c
		default:
			st.mu.Unlock()
			return nil, grpcError(apierror.InvalidArgument("update_mask path %q is not updatable: an index updates display_name, description, labels and metadata", p))
		}
	}
	if cfg != nil && v.ix.GetIndexUpdateMethod() == aiplatformpb.Index_STREAM_UPDATE {
		st.mu.Unlock()
		return nil, grpcError(apierror.InvalidArgument("Index `%s` is a STREAM_UPDATE index, which cannot take a batch update (metadata.contentsDeltaUri): "+
			"update its datapoints with UpsertDatapoints and RemoveDatapoints", in.GetName()))
	}
	if cfg != nil && len(paths) > 1 && req.GetUpdateMask() != nil {
		st.mu.Unlock()
		return nil, grpcError(apierror.InvalidArgument("update_mask %v updates the index's contents (metadata) and other fields; one UpdateIndex call "+
			"updates the embeddings or the other fields, not both", paths))
	}
	if cfg != nil && v.busy != "" {
		st.mu.Unlock()
		return nil, grpcError(apierror.FailedPrecondition("Index %s is being updated by operation %s; wait for it to finish", in.GetName(), v.busy))
	}
	if cfg != nil {
		// A batch update writes the index's datapoints: its key must open
		// them.
		if err := is.s.vsUnlock(ctx, v); err != nil {
			st.mu.Unlock()
			return nil, grpcError(err)
		}
	}
	now := time.Now()
	next.UpdateTime, next.Etag = timestamppb.New(now), newEtag()
	op := is.s.newOp(in.GetName())
	meta := &aiplatformpb.UpdateIndexOperationMetadata{GenericMetadata: genericMeta(now, now)}
	_ = is.s.ops.SetMetadata(op, meta)
	if cfg == nil {
		v.ix = next
		st.save()
		out := st.view(v)
		st.mu.Unlock()
		_ = is.s.ops.Succeed(op, out)
		return is.s.opView(op)
	}
	v.busy = op
	st.mu.Unlock()
	st.bg.Add(1)
	go func() {
		defer st.bg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		stats, err := st.importInto(ctx, v, *cfg, false)
		if stats != nil {
			// A copy: the stored metadata may be being read (opView).
			m := proto.Clone(meta).(*aiplatformpb.UpdateIndexOperationMetadata)
			m.NearestNeighborSearchOperationMetadata = stats
			m.GenericMetadata = genericMeta(now, time.Now())
			_ = is.s.ops.SetMetadata(op, m)
		}
		st.mu.Lock()
		v.busy = ""
		if err != nil {
			st.mu.Unlock()
			_ = is.s.ops.Fail(op, err)
			return
		}
		next.UpdateTime = timestamppb.Now()
		v.ix = next
		st.syncDeployed(v.ix.GetName())
		st.save()
		out := st.view(v)
		st.mu.Unlock()
		_ = is.s.ops.Succeed(op, out)
	}()
	return is.s.opView(op)
}

// syncDeployed sets index_sync_time on every deployment of index; the
// caller holds st.mu.
func (st *vsStore) syncDeployed(index string) {
	now := timestamppb.Now()
	for _, e := range st.endpoints {
		for _, d := range e.GetDeployedIndexes() {
			if d.GetIndex() == index {
				d.IndexSyncTime = now
			}
		}
	}
}

func (is *indexService) DeleteIndex(_ context.Context, req *aiplatformpb.DeleteIndexRequest) (*longrunningpb.Operation, error) {
	st := is.s.vectors()
	st.mu.Lock()
	v, err := st.index(req.GetName())
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	if refs := st.view(v).GetDeployedIndexes(); len(refs) > 0 {
		st.mu.Unlock()
		return nil, grpcError(apierror.FailedPrecondition("The Index `%s` is still deployed to IndexEndpoint `%s` as DeployedIndex `%s`; "+
			"undeploy it before deleting the Index.", req.GetName(), refs[0].GetIndexEndpoint(), refs[0].GetDeployedIndexId()))
	}
	delete(st.indexes, v.ix.GetName())
	st.save()
	st.mu.Unlock()
	return is.s.finished(req.GetName(), &aiplatformpb.DeleteOperationMetadata{GenericMetadata: generic()}, &emptypb.Empty{}, nil)
}

// UpsertDatapoints adds or replaces datapoints of a STREAM_UPDATE index,
// visible to its deployments at once. With update_mask all_restricts, an
// existing datapoint's restricts (token and numeric) alone are replaced.
func (is *indexService) UpsertDatapoints(ctx context.Context, req *aiplatformpb.UpsertDatapointsRequest) (*aiplatformpb.UpsertDatapointsResponse, error) {
	st := is.s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.index(req.GetIndex())
	if err != nil {
		return nil, grpcError(err)
	}
	if err := is.s.vsUnlock(ctx, v); err != nil {
		return nil, grpcError(err)
	}
	if v.ix.GetIndexUpdateMethod() != aiplatformpb.Index_STREAM_UPDATE {
		return nil, grpcError(apierror.FailedPrecondition("Index `%s` is not a STREAM_UPDATE index: UpsertDatapoints updates only an index "+
			"created with index_update_method STREAM_UPDATE; update a BATCH_UPDATE index's contents with UpdateIndex", req.GetIndex()))
	}
	if n := len(req.GetDatapoints()); n > vsMaxUpsert {
		return nil, grpcError(apierror.InvalidArgument("datapoints has %d entries; at most %d can be upserted in one request", n, vsMaxUpsert))
	}
	restrictsOnly := false
	for _, p := range req.GetUpdateMask().GetPaths() {
		if p != "all_restricts" {
			return nil, grpcError(apierror.InvalidArgument("update_mask path %q is not supported: UpsertDatapoints takes all_restricts", p))
		}
		restrictsOnly = true
	}
	for i, dp := range req.GetDatapoints() {
		f := fmt.Sprintf("datapoints[%d]", i)
		if restrictsOnly {
			if dp.GetDatapointId() == "" {
				return nil, grpcError(apierror.InvalidArgument("%s.datapoint_id is required", f))
			}
			if _, ok := v.points[dp.GetDatapointId()]; !ok {
				return nil, grpcError(apierror.NotFound("%s: datapoint %q is not in the index, so its restricts cannot be updated", f, dp.GetDatapointId()))
			}
			continue
		}
		if err := v.space.checkDatapoint(f, dp, true); err != nil {
			return nil, grpcError(err)
		}
	}
	for _, dp := range req.GetDatapoints() {
		if restrictsOnly {
			old := proto.Clone(v.points[dp.GetDatapointId()].dp).(*aiplatformpb.IndexDatapoint)
			old.Restricts, old.NumericRestricts = dp.GetRestricts(), dp.GetNumericRestricts()
			v.points[old.GetDatapointId()] = newVSPoint(v.space, old)
			continue
		}
		v.points[dp.GetDatapointId()] = newVSPoint(v.space, proto.Clone(dp).(*aiplatformpb.IndexDatapoint))
	}
	v.ix.UpdateTime = timestamppb.Now()
	st.syncDeployed(v.ix.GetName())
	st.save()
	return &aiplatformpb.UpsertDatapointsResponse{}, nil
}

// RemoveDatapoints removes datapoints of a STREAM_UPDATE index by ID; an
// ID the index does not hold is ignored.
func (is *indexService) RemoveDatapoints(ctx context.Context, req *aiplatformpb.RemoveDatapointsRequest) (*aiplatformpb.RemoveDatapointsResponse, error) {
	st := is.s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.index(req.GetIndex())
	if err != nil {
		return nil, grpcError(err)
	}
	if err := is.s.vsUnlock(ctx, v); err != nil {
		return nil, grpcError(err)
	}
	if v.ix.GetIndexUpdateMethod() != aiplatformpb.Index_STREAM_UPDATE {
		return nil, grpcError(apierror.FailedPrecondition("Index `%s` is not a STREAM_UPDATE index: RemoveDatapoints updates only an index "+
			"created with index_update_method STREAM_UPDATE; remove a BATCH_UPDATE index's datapoints with UpdateIndex (a delete directory)", req.GetIndex()))
	}
	for _, id := range req.GetDatapointIds() {
		delete(v.points, id)
	}
	v.ix.UpdateTime = timestamppb.Now()
	st.syncDeployed(v.ix.GetName())
	st.save()
	return &aiplatformpb.RemoveDatapointsResponse{}, nil
}

// ---- IndexEndpointService

func vsDomain(project, location string) string {
	return fmt.Sprintf("%d.%s-%d.vdb.vertexai.goog", 1_000_000_000+rand.Int64N(9_000_000_000), location, resource.ProjectNumber(project))
}

func (es *indexEndpointService) CreateIndexEndpoint(ctx context.Context, req *aiplatformpb.CreateIndexEndpointRequest) (*longrunningpb.Operation, error) {
	project, location, err := vsParent(req.GetParent())
	if err != nil {
		return nil, grpcError(err)
	}
	in := req.GetIndexEndpoint()
	if in == nil {
		return nil, grpcError(apierror.InvalidArgument("index_endpoint is required"))
	}
	if err := checkDisplayName("index_endpoint.display_name", in.GetDisplayName()); err != nil {
		return nil, grpcError(err)
	}
	if err := checkLabels(in.GetLabels()); err != nil {
		return nil, grpcError(err)
	}
	st := es.s.vectors()
	st.mu.Lock()
	err = st.checkNetworking(project, in)
	st.mu.Unlock()
	if err != nil {
		return nil, grpcError(err)
	}
	now := time.Now()
	e := proto.Clone(in).(*aiplatformpb.IndexEndpoint)
	e.Name = req.GetParent() + "/indexEndpoints/" + numericID()
	e.CreateTime, e.UpdateTime, e.Etag = timestamppb.New(now), timestamppb.New(now), newEtag()
	e.DeployedIndexes = nil
	e.PublicEndpointDomainName = ""
	if e.GetPublicEndpointEnabled() {
		e.PublicEndpointDomainName = vsDomain(project, location)
	}
	e.SatisfiesPzs, e.SatisfiesPzi = false, false
	var probe *cmek.Sealed
	if key := vsKeyOf(in.GetEncryptionSpec()); key != "" {
		p, err := es.s.vsCheckKey(ctx, "index_endpoint.encryption_spec.kms_key_name", e.GetName(), project, location, key)
		if err != nil {
			return nil, grpcError(err)
		}
		probe = &p
	}
	st.mu.Lock()
	st.endpoints[e.GetName()] = e
	if probe != nil {
		st.probes[e.GetName()] = *probe
	}
	st.save()
	out := proto.Clone(e).(*aiplatformpb.IndexEndpoint)
	st.mu.Unlock()
	return es.s.finished(e.GetName(), &aiplatformpb.CreateIndexEndpointOperationMetadata{GenericMetadata: generic()}, out, nil)
}

func (es *indexEndpointService) GetIndexEndpoint(_ context.Context, req *aiplatformpb.GetIndexEndpointRequest) (*aiplatformpb.IndexEndpoint, error) {
	st := es.s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, _, _, err := parseChild("name", "indexEndpoints", req.GetName()); err != nil {
		return nil, grpcError(err)
	}
	e, err := st.endpoint(req.GetName())
	if err != nil {
		return nil, grpcError(err)
	}
	return st.endpointView(e), nil
}

func (es *indexEndpointService) ListIndexEndpoints(_ context.Context, req *aiplatformpb.ListIndexEndpointsRequest) (*aiplatformpb.ListIndexEndpointsResponse, error) {
	if _, _, err := vsParent(req.GetParent()); err != nil {
		return nil, grpcError(err)
	}
	st := es.s.vectors()
	st.mu.Lock()
	var all []*aiplatformpb.IndexEndpoint
	for _, n := range sortedNames(st.endpoints) {
		if strings.HasPrefix(n, req.GetParent()+"/indexEndpoints/") {
			all = append(all, st.endpointView(st.endpoints[n]))
		}
	}
	st.mu.Unlock()
	all, err := aipfilter.Apply(req.GetFilter(), all, vsIndexFilter...)
	if err != nil {
		return nil, grpcError(err)
	}
	items, next, err := aipfilter.Page("indexEndpoints:"+req.GetParent()+"|"+req.GetFilter(), all, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, grpcError(err)
	}
	return &aiplatformpb.ListIndexEndpointsResponse{IndexEndpoints: items, NextPageToken: next}, nil
}

func (es *indexEndpointService) UpdateIndexEndpoint(_ context.Context, req *aiplatformpb.UpdateIndexEndpointRequest) (*aiplatformpb.IndexEndpoint, error) {
	in := req.GetIndexEndpoint()
	st := es.s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	e, err := st.endpoint(in.GetName())
	if err != nil {
		return nil, grpcError(err)
	}
	if len(req.GetUpdateMask().GetPaths()) == 0 {
		return nil, grpcError(apierror.InvalidArgument("update_mask is required"))
	}
	next := proto.Clone(e).(*aiplatformpb.IndexEndpoint)
	for _, p := range req.GetUpdateMask().GetPaths() {
		switch p {
		case "display_name", "displayName":
			if err := checkDisplayName("index_endpoint.display_name", in.GetDisplayName()); err != nil {
				return nil, grpcError(err)
			}
			next.DisplayName = in.GetDisplayName()
		case "description":
			next.Description = in.GetDescription()
		case "labels":
			if err := checkLabels(in.GetLabels()); err != nil {
				return nil, grpcError(err)
			}
			next.Labels = in.GetLabels()
		default:
			return nil, grpcError(apierror.InvalidArgument("update_mask path %q is not updatable: an index endpoint updates display_name, description and labels", p))
		}
	}
	next.UpdateTime, next.Etag = timestamppb.Now(), newEtag()
	st.endpoints[e.GetName()] = next
	st.save()
	st.publishLocked()
	return st.endpointView(next), nil
}

func (es *indexEndpointService) DeleteIndexEndpoint(_ context.Context, req *aiplatformpb.DeleteIndexEndpointRequest) (*longrunningpb.Operation, error) {
	st := es.s.vectors()
	st.mu.Lock()
	e, err := st.endpoint(req.GetName())
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	if len(e.GetDeployedIndexes()) > 0 {
		st.mu.Unlock()
		return nil, grpcError(apierror.FailedPrecondition("The IndexEndpoint `%s` has DeployedIndex `%s`; undeploy every index before deleting the IndexEndpoint.",
			req.GetName(), e.GetDeployedIndexes()[0].GetId()))
	}
	delete(st.endpoints, req.GetName())
	delete(st.probes, req.GetName())
	st.save()
	st.syncPlanesLocked()
	st.mu.Unlock()
	return es.s.finished(req.GetName(), &aiplatformpb.DeleteOperationMetadata{GenericMetadata: generic()}, &emptypb.Empty{}, nil)
}

// checkResources validates a deployed index's automatic or dedicated
// resources and fills automatic_resources' defaults: 2 replicas at least,
// as many at most, when neither is set.
func checkResources(d *aiplatformpb.DeployedIndex) error {
	if d.GetDedicatedResources() != nil && d.GetAutomaticResources() != nil {
		return apierror.InvalidArgument("deployed_index sets both automatic_resources and dedicated_resources; it takes one")
	}
	if dr := d.GetDedicatedResources(); dr != nil {
		if dr.GetMachineSpec().GetMachineType() == "" {
			return apierror.InvalidArgument("deployed_index.dedicated_resources.machine_spec.machine_type is required")
		}
		if dr.GetMinReplicaCount() < 1 {
			return apierror.InvalidArgument("deployed_index.dedicated_resources.min_replica_count must be at least 1")
		}
		if dr.GetMaxReplicaCount() != 0 && dr.GetMaxReplicaCount() < dr.GetMinReplicaCount() {
			return apierror.InvalidArgument("deployed_index.dedicated_resources.max_replica_count must be at least min_replica_count")
		}
		return nil
	}
	ar := d.GetAutomaticResources()
	if ar == nil {
		ar = &aiplatformpb.AutomaticResources{}
		d.AutomaticResources = ar
	}
	if ar.GetMinReplicaCount() < 0 || ar.GetMaxReplicaCount() < 0 {
		return apierror.InvalidArgument("deployed_index.automatic_resources' replica counts cannot be negative")
	}
	if ar.MinReplicaCount == 0 {
		ar.MinReplicaCount = 2
	}
	if ar.MaxReplicaCount == 0 {
		ar.MaxReplicaCount = ar.MinReplicaCount
	}
	if ar.MaxReplicaCount < ar.MinReplicaCount {
		return apierror.InvalidArgument("deployed_index.automatic_resources.max_replica_count must be at least min_replica_count")
	}
	return nil
}

// DeployIndex deploys an index to the endpoint as a DeployedIndex, which
// FindNeighbors and ReadIndexDatapoints then query. The operation completes
// once the deployed index is serving.
func (es *indexEndpointService) DeployIndex(ctx context.Context, req *aiplatformpb.DeployIndexRequest) (*longrunningpb.Operation, error) {
	d := proto.Clone(req.GetDeployedIndex()).(*aiplatformpb.DeployedIndex)
	if req.GetDeployedIndex() == nil {
		return nil, grpcError(apierror.InvalidArgument("deployed_index is required"))
	}
	id := d.GetId()
	if id == "" {
		return nil, grpcError(apierror.InvalidArgument("deployed_index.id is required"))
	}
	if len(id) > vsMaxDeployedIDLen || !vsDeployedIDRE.MatchString(id) {
		return nil, grpcError(apierror.InvalidArgument("deployed_index.id %q is invalid: it must start with a letter and contain only letters, numbers "+
			"and underscores, at most %d characters", id, vsMaxDeployedIDLen))
	}
	if err := checkResources(d); err != nil {
		return nil, grpcError(err)
	}
	// deployment_group is "default" when unset ("If not set, we will use
	// the 'default' deployment group", DeployedIndex's reference); Terraform
	// sends that default. Another group, or reserved IP ranges, apply to an
	// endpoint on a VPC network.
	if d.GetDeploymentGroup() == "" {
		d.DeploymentGroup = "default"
	}
	st := es.s.vectors()
	st.mu.Lock()
	e, err := st.endpoint(req.GetIndexEndpoint())
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	ep, el, _, _ := parseChild("index_endpoint", "indexEndpoints", req.GetIndexEndpoint())
	ip, il, _, err := parseChild("deployed_index.index", "indexes", d.GetIndex())
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	if il != el {
		st.mu.Unlock()
		return nil, grpcError(apierror.InvalidArgument("the Index %s is in %s and the IndexEndpoint in %s; an index deploys to an endpoint in its own region",
			d.GetIndex(), il, el))
	}
	_ = ip
	v, err := st.index(d.GetIndex())
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	// The deployment names the index as it is kept (by project ID).
	d.Index = v.ix.GetName()
	// A deployed index's ID is unique within the project.
	for _, n := range sortedNames(st.endpoints) {
		if !strings.HasPrefix(n, "projects/"+ep+"/") {
			continue
		}
		for _, x := range st.endpoints[n].GetDeployedIndexes() {
			if x.GetId() == id {
				st.mu.Unlock()
				return nil, grpcError(apierror.AlreadyExists("DeployedIndex with id `%s` already exists in IndexEndpoint `%s`; a deployed index ID is "+
					"unique within the project.", id, n))
			}
		}
	}
	if len(e.GetDeployedIndexes()) >= vsMaxDeployed {
		st.mu.Unlock()
		return nil, grpcError(apierror.FailedPrecondition("IndexEndpoint `%s` has %d deployed indexes: a maximum of %d indexes can be deployed on a single endpoint",
			req.GetIndexEndpoint(), len(e.GetDeployedIndexes()), vsMaxDeployed))
	}
	if v.busy != "" && len(v.points) == 0 {
		st.mu.Unlock()
		return nil, grpcError(apierror.FailedPrecondition("Index %s is still being built by operation %s", d.GetIndex(), v.busy))
	}
	if err := vsSameKey(v.ix, e); err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	// Serving the index reads its datapoints: its key, and the
	// endpoint's, must be usable.
	if err := es.s.vsUnlock(ctx, v); err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	if err := es.s.vsUnlockEndpoint(ctx, st, e.GetName()); err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	if err := st.checkDeployNetworking(e, d); err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	now := timestamppb.Now()
	d.CreateTime, d.IndexSyncTime = now, now
	if d.GetDisplayName() == "" {
		d.DisplayName = id
	}
	e.DeployedIndexes = append(e.DeployedIndexes, d)
	e.UpdateTime = now
	st.save()
	st.syncPlanesLocked()
	call, automated := st.automationOfLocked(e.GetName(), d)
	st.mu.Unlock()
	if automated {
		es.s.automate(call)
	}
	st.mu.Lock()
	view := proto.Clone(d).(*aiplatformpb.DeployedIndex)
	if vsIsPSC(e) {
		st.fillAutomation(view)
	}
	out := view
	st.mu.Unlock()
	return es.s.finished(req.GetIndexEndpoint(), &aiplatformpb.DeployIndexOperationMetadata{GenericMetadata: generic(), DeployedIndexId: id},
		&aiplatformpb.DeployIndexResponse{DeployedIndex: out}, nil)
}

func (es *indexEndpointService) UndeployIndex(_ context.Context, req *aiplatformpb.UndeployIndexRequest) (*longrunningpb.Operation, error) {
	st := es.s.vectors()
	st.mu.Lock()
	e, err := st.endpoint(req.GetIndexEndpoint())
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	if req.GetDeployedIndexId() == "" {
		st.mu.Unlock()
		return nil, grpcError(apierror.InvalidArgument("deployed_index_id is required"))
	}
	kept := e.DeployedIndexes[:0:0]
	var gone *aiplatformpb.DeployedIndex
	for _, d := range e.GetDeployedIndexes() {
		if d.GetId() == req.GetDeployedIndexId() {
			gone = d
			continue
		}
		kept = append(kept, d)
	}
	if gone == nil {
		st.mu.Unlock()
		return nil, grpcError(apierror.NotFound("DeployedIndex `%s` is not found in IndexEndpoint `%s`.", req.GetDeployedIndexId(), req.GetIndexEndpoint()))
	}
	call, automated := st.automationOfLocked(e.GetName(), gone)
	e.DeployedIndexes, e.UpdateTime = kept, timestamppb.Now()
	st.save()
	st.syncPlanesLocked()
	st.mu.Unlock()
	if automated {
		// Its automated endpoints go with it.
		call.consumers = nil
		es.s.automate(call)
	}
	return es.s.finished(req.GetIndexEndpoint(), &aiplatformpb.UndeployIndexOperationMetadata{GenericMetadata: generic()},
		&aiplatformpb.UndeployIndexResponse{}, nil)
}

// MutateDeployedIndex changes a deployed index's resources and logging:
// automatic_resources, dedicated_resources and enable_access_logging.
func (es *indexEndpointService) MutateDeployedIndex(_ context.Context, req *aiplatformpb.MutateDeployedIndexRequest) (*longrunningpb.Operation, error) {
	in := req.GetDeployedIndex()
	if in.GetId() == "" {
		return nil, grpcError(apierror.InvalidArgument("deployed_index.id is required"))
	}
	st := es.s.vectors()
	st.mu.Lock()
	e, err := st.endpoint(req.GetIndexEndpoint())
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	var d *aiplatformpb.DeployedIndex
	for _, x := range e.GetDeployedIndexes() {
		if x.GetId() == in.GetId() {
			d = x
		}
	}
	if d == nil {
		st.mu.Unlock()
		return nil, grpcError(apierror.NotFound("DeployedIndex `%s` is not found in IndexEndpoint `%s`.", in.GetId(), req.GetIndexEndpoint()))
	}
	if in.GetIndex() != "" && in.GetIndex() != d.GetIndex() {
		st.mu.Unlock()
		return nil, grpcError(apierror.InvalidArgument("deployed_index.index cannot be changed; deploy the other index under a new id"))
	}
	next := proto.Clone(d).(*aiplatformpb.DeployedIndex)
	next.AutomaticResources, next.DedicatedResources = in.GetAutomaticResources(), in.GetDedicatedResources()
	if in.GetAutomaticResources() == nil && in.GetDedicatedResources() == nil {
		next.AutomaticResources, next.DedicatedResources = d.GetAutomaticResources(), d.GetDedicatedResources()
	}
	next.EnableAccessLogging = in.GetEnableAccessLogging()
	if err := checkResources(next); err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	proto.Reset(d)
	proto.Merge(d, next)
	e.UpdateTime = timestamppb.Now()
	st.save()
	out := proto.Clone(d).(*aiplatformpb.DeployedIndex)
	st.mu.Unlock()
	return es.s.finished(req.GetIndexEndpoint(), &aiplatformpb.MutateDeployedIndexOperationMetadata{GenericMetadata: generic(), DeployedIndexId: in.GetId()},
		&aiplatformpb.MutateDeployedIndexResponse{DeployedIndex: out}, nil)
}

// ---- MatchService

// publicDeployed is deployed for a query at the regional API: of a public
// endpoint, its keys usable. The caller holds st.mu.
func (s *Server) publicDeployed(ctx context.Context, st *vsStore, endpoint, id string) (*vsIndex, error) {
	e, err := st.endpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if err := checkPublicQuery(e); err != nil {
		return nil, err
	}
	return s.openDeployed(ctx, st, endpoint, id)
}

// openDeployed is deployed with the endpoint's and the index's keys
// checked, and the index's datapoints opened. The caller holds st.mu.
func (s *Server) openDeployed(ctx context.Context, st *vsStore, endpoint, id string) (*vsIndex, error) {
	v, err := st.deployed(endpoint, id)
	if err != nil {
		return nil, err
	}
	if err := s.vsUnlockEndpoint(ctx, st, endpoint); err != nil {
		return nil, err
	}
	if err := s.vsUnlock(ctx, v); err != nil {
		return nil, err
	}
	return v, nil
}

// deployed returns the index deployed as id on the endpoint; the caller
// holds st.mu.
func (st *vsStore) deployed(endpoint, id string) (*vsIndex, error) {
	e, err := st.endpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, apierror.InvalidArgument("deployed_index_id is required")
	}
	for _, d := range e.GetDeployedIndexes() {
		if d.GetId() == id {
			v, ok := st.indexes[d.GetIndex()]
			if !ok {
				return nil, apierror.NotFound("the Index %s of DeployedIndex `%s` is not found", d.GetIndex(), id)
			}
			return v, nil
		}
	}
	return nil, apierror.NotFound("DeployedIndex `%s` is not found in IndexEndpoint `%s`.", id, endpoint)
}

func (ms *matchService) FindNeighbors(ctx context.Context, req *aiplatformpb.FindNeighborsRequest) (*aiplatformpb.FindNeighborsResponse, error) {
	st := ms.s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := ms.s.publicDeployed(ctx, st, req.GetIndexEndpoint(), req.GetDeployedIndexId())
	if err != nil {
		return nil, grpcError(err)
	}
	points := make([]*vsPoint, 0, len(v.points))
	for _, id := range sortedNames(v.points) {
		points = append(points, v.points[id])
	}
	out := &aiplatformpb.FindNeighborsResponse{}
	for i, q := range req.GetQueries() {
		f := fmt.Sprintf("queries[%d]", i)
		vq, err := v.resolve(f, q)
		if err != nil {
			return nil, grpcError(err)
		}
		out.NearestNeighbors = append(out.NearestNeighbors, &aiplatformpb.FindNeighborsResponse_NearestNeighbors{
			Id: q.GetDatapoint().GetDatapointId(), Neighbors: v.space.search(points, vq, req.GetReturnFullDatapoint())})
	}
	return out, nil
}

// resolve checks one query and prepares its vectors. A query with no
// vector and a datapoint_id the index holds is a query by that
// datapoint's vectors.
func (v *vsIndex) resolve(f string, q *aiplatformpb.FindNeighborsRequest_Query) (vsQuery, error) {
	dp := q.GetDatapoint()
	if dp == nil {
		return vsQuery{}, apierror.InvalidArgument("%s.datapoint is required", f)
	}
	if n := q.GetNeighborCount(); n < 0 || n > vsMaxNeighbors {
		return vsQuery{}, apierror.InvalidArgument("%s.neighbor_count must be in [0, %d], got %d", f, vsMaxNeighbors, n)
	}
	if q.GetPerCrowdingAttributeNeighborCount() < 0 {
		return vsQuery{}, apierror.InvalidArgument("%s.per_crowding_attribute_neighbor_count cannot be negative", f)
	}
	if fr := q.GetFractionLeafNodesToSearchOverride(); fr < 0 || fr > 1 {
		return vsQuery{}, apierror.InvalidArgument("%s.fraction_leaf_nodes_to_search_override must be in [0, 1], got %v", f, fr)
	}
	if r := q.GetRrf(); r != nil && (r.GetAlpha() < 0 || r.GetAlpha() > 1) {
		return vsQuery{}, apierror.InvalidArgument("%s.rrf.alpha must be in [0, 1], got %v", f, r.GetAlpha())
	}
	if err := checkSparse(f+".datapoint", dp.GetSparseEmbedding()); err != nil {
		return vsQuery{}, err
	}
	vec, se := dp.GetFeatureVector(), dp.GetSparseEmbedding()
	if len(vec) == 0 && len(se.GetDimensions()) == 0 {
		stored, ok := v.points[dp.GetDatapointId()]
		if dp.GetDatapointId() == "" || !ok {
			return vsQuery{}, apierror.InvalidArgument("%s.datapoint has no feature_vector or sparse_embedding, and no datapoint_id of a datapoint in the index", f)
		}
		vec, se = stored.dp.GetFeatureVector(), stored.dp.GetSparseEmbedding()
	}
	if len(vec) > 0 && len(vec) != v.space.dims {
		return vsQuery{}, apierror.InvalidArgument("%s.datapoint.feature_vector has %d dimensions; the index has %d", f, len(vec), v.space.dims)
	}
	vq := vsQuery{q: q, dense: v.space.prepare(vec), filter: vsFilter{tokens: dp.GetRestricts(), numeric: dp.GetNumericRestricts()}}
	if len(se.GetDimensions()) > 0 {
		vq.sparse = newVSPoint(v.space, &aiplatformpb.IndexDatapoint{SparseEmbedding: se}).sparse
	}
	return vq, nil
}

func (ms *matchService) ReadIndexDatapoints(ctx context.Context, req *aiplatformpb.ReadIndexDatapointsRequest) (*aiplatformpb.ReadIndexDatapointsResponse, error) {
	if n := len(req.GetIds()); n > vsMaxReadIDs {
		return nil, grpcError(apierror.InvalidArgument("ids has %d entries; a maximum of %d datapoints can be retrieved in a batch", n, vsMaxReadIDs))
	}
	st := ms.s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := ms.s.publicDeployed(ctx, st, req.GetIndexEndpoint(), req.GetDeployedIndexId())
	if err != nil {
		return nil, grpcError(err)
	}
	out := &aiplatformpb.ReadIndexDatapointsResponse{}
	for _, id := range req.GetIds() {
		if p, ok := v.points[id]; ok {
			out.Datapoints = append(out.Datapoints, proto.Clone(p.dp).(*aiplatformpb.IndexDatapoint))
		}
	}
	return out, nil
}
