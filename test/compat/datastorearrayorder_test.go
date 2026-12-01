//go:build compat

package compat

import (
	"slices"
	"testing"

	"cloud.google.com/go/datastore"
	"cloud.google.com/go/datastore/apiv1/datastorepb"
)

// TestDatastoreEmulatorOrdersAMixedArrayIndexedFirst (#941). Google's
// Datastore v1 API reference says of ArrayValue.values only that "the order
// of values in an array is preserved as long as all values have identical
// settings for 'excludeFromIndexes'" (re-read 2026-11-29); what order an
// array mixing the two reads back in is not documented. The console's
// datastoreArrayOrder refuses a change that would put an excluded value
// before an indexed one, because the emulator moves it (#911). This pins
// both halves against the emulator, through the official package's v1 API
// types and read back with the official Go client:
//
//   - every value indexed, and every value excluded, at the top level and
//     inside an embedded entity, reads back in the order written, as Google
//     documents;
//   - indexed values followed by excluded ones read back as written;
//   - [a, b (excluded), c] reads back as [a, c, b], at the top level and
//     inside an embedded entity: each group keeps its order, the excluded
//     values last. Should the emulator stop doing so, this fails and the
//     refusal is to be revisited.
//
// UNVERIFIED (#941; docs re-read 2026-11-29, still unanswered:
// https://cloud.google.com/datastore/docs/reference/data/rest/Shared.Types/ArrayValue):
// production Firestore in Datastore mode's order for a mixed array is
// neither documented nor measured here (no live GCP).
func TestDatastoreEmulatorOrdersAMixedArrayIndexedFirst(t *testing.T) {
	h := New(t)
	raw := rawDatastore(t, h)
	c := datastoreClient(t, h, h.Project())
	ctx := h.Context()
	project := h.Project()

	str := func(s string, excluded bool) *datastorepb.Value {
		return &datastorepb.Value{ValueType: &datastorepb.Value_StringValue{StringValue: s}, ExcludeFromIndexes: excluded}
	}
	arr := func(vs ...*datastorepb.Value) *datastorepb.Value {
		return &datastorepb.Value{ValueType: &datastorepb.Value_ArrayValue{ArrayValue: &datastorepb.ArrayValue{Values: vs}}}
	}
	inEntity := func(v *datastorepb.Value) *datastorepb.Value {
		return &datastorepb.Value{ValueType: &datastorepb.Value_EntityValue{EntityValue: &datastorepb.Entity{
			Properties: map[string]*datastorepb.Value{"items": v}}}}
	}
	for _, tc := range []struct {
		name    string
		written []*datastorepb.Value
		want    []string // as read back
	}{
		{"all indexed", []*datastorepb.Value{str("a", false), str("b", false), str("c", false)}, []string{"a", "b", "c"}},
		{"all excluded", []*datastorepb.Value{str("a", true), str("b", true), str("c", true)}, []string{"a", "b", "c"}},
		{"indexed then excluded", []*datastorepb.Value{str("a", false), str("b", true), str("c", true)}, []string{"a", "b", "c"}},
		{"excluded between indexed", []*datastorepb.Value{str("a", false), str("b", true), str("c", false)}, []string{"a", "c", "b"}},
		{"excluded first", []*datastorepb.Value{str("x", true), str("y", true), str("a", false), str("b", false)}, []string{"a", "b", "x", "y"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := datastore.NameKey("Order941", tc.name, nil)
			keyPB := &datastorepb.Key{PartitionId: &datastorepb.PartitionId{ProjectId: project},
				Path: []*datastorepb.Key_PathElement{{Kind: "Order941", IdType: &datastorepb.Key_PathElement_Name{Name: tc.name}}}}
			props := map[string]*datastorepb.Value{"items": arr(tc.written...), "line": inEntity(arr(tc.written...))}
			if _, err := raw.Commit(ctx, &datastorepb.CommitRequest{ProjectId: project, Mode: datastorepb.CommitRequest_NON_TRANSACTIONAL,
				Mutations: []*datastorepb.Mutation{{Operation: &datastorepb.Mutation_Upsert{
					Upsert: &datastorepb.Entity{Key: keyPB, Properties: props}}}}}); err != nil {
				t.Fatalf("Commit through the v1 API: %v", err)
			}
			t.Cleanup(func() { _ = c.Delete(ctx, key) })

			// The v1 API's Lookup, each value with its flag.
			r, err := raw.Lookup(ctx, &datastorepb.LookupRequest{ProjectId: project, Keys: []*datastorepb.Key{keyPB}})
			if err != nil || len(r.GetFound()) != 1 {
				t.Fatalf("Lookup through the v1 API = %v, %v", r, err)
			}
			got := r.GetFound()[0].GetEntity().GetProperties()
			flags := map[string]bool{}
			for _, v := range tc.written {
				flags[v.GetStringValue()] = v.GetExcludeFromIndexes()
			}
			check := func(where string, vs []*datastorepb.Value) {
				t.Helper()
				var order []string
				for _, v := range vs {
					order = append(order, v.GetStringValue())
					if v.GetExcludeFromIndexes() != flags[v.GetStringValue()] {
						t.Errorf("%s: %q reads back excluded %v, written %v", where, v.GetStringValue(), v.GetExcludeFromIndexes(), flags[v.GetStringValue()])
					}
				}
				if !slices.Equal(order, tc.want) {
					t.Errorf("%s reads back %v through Lookup, want %v", where, order, tc.want)
				}
			}
			check("items", got["items"].GetArrayValue().GetValues())
			check("line.items", got["line"].GetEntityValue().GetProperties()["items"].GetArrayValue().GetValues())

			// The official Go client reads the same order.
			var back datastore.PropertyList
			if err := c.Get(ctx, key, &back); err != nil {
				t.Fatalf("Get with the official client: %v", err)
			}
			for _, p := range back {
				if p.Name != "items" {
					continue
				}
				vs, _ := p.Value.([]any)
				var order []string
				for _, v := range vs {
					s, _ := v.(string)
					order = append(order, s)
				}
				if !slices.Equal(order, tc.want) {
					t.Errorf("the official client reads items %v, want %v", order, tc.want)
				}
			}
		})
	}
}
