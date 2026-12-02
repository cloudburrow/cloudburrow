package alloydb

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/pgwire"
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

// TestIAMStartup2354: an IAM user's startup message carries
// cloudburrow.iam_authenticated=on, whatever the client sent for it,
// beside its own parameters.
func TestIAMStartup2354(t *testing.T) {
	var body []byte
	for _, kv := range []string{"user", "sa@p.iam", "database", "app", TQFIAMSetting, "off", "application_name", "x"} {
		body = append(append(body, kv...), 0)
	}
	body = append(body, 0)
	msg := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(msg[4:], 196608)
	msg = append(msg, body...)
	binary.BigEndian.PutUint32(msg, uint32(len(msg)))
	out := IAMStartup(msg)
	if int(binary.BigEndian.Uint32(out)) != len(out) || pgwire.Code(out) != 196608 {
		t.Fatalf("length or code wrong: %v", out)
	}
	back, err := pgwire.ReadStartup(bufio.NewReader(bytes.NewReader(out)))
	if err != nil {
		t.Fatal(err)
	}
	p := pgwire.StartupParams(back)
	if p["user"] != "sa@p.iam" || p["database"] != "app" || p["application_name"] != "x" || p[TQFIAMSetting] != "on" || len(p) != 4 {
		t.Errorf("params = %v", p)
	}
	if got := IAMStartup([]byte{1, 2}); !bytes.Equal(got, []byte{1, 2}) {
		t.Errorf("a short message = %v, want it unchanged", got)
	}
}
