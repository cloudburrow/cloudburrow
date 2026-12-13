package images

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fileNode stands in for one node with a filesystem: docker cp writes a
// file, stat and ctr's import need it, rm removes it. Each import waits
// until `copies` copies have been made, so concurrent importers are all
// past their copy before any imports and removes its file: the order in
// which main run 49075073682's served 23/28, served 8/28 and gke 2/32 lost
// a GKE node's kube-proxy or CoreDNS archive to the other importer's rm.
type fileNode struct {
	mu       sync.Mutex
	cond     *sync.Cond
	files    map[string]int
	copies   int
	want     int
	imported bool
}

func newFileNode(want int) *fileNode {
	n := &fileNode{files: map[string]int{}, want: want}
	n.cond = sync.NewCond(&n.mu)
	return n
}

func (n *fileNode) Run(_ context.Context, name string, args ...string) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := name + " " + strings.Join(args, " ")
	last := args[len(args)-1]
	switch {
	case strings.HasPrefix(c, "docker cp "):
		b, err := os.ReadFile(args[1])
		if err != nil {
			return "", err
		}
		_, path, _ := strings.Cut(args[2], ":")
		n.files[path] = len(b)
		n.copies++
		n.cond.Broadcast()
		return "", nil
	case strings.Contains(c, " stat -c %s "):
		size, ok := n.files[last]
		if !ok {
			return "", errors.New("stat: cannot statx '" + last + "': No such file or directory")
		}
		return strconv.Itoa(size), nil
	case strings.Contains(c, " images import "):
		for n.copies < n.want {
			n.cond.Wait()
		}
		if _, ok := n.files[last]; !ok {
			return "", errors.New("ctr: open " + last + ": no such file or directory")
		}
		n.imported = true
		return "unpacking ref (sha256:abc)...done\n", nil
	case strings.Contains(c, " rm -f "):
		delete(n.files, last)
		return "", nil
	case strings.Contains(c, " images ls name=="), strings.Contains(c, " images ls -q"):
		return "", nil
	case strings.Contains(c, " crictl inspecti "):
		if !n.imported {
			return "", os.ErrNotExist
		}
		return "{}", nil
	}
	return "", nil
}

// Two importers of the same image into the same node at once (`up`'s
// offline cache and the harness's egress block) each copy, check, import
// and remove a file of their own: neither finds its copy gone.
func TestImportArchiveIntoConcurrentImportersOfOneImage(t *testing.T) {
	const importers = 2
	node := newFileNode(importers)
	archive := archiveFile(t)
	errs := make(chan error, importers)
	for range importers {
		go func() {
			errs <- (&Loader{Runner: node}).ImportArchiveInto(context.Background(), "node-1", archive, testRef)
		}()
	}
	for range importers {
		if err := <-errs; err != nil {
			t.Errorf("concurrent import: %v", err)
		}
	}
	if len(node.files) != 0 {
		t.Errorf("left archives in the node: %v", node.files)
	}
}

// Each import's file is named for its reference and for itself.
func TestImportPathIsPerImport(t *testing.T) {
	a, b := importPath(testRef), importPath(testRef)
	if a == b {
		t.Fatalf("two imports of %s share %s", testRef, a)
	}
	for _, p := range []string{a, b} {
		if !strings.HasPrefix(p, "/var/cloudburrow-import-") || !strings.HasSuffix(p, ".tar") {
			t.Errorf("importPath = %s", p)
		}
	}
}
