package vertexai

// The MatchService a private deployed index serves at its address, port
// 10000 (#2364): google.cloud.aiplatform.container.v1's Match, BatchMatch
// and BatchGetEmbeddings, as match_service.proto (which the Python SDK
// ships and its MatchingEngineIndexEndpoint.match, find_neighbors and
// read_index_datapoints call on a private endpoint) defines them, and
// https://docs.cloud.google.com/vertex-ai/docs/vector-search/query-index-vpc
// (re-read 2026-12-01) calls them. Each private endpoint's listener serves
// its own deployed indexes, named by deployed_index_id. A query is the v1
// FindNeighbors query it maps to, searched and filtered the same way
// (vectorsearchengine.go):
//
//   - float_val is the dense vector, sparse_embedding the sparse one, rrf
//     their fusion; embedding_id queries by a stored datapoint's vectors;
//   - num_neighbors, per_crowding_attribute_num_neighbors,
//     approx_num_neighbors and fraction_leaf_nodes_to_search_override are
//     the query's; leaf_nodes_to_search_percent_override is checked in
//     [0, 100] and, as the search is exact, changes nothing;
//   - restricts and numeric_restricts are the datapoint restricts';
//   - a neighbour carries id, distance, sparse_distance and
//     crowding_attribute (a crowding tag that is not an integer is 0), and
//     with embedding_enabled the response carries each neighbour's
//     embedding in its order.
//
// BatchMatch answers each index's requests with a status of its own, so
// one failing index does not fail the others'; BatchGetEmbeddings answers
// the IDs the index holds, at most 1000. The listener is plaintext and
// takes no credentials, as Google's private endpoint without
// deployed_index_auth_config. UNVERIFIED (re-read 2026-12-01, the same page
// and the proto's comments, which quote no error): the codes and texts of
// the refusals.

import (
	"context"
	"fmt"
	"strconv"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai/matchcontainerpb"
)

type containerMatch struct {
	matchcontainerpb.UnimplementedMatchServiceServer
	s        *Server
	endpoint string
}

func (c *containerMatch) Match(ctx context.Context, req *matchcontainerpb.MatchRequest) (*matchcontainerpb.MatchResponse, error) {
	ctx, cancel := queryContext(ctx)
	defer cancel()
	st := c.s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	out, err := c.matchLocked(ctx, st, req.GetDeployedIndexId(), req)
	if err != nil {
		return nil, grpcError(err)
	}
	return out, nil
}

func (c *containerMatch) BatchMatch(ctx context.Context, req *matchcontainerpb.BatchMatchRequest) (*matchcontainerpb.BatchMatchResponse, error) {
	ctx, cancel := queryContext(ctx)
	defer cancel()
	st := c.s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	out := &matchcontainerpb.BatchMatchResponse{}
	for _, per := range req.GetRequests() {
		r := &matchcontainerpb.BatchMatchResponse_BatchMatchResponsePerIndex{DeployedIndexId: per.GetDeployedIndexId()}
		for i, q := range per.GetRequests() {
			if q.GetDeployedIndexId() != "" && q.GetDeployedIndexId() != per.GetDeployedIndexId() {
				r.Responses, r.Status = nil, statusOf(apierror.InvalidArgument("requests[%d].deployed_index_id %q is not the batch's %q",
					i, q.GetDeployedIndexId(), per.GetDeployedIndexId()))
				break
			}
			m, err := c.matchLocked(ctx, st, per.GetDeployedIndexId(), q)
			if err != nil {
				r.Responses, r.Status = nil, statusOf(err)
				break
			}
			r.Responses = append(r.Responses, m)
		}
		if r.Status == nil {
			r.Status = &rpcstatus.Status{}
		}
		out.Responses = append(out.Responses, r)
	}
	return out, nil
}

func (c *containerMatch) BatchGetEmbeddings(ctx context.Context, req *matchcontainerpb.BatchGetEmbeddingsRequest) (*matchcontainerpb.BatchGetEmbeddingsResponse, error) {
	if n := len(req.GetId()); n > vsMaxReadIDs {
		return nil, grpcError(apierror.InvalidArgument("id has %d entries; a maximum of %d embeddings can be retrieved in a batch", n, vsMaxReadIDs))
	}
	ctx, cancel := queryContext(ctx)
	defer cancel()
	st := c.s.vectors()
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := c.s.openDeployed(ctx, st, c.endpoint, req.GetDeployedIndexId())
	if err != nil {
		return nil, grpcError(err)
	}
	out := &matchcontainerpb.BatchGetEmbeddingsResponse{}
	for _, id := range req.GetId() {
		if p, ok := v.points[id]; ok {
			out.Embeddings = append(out.Embeddings, embeddingOf(p.dp))
		}
	}
	return out, nil
}

// matchLocked answers one Match of the index deployed as id; the caller
// holds st.mu.
func (c *containerMatch) matchLocked(ctx context.Context, st *vsStore, id string, req *matchcontainerpb.MatchRequest) (*matchcontainerpb.MatchResponse, error) {
	v, err := c.s.openDeployed(ctx, st, c.endpoint, id)
	if err != nil {
		return nil, err
	}
	if p := req.GetLeafNodesToSearchPercentOverride(); p < 0 || p > 100 {
		return nil, apierror.InvalidArgument("leaf_nodes_to_search_percent_override must be in [0, 100], got %d", p)
	}
	if req.GetNumNeighbors() < 0 || req.GetApproxNumNeighbors() < 0 {
		return nil, apierror.InvalidArgument("num_neighbors and approx_num_neighbors cannot be negative")
	}
	dp := &aiplatformpb.IndexDatapoint{DatapointId: req.GetEmbeddingId(), FeatureVector: req.GetFloatVal()}
	if se := req.GetSparseEmbedding(); se != nil {
		if len(se.GetFloatVal()) != len(se.GetDimension()) {
			return nil, apierror.InvalidArgument("sparse_embedding has %d float_val and %d dimension: they must be as many", len(se.GetFloatVal()), len(se.GetDimension()))
		}
		dp.SparseEmbedding = &aiplatformpb.IndexDatapoint_SparseEmbedding{Values: se.GetFloatVal(), Dimensions: se.GetDimension()}
	}
	for _, r := range req.GetRestricts() {
		dp.Restricts = append(dp.Restricts, &aiplatformpb.IndexDatapoint_Restriction{Namespace: r.GetName(), AllowList: r.GetAllowTokens(), DenyList: r.GetDenyTokens()})
	}
	for _, r := range req.GetNumericRestricts() {
		nr := &aiplatformpb.IndexDatapoint_NumericRestriction{Namespace: r.GetName(), Op: aiplatformpb.IndexDatapoint_NumericRestriction_Operator(r.GetOp())}
		switch x := r.GetValue().(type) {
		case *matchcontainerpb.NumericNamespace_ValueInt:
			nr.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueInt{ValueInt: x.ValueInt}
		case *matchcontainerpb.NumericNamespace_ValueFloat:
			nr.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueFloat{ValueFloat: x.ValueFloat}
		case *matchcontainerpb.NumericNamespace_ValueDouble:
			nr.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueDouble{ValueDouble: x.ValueDouble}
		}
		dp.NumericRestricts = append(dp.NumericRestricts, nr)
	}
	q := &aiplatformpb.FindNeighborsRequest_Query{Datapoint: dp, NeighborCount: req.GetNumNeighbors(),
		PerCrowdingAttributeNeighborCount: req.GetPerCrowdingAttributeNumNeighbors(), ApproximateNeighborCount: req.GetApproxNumNeighbors(),
		FractionLeafNodesToSearchOverride: req.GetFractionLeafNodesToSearchOverride()}
	if r := req.GetRrf(); r != nil {
		q.Ranking = &aiplatformpb.FindNeighborsRequest_Query_Rrf{Rrf: &aiplatformpb.FindNeighborsRequest_Query_RRF{Alpha: r.GetAlpha()}}
	}
	vq, err := v.resolve("query", q)
	if err != nil {
		return nil, err
	}
	points := make([]*vsPoint, 0, len(v.points))
	for _, pid := range sortedNames(v.points) {
		points = append(points, v.points[pid])
	}
	out := &matchcontainerpb.MatchResponse{}
	for _, n := range v.space.search(points, vq, true) {
		nb := &matchcontainerpb.MatchResponse_Neighbor{Id: n.GetDatapoint().GetDatapointId(), Distance: n.GetDistance(),
			SparseDistance: n.GetSparseDistance(), CrowdingAttribute: crowdingOf(n.GetDatapoint())}
		out.Neighbor = append(out.Neighbor, nb)
		if req.GetEmbeddingEnabled() {
			if p, ok := v.points[nb.GetId()]; ok {
				out.Embeddings = append(out.Embeddings, embeddingOf(p.dp))
			}
		}
	}
	return out, nil
}

// crowdingOf is a datapoint's crowding attribute as the container API's
// int64, 0 when it is not an integer.
func crowdingOf(dp *aiplatformpb.IndexDatapoint) int64 {
	n, err := strconv.ParseInt(dp.GetCrowdingTag().GetCrowdingAttribute(), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// embeddingOf is a datapoint as the container API's Embedding.
func embeddingOf(dp *aiplatformpb.IndexDatapoint) *matchcontainerpb.Embedding {
	e := &matchcontainerpb.Embedding{Id: dp.GetDatapointId(), FloatVal: dp.GetFeatureVector(), CrowdingAttribute: crowdingOf(dp),
		EmbeddingMetadata: dp.GetEmbeddingMetadata()}
	if se := dp.GetSparseEmbedding(); se != nil && len(se.GetDimensions()) > 0 {
		e.SparseEmbedding = &matchcontainerpb.SparseEmbedding{FloatVal: se.GetValues(), Dimension: se.GetDimensions()}
	}
	for _, r := range dp.GetRestricts() {
		e.Restricts = append(e.Restricts, &matchcontainerpb.Namespace{Name: r.GetNamespace(), AllowTokens: r.GetAllowList(), DenyTokens: r.GetDenyList()})
	}
	for _, r := range dp.GetNumericRestricts() {
		nn := &matchcontainerpb.NumericNamespace{Name: r.GetNamespace(), Op: matchcontainerpb.NumericNamespace_Operator(r.GetOp())}
		switch x := r.GetValue().(type) {
		case *aiplatformpb.IndexDatapoint_NumericRestriction_ValueInt:
			nn.Value = &matchcontainerpb.NumericNamespace_ValueInt{ValueInt: x.ValueInt}
		case *aiplatformpb.IndexDatapoint_NumericRestriction_ValueFloat:
			nn.Value = &matchcontainerpb.NumericNamespace_ValueFloat{ValueFloat: x.ValueFloat}
		case *aiplatformpb.IndexDatapoint_NumericRestriction_ValueDouble:
			nn.Value = &matchcontainerpb.NumericNamespace_ValueDouble{ValueDouble: x.ValueDouble}
		}
		e.NumericRestricts = append(e.NumericRestricts, nn)
	}
	return e
}

// statusOf is err as a google.rpc.Status.
func statusOf(err error) *rpcstatus.Status {
	st, _ := status.FromError(grpcError(err))
	if st == nil {
		return &rpcstatus.Status{Code: 2, Message: fmt.Sprint(err)}
	}
	return st.Proto()
}
