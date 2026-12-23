package sparkproc

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// A Dataproc cluster (#2162) is a Spark standalone cluster in Docker: a
// master node (the standalone Master and the Spark History Server, as a
// Dataproc master runs the History Server) and one container a worker,
// on a network created --internal whose one other peer is the relay of a
// workload's (relay.py): the connector's BigQuery endpoints, and the
// master's web interfaces published on the host's loopback. A job is a
// driver container on that network, spark-submit in client mode against
// the master, its event log in the cluster's history directory, which
// the History Server reads.
//
// Dataproc runs Spark on YARN; a local cluster runs Spark's own
// standalone scheduler, which needs no Hadoop daemons: a job's
// application, its executors on the workers and their logs are Spark's
// either way.

// ClusterSpec is a cluster to start.
type ClusterSpec struct {
	// ID is the cluster's UUID; Name its name, its nodes' host names'
	// prefix (NAME-m, NAME-w-0, ..., NAME-sw-0, ...), as Dataproc names
	// its instances.
	ID, Name string
	// Project and Location are the cluster's.
	Project, Location string
	// ImageVersion is the cluster's image version, MAJOR.MINOR.
	ImageVersion string
	// Workers is the number of primary worker nodes; 0 is a single node
	// cluster, whose master runs a worker too.
	Workers int
	// SecondaryWorkers is the number of secondary worker nodes
	// (NAME-sw-N): processing only, as Dataproc's ("Secondary workers do
	// not store data. They only function as processing nodes."), so a
	// Spark worker and a YARN NodeManager, no HDFS DataNode.
	SecondaryWorkers int
	// WorkerCores and WorkerMemory are each worker's (0 and "": 2 and
	// 2g).
	WorkerCores  int
	WorkerMemory string
	// Properties are the cluster's Spark properties
	// (softwareConfig.properties' spark: ones, unprefixed), every job's
	// defaults.
	Properties map[string]string
	// HistoryOnly starts the History Server alone, on no workers: the
	// instance's own, which serves the Spark UI of batches and sessions.
	HistoryOnly bool
	// HistoryBase is the path the History Server is reached at through
	// the API's proxy (spark.ui.proxyBase).
	HistoryBase string
	// GatewayBase is the cluster's Component Gateway path (ending in
	// /), under which the components' web interfaces are served.
	GatewayBase string
	// Components are the optional components the cluster runs
	// (ComponentTrino, ...).
	Components []string
	// ConfProperties are the cluster's properties of its other engines'
	// files, prefixed as softwareConfig.properties has them (core:,
	// mapred:, hive:, pig:, trino:, flink:).
	ConfProperties map[string]string
	// IcebergVersion is the ICEBERG component's version
	// (dataproc:dataproc.iceberg.version, "" for the image's default).
	IcebergVersion string
	// RangerPassword is the RANGER component's admin password, decrypted
	// from dataproc:ranger.admin.password.uri.
	RangerPassword string
	// BootDiskGB is the primary workers' boot disk size (a single node
	// cluster's master's), each DataNode's capacity; 0 is
	// DefaultBootDiskGB.
	BootDiskGB int
	// Masters is the number of masters: 1, or 3 for a High Availability
	// cluster (0 is 1).
	Masters int
	// LocalSSDs is the number of local SSDs of the primary workers (a
	// single node cluster's master's), where their DataNodes and
	// NodeManagers keep HDFS's blocks and YARN's scratch;
	// LocalSSDsUnmounted is dataproc:dataproc.localssd.mount.enable=false,
	// which leaves them unused.
	LocalSSDs          int
	LocalSSDsUnmounted bool
}

// Cluster is a running cluster.
type Cluster struct {
	d       *Docker
	spec    ClusterSpec
	rt      Runtime
	version string
	jar     string

	dir, network, relay, master string
	label                       string
	history                     string // the event logs' host directory
	stopRelay                   func()
	// published are the relay's host ports from the instance's range
	// (#2376), freed by Delete.
	published []int

	mu          sync.Mutex
	workers     []string // primary worker container names (-w-N), in order
	secondaries []string // secondary worker container names (-sw-N), in order
	extras      []string // the components' containers, in start order
	masters     []string // a High Availability cluster's -m-1 and -m-2 nodes
	stopped     bool
	gone        bool

	// addrs are the nodes' fixed addresses on the cluster's network
	// (createNetwork, allocNode), guarded by addrMu: a node is added
	// under mu, and its components look its hosts file up.
	addrMu sync.Mutex
	addrs  *nodeAddrs

	// lakeMounts and lakeProps are the table formats' jars' mounts and
	// Spark properties (setupLake).
	lakeMounts []string
	lakeProps  map[string]string

	// singleNM is set once a single node cluster's NodeManager runs.
	singleNM bool

	hiveMu sync.Mutex
	hiveUp bool

	// groups are the driver node groups' instances by group ID, and
	// groupNodes each instance's container.
	groups     map[string][]string
	groupNodes map[string]string
}

// nodeAlias is a node's host name on the cluster's network.
func (c *Cluster) nodeAlias(i int) string {
	if i < 0 {
		return c.masterAlias(0)
	}
	return c.groupAlias("w", i)
}

// groupAlias is the host name of node i of the worker group ("w" the
// primary workers, "sw" the secondary ones): NAME-w-i or NAME-sw-i, the
// instance's name in the API's workerConfig or secondaryWorkerConfig
// instanceNames.
func (c *Cluster) groupAlias(group string, i int) string {
	return fmt.Sprintf("%s-%s-%d", c.spec.Name, group, i)
}

// workerAlias is the host name of a worker's container (base-w-i or
// base-sw-i): NAME-w-i or NAME-sw-i.
func (c *Cluster) workerAlias(container string) string {
	return c.spec.Name + strings.TrimPrefix(container, strings.TrimSuffix(c.master, "-m"))
}

// allWorkersLocked are the primary workers' containers, then the
// secondary workers'.
func (c *Cluster) allWorkersLocked() []string {
	return append(append([]string(nil), c.workers...), c.secondaries...)
}

// HistoryDir is the host directory of the cluster's event logs, which
// its History Server reads (and the Dataproc API fills from Cloud
// Storage, for a Persistent History Server).
func (c *Cluster) HistoryDir() string {
	if c.history != "" {
		return c.history
	}
	return filepath.Join(c.dir, "history")
}

// Workers is the number of worker containers, primary and secondary.
func (c *Cluster) Workers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.workers) + len(c.secondaries)
}

// clusterRuntime is the image version's runtime, with the image that
// carries R as well as Python (every cluster image runs SparkR jobs).
func (d *Docker) clusterRuntime(version string) (Runtime, bool) {
	rt, ok := d.Clusters[version]
	if !ok || rt.Connector == nil {
		return Runtime{}, false
	}
	if rt.RImage != "" {
		rt.Image = rt.RImage
	}
	return rt, rt.Image != ""
}

// StartCluster starts spec's nodes and returns once its master answers.
func (d *Docker) StartCluster(ctx context.Context, spec ClusterSpec) (_ *Cluster, err error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, &Unavailable{Msg: "docker is not on PATH: Dataproc clusters run in local Spark containers"}
	}
	var rt Runtime
	version := spec.ImageVersion
	if spec.HistoryOnly {
		var ok bool
		rt, version, ok = d.runtime(Job{})
		if !ok {
			return nil, &Unavailable{Msg: "the Spark runner serves no default runtime"}
		}
	} else {
		var ok bool
		if rt, ok = d.clusterRuntime(version); !ok {
			return nil, &Unavailable{Msg: "the Spark runner serves no image version " + version}
		}
	}
	jar, err := rt.Connector(ctx)
	if err != nil {
		return nil, &Unavailable{Msg: "the BigQuery connector for Spark is not available: " + err.Error()}
	}
	if rt.Python != nil && !spec.HistoryOnly {
		// The image version's Python (#2490), on its nodes and so in
		// every image built on theirs (the Jupyter component's).
		image, err := d.nodeImage(ctx, rt.Image, rt.Python)
		if err != nil {
			return nil, &Unavailable{Msg: "the cluster's node image: " + err.Error()}
		}
		rt.Image = image
	}
	rest, storage := d.BigQuery(), d.Storage()
	if rest == "" || storage == "" {
		return nil, &Unavailable{Msg: "the instance's BigQuery REST and Storage API ports are not live"}
	}
	c := &Cluster{d: d, spec: spec, rt: rt, version: version, jar: jar, label: d.instanceLabel()}
	defer func() {
		if err != nil {
			c.Delete()
		}
	}()
	if c.dir, err = os.MkdirTemp(d.Tmp, "cb-dpc-"); err != nil {
		return nil, err
	}
	if spec.HistoryOnly && d.History != "" {
		// The instance's History Server reads the batches' and sessions'
		// event logs.
		c.history = d.History
	}
	for _, name := range []string{"relay.py", "run.sh", "node.sh", "eco.sh", "hivenode.sh", "nodemanager.sh", "hdfs.sh"} {
		b, _ := assets.ReadFile("assets/" + name)
		if err := os.WriteFile(filepath.Join(c.dir, name), b, 0o644); err != nil {
			return nil, err
		}
	}
	if err := writeTLS(filepath.Join(c.dir, "tls")); err != nil {
		return nil, err
	}
	for _, sub := range []string{"history", "jobs", "warehouse", "shared"} {
		if err := os.MkdirAll(filepath.Join(c.dir, sub), 0o777); err != nil {
			return nil, err
		}
		_ = os.Chmod(filepath.Join(c.dir, sub), 0o777)
	}
	_ = filepath.Walk(filepath.Join(c.dir, "tls"), func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
	_ = os.Chmod(c.dir, 0o755)
	if err := c.remoteTrees(ctx); err != nil {
		return nil, &Unavailable{Msg: err.Error()}
	}

	suffix := nameSafe.ReplaceAllString(strings.ToLower(spec.ID), "-")
	if len(suffix) > 12 {
		suffix = suffix[:12]
	}
	base := "cb-dpc-" + strings.Trim(suffix, "-")
	c.network, c.relay, c.master = base+"-net", base+"-relay", base+"-m"

	if err := c.writeConf(filepath.Join(c.dir, "conf"), nil, nil); err != nil {
		return nil, err
	}
	hosts := []string{rest, storage}
	gcs := ""
	if d.GCS != nil {
		gcs = d.GCS()
	}
	if gcs != "" {
		hosts = append(hosts, gcs)
	}
	targets, stop, err := d.hostTargets(ctx, hosts...)
	if err != nil {
		return nil, &Unavailable{Msg: err.Error()}
	}
	restTarget, storageTarget := targets[0], targets[1]
	c.stopRelay = stop
	if err := c.createNetwork(ctx); err != nil {
		return nil, err
	}
	alias := c.nodeAlias(-1)
	relayArgs := []string{"run", "-d", "--name", c.relay, "--label", c.label, "-v", c.dir + ":/cb:ro", "--entrypoint", "python3"}
	if !d.desktop {
		relayArgs = append(relayArgs, "--add-host", "host.docker.internal:host-gateway")
	}
	// The History Server (18080), the master's web UI (18088) and the
	// components' web ports; and the instance's Cloud Storage, for the
	// Hadoop connector, on gcsPort.
	relays := []string{alias + ":18080", alias + ":18088"}
	publish := []string{"18080", "18088"}
	for _, comp := range spec.Components {
		if p, ok := componentPorts[comp]; ok {
			publish = append(publish, p.listen)
			relays = append(relays, p.listen+"="+alias+":"+p.port)
		}
	}
	if c.yarnEnabled() {
		for _, p := range yarnPorts {
			publish = append(publish, p.port)
			target := alias
			if p.key == "yarn" {
				// The active ResourceManager's (of each master's on a
				// High Availability cluster).
				target = strings.Join(c.resourceManagers(), "|")
			}
			relays = append(relays, target+":"+p.port)
		}
	}
	if len(targets) > 2 {
		relays = append(relays, gcsPort+"=@"+targets[2])
	}
	// The host ports come from the instance's range when it has one
	// (#2376), and go back to it with the cluster (Delete).
	published, out, err := portrange.RunPublishing("127.0.0.1", publish, func(pubs []string) (string, error) {
		a := append([]string(nil), relayArgs...)
		for _, pub := range pubs {
			a = append(a, "-p", pub)
		}
		a = append(append(a, rt.Image, "/cb/relay.py", restTarget, storageTarget), relays...)
		return d.docker(ctx, a...)
	}, func() { _, _ = d.docker(context.Background(), "rm", "-f", "-v", c.relay) })
	if err != nil {
		return nil, &Unavailable{Msg: "start the cluster's relay: " + out}
	}
	c.published = published
	if err := d.waitReady(ctx, c.relay); err != nil {
		return nil, &Unavailable{Msg: err.Error()}
	}
	if out, err := d.docker(ctx, "network", "connect", "--alias", restHost, "--alias", storageHost, c.network, c.relay); err != nil {
		return nil, &Unavailable{Msg: "connect the cluster's relay: " + out}
	}
	if err := c.setupLake(ctx); err != nil {
		return nil, err
	}
	// A --mount type=image source is not pulled by docker run (only the
	// container's own image is): the DOCKER component's dind-rootless
	// image, whose docker CLI every node mounts, must be present first.
	if image := c.dockerImage(); image != "" {
		if err := d.ensureImage(ctx, image); err != nil {
			return nil, &Unavailable{Msg: "pull the DOCKER component's image: " + err.Error()}
		}
	}
	role := "master"
	switch {
	case spec.HistoryOnly:
		role = "history"
	case spec.Workers == 0:
		role = "single"
	}
	if err := c.startNode(ctx, c.master, alias, role); err != nil {
		return nil, err
	}
	if err := c.waitLog(ctx, c.master, regexp.MustCompile(`Bound HistoryServer|HistoryServer.*started|Started HistoryServer`), 3*time.Minute); err != nil {
		return nil, err
	}
	if !spec.HistoryOnly {
		if err := c.startDockerd(ctx, c.master); err != nil {
			return nil, err
		}
	}
	if !spec.HistoryOnly {
		if err := c.waitLog(ctx, c.master, regexp.MustCompile(`I have been elected leader|Starting Spark master`), 3*time.Minute); err != nil {
			return nil, err
		}
		if c.yarnEnabled() {
			// HDFS first: the JobHistory Server's directories are in it.
			// It leaves safe mode once the DataNodes (Scale) report the
			// blocks a disk kept, and the JobHistory Server starts then.
			if err := c.startHDFS(ctx); err != nil {
				return nil, err
			}
			if err := c.startYARN(ctx); err != nil {
				return nil, err
			}
		}
		if err := c.Scale(ctx, spec.Workers, spec.SecondaryWorkers); err != nil {
			return nil, err
		}
		if c.yarnEnabled() {
			if err := c.waitHDFS(ctx); err != nil {
				return nil, err
			}
			if err := c.waitHistoryServers(ctx); err != nil {
				return nil, err
			}
		}
		if err := c.startComponents(ctx); err != nil {
			return nil, err
		}
	}
	d.logf("spark: cluster %s (%s) started on image version %s in %s, %d primary and %d secondary workers", spec.Name, spec.ID, version, rt.Image, spec.Workers, spec.SecondaryWorkers)
	return c, nil
}

// startNode runs a node's container, role its node.sh role.
func (c *Cluster) startNode(ctx context.Context, name, alias, role string) error {
	cores, mem := c.spec.WorkerCores, c.spec.WorkerMemory
	if cores <= 0 {
		cores = 2
	}
	if mem == "" {
		mem = "2g"
	}
	args := []string{"run", "-d", "--name", name, "--hostname", alias, "--network-alias", alias, "--label", c.label,
		"--label", "cloudburrow.dataproc.cluster=" + c.spec.ID, "--label", "cloudburrow.dataproc.node=" + alias, "--network", c.network,
		"-v", filepath.Join(c.dir, "tls") + ":/cb/tls:ro", "-v", filepath.Join(c.dir, "node.sh") + ":/cb/node.sh:ro",
		"-v", c.HistoryDir() + ":/cb/history",
		"-e", "PYSPARK_PYTHON=python3", "-e", "SPARK_LOCAL_HOSTNAME=" + alias,
		"-e", fmt.Sprintf("CB_CORES=%d", cores), "-e", "CB_MEMORY=" + mem, "-e", "CB_MASTER=" + c.nodeAlias(-1),
		"-e", "CB_HISTORY_BASE=" + c.spec.HistoryBase}
	master := -1
	if name == c.master {
		master = 0
	}
	addr, err := c.allocNode(alias, master)
	if err != nil {
		return err
	}
	args = append(args, addr...)
	args = append(args, c.lakeMounts...)
	args = append(args, c.dockerClient(true)...)
	args = append(args, "--entrypoint", "/bin/bash", c.rt.Image, "/cb/node.sh", role)
	if out, err := c.d.docker(ctx, args...); err != nil {
		c.releaseNode(alias)
		return &Unavailable{Msg: "start the cluster's node " + alias + ": " + out}
	}
	return nil
}

// waitLog waits for a line matching re in the container's output.
func (c *Cluster) waitLog(ctx context.Context, name string, re *regexp.Regexp, max time.Duration) error {
	deadline := time.Now().Add(max)
	for {
		logs, _ := c.d.docker(ctx, "logs", name)
		if re.MatchString(logs) {
			return nil
		}
		if st, _ := c.d.docker(ctx, "inspect", "-f", "{{.State.Running}}", name); st == "false" {
			return fmt.Errorf("the cluster's node %s stopped: %s", name, lastLines(logs, 20))
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("the cluster's node %s did not start: %s", name, lastLines(logs, 20))
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Scale sets the number of primary workers (NAME-w-N) to primary and of
// secondary workers (NAME-sw-N) to secondary, adding or removing each
// group's last nodes: a group's resize touches its own nodes only, as
// Dataproc's instance groups are each their own. A secondary worker is
// processing only (a Spark worker and a NodeManager, no DataNode). A
// single node cluster (0 workers) cannot be scaled.
func (c *Cluster) Scale(ctx context.Context, primary, secondary int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone {
		return errors.New("the cluster was deleted")
	}
	yarn := c.yarnEnabled()
	base := strings.TrimSuffix(c.master, "-m")
	groups := []struct {
		nodes *[]string
		tag   string
		n     int
		hdfs  bool // the group's nodes run DataNodes
	}{{&c.workers, "w", primary, true}, {&c.secondaries, "sw", secondary, false}}
	var addedDN, addedNM []string
	for _, g := range groups {
		for len(*g.nodes) < g.n {
			i := len(*g.nodes)
			name, alias := fmt.Sprintf("%s-%s-%d", base, g.tag, i), c.groupAlias(g.tag, i)
			if err := c.startNode(ctx, name, alias, "worker"); err != nil {
				return err
			}
			*g.nodes = append(*g.nodes, name)
			if err := c.startDockerd(ctx, name); err != nil {
				return err
			}
			if yarn {
				if g.hdfs {
					if err := c.startDataNode(ctx, name, alias); err != nil {
						return err
					}
					addedDN = append(addedDN, name)
				}
				if err := c.startNodeManager(ctx, name, alias); err != nil {
					return err
				}
				addedNM = append(addedNM, name)
			}
		}
	}
	if yarn && primary == 0 && c.spec.Workers == 0 && !c.singleNM {
		// A single node cluster's DataNode and NodeManager are the
		// master's.
		if err := c.startDataNode(ctx, c.master, c.nodeAlias(-1)); err != nil {
			return err
		}
		if err := c.startNodeManager(ctx, c.master, c.nodeAlias(-1)); err != nil {
			return err
		}
		c.singleNM = true
		addedDN, addedNM = append(addedDN, c.master), append(addedNM, c.master)
	}
	if yarn && len(c.workers) > primary {
		// The removed primary workers' DataNodes are decommissioned
		// first.
		var hosts []string
		for _, w := range c.workers[primary:] {
			hosts = append(hosts, c.workerAlias(w))
		}
		if err := c.decommissionLocked(ctx, hosts, 3*time.Minute); err != nil {
			return err
		}
		defer c.clearExcludedLocked(context.Background())
	}
	for _, g := range groups {
		for len(*g.nodes) > g.n {
			last := (*g.nodes)[len(*g.nodes)-1]
			alias := c.workerAlias(last)
			if yarn {
				rm := []string{"rm", "-f", "-v", nodeManager(last)}
				if g.hdfs {
					rm = append(rm, dataNode(last))
				}
				_, _ = c.d.docker(context.Background(), rm...)
			}
			if c.dockerImage() != "" {
				_, _ = c.d.docker(context.Background(), "rm", "-f", "-v", dockerd(last))
			}
			_, _ = c.d.docker(context.Background(), "rm", "-f", "-v", last)
			if yarn {
				// The node's disk goes with it.
				c.d.removeDir(c.disk(alias))
			}
			// And its address and name, as a deleted VM's.
			c.releaseNode(alias)
			*g.nodes = (*g.nodes)[:len(*g.nodes)-1]
		}
	}
	for _, w := range c.allWorkersLocked() {
		if err := c.waitLog(ctx, w, regexp.MustCompile(`Successfully registered with master`), 3*time.Minute); err != nil {
			return err
		}
	}
	if err := c.waitDataNodes(ctx, addedDN); err != nil {
		return err
	}
	return c.waitNodeManagers(ctx, addedNM)
}

// nodes are every container of the cluster, the relay first.
func (c *Cluster) nodesLocked() []string {
	nodes := append(append(append(append([]string{c.relay, c.master}, c.masters...), c.allWorkersLocked()...), c.extras...), c.groupContainersLocked()...)
	return append(append(append(nodes, c.dataNodesLocked()...), c.nodeManagersLocked()...), c.dockerdsLocked()...)
}

// Stop stops the cluster's containers, keeping them.
func (c *Cluster) Stop(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	args := append([]string{"stop", "-t", "10"}, c.nodesLocked()...)
	if out, err := c.d.docker(ctx, args...); err != nil {
		return errors.New("stop the cluster's nodes: " + out)
	}
	c.stopped = true
	return nil
}

// Start starts a stopped cluster's containers again: with HDFS, the
// nodes and the NameNode and DataNodes first (their data as the cluster
// left it), the rest once HDFS is out of safe mode.
func (c *Cluster) Start(ctx context.Context) error {
	c.mu.Lock()
	nodes := c.nodesLocked()
	workers := c.allWorkersLocked()
	var first []string
	if c.hdfsEnabled() {
		first = c.hdfsFirstLocked()
	}
	c.mu.Unlock()
	since := time.Now().Add(-5 * time.Second).UTC().Format(time.RFC3339)
	if len(first) > 0 {
		if out, err := c.d.docker(ctx, append([]string{"start"}, first...)...); err != nil {
			return errors.New("start the cluster's nodes: " + out)
		}
		if err := c.waitSince(ctx, c.nameNode(), since, `CLOUDBURROW HDFS READY`); err != nil {
			return err
		}
		started := map[string]bool{}
		for _, n := range first {
			started[n] = true
		}
		var rest []string
		for _, n := range nodes {
			if !started[n] {
				rest = append(rest, n)
			}
		}
		nodes = rest
	}
	args := append([]string{"start"}, nodes...)
	if out, err := c.d.docker(ctx, args...); err != nil {
		return errors.New("start the cluster's nodes: " + out)
	}
	if err := c.d.waitReady(ctx, c.relay); err != nil {
		return err
	}
	if !c.spec.HistoryOnly {
		for _, w := range workers {
			if err := c.waitSince(ctx, w, since, `Successfully registered with master`); err != nil {
				return err
			}
		}
	}
	c.mu.Lock()
	c.stopped = false
	c.mu.Unlock()
	return nil
}

func (c *Cluster) waitSince(ctx context.Context, name, since, pattern string) error {
	re := regexp.MustCompile(pattern)
	deadline := time.Now().Add(3 * time.Minute)
	for {
		logs, _ := c.d.docker(ctx, "logs", "--since", since, name)
		if re.MatchString(logs) {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("the cluster's node %s did not start again: %s", name, lastLines(logs, 20))
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// Delete removes the cluster's containers, network and directory.
func (c *Cluster) Delete() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone {
		return
	}
	c.gone = true
	bg := context.Background()
	if c.relay != "" {
		args := append([]string{"rm", "-f", "-v"}, c.nodesLocked()...)
		_, _ = c.d.docker(bg, args...)
		// Drivers still running.
		if out, err := c.d.docker(bg, "ps", "-aq", "--filter", "label=cloudburrow.dataproc.cluster="+c.spec.ID); err == nil {
			for _, id := range strings.Fields(out) {
				_, _ = c.d.docker(bg, "rm", "-f", "-v", id)
			}
		}
	}
	if c.network != "" {
		_, _ = c.d.docker(bg, "network", "rm", c.network)
	}
	if c.stopRelay != nil {
		c.stopRelay()
	}
	portrange.FreeAll(c.published)
	if c.dir != "" {
		// On a remote compute host, the volumes of the cluster's
		// directory, its own event logs and its disks under it.
		c.d.dropTree(bg, c.dir)
		_ = os.RemoveAll(c.dir)
	}
}

// Web is the cluster's web interfaces on the host: "history" the Spark
// History Server's address, "master" the standalone master's UI.
func (c *Cluster) Web(ctx context.Context) map[string]string {
	out := map[string]string{}
	ports := map[string]string{"history": "18080", "master": "18088"}
	if c.yarnEnabled() {
		for _, p := range yarnPorts {
			ports[p.key] = p.port
		}
	}
	for _, comp := range c.spec.Components {
		if p, ok := componentPorts[comp]; ok {
			ports[p.key] = p.listen
		}
	}
	for key, port := range ports {
		if a, err := c.d.docker(ctx, "port", c.relay, port); err == nil {
			out[key] = strings.TrimSpace(strings.Split(a, "\n")[0])
		}
	}
	return out
}

// appIDLine is the line Spark's standalone scheduler logs with the
// application's ID.
var appIDLine = regexp.MustCompile(`Connected to Spark cluster with app ID (\S+)`)

// Submit runs job (a batch-like Kind) on the cluster: its driver in a
// container of its own, on the cluster's network or in its node's
// (driverNodeNetwork), in client mode.
func (c *Cluster) Submit(ctx context.Context, job Job) (Result, error) {
	c.mu.Lock()
	if c.gone || c.stopped {
		c.mu.Unlock()
		return Result{}, errors.New("the cluster is not running")
	}
	c.mu.Unlock()
	switch job.Kind {
	case KindHadoop, KindHive, KindPig, KindTrino, KindFlink:
		return c.submitEco(ctx, job)
	}
	d := c.d
	token := accessToken
	if job.RunAs != "" {
		if d.Mint == nil {
			return Result{}, &Unavailable{Msg: "the Spark runner cannot mint a token for " + job.RunAs}
		}
		tok, err := d.Mint(job.RunAs)
		if err != nil {
			return Result{Failed: true, Message: err.Error()}, nil
		}
		token = tok
	}
	dir, err := os.MkdirTemp(filepath.Join(c.dir, "jobs"), "job-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(dir)
	args, err := writeJob(dir, job)
	if err != nil {
		return Result{}, err
	}
	if err := writeToken(dir, token); err != nil {
		return Result{}, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "tls"), 0o755); err != nil {
		return Result{}, err
	}
	ca, err := os.ReadFile(filepath.Join(c.dir, "tls", "ca.pem"))
	if err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "tls", "ca.pem"), ca, 0o644); err != nil {
		return Result{}, err
	}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil {
			mode := os.FileMode(0o644)
			if info.IsDir() {
				mode = 0o755
			}
			_ = os.Chmod(p, mode)
		}
		return nil
	})
	_ = os.Chmod(filepath.Join(dir, "out"), 0o777)
	suffix := nameSafe.ReplaceAllString(strings.ToLower(job.SparkJobID), "-")
	if len(suffix) > 40 {
		suffix = suffix[len(suffix)-40:]
	}
	driver := c.master[:len(c.master)-2] + "-d-" + strings.Trim(suffix, "-") + fmt.Sprintf("-%d", time.Now().UnixNano()%1e6)
	netArgs, driverHost, driverNode := c.driverNodeNetwork(ctx, job, driver)
	conf := map[string]string{
		"spark.driver.host":                driverHost,
		"spark.submit.deployMode":          "client",
		"spark.eventLog.enabled":           "true",
		"spark.eventLog.dir":               "file:/cb-history",
		"spark.executor.extraJavaOptions":  "-Djavax.net.ssl.trustStore=/tmp/cb-trust.jks -Djavax.net.ssl.trustStorePassword=changeit",
		"spark.executorEnv.PYSPARK_PYTHON": "python3",
	}
	for k, v := range c.lakeProps {
		conf[k] = v
	}
	for k, v := range c.spec.Properties {
		conf[k] = v
	}
	if job.Kind == KindSparkR {
		conf["spark.r.command"] = "Rscript"
	}
	master := "spark://" + c.nodeAlias(-1) + ":7077"
	yarn := c.yarnEnabled()
	if yarn {
		master = "yarn"
		c.yarnSparkConf(job, conf)
	}
	submit := submitArgs(job, args, token, conf)
	submit[1] = master
	run := append(append([]string{"run", "--name", driver, "--label", c.label, "--label", "cloudburrow.dataproc.cluster=" + c.spec.ID}, netArgs...),
		"-v", dir+":/cb", "-v", c.jar+":/cb-connector/spark-bigquery.jar:ro", "-v", c.HistoryDir()+":/cb-history")
	if yarn {
		// A job runs as root, as a Dataproc job's driver does: its HDFS
		// user, whatever the image's own.
		run = append(run, "-v", filepath.Join(c.dir, "conf")+":/cb-conf:ro", "-v", filepath.Join(c.dir, "shared")+":/cb-shared",
			"-e", "HADOOP_CONF_DIR=/cb-conf", "-e", "HADOOP_USER_NAME=root")
	}
	run = append(run, c.lakeMounts...)
	run = append(run, c.dockerClient(false)...)
	run = append(run,
		"-e", "CB_SPARK_OUT=/cb/out/params.json", "-e", "CB_SPARK_TYPES=/cb/types.json", "-e", "PYTHONPATH=/cb/lib", "-e", "PYSPARK_PYTHON=python3",
		"--entrypoint", "/bin/bash", c.rt.Image, "/cb/run.sh")
	run = append(run, submit...)
	defer func() { _, _ = d.docker(context.Background(), "rm", "-f", "-v", driver) }()
	d.logf("spark: running %s (%s) on cluster %s", job.Procedure, job.SparkJobID, c.spec.Name)
	if err := prefetch.EnsureHostImages(ctx, run...); err != nil {
		return Result{}, &Unavailable{Msg: err.Error()}
	}
	if run, err = d.remoteArgs(ctx, run); err != nil {
		return Result{}, &Unavailable{Msg: err.Error()}
	}
	cmd := hostdocker.CommandContext(ctx, "docker", run...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return Result{}, &Unavailable{Msg: "start the job's driver: " + err.Error()}
	}
	nodeStopped := c.watchDriverNode(driverNode, driver)
	var appID string
	tail, output := d.follow(job, stdout, func(line string) {
		if m := appIDLine.FindStringSubmatch(line); m != nil && appID == "" {
			appID = m[1]
		}
		if m := yarnAppLine.FindStringSubmatch(line); m != nil && appID == "" {
			appID = m[1]
		}
	})
	waitErr := cmd.Wait()
	stopped := nodeStopped()
	// The job's event log, on a remote compute host, comes back here for
	// the Dataproc API's copy to Cloud Storage.
	if err := c.SyncHistory(context.WithoutCancel(ctx)); err != nil {
		d.logf("spark: %v", err)
	}
	res := Result{DriverOutput: output, AppID: appID}
	if waitErr != nil {
		var exit *exec.ExitError
		if !errors.As(waitErr, &exit) {
			return res, &Unavailable{Msg: "the job's driver: " + waitErr.Error()}
		}
		if stopped {
			res.Failed = true
			res.Message = driverNodeStopped(exit.ExitCode())
			return res, nil
		}
		if exit.ExitCode() == 125 {
			return res, &Unavailable{Msg: "the job's driver did not start: " + strings.Join(tail(), "\n")}
		}
		res.Failed = true
		res.Message = failure(tail())
	}
	return res, nil
}

// diagHost is the host name of Diagnose's node i, container n: the
// master's first, then the workers'.
func (c *Cluster) diagHost(i int, n string) string {
	if i == 0 {
		return c.nodeAlias(-1)
	}
	return c.workerAlias(n)
}

// Diagnose is the cluster's diagnostic tarball (.tar.gz), laid out as
// Dataproc's: summary.txt at its root, each node's logs under logs/, and
// the cluster's configuration under conf/.
func (c *Cluster) Diagnose(ctx context.Context, summary string) ([]byte, error) {
	c.mu.Lock()
	nodes := append([]string{c.master}, c.allWorkersLocked()...)
	c.mu.Unlock()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: time.Now()}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	var sb strings.Builder
	sb.WriteString(summary)
	fmt.Fprintf(&sb, "\nImage version: %s (%s)\nNodes:\n", c.version, c.rt.Image)
	for i, n := range nodes {
		st, _ := c.d.docker(ctx, "inspect", "-f", "{{.State.Status}} since {{.State.StartedAt}}", n)
		host := c.diagHost(i, n)
		fmt.Fprintf(&sb, "  %s: %s\n", host, st)
	}
	if err := add("summary.txt", []byte(sb.String())); err != nil {
		return nil, err
	}
	for i, n := range nodes {
		host := c.diagHost(i, n)
		logs, _ := c.d.docker(ctx, "logs", "--tail", "5000", n)
		if err := add("logs/"+host+"/spark.log", []byte(logs)); err != nil {
			return nil, err
		}
	}
	var conf strings.Builder
	keys := make([]string, 0, len(c.spec.Properties))
	for k := range c.spec.Properties {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&conf, "%s %s\n", k, c.spec.Properties[k])
	}
	if err := add("conf/spark/spark-defaults.conf", []byte(conf.String())); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
