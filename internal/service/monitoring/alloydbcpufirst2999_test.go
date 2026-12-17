package monitoring

import (
	"testing"
	"time"
)

// TestAlloyDBCPUFirstSampleOfANewPod2999: a server's pod started since the
// last sample has its CPU utilization at the first sample after it starts,
// its CPU time over the time since it started, not only at the second one
// (System insights had no reading for up to two minutes after a new
// instance served, #2999); a restarted pod's too. A pod found running
// from before has no reading until the next sample, a pod started a
// moment ago none until it has run for minGap, and a pod with no CPU time
// read yet none.
func TestAlloyDBCPUFirstSampleOfANewPod2999(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	now := t0
	old := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "old", VCPUs: 2, Nodes: 1, Up: true,
		HasPod: true, CPUSeconds: 500, PodStarted: t0.Add(-time.Hour)}
	src := &fakeAlloyDB{instances: []AlloyDBInstance{old}}
	b := NewAlloyDBBuiltin(src, func() time.Time { return now })
	cpu := func(instance string) []float64 {
		t.Helper()
		ts, err := b.Series("p1", AlloyDBCPUAvg, t0.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		var out []float64
		for _, s := range ts {
			if s.GetResource().GetLabels()["instance_id"] != instance {
				continue
			}
			for _, p := range s.GetPoints() {
				out = append(out, p.GetValue().GetDoubleValue())
			}
		}
		return out
	}

	b.Sample()
	if got := cpu("old"); len(got) != 0 {
		t.Errorf("a pod running from before the builtin has a reading at its first sample: %v", got)
	}

	// A new instance's pod, started 50 s before the next sample, has used
	// 5 s of CPU on 2 vCPUs: 5%. One started 4 s before it has none yet,
	// nor has one whose CPU time the kubelet has not read.
	old.CPUSeconds = 524 // 24 s over 60 s on 2 vCPUs: 20%
	fresh := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "fresh", VCPUs: 2, Nodes: 1, Up: true,
		HasPod: true, CPUSeconds: 5, PodStarted: t0.Add(10 * time.Second)}
	moment := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "moment", VCPUs: 2, Nodes: 1, Up: true,
		HasPod: true, CPUSeconds: 1, PodStarted: t0.Add(56 * time.Second)}
	unread := AlloyDBInstance{Project: "p1", Location: "us-central1", Cluster: "c1", Instance: "unread", VCPUs: 2, Nodes: 1, Up: true,
		HasPod: true, PodStarted: t0.Add(20 * time.Second)}
	src.instances = []AlloyDBInstance{old, fresh, moment, unread}
	now = t0.Add(time.Minute)
	b.Sample()
	if got := cpu("old"); len(got) != 1 || got[0] != 20 {
		t.Errorf("the running pod's CPU utilization = %v, want [20]", got)
	}
	if got := cpu("fresh"); len(got) != 1 || got[0] != 5 {
		t.Errorf("the new pod's first CPU utilization = %v, want [5]", got)
	}
	if got := cpu("moment"); len(got) != 0 {
		t.Errorf("a pod started 4 s before the sample has a reading: %v", got)
	}
	if got := cpu("unread"); len(got) != 0 {
		t.Errorf("a pod with no CPU time read has a reading: %v", got)
	}

	// The new instance's pod is replaced (a restart for a flag): the new
	// pod, started 40 s before the sample, has used 8 s: 10%, not a change
	// across the two pods' counters. The next sample is the new pod's
	// change since this one.
	fresh.CPUSeconds, fresh.PodStarted = 8, t0.Add(80*time.Second)
	src.instances = []AlloyDBInstance{old, fresh}
	now = t0.Add(2 * time.Minute)
	b.Sample()
	if got := cpu("fresh"); len(got) != 2 || got[1] != 10 {
		t.Errorf("the restarted pod's first CPU utilization = %v, want [5 10]", got)
	}
	fresh.CPUSeconds = 14 // 6 s over 60 s on 2 vCPUs: 5%
	src.instances = []AlloyDBInstance{old, fresh}
	now = t0.Add(3 * time.Minute)
	b.Sample()
	if got := cpu("fresh"); len(got) != 3 || got[2] != 5 {
		t.Errorf("the restarted pod's next CPU utilization = %v, want [5 10 5]", got)
	}
}
