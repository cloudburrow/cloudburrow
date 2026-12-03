package remotecompute

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestCarryGivesANodeTheTargetsGPUs2209: a kind node carried to a host
// whose Docker runs the NVIDIA runtime by default is made with the GPU
// devices mount it would have had if made there (#2209 round 8); to a host
// without it, or a node that has the mount already, nothing is added.
func TestCarryGivesANodeTheTargetsGPUs2209(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake docker is a shell script")
	}
	for _, tc := range []struct {
		name     string
		runtime  string
		hasMount bool
		want     int
	}{
		{"GPU target", "nvidia", false, 1},
		{"CPU target", "runc", false, 0},
		{"node with the mount already", "nvidia", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "docker")
			script := `#!/bin/sh
echo "$*" >> "` + dir + `/calls"
case "$*" in
  "info --format {{.DefaultRuntime}}") echo ` + tc.runtime + ` ;;
  create*) echo newid ;;
  *) exit 1 ;;
esac
`
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			mounts := `[{"Type":"volume","Name":"v1","Destination":"/var","RW":true}]`
			if tc.hasMount {
				mounts = `[{"Type":"bind","Source":"/dev/null","Destination":"/var/run/nvidia-container-devices/all","RW":true}]`
			}
			var ct containerInfo
			raw := `{"Id":"0123456789abcdef","Name":"/cloudburrow-w1-control-plane","Config":{"Labels":{"io.x-k8s.kind.cluster":"cloudburrow-w1"}},` +
				`"Mounts":` + mounts + `}`
			if err := json.Unmarshal([]byte(raw), &ct); err != nil {
				t.Fatal(err)
			}
			c := &Carry{o: CarryOptions{Instance: "w1", Docker: bin, To: DockerEndpoint{Host: "ssh://cb@gpu"}}}
			c.init()
			if err := c.create(context.Background(), ct, "img:1"); err != nil {
				t.Fatal(err)
			}
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			var create string
			for _, l := range strings.Split(string(calls), "\n") {
				if strings.HasPrefix(l, "create ") {
					create = l
				}
			}
			if got := strings.Count(create, "/dev/null:/var/run/nvidia-container-devices/all"); got != tc.want {
				t.Errorf("create = %q: %d GPU mounts, want %d", create, got, tc.want)
			}
		})
	}
}
