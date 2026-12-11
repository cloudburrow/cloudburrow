package dockergc

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// volDocker is a Docker with one moved node of cloudburrow-w1: it mounts
// its /var by name, a copy the move made with the anonymous volume's
// labels, a volume of the user's by name, and an anonymous volume kind's
// delete has already removed.
type volDocker struct {
	volumes map[string]map[string]string
	calls   []string
}

func (d *volDocker) Run(_ context.Context, _ string, args ...string) (string, error) {
	j := strings.Join(args, " ")
	d.calls = append(d.calls, j)
	switch {
	case j == "ps -a -q --no-trunc --filter label=io.x-k8s.kind.cluster=cloudburrow-w1":
		return "node1\n", nil
	case j == "container inspect --format {{json .Mounts}} node1":
		return `[{"Type":"volume","Name":"varcopy"},{"Type":"bind","Name":"","Source":"/lib/modules"},` +
			`{"Type":"volume","Name":"users"},{"Type":"volume","Name":"anon"}]`, nil
	case strings.HasPrefix(j, "volume inspect --format {{json .Labels}} "):
		l, ok := d.volumes[args[4]]
		if !ok {
			return "", errors.New("no such volume")
		}
		b := "{"
		for k, v := range l {
			if b != "{" {
				b += ","
			}
			b += `"` + k + `":"` + v + `"`
		}
		return b + "}", nil
	case strings.HasPrefix(j, "volume rm "):
		delete(d.volumes, args[2])
		return args[2], nil
	}
	return "", errors.New("unexpected docker " + j)
}

// Deleting an instance removes its nodes' own volumes that kind's delete
// leaves (#2641): a moved node's /var, mounted by name, which
// `docker rm -v` keeps. Every walk-through instance deleted after a move
// back left 3 to 7 GB this way. A volume of the user's stays.
func TestDeleteRemovesTheMovedNodesVar2641(t *testing.T) {
	d := &volDocker{volumes: map[string]map[string]string{
		"varcopy": {anonymousLabel: ""},
		"users":   {"owner": "me"},
	}}
	ctx := context.Background()
	names, err := NodeVolumes(ctx, d, "cloudburrow-w1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"varcopy", "users", "anon"}; !slices.Equal(names, want) {
		t.Fatalf("NodeVolumes = %v, want %v", names, want)
	}
	removed, errs := RemoveNodeVolumes(ctx, d, "w1", names)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if !slices.Equal(removed, []string{"varcopy"}) {
		t.Errorf("removed %v, want the moved node's /var alone", removed)
	}
	if _, ok := d.volumes["varcopy"]; ok {
		t.Error("the moved node's /var is left")
	}
	if _, ok := d.volumes["users"]; !ok {
		t.Error("the user's volume was removed")
	}
}
