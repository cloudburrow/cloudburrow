package alloydb

import (
	"slices"
	"testing"
)

// TestStandbyArgs2261: every server streams as its own name, after the
// arguments it already has.
func TestStandbyArgs2261(t *testing.T) {
	if got := StandbyArgs(nil, "alloydb-x"); !slices.Equal(got, []string{"postgres", "-c", "cluster_name=alloydb-x"}) {
		t.Errorf("StandbyArgs(nil) = %v", got)
	}
	in := []string{"postgres", "-c", "a=b"}
	if got := StandbyArgs(in, "s"); !slices.Equal(got, []string{"postgres", "-c", "a=b", "-c", "cluster_name=s"}) || len(in) != 3 {
		t.Errorf("StandbyArgs = %v (in %v)", got, in)
	}
}
