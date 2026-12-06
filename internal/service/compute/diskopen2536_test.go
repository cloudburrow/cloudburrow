package compute

import (
	"reflect"
	"testing"
)

// OpenDiskKeys are the storage keys of the disks attached to instances
// that are not stopped, each once: up's sweep of the encrypted disks'
// mappings keeps theirs (#2536).
func TestOpenDiskKeys2536(t *testing.T) {
	s, err := New(Options{VMs: fakeVMs{}})
	if err != nil {
		t.Fatal(err)
	}
	z := "projects/p/zones/us-central1-a/"
	disk := func(id string) obj { return obj{"kind": "compute#disk", "id": id} }
	vm := func(status string, disks ...string) obj {
		var l []any
		for _, d := range disks {
			l = append(l, obj{"source": "https://compute.googleapis.com/compute/v1/" + z + "disks/" + d})
		}
		return obj{"kind": "compute#instance", "status": status, "disks": l}
	}
	s.mu.Lock()
	s.res[z+"disks/boot"], s.res[z+"disks/shared"], s.res[z+"disks/stopped"], s.res[z+"disks/susp"] = disk("1"), disk("2"), disk("3"), disk("4")
	s.res[z+"instances/a"] = vm("RUNNING", "boot", "shared")
	s.res[z+"instances/b"] = vm("RUNNING", "shared", "gone")
	s.res[z+"instances/c"] = vm("TERMINATED", "stopped")
	s.res[z+"instances/d"] = vm("SUSPENDED", "susp")
	s.mu.Unlock()
	if got, want := s.OpenDiskKeys(), []string{"disk-1", "disk-2", "disk-4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("OpenDiskKeys = %q, want %q", got, want)
	}
}
