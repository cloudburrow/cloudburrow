package alloydb

import (
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
)

// TestForwardingNodes2354: a primary forwards to its own cluster's serving
// read pools' nodes, server:vCPUs each, in order; not to another
// cluster's, a secondary cluster's, or a stopped pool's.
func TestForwardingNodes2354(t *testing.T) {
	primary := MetricInstance{Project: "p", Location: "us-central1", Cluster: "c", Instance: "primary", Type: alloydbpb.Instance_PRIMARY}
	all := []MetricInstance{primary,
		{Project: "p", Location: "us-central1", Cluster: "c", Instance: "pool", Type: alloydbpb.Instance_READ_POOL, Serving: true, CPUs: 4,
			Servers: []string{"alloydb-b", "alloydb-b-1"}},
		{Project: "p", Location: "us-central1", Cluster: "c", Instance: "pool2", Type: alloydbpb.Instance_READ_POOL, Serving: true,
			Servers: []string{"alloydb-a"}},
		{Project: "p", Location: "us-central1", Cluster: "c", Instance: "stopped", Type: alloydbpb.Instance_READ_POOL, CPUs: 2,
			Servers: []string{"alloydb-s"}},
		{Project: "p", Location: "us-central1", Cluster: "other", Instance: "pool", Type: alloydbpb.Instance_READ_POOL, Serving: true, CPUs: 2,
			Servers: []string{"alloydb-o"}},
		{Project: "p", Location: "us-east1", Cluster: "c", Instance: "secondary", Type: alloydbpb.Instance_SECONDARY, Serving: true, CPUs: 2,
			Servers: []string{"alloydb-x"}},
	}
	if got := forwardingNodes(primary, all); got != "alloydb-a:1,alloydb-b-1:4,alloydb-b:4" {
		t.Errorf("forwardingNodes = %q", got)
	}
	if got := forwardingNodes(primary, all[:1]); got != "" {
		t.Errorf("with no read pool = %q, want none", got)
	}
}

// TestParseTQFCounts2354: the library's counts line, every status.
func TestParseTQFCounts2354(t *testing.T) {
	got, ok := ParseTQFCounts("completed=4 fallback=2 disqualified=12")
	if !ok || got["completed"] != 4 || got["fallback"] != 2 || got["disqualified"] != 12 {
		t.Errorf("ParseTQFCounts = %v %v", got, ok)
	}
	for _, bad := range []string{"", "completed=1 fallback=2", "completed=x fallback=0 disqualified=0", "completed=-1 fallback=0 disqualified=0", "junk"} {
		if _, ok := ParseTQFCounts(bad); ok {
			t.Errorf("ParseTQFCounts(%q) parsed", bad)
		}
	}
}

// TestIAMRoleStatement2354: an IAM user's role is marked with its own
// setting, its name quoted.
func TestIAMRoleStatement2354(t *testing.T) {
	if got := iamRoleStatement("sa@p.iam"); got != `ALTER ROLE "sa@p.iam" SET cloudburrow.iam_authenticated = on` {
		t.Errorf("statement = %s", got)
	}
}
