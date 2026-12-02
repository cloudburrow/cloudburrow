package sparkproc

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostmount"
)

// With remote compute (#2209) the docker CLI here drives the Docker of a
// remote host, where a bind mount (`-v /path:/dst`) would name the host's
// own filesystem. A Dataproc cluster's containers bind dozens of paths of
// this machine (its directory's scripts, configuration, jobs, warehouse and
// hosts file; the event logs its History Server reads; its nodes' disks;
// the connector jars), and so do a batch's or session's Spark container
// (the event logs). remoteFS turns each such -v into a volume on the host
// as each container is created (remoteArgs), by what the path is:
//
//   - a registered tree (a cluster's directory, an event log directory) is
//     one volume (hostmount.Tree), pushed before every docker run and exec
//     so a container sees this machine's files as they are now, and the
//     -v of any path in it mounts that entry of the volume;
//   - a path under a disk root (Docker.Disks, a cluster's disks) is a
//     volume of its own that stays on the host (hostmount.Cache): an HDFS
//     DataNode's blocks are the node's, never this machine's;
//   - any other path of this machine (a jar, a component's files) is
//     carried read-only, or as a cache when the container may write it.
//
// With local compute remoteArgs returns the arguments unchanged.
type remoteFS struct {
	mu    sync.Mutex
	trees map[string]*hostmount.Mount // by the tree's path here
	disks map[string]bool             // disk roots
}

// bindRE is a -v of an absolute path of this machine onto an absolute path
// of the container, with docker's options (ro, rw, z, ...).
var bindRE = regexp.MustCompile(`^(/[^:]*):(/[^:]*)(?::([a-zA-Z,]+))?$`)

// addTree registers dir (a directory here) as a tree, its volume made and
// filled now; except are top-level names under it left out (registered
// trees of their own, or files written in place). It returns nil with local
// compute.
func (d *Docker) addTree(ctx context.Context, dir string, except ...string) (*hostmount.Mount, error) {
	if !hostmount.Remote() || dir == "" {
		return nil, nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	d.rfs.mu.Lock()
	defer d.rfs.mu.Unlock()
	if m := d.rfs.trees[abs]; m != nil {
		return m, nil
	}
	m, err := hostmount.Tree(ctx, abs, except...)
	if err != nil {
		return nil, err
	}
	if d.rfs.trees == nil {
		d.rfs.trees = map[string]*hostmount.Mount{}
	}
	d.rfs.trees[abs] = m
	return m, nil
}

// tree is the registered tree of dir, or nil.
func (d *Docker) tree(dir string) *hostmount.Mount {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	d.rfs.mu.Lock()
	defer d.rfs.mu.Unlock()
	return d.rfs.trees[abs]
}

// dropTree forgets every tree and disk root at or under dir, and removes
// the volumes of every path at or under it on the host.
func (d *Docker) dropTree(ctx context.Context, dir string) {
	abs, err := filepath.Abs(dir)
	if err != nil || dir == "" {
		return
	}
	d.rfs.mu.Lock()
	for root := range d.rfs.trees {
		if within(abs, root) {
			delete(d.rfs.trees, root)
		}
	}
	for root := range d.rfs.disks {
		if within(abs, root) {
			delete(d.rfs.disks, root)
		}
	}
	d.rfs.mu.Unlock()
	if err := hostmount.DropUnder(ctx, abs); err != nil {
		d.logf("spark: %v", err)
	}
}

// addDiskRoot registers root: each path under it a container mounts is a
// volume kept on the host.
func (d *Docker) addDiskRoot(root string) {
	if !hostmount.Remote() || root == "" {
		return
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return
	}
	d.rfs.mu.Lock()
	defer d.rfs.mu.Unlock()
	if d.rfs.disks == nil {
		d.rfs.disks = map[string]bool{}
	}
	d.rfs.disks[abs] = true
}

// within reports whether p is root or under it.
func within(root, p string) bool {
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
}

// resolve is how a container mounts the path src of this machine: the
// longest registered tree holding it, or a disk root's, or neither.
func (d *Docker) resolve(src string) (tree *hostmount.Mount, rel string, disk bool) {
	d.rfs.mu.Lock()
	defer d.rfs.mu.Unlock()
	best := ""
	for root, m := range d.rfs.trees {
		if within(root, src) && len(root) > len(best) {
			best, tree = root, m
		}
	}
	diskRoot := ""
	for root := range d.rfs.disks {
		if within(root, src) && len(root) > len(diskRoot) {
			diskRoot = root
		}
	}
	if diskRoot != "" && len(diskRoot) >= len(best) {
		return nil, "", true
	}
	if tree != nil {
		r, _ := filepath.Rel(best, src)
		if r == "." {
			r = ""
		}
		return tree, filepath.ToSlash(r), false
	}
	return nil, "", false
}

// pushTrees sends every registered tree's changes to the host.
func (d *Docker) pushTrees(ctx context.Context) error {
	d.rfs.mu.Lock()
	trees := make([]*hostmount.Mount, 0, len(d.rfs.trees))
	for _, m := range d.rfs.trees {
		trees = append(trees, m)
	}
	d.rfs.mu.Unlock()
	for _, m := range trees {
		if err := m.Push(ctx); err != nil {
			return err
		}
	}
	return nil
}

// remoteArgs are args (a docker command line) as the compute host runs
// them: before a run, create or exec the trees are pushed, and a run's or
// create's every -v of a path of this machine mounts its volume instead.
func (d *Docker) remoteArgs(ctx context.Context, args []string) ([]string, error) {
	if len(args) == 0 || !hostmount.Remote() {
		return args, nil
	}
	switch args[0] {
	case "run", "create", "exec":
	default:
		return args, nil
	}
	if err := d.pushTrees(ctx); err != nil {
		return nil, err
	}
	if args[0] == "exec" {
		return args, nil
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if (a != "-v" && a != "--volume") || i+1 >= len(args) {
			out = append(out, a)
			continue
		}
		g := bindRE.FindStringSubmatch(args[i+1])
		if g == nil {
			// A named volume, or not a mount of this machine's path.
			out = append(out, a)
			continue
		}
		i++
		src, dst := filepath.Clean(g[1]), g[2]
		readonly := false
		for _, o := range strings.Split(g[3], ",") {
			readonly = readonly || o == "ro"
		}
		mount, err := d.remoteMount(ctx, src, dst, readonly)
		if err != nil {
			return nil, err
		}
		out = append(out, mount...)
	}
	return out, nil
}

// remoteMount is the mount of src at dst on the compute host.
func (d *Docker) remoteMount(ctx context.Context, src, dst string, readonly bool) ([]string, error) {
	tree, rel, disk := d.resolve(src)
	switch {
	case tree != nil:
		return tree.Sub(rel, dst, readonly), nil
	case disk:
		if err := os.MkdirAll(src, 0o755); err != nil {
			return nil, err
		}
		m, err := hostmount.Bind(ctx, src, dst, hostmount.Cache)
		if err != nil {
			return nil, err
		}
		return m.Args(), nil
	}
	mode := hostmount.Cache
	if readonly {
		mode = hostmount.ReadOnly
	}
	m, err := hostmount.Bind(ctx, src, dst, mode)
	if err != nil {
		return nil, fmt.Errorf("mount %s in a Spark container: %w", src, err)
	}
	return m.Args(), nil
}

// SyncHistory brings the batches' and sessions' event logs the compute
// host holds back here (and sends those written here, a Persistent History
// Server's), for the Spark UI's lookups and the copies to Cloud Storage.
// It does nothing with local compute.
func (d *Docker) SyncHistory(ctx context.Context) error {
	if d.History == "" {
		return nil
	}
	return d.tree(d.History).Sync(ctx)
}

// SyncHistory is Docker.SyncHistory for the cluster's own event logs.
func (c *Cluster) SyncHistory(ctx context.Context) error {
	return c.d.tree(c.HistoryDir()).Sync(ctx)
}

// remoteTrees registers the cluster's trees on a remote compute host: its
// directory (without its own event logs, its disks, or the hosts file,
// which writeHostsLocked writes in place), its event logs, and its disks.
func (c *Cluster) remoteTrees(ctx context.Context) error {
	if !hostmount.Remote() {
		return nil
	}
	if _, err := c.d.addTree(ctx, c.HistoryDir()); err != nil {
		return err
	}
	if _, err := c.d.addTree(ctx, c.dir, "history", "disks", "hosts"); err != nil {
		return err
	}
	c.d.addDiskRoot(c.diskRoot())
	return nil
}

// writeRemoteHosts writes the hosts file into the cluster's tree on a
// remote compute host, in place. It does nothing with local compute.
func (c *Cluster) writeRemoteHosts(data []byte) error {
	if c.d == nil || !hostmount.Remote() {
		return nil
	}
	t := c.d.tree(c.dir)
	if t == nil {
		return nil
	}
	rel, err := filepath.Rel(c.dir, c.addrs.hosts)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return t.WriteInPlace(ctx, rel, data)
}

// forwardWait is how long waitForwarded waits.
var forwardWait = 30 * time.Second

// waitForwarded waits until addr (a port a container publishes on the
// host's loopback, as `docker port` names it) answers here. With remote
// compute the instance's mirror forwards each published port to this
// machine's loopback once it sees it (internal/remotecompute), a scan
// later than docker publishes it; with local compute it is there already.
func waitForwarded(ctx context.Context, addr string) error {
	if !hostmount.Remote() || addr == "" {
		return nil
	}
	deadline := time.Now().Add(forwardWait)
	for {
		c, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = c.Close()
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("the compute host's port %s is not forwarded to this machine: %v", addr, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
