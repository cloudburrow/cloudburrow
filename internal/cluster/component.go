package cluster

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

// Component adapts a Cluster to the lifecycle.Component interface, so the
// coordinator owns cluster startup ordering and readiness like any other
// component.
//
// Start is deliberately allowed to take minutes: creating a cluster pulls a
// node image and waits for the API server. The bound comes from ReadyTimeout.
type Component struct {
	cluster      *Cluster
	configPath   string
	readyTimeout time.Duration
	out          io.Writer

	// serverVersion is recorded on a successful start, for reporting.
	serverVersion string

	// secretsKeyDir, when set, is the state directory that keeps the etcd
	// encryption key, and Start encrypts the cluster's Secrets at rest
	// with it (#3385).
	secretsKeyDir string

	// nodes is the wait for a created cluster's nodes to be Ready, running
	// in the background from the create; nil when Start found the cluster
	// rather than creating it (#1588).
	nodes *nodesWait

	// settled is closed once Start is done with the API server (Settled).
	settled     chan struct{}
	settledOnce sync.Once
}

// nodesWait is WaitNodesReady running in the background.
type nodesWait struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// NewComponent returns a lifecycle component for the given cluster.
func NewComponent(c *Cluster, configPath string, readyTimeout time.Duration, out io.Writer) *Component {
	return &Component{cluster: c, configPath: configPath, readyTimeout: readyTimeout, out: out, settled: make(chan struct{})}
}

func (c *Component) Name() string { return "cluster" }

// ServerVersion returns the Kubernetes version observed at start, if any.
func (c *Component) ServerVersion() string { return c.serverVersion }

// EncryptSecrets makes Start encrypt the cluster's Secrets at rest with the
// key kept in stateDir (#3385), on a new cluster and on one that already
// exists alike.
func (c *Component) EncryptSecrets(stateDir string) { c.secretsKeyDir = stateDir }

// Settled is closed once Start has succeeded: the API server answers and
// Start restarts it no more. It may answer well before that and then go
// away: Start restarts it when its Secret encryption changes, as on the
// first `up` after an upgrade from a release before #3385. Work in the
// background that began before the cluster did waits for this rather than
// for the API server's first answer (#3430).
func (c *Component) Settled() <-chan struct{} { return c.settled }

// Cluster exposes the underlying cluster for callers that need it.
func (c *Component) Cluster() *Cluster { return c.cluster }

// Start creates or starts the cluster and waits for the Kubernetes API.
//
// Readiness is confirmed by asking the API server, not by assuming that a
// successful create means a usable cluster.
func (c *Component) Start(ctx context.Context) error {
	if c.out != nil {
		fmt.Fprintf(c.out, "cluster %s: ensuring it exists...\n", c.cluster.Name())
		// Ensure's retry notes (#3149) go where up's progress goes.
		c.cluster.log = c.out
	}
	created, err := c.cluster.Ensure(ctx, c.configPath)
	if err != nil {
		return err
	}
	if created {
		// `kind create` no longer waits for the node (#1588): it becomes
		// Ready while what needs only the API runs, and NodesReady,
		// registered before anything is scheduled, waits for it.
		wctx, cancel := context.WithCancel(ctx)
		w := &nodesWait{cancel: cancel, done: make(chan struct{})}
		c.nodes = w
		go func() {
			defer close(w.done)
			w.err = c.cluster.WaitNodesReady(wctx, NodesReadyTimeout)
		}()
	}

	if c.out != nil {
		fmt.Fprintf(c.out, "cluster %s: waiting for the Kubernetes API...\n", c.cluster.Name())
	}
	if err := c.cluster.WaitReady(ctx, c.readyTimeout); err != nil {
		return err
	}

	// A cluster that already existed may predate this CLI's pins: its node
	// image cannot change in place, so a mismatch stops here (#601).
	_, note, err := c.cluster.Reconcile(ctx, created)
	if err != nil {
		return err
	}
	if note != "" && c.out != nil {
		fmt.Fprintf(c.out, "cluster %s: %s\n", c.cluster.Name(), note)
	}
	// A cluster created before #1610 gets what kubeadmPatches give a new
	// one: no leader election, so a restarted controller manager makes
	// pods at once rather than after its old lease runs out.
	if !created {
		changed, err := c.cluster.SingleLeader(ctx)
		if err != nil {
			return err
		}
		if changed && c.out != nil {
			fmt.Fprintf(c.out, "cluster %s: the controller manager and the scheduler now run without leader election\n", c.cluster.Name())
		}
	}

	if c.secretsKeyDir != "" {
		if c.out != nil {
			fmt.Fprintf(c.out, "cluster %s: checking Secrets are encrypted at rest...\n", c.cluster.Name())
		}
		note, err := c.cluster.EncryptSecrets(ctx, c.secretsKeyDir, EncryptionTimeout)
		if err != nil {
			return fmt.Errorf("encrypt the cluster's Secrets at rest: %w", err)
		}
		if note != "" && c.out != nil {
			fmt.Fprintf(c.out, "cluster %s: %s\n", c.cluster.Name(), note)
		}
	}

	version, err := c.cluster.ServerVersion(ctx)
	if err != nil {
		// The API answered readyz, so a version read failure is worth
		// reporting but is not fatal to startup.
		if c.out != nil {
			fmt.Fprintf(c.out, "cluster %s: could not read server version: %v\n", c.cluster.Name(), err)
		}
	}
	c.serverVersion = version
	c.settledOnce.Do(func() { close(c.settled) })
	return nil
}

// Stop leaves the cluster running.
//
// Shutting down the CLI must not stop the cluster: `stop` and `delete` are
// explicit commands, and a Ctrl-C that silently tore down the developer's
// environment would be a serious surprise.
//
// It does end a node wait still running, as when startup unwinds before
// NodesReady.
func (c *Component) Stop(context.Context) error {
	if w := c.nodes; w != nil {
		w.cancel()
		<-w.done
	}
	return nil
}

// NodesReady is the component that waits for the nodes of a cluster Start
// created to be Ready, what `kind create --wait` waited for (#1588).
// Registered after the work that needs only the API (the images, Knative's
// manifests) and before the backends, so that work overlaps the node's
// start and nothing is scheduled before it is Ready. Against a cluster
// Start found, it returns at once, as `up` always has.
func (c *Component) NodesReady() *NodesReadyPhase { return &NodesReadyPhase{c: c} }

// NodesReadyPhase is the lifecycle component NodesReady returns.
type NodesReadyPhase struct{ c *Component }

func (p *NodesReadyPhase) Name() string { return "cluster-nodes" }

func (p *NodesReadyPhase) Start(ctx context.Context) error {
	w := p.c.nodes
	if w == nil {
		return nil
	}
	select {
	case <-w.done:
		return w.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stop cancels a wait still running when startup unwinds.
func (p *NodesReadyPhase) Stop(context.Context) error {
	if w := p.c.nodes; w != nil {
		w.cancel()
		<-w.done
	}
	return nil
}
