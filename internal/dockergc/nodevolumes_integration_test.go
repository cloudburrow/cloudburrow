//go:build integration

package dockergc

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// On a real Docker (#2641): a node a move recreated mounts its /var by name,
// a volume with the anonymous volume's labels copied, and kind's delete,
// `docker rm -f -v`, leaves it: the leak. NodeVolumes, read before, and
// RemoveNodeVolumes, after, remove it. A node's own anonymous /var goes
// with `docker rm -v`, as before. Nothing is pulled: the container is only
// created, from an image this Docker already has.
func TestDeleteRemovesTheMovedNodesVarOnDocker2641(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	docker := func(args ...string) (string, error) {
		out, err := exec.Command("docker", args...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	image, _ := docker("image", "ls", "-q")
	if image = strings.Fields(image + " ")[0]; image == "" {
		t.Skip("this Docker has no image to create a container from; the test does not pull one")
	}
	suffix := fmt.Sprint(time.Now().UnixNano())
	cluster, vol := "cbtest-nodevol-"+suffix, "cbtest-nodevar-"+suffix
	if out, err := docker("volume", "create", "--label", anonymousLabel+"=", vol); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Cleanup(func() { _, _ = docker("volume", "rm", "-f", vol) })
	id, err := docker("create", "--label", "io.x-k8s.kind.cluster="+cluster, "-v", vol+":/var", "-v", "/anon", image)
	if err != nil {
		t.Fatalf("%v: %s", err, id)
	}
	t.Cleanup(func() { _, _ = docker("rm", "-f", "-v", id) })
	anon, _ := docker("container", "inspect", "--format", `{{range .Mounts}}{{if eq .Destination "/anon"}}{{.Name}}{{end}}{{end}}`, id)

	ctx := context.Background()
	names, err := NodeVolumes(ctx, execRunner{}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := docker("rm", "-f", "-v", id); err != nil { // kind's delete
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := docker("volume", "inspect", anon); err == nil {
		t.Errorf("docker rm -v kept the anonymous volume %s", anon)
	}
	if _, err := docker("volume", "inspect", vol); err != nil {
		t.Fatalf("docker rm -v removed the by-name /var: the leak this guards is not reproduced (%v)", err)
	}
	removed, errs := RemoveNodeVolumes(ctx, execRunner{}, "w1", names)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if _, err := docker("volume", "inspect", vol); err == nil {
		t.Errorf("the moved node's /var %s is left after the delete (removed %v)", vol, removed)
	}
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}
