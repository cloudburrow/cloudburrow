package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/remotecompute"
	"github.com/cloudburrow/cloudburrow/internal/sparkproc"
	"github.com/cloudburrow/cloudburrow/internal/version"
)

// newCluster builds the cluster for a configuration. Ownership rules live in
// internal/cluster, so an invalid or unowned target cannot be constructed here.
func newCluster(cfg config.Config) (*cluster.Cluster, error) {
	return cluster.New(cluster.Options{
		Name:       cfg.ClusterName(),
		NodeImage:  cfg.Cluster.NodeImage,
		Kubeconfig: cfg.KubeconfigPath(),
		CLIVersion: version.Get().Version,
		Instance:   cfg.Name,
		Runner:     clusterRunner,
	})
}

// clusterRunner runs newCluster's kind and docker commands: nil is the real
// ones. Unit tests set a fake, so none reads this machine's Docker (#2397).
var clusterRunner cluster.Runner

// describeClusterError turns an infrastructure failure into something a
// developer can act on, rather than a raw command failure.
func describeClusterError(err error) error {
	switch {
	case errors.Is(err, cluster.ErrDockerUnavailable):
		return fmt.Errorf("%w\n\nCloudBurrow runs a local Kubernetes cluster, which needs a container runtime.", err)
	case errors.Is(err, cluster.ErrAbsent):
		return fmt.Errorf("%w\n\nRun `cloudburrow up` to create it.", err)
	case errors.Is(err, cluster.ErrNotOwned):
		return fmt.Errorf("%w\n\nCloudBurrow only manages clusters it created.", err)
	case errors.As(err, new(*cluster.StopInterruptedError)):
		return fmt.Errorf("%w\n\nRun `cloudburrow stop` again to stop what is left running.", err)
	default:
		return err
	}
}

// runStop stops the cluster without destroying it. State held in volumes
// survives, which is what distinguishes stop from delete.
func runStop(args []string, stdout, stderr io.Writer) error {
	cfg, err := config.Load(config.Options{Args: args, Output: stderr})
	if err != nil {
		return err
	}
	// The instance's up, wherever its state directory is (#2576): stopping
	// the cluster under an up this command did not find left it serving
	// nothing, and reported success.
	if cfg, err = locateInstance(args, cfg, "stop", stdout, stderr); err != nil {
		return err
	}
	// Firestore's documents are exported first, through `up`'s tunnel
	// (#1615).
	if info, ok := running(cfg); ok {
		exportFirestoreDocuments(info.Endpoints[string(config.ServiceFirestore)], cliOwnerToken(cfg), time.Duration(cfg.ShutdownTimeout), stdout)
	}
	// The `up` serving this instance goes first. Stopping the cluster under
	// it left a process holding ports and tunnels to nothing (#278).
	if err := stopRunning(cfg, stdout); err != nil {
		return err
	}
	removeWorkloadContainers(cfg.Name, stdout)
	c, err := newCluster(cfg)
	if err != nil {
		return describeClusterError(err)
	}
	// From here the user's Ctrl-C (or a SIGTERM) interrupts the stop, which
	// then says what it left running, rather than killing it mid-way or
	// being ignored (#2940).
	intr, stopSignals := interruptContext()
	defer stopSignals()
	ctx, cancel := context.WithTimeout(intr, time.Duration(cfg.ShutdownTimeout))
	defer cancel()
	compute, err := connectCompute(ctx, cfg, stderr, false)
	if err != nil {
		return err
	}
	defer compute.Close()

	// AlloyDB's encrypted volumes hold the Docker VM's loop devices, which
	// outlive the node unless released first: the node may be deleted
	// next, with kind (#2519). A next up opens them again.
	if err := releaseAlloyDBVolumes(ctx, cfg); err != nil {
		fmt.Fprintf(stderr, "warning: releasing AlloyDB's encrypted volumes: %v\n", err)
	}
	// Compute Engine's encrypted disks too, each a dm-crypt mapping on one
	// of them (#2536).
	if err := releaseComputeDisks(ctx, cfg); err != nil {
		fmt.Fprintf(stderr, "warning: releasing Compute Engine's encrypted disks: %v\n", err)
	}
	used := instanceNodeImages(ctx, cfg.Name)
	// The nodes' stop is bounded by the cluster package, its listing and
	// then a node at a time, not by the services' shutdown timeout:
	// Docker's own stop of a node takes up to 20 s, and asking again for
	// an exit Docker missed (#2897) needs more than the 30 s (main run
	// 49221467433). Only the user's interrupt ends it early (#2940).
	if err := c.Stop(intr); err != nil {
		return describeClusterError(err)
	}
	fmt.Fprintf(stdout, "stopped cluster %s\n", c.Name())
	fmt.Fprintln(stdout, "state held in volumes is preserved; run `cloudburrow up` to start again")
	// The images CloudBurrow built into the host's Docker for the instance
	// are not its state: the cluster's nodes keep what they loaded, and up
	// rebuilds the rest (#2152).
	cleanInstanceDocker(cfg.Name, cfg.InstanceDir(), used, stdout)
	return nil
}

// interruptContext is the context `cloudburrow stop` stops the nodes on:
// only SIGINT (Ctrl-C) or SIGTERM ends it. While it is in use those
// signals end it instead of the process; stop restores their default.
func interruptContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// runDelete destroys the cluster CloudBurrow created.
func runDelete(args []string, stdout, stderr io.Writer) error {
	cfg, err := config.Load(config.Options{Args: args, Output: stderr})
	if err != nil {
		return err
	}
	// As for stop (#2576).
	if cfg, err = locateInstance(args, cfg, "delete", stdout, stderr); err != nil {
		return err
	}
	// As for stop: the `up` serving this instance goes first, or deleting its
	// cluster leaves a detached process serving tunnels to nothing (#282).
	if err := stopRunning(cfg, stdout); err != nil {
		return err
	}
	removeWorkloadContainers(cfg.Name, stdout)
	c, err := newCluster(cfg)
	if err != nil {
		return describeClusterError(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	compute, err := connectCompute(ctx, cfg, stderr, false)
	if err != nil {
		return err
	}
	defer compute.Close()

	// The Kubernetes Engine API's clusters (#1913) go with the instance.
	if err := deleteGKEClusters(ctx, cfg, stdout); err != nil {
		return err
	}
	// Filestore's NFS servers (#2192), which stop keeps, go with it too.
	deleteFilestoreServers(ctx, cfg, stdout)
	// Managed Kafka's broker disks are on the Docker VM's loop devices,
	// which outlive the node unless detached first (#2497).
	if err := releaseKafkaDisks(ctx, cfg.ClusterName()+"-control-plane"); err != nil {
		fmt.Fprintf(stderr, "warning: detaching Managed Kafka's broker disks: %v\n", err)
	}
	// And AlloyDB's encrypted volumes, each a dm-crypt mapping on one of
	// them (#2519).
	if err := releaseAlloyDBVolumes(ctx, cfg); err != nil {
		fmt.Fprintf(stderr, "warning: releasing AlloyDB's encrypted volumes: %v\n", err)
	}
	// Compute Engine's encrypted disks too, each a dm-crypt mapping on one
	// of them (#2536).
	if err := releaseComputeDisks(ctx, cfg); err != nil {
		fmt.Fprintf(stderr, "warning: releasing Compute Engine's encrypted disks: %v\n", err)
	}
	used := instanceNodeImages(ctx, cfg.Name)
	// The nodes' volumes, read before kind deletes the nodes: its
	// `docker rm -v` keeps a /var a move recreated by name (#2641).
	nodeVolumes, err := dockergc.NodeVolumes(ctx, dockerGCRunner, cfg.ClusterName())
	if err != nil {
		fmt.Fprintf(stderr, "warning: the cluster's node volumes: %v\n", err)
	}
	if err := c.Delete(ctx); err != nil {
		return describeClusterError(err)
	}
	fmt.Fprintf(stdout, "deleted cluster %s and its state\n", c.Name())
	removeNodeVolumes(ctx, cfg.Name, nodeVolumes, stdout)
	cleanInstanceDocker(cfg.Name, cfg.InstanceDir(), used, stdout)
	if compute != nil {
		// The instance is gone from the host; a next up may choose again.
		if err := remotecompute.RemoveRecord(cfg.InstanceDir()); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "the instance no longer runs on %s; CloudBurrow's key for it stays in %s\n",
			compute.record.Target, cfg.InstanceDir())
	}
	return nil
}

// runReset destroys CloudBurrow-managed state while keeping the cluster.
//
// With an `up` running, the reset goes through its admin API (#586): the
// services clear their own state and every pod, port-forward and tunnel
// stays up. Deleting the namespace beneath a live `up` left it serving
// forwards to nothing, and a foreground `up` then refused to start while the
// old one lived.
//
// With no `up` running, it deletes only the managed namespace, never the
// cluster and never a namespace CloudBurrow did not create.
func runReset(args []string, stdout, stderr io.Writer) error {
	opts, rest, err := resetFlags(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return errUsage
	}
	cfg, err := config.Load(config.Options{Args: rest, Output: stderr})
	if err != nil {
		return err
	}
	if info, ok := running(cfg); ok {
		return resetViaAdmin(cfg, info, opts, stdout)
	}
	// Scoping is the admin API's. Without it, a reset asked for one service
	// or one project must not become a wipe of everything.
	if opts.scoped() {
		return fmt.Errorf("instance %q is not running: -service, -project and -reseed need a running `cloudburrow up`; "+
			"without them, reset deletes the whole managed namespace", cfg.Name)
	}
	return resetNamespace(cfg, stdout)
}

// resetNamespace is the reset with no `up` running. A variable so a test can
// show a running `up` never reaches it.
var resetNamespace = func(cfg config.Config, stdout io.Writer) error {
	c, err := newCluster(cfg)
	if err != nil {
		return describeClusterError(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.ReadyTimeout))
	defer cancel()
	compute, err := connectCompute(ctx, cfg, io.Discard, false)
	if err != nil {
		return err
	}
	defer compute.Close()

	status, err := c.Status(ctx)
	if err != nil {
		return describeClusterError(err)
	}
	if status != cluster.StatusRunning {
		return fmt.Errorf("cluster %s is %s; reset needs a running cluster", c.Name(), status)
	}

	if err := c.DeleteNamespace(ctx, cfg.Cluster.Namespace); err != nil {
		return describeClusterError(err)
	}
	fmt.Fprintf(stdout, "reset: deleted namespace %s in cluster %s\n", cfg.Cluster.Namespace, c.Name())

	// Secret Manager's objects live in the workload namespace, because a
	// secretKeyRef cannot cross namespaces. Deleting the managed namespace
	// would leave them behind, so they are removed by ownership label —
	// never by name, and never touching an object CloudBurrow did not create.
	removed, err := c.DeleteOwnedSecrets(ctx, runadapter.WorkloadNamespace)
	if err != nil {
		return describeClusterError(err)
	}
	if removed > 0 {
		fmt.Fprintf(stdout, "reset: deleted %d Secret Manager secret(s) in namespace %s\n",
			removed, runadapter.WorkloadNamespace)
	}
	fmt.Fprintln(stdout, "the cluster itself is untouched; run `cloudburrow up` to recreate components")
	return nil
}

// removeWorkloadContainers removes the Docker containers and networks
// the instance's Spark workloads, Dataproc clusters and notebook kernels
// ran in (io.cloudburrow.instance=<name>), once its `up` has ended: one
// whose own cleanup did not finish (a cancelled batch's relay, #2162)
// would outlive the instance.
func removeWorkloadContainers(instance string, stdout io.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	containers, networks := sparkproc.RemoveInstance(ctx, instance)
	if len(containers)+len(networks) > 0 {
		fmt.Fprintf(stdout, "removed %d workload container(s) and %d network(s) of instance %s\n", len(containers), len(networks), instance)
	}
}
