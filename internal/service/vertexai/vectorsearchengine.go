package vertexai

// Agent Platform Vector Search's nearest-neighbour search (#2360): the
// MatchService FindNeighbors answer over an index's datapoints, the
// restricts that filter them and crowding. vectorsearch.go keeps the
// indexes and serves the APIs.
//
// The search is exact: every datapoint that passes the query's filters is
// scored, for a tree-AH index as for a brute-force one. Google's tree-AH
// search is approximate, so its answers can miss a true neighbour an exact
// search finds; an exact answer is what its approximate one is measured
// against (Vector Search's recall), and a test written against Google's
// can only be stricter than this. No ANN library is used.

import (
	"math"
	"sort"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// The distance measures and feature norm types, as the index metadata
// schema names them.
const (
	vsDotProduct = "DOT_PRODUCT_DISTANCE"
	vsCosine     = "COSINE_DISTANCE"
	vsSquaredL2  = "SQUARED_L2_DISTANCE"
	vsL1         = "L1_DISTANCE"
	vsUnitL2Norm = "UNIT_L2_NORM"
	vsNoNorm     = "NONE"
)

// vsDefaultNeighbors is a query's neighbor_count when it sets none.
const vsDefaultNeighbors = 10

// vsSpace is how an index measures its vectors.
type vsSpace struct {
	dims    int
	measure string
	unitL2  bool
}

// vsPoint is a stored datapoint and its vectors, normalized when the
// index's feature norm type is UNIT_L2_NORM.
type vsPoint struct {
	dp     *aiplatformpb.IndexDatapoint
	dense  []float64
	sparse map[int64]float64
}

func newVSPoint(sp vsSpace, dp *aiplatformpb.IndexDatapoint) *vsPoint {
	p := &vsPoint{dp: dp, dense: sp.prepare(dp.GetFeatureVector())}
	if se := dp.GetSparseEmbedding(); se != nil && len(se.GetDimensions()) > 0 {
		p.sparse = make(map[int64]float64, len(se.GetDimensions()))
		for i, d := range se.GetDimensions() {
			p.sparse[d] += float64(se.GetValues()[i])
		}
	}
	return p
}

// prepare converts v, normalizing it to unit length when the space asks
// (or measures cosine, which is the dot product of unit vectors).
func (sp vsSpace) prepare(v []float32) []float64 {
	if len(v) == 0 {
		return nil
	}
	out := make([]float64, len(v))
	var n float64
	for i, x := range v {
		out[i] = float64(x)
		n += out[i] * out[i]
	}
	if (sp.unitL2 || sp.measure == vsCosine) && n > 0 {
		n = math.Sqrt(n)
		for i := range out {
			out[i] /= n
		}
	}
	return out
}

// similar reports whether a larger distance is nearer: the dot product
// and cosine measures return the similarity, larger first; the L1 and
// squared L2 distances, smaller first.
func (sp vsSpace) similar() bool {
	return sp.measure == vsDotProduct || sp.measure == vsCosine || sp.measure == ""
}

// distance is the query's distance to p as FindNeighbors reports it.
func (sp vsSpace) distance(q, p []float64) float64 {
	var d float64
	switch sp.measure {
	case vsSquaredL2:
		for i := range q {
			x := q[i] - p[i]
			d += x * x
		}
	case vsL1:
		for i := range q {
			d += math.Abs(q[i] - p[i])
		}
	default: // the dot product, and cosine on unit vectors
		for i := range q {
			d += q[i] * p[i]
		}
	}
	return d
}

// sparseDot is the dot product of two sparse vectors, the sparse
// embeddings' only measure.
func sparseDot(q, p map[int64]float64) float64 {
	if len(p) < len(q) {
		q, p = p, q
	}
	var d float64
	for k, v := range q {
		d += v * p[k]
	}
	return d
}

// ---- restricts

// vsFilter is a query's restricts.
type vsFilter struct {
	tokens  []*aiplatformpb.IndexDatapoint_Restriction
	numeric []*aiplatformpb.IndexDatapoint_NumericRestriction
}

// passes reports whether p is a candidate for the query.
//
// Token restricts: for each namespace the query names, a datapoint is a
// candidate when one of its allow tokens in that namespace is in the
// query's allow list (an empty query allow list allows every datapoint)
// and none is in the query's deny list; namespaces combine with AND, the
// tokens of one namespace with OR. A datapoint's own deny tokens exclude
// it from a query whose allow list names one. A datapoint with no tokens
// in a namespace the query allows from is not a candidate.
//
// Numeric restricts: each of the query's names a namespace, a value and
// an operator; a datapoint is a candidate when, for each, it has a value
// in that namespace of the same type that the comparison holds for. A
// datapoint with no value in the namespace is not a candidate.
func (f vsFilter) passes(p *vsPoint) bool {
	for _, q := range f.tokens {
		var allow, deny []string
		for _, r := range p.dp.GetRestricts() {
			if r.GetNamespace() == q.GetNamespace() {
				allow = append(allow, r.GetAllowList()...)
				deny = append(deny, r.GetDenyList()...)
			}
		}
		if len(q.GetAllowList()) > 0 {
			if !anyIn(allow, q.GetAllowList()) || anyIn(deny, q.GetAllowList()) {
				return false
			}
		}
		if anyIn(allow, q.GetDenyList()) {
			return false
		}
	}
	for _, q := range f.numeric {
		ok := false
		for _, r := range p.dp.GetNumericRestricts() {
			if r.GetNamespace() == q.GetNamespace() {
				if c, same := compareNumeric(r, q); same && opHolds(q.GetOp(), c) {
					ok = true
				}
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func anyIn(have, want []string) bool {
	for _, h := range have {
		for _, w := range want {
			if h == w {
				return true
			}
		}
	}
	return false
}

// compareNumeric compares a datapoint's value with the query's: -1, 0 or
// 1, and whether the two are of one type (value_int, value_float or
// value_double), as only those compare.
func compareNumeric(dp, q *aiplatformpb.IndexDatapoint_NumericRestriction) (int, bool) {
	cmp := func(a, b float64) int {
		switch {
		case a < b:
			return -1
		case a > b:
			return 1
		}
		return 0
	}
	switch qv := q.GetValue().(type) {
	case *aiplatformpb.IndexDatapoint_NumericRestriction_ValueInt:
		v, ok := dp.GetValue().(*aiplatformpb.IndexDatapoint_NumericRestriction_ValueInt)
		if !ok {
			return 0, false
		}
		switch {
		case v.ValueInt < qv.ValueInt:
			return -1, true
		case v.ValueInt > qv.ValueInt:
			return 1, true
		}
		return 0, true
	case *aiplatformpb.IndexDatapoint_NumericRestriction_ValueFloat:
		v, ok := dp.GetValue().(*aiplatformpb.IndexDatapoint_NumericRestriction_ValueFloat)
		if !ok {
			return 0, false
		}
		return cmp(float64(v.ValueFloat), float64(qv.ValueFloat)), true
	case *aiplatformpb.IndexDatapoint_NumericRestriction_ValueDouble:
		v, ok := dp.GetValue().(*aiplatformpb.IndexDatapoint_NumericRestriction_ValueDouble)
		if !ok {
			return 0, false
		}
		return cmp(v.ValueDouble, qv.ValueDouble), true
	}
	return 0, false
}

// opHolds reports whether "datapoint's value OP query's value" holds,
// given their comparison c.
func opHolds(op aiplatformpb.IndexDatapoint_NumericRestriction_Operator, c int) bool {
	switch op {
	case aiplatformpb.IndexDatapoint_NumericRestriction_LESS:
		return c < 0
	case aiplatformpb.IndexDatapoint_NumericRestriction_LESS_EQUAL:
		return c <= 0
	case aiplatformpb.IndexDatapoint_NumericRestriction_EQUAL:
		return c == 0
	case aiplatformpb.IndexDatapoint_NumericRestriction_GREATER_EQUAL:
		return c >= 0
	case aiplatformpb.IndexDatapoint_NumericRestriction_GREATER:
		return c > 0
	case aiplatformpb.IndexDatapoint_NumericRestriction_NOT_EQUAL:
		return c != 0
	}
	return false
}

// ---- search

// vsHit is one scored candidate.
type vsHit struct {
	p               *vsPoint
	dense, sparse   float64
	hasD, hasS      bool
	score           float64 // the order: larger first
	denseR, sparseR int     // ranks, from 1, for RRF
}

// vsQuery is one FindNeighbors query, resolved: its vectors prepared, and
// its datapoint_id's when it queries by a stored datapoint.
type vsQuery struct {
	q      *aiplatformpb.FindNeighborsRequest_Query
	dense  []float64
	sparse map[int64]float64
	filter vsFilter
}

// search answers one query over points (every datapoint of the index), as
// FindNeighbors does: the candidates its restricts leave, nearest first,
// at most neighbor_count of them and at most
// per_crowding_attribute_neighbor_count with one crowding attribute.
//
// A dense query is ordered by its distance, a sparse one by its sparse
// distance (the dot product). A hybrid query (both) is ordered by
// Reciprocal Rank Fusion of its dense and sparse ranks, rrf.alpha
// weighting the dense rank: score = alpha/(60+rank_dense) +
// (1-alpha)/(60+rank_sparse). "If the alpha is 0, we only return sparse
// and if the alpha is 1, we only return dense" (match_service.proto); a
// hybrid query without rrf is answered as alpha 1, by its dense search
// (UNVERIFIED (re-read 2026-12-01): not documented; docs/vectorsearch.md). The constant 60 is
// RRF's usual k (UNVERIFIED (re-read 2026-12-01): Google documents none). A neighbour carries
// its distance to each of the query's vectors it has.
func (sp vsSpace) search(points []*vsPoint, vq vsQuery, full bool) []*aiplatformpb.FindNeighborsResponse_Neighbor {
	q := vq.q
	var hits []*vsHit
	for _, p := range points {
		if !vq.filter.passes(p) {
			continue
		}
		h := &vsHit{p: p}
		if vq.dense != nil && p.dense != nil {
			h.dense, h.hasD = sp.distance(vq.dense, p.dense), true
		}
		if vq.sparse != nil && p.sparse != nil {
			h.sparse, h.hasS = sparseDot(vq.sparse, p.sparse), true
		}
		if h.hasD || h.hasS {
			hits = append(hits, h)
		}
	}
	n := int(q.GetNeighborCount())
	if n <= 0 {
		n = vsDefaultNeighbors
	}
	tie := func(a, b *vsHit) bool { return a.p.dp.GetDatapointId() < b.p.dp.GetDatapointId() }
	switch {
	case vq.dense != nil && vq.sparse != nil:
		// Each search ranks its own candidates and keeps its nearest n,
		// then RRF fuses the two lists.
		var ds, ss []*vsHit
		for _, h := range hits {
			if h.hasD {
				ds = append(ds, h)
			}
			if h.hasS {
				ss = append(ss, h)
			}
		}
		sort.SliceStable(ds, func(i, j int) bool {
			if ds[i].dense != ds[j].dense {
				return sp.nearer(ds[i].dense, ds[j].dense)
			}
			return tie(ds[i], ds[j])
		})
		sort.SliceStable(ss, func(i, j int) bool {
			if ss[i].sparse != ss[j].sparse {
				return ss[i].sparse > ss[j].sparse
			}
			return tie(ss[i], ss[j])
		})
		ds, ss = crowd(ds, q, n), crowd(ss, q, n)
		alpha := 1.0
		if r := q.GetRrf(); r != nil {
			alpha = float64(r.GetAlpha())
		}
		if alpha == 1 {
			ss = nil
		}
		if alpha == 0 {
			ds = nil
		}
		fused := map[*vsHit]bool{}
		for i, h := range ds {
			h.denseR, fused[h] = i+1, true
		}
		for i, h := range ss {
			h.sparseR, fused[h] = i+1, true
		}
		hits = hits[:0]
		for h := range fused {
			if h.denseR > 0 {
				h.score += alpha / float64(60+h.denseR)
			}
			if h.sparseR > 0 {
				h.score += (1 - alpha) / float64(60+h.sparseR)
			}
			hits = append(hits, h)
		}
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].score != hits[j].score {
				return hits[i].score > hits[j].score
			}
			return tie(hits[i], hits[j])
		})
	case vq.sparse != nil:
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].sparse != hits[j].sparse {
				return hits[i].sparse > hits[j].sparse
			}
			return tie(hits[i], hits[j])
		})
	default:
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].dense != hits[j].dense {
				return sp.nearer(hits[i].dense, hits[j].dense)
			}
			return tie(hits[i], hits[j])
		})
	}
	hits = crowd(hits, q, n)
	out := make([]*aiplatformpb.FindNeighborsResponse_Neighbor, 0, len(hits))
	for _, h := range hits {
		nb := &aiplatformpb.FindNeighborsResponse_Neighbor{Datapoint: neighborDatapoint(h.p.dp, full)}
		if h.hasD {
			nb.Distance = h.dense
		}
		if h.hasS {
			nb.SparseDistance = h.sparse
		}
		out = append(out, nb)
	}
	return out
}

// nearer reports whether distance a is nearer than b.
func (sp vsSpace) nearer(a, b float64) bool {
	if sp.similar() {
		return a > b
	}
	return a < b
}

// crowd keeps, in order, at most n hits and at most
// per_crowding_attribute_neighbor_count of one crowding attribute (none
// when it is 0). A datapoint with no crowding tag has the attribute "".
func crowd(hits []*vsHit, q *aiplatformpb.FindNeighborsRequest_Query, n int) []*vsHit {
	per := int(q.GetPerCrowdingAttributeNeighborCount())
	seen := map[string]int{}
	var out []*vsHit
	for _, h := range hits {
		if len(out) == n {
			break
		}
		if per > 0 {
			a := h.p.dp.GetCrowdingTag().GetCrowdingAttribute()
			if seen[a] >= per {
				continue
			}
			seen[a]++
		}
		out = append(out, h)
	}
	return out
}

// neighborDatapoint is a neighbour's datapoint: its ID, and with
// return_full_datapoint its vectors, restricts and crowding tag too.
func neighborDatapoint(dp *aiplatformpb.IndexDatapoint, full bool) *aiplatformpb.IndexDatapoint {
	if full {
		return proto.Clone(dp).(*aiplatformpb.IndexDatapoint)
	}
	return &aiplatformpb.IndexDatapoint{DatapointId: dp.GetDatapointId(), CrowdingTag: proto.Clone(dp.GetCrowdingTag()).(*aiplatformpb.IndexDatapoint_CrowdingTag)}
}

// checkDatapoint validates a datapoint against the index's space; field
// names it in errors.
func (sp vsSpace) checkDatapoint(field string, dp *aiplatformpb.IndexDatapoint, sparseOK bool) error {
	if dp.GetDatapointId() == "" {
		return apierror.InvalidArgument("%s.datapoint_id is required", field)
	}
	if err := checkSparse(field, dp.GetSparseEmbedding()); err != nil {
		return err
	}
	hasSparse := len(dp.GetSparseEmbedding().GetDimensions()) > 0
	if hasSparse && !sparseOK {
		return apierror.InvalidArgument("%s.sparse_embedding is set, and this index takes dense embeddings only", field)
	}
	if n := len(dp.GetFeatureVector()); n > 0 && n != sp.dims {
		return apierror.InvalidArgument("%s.feature_vector has %d dimensions; the index has %d (Incorrect dimensionality)", field, n, sp.dims)
	}
	if len(dp.GetFeatureVector()) == 0 && !hasSparse {
		return apierror.InvalidArgument("%s has neither feature_vector nor sparse_embedding", field)
	}
	for _, v := range dp.GetFeatureVector() {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return apierror.InvalidArgument("%s.feature_vector holds %v, which is not a finite number", field, v)
		}
	}
	for i, r := range dp.GetNumericRestricts() {
		if r.GetValue() == nil {
			return apierror.InvalidArgument("%s.numeric_restricts[%d] (namespace %q) sets no value_int, value_float or value_double", field, i, r.GetNamespace())
		}
	}
	return nil
}

func checkSparse(field string, se *aiplatformpb.IndexDatapoint_SparseEmbedding) error {
	if se == nil {
		return nil
	}
	if len(se.GetValues()) != len(se.GetDimensions()) {
		return apierror.InvalidArgument("%s.sparse_embedding has %d values and %d dimensions; they must be as many", field,
			len(se.GetValues()), len(se.GetDimensions()))
	}
	seen := map[int64]bool{}
	for _, d := range se.GetDimensions() {
		if d < 0 {
			return apierror.InvalidArgument("%s.sparse_embedding.dimensions holds %d; a dimension is not negative", field, d)
		}
		if seen[d] {
			return apierror.InvalidArgument("%s.sparse_embedding.dimensions holds %d twice", field, d)
		}
		seen[d] = true
	}
	return nil
}
