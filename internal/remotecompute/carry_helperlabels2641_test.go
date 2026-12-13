package remotecompute

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A helper container the carry runs from a committed kind node's image does
// not look like one of the cluster's nodes (#2641): `docker commit` keeps
// the node's kind labels in the image, so a helper sets them empty. Before,
// a helper on the target carried io.x-k8s.kind.cluster=cloudburrow-<name>
// while it ran, and the CI egress block's watch took it for a node.
func TestCarryHelpersDropTheKindLabels2641(t *testing.T) {
	bin, dir := fakeMoveDocker(t)
	helper := "cloudburrow.local/move-w1-cloudburrow-w1-control-plane:1"
	c := &Carry{o: CarryOptions{Instance: "w1", Docker: bin, From: DockerEndpoint{Host: "ssh://cb@vm", Helper: helper}}}
	c.init()
	c.helperTools(context.Background(), c.o.From, helper)
	b, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(string(b))
	if !strings.Contains(got, " run --rm --log-driver none --label io.x-k8s.kind.cluster= --label io.x-k8s.kind.role= --network none --entrypoint sh "+helper) {
		t.Errorf("the helper probe ran with the image's kind labels:\n%s", got)
	}

	// Every other helper (the volume copies' tar, the image copy's pigz)
	// is a docker run built by helperRun too: none is spelled out.
	src, err := os.ReadFile("carry.go")
	if err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`"run", "--rm"`).FindAllIndex(src, -1); len(m) != 1 {
		t.Errorf(`carry.go spells out "run", "--rm" %d times, want once, in helperRun`, len(m))
	}
	if n := strings.Count(string(src), "helperRun("); n < 8 {
		t.Errorf("carry.go calls helperRun %d times, want its 7 helpers and the definition", n)
	}
}
