package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoProcessLeftNeedsBothProofs (main run 49221467433, run 4/29's retry
// and served 18/29; main run 49268166348, crossservice 23/36): a node
// Docker still lists as running is excused only when its init has left
// its network namespace and no process on the host is in its cgroup.
func TestNoProcessLeftNeedsBothProofs(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	type proc struct {
		pid    string
		cgroup string
		netns  bool
	}
	for _, tc := range []struct {
		name  string
		procs []proc
		pid   int
		want  bool
	}{
		{"init gone, nothing in the cgroup", []proc{{"1", "0::/init.scope\n", true}, {"200", "0::/system.slice/docker-other.scope\n", true}}, 14341, true},
		{"init entry left without namespaces or cgroup", []proc{{"14341", "", false}}, 14341, true},
		{"init still holds its network namespace", []proc{{"14341", "0::/system.slice/docker-" + id + ".scope/init.scope\n", true}}, 14341, false},
		{"init gone but a process is still in the node's cgroup", []proc{{"14400", "0::/system.slice/docker-" + id + ".scope/kubelet.slice\n", true}}, 14341, false},
		{"cgroupfs driver path", []proc{{"14400", "0::/docker/" + id + "\n", true}}, 14341, false},
		{"no pid", nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, p := range tc.procs {
				d := filepath.Join(root, p.pid)
				if err := os.MkdirAll(filepath.Join(d, "ns"), 0o755); err != nil {
					t.Fatal(err)
				}
				if p.netns {
					if err := os.Symlink("net:[4026531840]", filepath.Join(d, "ns", "net")); err != nil {
						t.Fatal(err)
					}
				}
				if p.cgroup != "" {
					if err := os.WriteFile(filepath.Join(d, "cgroup"), []byte(p.cgroup), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			got, why := noProcessLeft(root, tc.pid, id)
			if got != tc.want {
				t.Fatalf("noProcessLeft = %v (%q); want %v", got, why, tc.want)
			}
			if got && !strings.Contains(why, "no process on the host is in its cgroup") {
				t.Errorf("reason %q names no proof", why)
			}
		})
	}
}

// TestNoProcessLeftProvesNothingItCannotRead: a /proc that cannot be read
// proves nothing.
func TestNoProcessLeftProvesNothingItCannotRead(t *testing.T) {
	if got, _ := noProcessLeft(filepath.Join(t.TempDir(), "absent"), 14341, strings.Repeat("a", 64)); got {
		t.Fatal("an unreadable /proc proved the node gone")
	}
}
