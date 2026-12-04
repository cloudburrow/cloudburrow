package main

import (
	"context"
	"io"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// The disk scripts are valid sh (#2497).
func TestKafkaDiskScriptsParse(t *testing.T) {
	for name, sh := range map[string]string{"open": kafkaDiskOpenSh, "grow": kafkaDiskGrowSh, "remove": kafkaDiskRemoveSh,
		"sweep": kafkaDiskSweepSh, "release": kafkaDiskReleaseSh} {
		if out, err := exec.Command("sh", "-n", "-c", sh).CombinedOutput(); err != nil {
			t.Errorf("%s: %v: %s", name, err, out)
		}
	}
	// Every script that frees a disk detaches its loop device (#2497).
	for name, sh := range map[string]string{"remove": kafkaDiskRemoveSh, "sweep": kafkaDiskSweepSh, "release": kafkaDiskReleaseSh} {
		if !strings.Contains(sh, `losetup -d "$l"`) || !strings.Contains(sh, "losetup -j") {
			t.Errorf("%s does not detach the image's loop devices", name)
		}
	}
	if !strings.Contains(kafkaDiskFreeFn, `umount -l "$2"`) {
		t.Error("free_disk does not fall back to a lazy unmount of a busy disk")
	}
}

type diskCall struct {
	node   string
	script string
	args   []string
}

func fakeDiskSh(t *testing.T, out string) *[]diskCall {
	t.Helper()
	var calls []diskCall
	old := diskSh
	diskSh = func(_ context.Context, node string, _ io.Reader, script string, args ...string) (string, error) {
		calls = append(calls, diskCall{node, script, args})
		return out, nil
	}
	t.Cleanup(func() { diskSh = old })
	return &calls
}

// sweepDisks keeps the disks of the brokers the clusters have, and only
// brokers' names reach the script (#2497).
func TestKafkaSweepDisks(t *testing.T) {
	calls := fakeDiskSh(t, "kafka-gone-1a2b3c4d-0\nkafka-gone-1a2b3c4d-1\n")
	p := &managedKafkaProvisioner{cfg: config.Config{Name: "w1"}}
	gone, err := p.sweepDisks(context.Background(), func() []string {
		return []string{"kafka-keep-0a0b0c0d-0", "kconnect-x-0", "kafka-bad name-0", "kafka-keep-0a0b0c0d-1"}
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"kafka-gone-1a2b3c4d-0", "kafka-gone-1a2b3c4d-1"}; !reflect.DeepEqual(gone, want) {
		t.Errorf("gone = %q, want %q", gone, want)
	}
	if len(*calls) != 1 {
		t.Fatalf("%d node scripts, want 1", len(*calls))
	}
	c := (*calls)[0]
	if c.script != kafkaDiskSweepSh || c.node != p.diskNode() {
		t.Errorf("ran %q on %s", c.script, c.node)
	}
	want := []string{managedKafkaDiskStore, managedKafkaDiskMount, "kafka-keep-0a0b0c0d-0", "kafka-keep-0a0b0c0d-1"}
	if !reflect.DeepEqual(c.args, want) {
		t.Errorf("args = %q, want %q", c.args, want)
	}
}

// releaseKafkaDisks runs on a running node only (#2497).
func TestReleaseKafkaDisks(t *testing.T) {
	calls := fakeDiskSh(t, "")
	running := false
	old := nodeRunning
	nodeRunning = func(context.Context, string) bool { return running }
	t.Cleanup(func() { nodeRunning = old })
	if err := releaseKafkaDisks(context.Background(), "cloudburrow-w1-control-plane"); err != nil || len(*calls) != 0 {
		t.Fatalf("a stopped node: %v, %d scripts", err, len(*calls))
	}
	running = true
	if err := releaseKafkaDisks(context.Background(), "cloudburrow-w1-control-plane"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0].script != kafkaDiskReleaseSh ||
		!reflect.DeepEqual((*calls)[0].args, []string{managedKafkaDiskStore, managedKafkaDiskMount}) {
		t.Errorf("calls = %+v", *calls)
	}
}

// A broker crash-looping on its full disk is restarted after a grow, even
// when it is ready between two restarts (#2497).
func TestBrokerHealthy(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		pods string
		want bool
	}{
		{"true \n", true},
		{"true 2026-12-03T11:00:00Z\n", true},
		{"true 2026-12-03T11:58:00Z\n", false},
		{"false \n", false},
		{"false 2026-12-03T11:00:00Z\n", false},
		{"", false},
		{"true \ntrue \n", false},
		{"true garbage\n", false},
	} {
		if got := brokerHealthy(c.pods, now); got != c.want {
			t.Errorf("brokerHealthy(%q) = %v, want %v", c.pods, got, c.want)
		}
	}
}
