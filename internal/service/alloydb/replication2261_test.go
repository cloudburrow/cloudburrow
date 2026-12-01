package alloydb

import (
	"slices"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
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

// TestCheckObservability2261: advanced query insights are refused with
// Unimplemented (#2353); an instance without them, or with them off, is
// not.
func TestCheckObservability2261(t *testing.T) {
	if err := checkObservability(&alloydbpb.Instance{}); err != nil {
		t.Errorf("no observability_config: %v", err)
	}
	off := &alloydbpb.Instance{ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(false)}}
	if err := checkObservability(off); err != nil {
		t.Errorf("enabled false: %v", err)
	}
	on := &alloydbpb.Instance{ObservabilityConfig: &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}}
	if err := checkObservability(on); status.Code(err) != codes.Unimplemented {
		t.Errorf("enabled true: %v, want Unimplemented", err)
	}
}
