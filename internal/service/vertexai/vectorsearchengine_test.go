package vertexai

import (
	"math"
	"testing"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
)

func vsDP(id string, v ...float32) *aiplatformpb.IndexDatapoint {
	return &aiplatformpb.IndexDatapoint{DatapointId: id, FeatureVector: v}
}

func vsIDs(ns []*aiplatformpb.FindNeighborsResponse_Neighbor) []string {
	var out []string
	for _, n := range ns {
		out = append(out, n.GetDatapoint().GetDatapointId())
	}
	return out
}

func sameIDs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func vsPoints(sp vsSpace, dps ...*aiplatformpb.IndexDatapoint) []*vsPoint {
	var out []*vsPoint
	for _, d := range dps {
		out = append(out, newVSPoint(sp, d))
	}
	return out
}

func denseQuery(sp vsSpace, n int32, v ...float32) vsQuery {
	q := &aiplatformpb.FindNeighborsRequest_Query{NeighborCount: n, Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: v}}
	return vsQuery{q: q, dense: sp.prepare(v)}
}

// Each distance measure orders and reports as documented: the dot product
// and cosine as similarities (larger nearer), L1 and squared L2 as
// distances (smaller nearer).
func TestVectorSearchDistanceMeasures(t *testing.T) {
	dps := []*aiplatformpb.IndexDatapoint{vsDP("a", 1, 0), vsDP("b", 0, 1), vsDP("c", 3, 3), vsDP("d", -1, -1)}
	for _, tc := range []struct {
		measure string
		unit    bool
		want    []string
		first   float64
	}{
		{vsDotProduct, false, []string{"c", "a", "b", "d"}, 6},
		{vsSquaredL2, false, []string{"a", "b", "c", "d"}, 1},
		{vsL1, false, []string{"a", "b", "c", "d"}, 1},
		{vsCosine, false, []string{"c", "a", "b", "d"}, math.Sqrt2},
		// UNIT_L2_NORM with the dot product ranks as cosine does.
		{vsDotProduct, true, []string{"c", "a", "b", "d"}, math.Sqrt2},
	} {
		sp := vsSpace{dims: 2, measure: tc.measure, unitL2: tc.unit}
		got := sp.search(vsPoints(sp, dps...), denseQuery(sp, 10, 1, 1), false)
		ids := vsIDs(got)
		// a and b tie on every measure: the ID breaks the tie.
		if !sameIDs(ids, tc.want...) {
			t.Errorf("%s unit=%v: order %v, want %v", tc.measure, tc.unit, ids, tc.want)
		}
		wantFirst := tc.first
		if tc.measure == vsCosine || tc.unit {
			wantFirst = 1 // unit vectors (1,1)/√2 and (3,3)/√(18)
		}
		if math.Abs(got[0].GetDistance()-wantFirst) > 1e-6 {
			t.Errorf("%s unit=%v: first distance %v, want %v", tc.measure, tc.unit, got[0].GetDistance(), wantFirst)
		}
	}
}

func TestVectorSearchNeighborCountAndFullDatapoint(t *testing.T) {
	sp := vsSpace{dims: 1, measure: vsSquaredL2}
	var dps []*aiplatformpb.IndexDatapoint
	for i := 0; i < 15; i++ {
		dps = append(dps, vsDP(string(rune('a'+i)), float32(i)))
	}
	pts := vsPoints(sp, dps...)
	if got := sp.search(pts, denseQuery(sp, 0, 0), false); len(got) != vsDefaultNeighbors {
		t.Errorf("neighbor_count 0 returned %d, want the default %d", len(got), vsDefaultNeighbors)
	}
	got := sp.search(pts, denseQuery(sp, 3, 0), false)
	if !sameIDs(vsIDs(got), "a", "b", "c") || got[1].GetDistance() != 1 || got[2].GetDistance() != 4 {
		t.Errorf("nearest 3 = %v", got)
	}
	if len(got[0].GetDatapoint().GetFeatureVector()) != 0 {
		t.Error("return_full_datapoint false returned the vector")
	}
	if full := sp.search(pts, denseQuery(sp, 1, 0), true); len(full[0].GetDatapoint().GetFeatureVector()) != 1 {
		t.Error("return_full_datapoint true did not return the vector")
	}
}

func restrict(ns string, allow []string, deny ...string) *aiplatformpb.IndexDatapoint_Restriction {
	return &aiplatformpb.IndexDatapoint_Restriction{Namespace: ns, AllowList: allow, DenyList: deny}
}

func numeric(ns string, v any, op aiplatformpb.IndexDatapoint_NumericRestriction_Operator) *aiplatformpb.IndexDatapoint_NumericRestriction {
	r := &aiplatformpb.IndexDatapoint_NumericRestriction{Namespace: ns, Op: op}
	switch x := v.(type) {
	case int:
		r.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueInt{ValueInt: int64(x)}
	case float32:
		r.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueFloat{ValueFloat: x}
	case float64:
		r.Value = &aiplatformpb.IndexDatapoint_NumericRestriction_ValueDouble{ValueDouble: x}
	}
	return r
}

// The filtering page's rules: AND across namespaces, OR within one; a
// query deny excludes a datapoint with the token; a datapoint's deny
// blocks a query that allows the token; an empty query namespace matches
// everything, an empty datapoint namespace nothing; numeric restricts
// compare values of one type.
func TestVectorSearchRestricts(t *testing.T) {
	sp := vsSpace{dims: 1, measure: vsDotProduct}
	red := vsDP("red-square", 1)
	red.Restricts = []*aiplatformpb.IndexDatapoint_Restriction{restrict("color", []string{"red"}), restrict("shape", []string{"square"})}
	red.NumericRestricts = []*aiplatformpb.IndexDatapoint_NumericRestriction{numeric("price", 10, 0)}
	blue := vsDP("blue-circle", 2)
	blue.Restricts = []*aiplatformpb.IndexDatapoint_Restriction{restrict("color", []string{"blue"}, "kids"), restrict("shape", []string{"circle"})}
	blue.NumericRestricts = []*aiplatformpb.IndexDatapoint_NumericRestriction{numeric("price", 20, 0), numeric("ratio", float32(0.5), 0)}
	none := vsDP("untagged", 3)
	pts := vsPoints(sp, red, blue, none)
	run := func(tokens []*aiplatformpb.IndexDatapoint_Restriction, nums ...*aiplatformpb.IndexDatapoint_NumericRestriction) []string {
		q := denseQuery(sp, 10, 1)
		q.filter = vsFilter{tokens: tokens, numeric: nums}
		return vsIDs(sp.search(pts, q, false))
	}
	for name, tc := range map[string]struct {
		got  []string
		want []string
	}{
		"no restricts":               {run(nil), []string{"untagged", "blue-circle", "red-square"}},
		"OR within a namespace":      {run([]*aiplatformpb.IndexDatapoint_Restriction{restrict("color", []string{"red", "blue"})}), []string{"blue-circle", "red-square"}},
		"AND across namespaces":      {run([]*aiplatformpb.IndexDatapoint_Restriction{restrict("color", []string{"red", "blue"}), restrict("shape", []string{"circle"})}), []string{"blue-circle"}},
		"query deny":                 {run([]*aiplatformpb.IndexDatapoint_Restriction{restrict("color", nil, "red")}), []string{"untagged", "blue-circle"}},
		"datapoint deny blocks":      {run([]*aiplatformpb.IndexDatapoint_Restriction{restrict("color", []string{"blue", "kids"})}), []string{"red-square"}[:0]},
		"no datapoint namespace":     {run([]*aiplatformpb.IndexDatapoint_Restriction{restrict("size", []string{"big"})}), nil},
		"numeric LESS":               {run(nil, numeric("price", 15, aiplatformpb.IndexDatapoint_NumericRestriction_LESS)), []string{"red-square"}},
		"numeric GREATER_EQUAL":      {run(nil, numeric("price", 10, aiplatformpb.IndexDatapoint_NumericRestriction_GREATER_EQUAL)), []string{"blue-circle", "red-square"}},
		"numeric NOT_EQUAL":          {run(nil, numeric("price", 10, aiplatformpb.IndexDatapoint_NumericRestriction_NOT_EQUAL)), []string{"blue-circle"}},
		"numeric other type":         {run(nil, numeric("price", 10.0, aiplatformpb.IndexDatapoint_NumericRestriction_EQUAL)), nil},
		"numeric float":              {run(nil, numeric("ratio", float32(0.4), aiplatformpb.IndexDatapoint_NumericRestriction_GREATER)), []string{"blue-circle"}},
		"numeric with tokens is AND": {run([]*aiplatformpb.IndexDatapoint_Restriction{restrict("color", []string{"red"})}, numeric("price", 15, aiplatformpb.IndexDatapoint_NumericRestriction_GREATER)), nil},
	} {
		if !sameIDs(tc.got, tc.want...) {
			t.Errorf("%s: %v, want %v", name, tc.got, tc.want)
		}
	}
}

func TestVectorSearchCrowding(t *testing.T) {
	sp := vsSpace{dims: 1, measure: vsSquaredL2}
	var dps []*aiplatformpb.IndexDatapoint
	for i, tag := range []string{"x", "x", "x", "y", "y", "z"} {
		d := vsDP(string(rune('a'+i)), float32(i))
		d.CrowdingTag = &aiplatformpb.IndexDatapoint_CrowdingTag{CrowdingAttribute: tag}
		dps = append(dps, d)
	}
	q := denseQuery(sp, 4, 0)
	q.q.PerCrowdingAttributeNeighborCount = 1
	if got := vsIDs(sp.search(vsPoints(sp, dps...), q, false)); !sameIDs(got, "a", "d", "f") {
		t.Errorf("one per crowding attribute: %v, want [a d f]", got)
	}
	q.q.PerCrowdingAttributeNeighborCount = 2
	if got := vsIDs(sp.search(vsPoints(sp, dps...), q, false)); !sameIDs(got, "a", "b", "d", "e") {
		t.Errorf("two per crowding attribute: %v, want [a b d e]", got)
	}
}

func sparse(dims []int64, vals ...float32) *aiplatformpb.IndexDatapoint_SparseEmbedding {
	return &aiplatformpb.IndexDatapoint_SparseEmbedding{Dimensions: dims, Values: vals}
}

// Sparse queries rank by the sparse dot product; hybrid ones fuse the two
// rankings with RRF, alpha 1 being the dense ranking alone and 0 the
// sparse.
func TestVectorSearchSparseAndHybrid(t *testing.T) {
	sp := vsSpace{dims: 2, measure: vsDotProduct}
	a := vsDP("a", 1, 0)
	a.SparseEmbedding = sparse([]int64{7}, 0.1)
	b := vsDP("b", 0.5, 0)
	b.SparseEmbedding = sparse([]int64{7, 9}, 2, 1)
	c := &aiplatformpb.IndexDatapoint{DatapointId: "c", SparseEmbedding: sparse([]int64{9}, 5)}
	pts := vsPoints(sp, a, b, c)
	sq := vsQuery{q: &aiplatformpb.FindNeighborsRequest_Query{NeighborCount: 3}, sparse: newVSPoint(sp, &aiplatformpb.IndexDatapoint{SparseEmbedding: sparse([]int64{7, 9}, 1, 1)}).sparse}
	got := sp.search(pts, sq, false)
	if !sameIDs(vsIDs(got), "c", "b", "a") || got[0].GetSparseDistance() != 5 || got[1].GetSparseDistance() != 3 {
		t.Errorf("sparse: %v", got)
	}
	hy := func(alpha *float32) []string {
		q := vsQuery{q: &aiplatformpb.FindNeighborsRequest_Query{NeighborCount: 3}, dense: sp.prepare([]float32{1, 0}), sparse: sq.sparse}
		if alpha != nil {
			q.q.Ranking = &aiplatformpb.FindNeighborsRequest_Query_Rrf{Rrf: &aiplatformpb.FindNeighborsRequest_Query_RRF{Alpha: *alpha}}
		}
		return vsIDs(sp.search(pts, q, false))
	}
	one, zero, half := float32(1), float32(0), float32(0.5)
	if got := hy(&one); !sameIDs(got, "a", "b") {
		t.Errorf("alpha 1: %v, want the dense ranking [a b]", got)
	}
	if got := hy(nil); !sameIDs(got, "a", "b") {
		t.Errorf("no rrf: %v, want the dense ranking [a b]", got)
	}
	if got := hy(&zero); !sameIDs(got, "c", "b", "a") {
		t.Errorf("alpha 0: %v, want the sparse ranking [c b a]", got)
	}
	// b is second in both rankings, a first and third, c first and absent:
	// a = .5/61+.5/63, b = .5/62+.5/62, c = .5/61.
	if got := hy(&half); !sameIDs(got, "a", "b", "c") {
		t.Errorf("alpha 0.5: %v, want [a b c]", got)
	}
}

func TestVectorSearchCheckDatapoint(t *testing.T) {
	sp := vsSpace{dims: 3, measure: vsDotProduct}
	for name, dp := range map[string]*aiplatformpb.IndexDatapoint{
		"no id":            vsDP("", 1, 2, 3),
		"wrong dimensions": vsDP("x", 1, 2),
		"no vector":        {DatapointId: "x"},
		"NaN":              vsDP("x", 1, float32(math.NaN()), 3),
		"sparse mismatch":  {DatapointId: "x", SparseEmbedding: sparse([]int64{1, 2}, 1)},
		"sparse duplicate": {DatapointId: "x", SparseEmbedding: sparse([]int64{1, 1}, 1, 2)},
		"numeric with no value": {DatapointId: "x", FeatureVector: []float32{1, 2, 3},
			NumericRestricts: []*aiplatformpb.IndexDatapoint_NumericRestriction{{Namespace: "p"}}},
	} {
		if err := sp.checkDatapoint("datapoints[0]", dp, true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := sp.checkDatapoint("d", &aiplatformpb.IndexDatapoint{DatapointId: "s", SparseEmbedding: sparse([]int64{4}, 1)}, true); err != nil {
		t.Errorf("a sparse-only datapoint: %v", err)
	}
}
