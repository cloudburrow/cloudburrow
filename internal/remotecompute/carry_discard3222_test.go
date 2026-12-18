package remotecompute

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// discardLayersScript drops the content store's layers only when every
// image is unpacked, through containerd's own prune (so its metadata stays
// whole), and says how much the store held before and after; an image
// that is not unpacked, a failing images check or a node without ctr keeps
// everything (#3222). It runs against a fake ctr and du here; the real
// node's run is in the PR (978 MiB to 480 KiB in a default instance's
// node, every image still unpacked, the instance up again after).
func TestDiscardLayersScriptPrunesOnlyWhenEveryImageIsUnpacked3222(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fakes are shell scripts")
	}
	const header = "REF TYPE DIGEST STATUS SIZE UNPACKED\n"
	for _, tc := range []struct {
		name, check string
		checkFails  bool
		noCtr       bool
		want        string
		prune       bool
	}{
		{name: "all unpacked", check: header +
			"docker.io/a:1 application/vnd.oci.image.index.v1+json sha256:aa complete (4/4) 18.1 MiB/18.1 MiB true\n" +
			"registry.k8s.io/b:2 application/vnd.oci.image.manifest.v1+json sha256:bb complete (2/2) 258.8 KiB/258.8 KiB true\n",
			want: "discarded 1001472 480", prune: true},
		{name: "none listed", check: header, want: "discarded 1001472 480", prune: true},
		{name: "one packed", check: header +
			"docker.io/a:1 application/vnd.oci.image.index.v1+json sha256:aa complete (4/4) 18.1 MiB/18.1 MiB true\n" +
			"docker.io/c:3 application/vnd.oci.image.index.v1+json sha256:cc complete (4/4) 20.2 MiB/20.2 MiB false\n",
			want: "kept: an image is not unpacked"},
		{name: "check fails", checkFails: true, want: "kept: images check failed"},
		{name: "no ctr", noCtr: true, want: "kept: no ctr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			if !tc.noCtr {
				exit := "0"
				if tc.checkFails {
					exit = "1"
				}
				ctr := "#!/bin/sh\necho \"ctr $*\" >> " + calls + "\n" +
					"case \"$*\" in\n" +
					"  *'images check'*) cat " + filepath.Join(dir, "check") + "; exit " + exit + " ;;\n" +
					"  *'content prune references'*) touch " + filepath.Join(dir, "pruned") + " ;;\n" +
					"  *) exit 1 ;;\n" +
					"esac\n"
				if err := os.WriteFile(filepath.Join(dir, "ctr"), []byte(ctr), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "check"), []byte(tc.check), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			du := "#!/bin/sh\nif [ -e " + filepath.Join(dir, "pruned") + " ]; then printf '480\\t%s\\n' \"$2\"; else printf '1001472\\t%s\\n' \"$2\"; fi\n"
			if err := os.WriteFile(filepath.Join(dir, "du"), []byte(du), 0o755); err != nil {
				t.Fatal(err)
			}
			// The fakes first; the system's for the rest (awk, cut,
			// printf). A system ctr would be found after a missing fake,
			// so "no ctr" runs with the fakes' directory and the
			// system's tools alone, without a ctr on either.
			path := dir + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin"
			if tc.noCtr {
				for _, d := range []string{"/usr/bin", "/bin"} {
					if _, err := os.Stat(filepath.Join(d, "ctr")); err == nil {
						t.Skipf("%s has a ctr", d)
					}
				}
			}
			cmd := exec.Command("sh", "-c", discardLayersScript)
			cmd.Env = []string{"PATH=" + path}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("the script failed: %v\n%s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Errorf("the script printed %q, want %q", got, tc.want)
			}
			b, _ := os.ReadFile(calls)
			pruned := strings.Contains(string(b), "ctr -n k8s.io content prune references")
			if pruned != tc.prune {
				t.Errorf("prune ran: %v, want %v (calls:\n%s)", pruned, tc.prune, b)
			}
			if tc.prune && strings.Contains(string(b), "--async") {
				t.Errorf("the prune is asynchronous, so the move could start copying the layers it drops:\n%s", b)
			}
		})
	}
}

// A move discards the unpacked layers of the instance's own cluster's
// nodes only, after quiesce has stopped their pods, and says how much it
// left out; a Kubernetes Engine node pool's node keeps its layers (an
// upgrade exports its loaded images), and a container that is not a kind
// node is neither quiesced nor pruned (#3222).
func TestQuiesceDiscardsTheInstanceNodesLayersAlone3222(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake docker is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := `#!/bin/sh
printf '%s\0%s\0' "$2" "$5" >> "` + dir + `/calls"
case "$5" in
  *"content prune references"*) echo "discarded 1001472 480" ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	node := func(id, cluster string) containerInfo {
		var ct containerInfo
		ct.ID = id
		ct.Config.Labels = map[string]string{}
		if cluster != "" {
			ct.Config.Labels["io.x-k8s.kind.cluster"] = cluster
		}
		return ct
	}
	var steps []string
	c := &Carry{o: CarryOptions{
		Instance: "cbwalk",
		Clusters: []string{"cloudburrow-cbwalk", "cloudburrow-cbwalk-gke-a"},
		Docker:   bin,
		Progress: func(step, msg string) { steps = append(steps, step+": "+msg) },
	}}
	c.containers = []containerInfo{node("main", "cloudburrow-cbwalk"), node("gke", "cloudburrow-cbwalk-gke-a"), node("plain", "")}
	for _, id := range []string{"main", "gke", "plain"} {
		c.quiesce(context.Background(), id)
	}
	b, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	var quiesced, discarded, order []string
	f := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	for i := 0; i+1 < len(f); i += 2 {
		id, body := f[i], f[i+1]
		order = append(order, id)
		switch {
		case body == quiesceScript:
			quiesced = append(quiesced, id)
		case body == discardLayersScript:
			discarded = append(discarded, id)
		default:
			t.Errorf("unexpected docker call in %s: %q", id, body)
		}
	}
	if strings.Join(quiesced, ",") != "main,gke" {
		t.Errorf("quiesced %v, want main and gke", quiesced)
	}
	if strings.Join(discarded, ",") != "main" {
		t.Errorf("discarded the layers of %v, want main's alone", discarded)
	}
	// The order in the node: the pods stopped, then the layers dropped.
	if len(order) < 2 || order[0] != "main" || order[1] != "main" || f[1] != quiesceScript {
		t.Errorf("main's layers were not dropped after its pods stopped: calls in %v", order)
	}
	want := "stop: Left out 977.5 MiB of image layers the node has unpacked already; it runs its images from the unpacked copies"
	if len(steps) != 1 || steps[0] != want {
		t.Errorf("the move's steps say %q, want %q", steps, want)
	}
}
