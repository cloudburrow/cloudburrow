package main

import (
	"strings"
	"testing"

	"cloud.google.com/go/datastore/apiv1/datastorepb"
)

// TestDatastoreArrayOrderRefusesOnlyAnExcludedValueBeforeAnIndexedOne
// (#941). Google documents an array's order only while all its values have
// the same excludeFromIndexes setting; the emulator stores a mixed array's
// excluded values last (TestDatastoreEmulatorOrdersAMixedArrayIndexedFirst).
// datastoreArrayOrder accepts every array that reads back as written there —
// one setting throughout, or the indexed values first — and refuses an
// excluded value before an indexed one, saying why and what to do.
func TestDatastoreArrayOrderRefusesOnlyAnExcludedValueBeforeAnIndexedOne(t *testing.T) {
	v := func(excluded bool) *datastorepb.Value {
		return &datastorepb.Value{ValueType: &datastorepb.Value_StringValue{StringValue: "s"}, ExcludeFromIndexes: excluded}
	}
	for _, tc := range []struct {
		flags   []bool
		refused bool
	}{
		{nil, false},
		{[]bool{false}, false},
		{[]bool{true}, false},
		{[]bool{false, false, false}, false},
		{[]bool{true, true, true}, false},
		{[]bool{false, false, true, true}, false},
		{[]bool{false, true, false}, true},
		{[]bool{true, false}, true},
		{[]bool{false, true, true, false}, true},
	} {
		var values []*datastorepb.Value
		for _, f := range tc.flags {
			values = append(values, v(f))
		}
		err := datastoreArrayOrder(values, "items[1]")
		if !tc.refused {
			if err != nil {
				t.Errorf("%v: refused with %v, want it accepted", tc.flags, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%v: accepted, want it refused", tc.flags)
			continue
		}
		for _, want := range []string{"items[1]:", "only while all its values have the same Exclude from indexes setting",
			"reorder", "an excluded value goes after every indexed value"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%v: %q does not say %q", tc.flags, err, want)
			}
		}
	}
}
