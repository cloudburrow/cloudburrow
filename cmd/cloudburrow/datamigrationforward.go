package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
)

// A new SSH tunnel's Service is forwarded once every node's kube-proxy has
// written its rules, which follows the EndpointSlice by as long as
// kube-proxy takes to sync (#3155). A connection whose first SYN beats the
// rules leaves the node un-NATed, toward the ClusterIP itself, and its
// conntrack entry keeps every retransmission of that SYN un-NATed after
// the rules are written: the client waits out its whole connect timeout
// (psql's "timeout expired", main run 50205610421, sql 31/48), while a new
// connection a moment later is forwarded. So reach waits, after the ready
// endpoint, until each node of the instance's cluster opens a connection
// to the Service, each probe a new connection with a short timeout, before
// a destination's client makes the first.

// dmsForwardBound bounds the wait for the nodes to forward a tunnel's
// Service.
const dmsForwardBound = time.Minute

// dmsForwardProbe is one probe's connect timeout, in seconds.
const dmsForwardProbe = 2

// dmsForwardInterval is the pause between rounds of probes.
const dmsForwardInterval = 500 * time.Millisecond

// dmsNodeRunner runs a command on this machine (docker), its output back.
type dmsNodeRunner func(ctx context.Context, name string, args ...string) (string, error)

// dmsNodeRun is dmsNodeRunner with os/exec.
func dmsNodeRun(ctx context.Context, name string, args ...string) (string, error) {
	out, err := hostdocker.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// dmsTunnelNodes are the running node containers of the instance's kind
// cluster (kind's label), where the destinations' servers run.
func dmsTunnelNodes(ctx context.Context, run dmsNodeRunner, cluster string) ([]string, error) {
	out, err := run(ctx, "docker", "ps", "--filter", "label="+kindClusterLabel+"="+cluster, "--format", "{{.Names}}")
	if err != nil {
		return nil, fmt.Errorf("list the nodes of %s: %w", cluster, err)
	}
	nodes := strings.Fields(out)
	if len(nodes) == 0 {
		return nil, fmt.Errorf("the cluster %s has no running node", cluster)
	}
	return nodes, nil
}

// dmsForwardScript opens one TCP connection from the node to $0:$1 and
// closes it, within dmsForwardProbe seconds: bash's /dev/tcp, in the
// node's own network namespace, whose OUTPUT chain kube-proxy writes with
// the same sync as the pods' PREROUTING. Exit 0 once it connects.
const dmsForwardScript = `exec 3<>"/dev/tcp/$0/$1"`

// dmsNodeDialer is a probe of a node by docker exec.
func dmsNodeDialer(run dmsNodeRunner) func(ctx context.Context, node, ip string, port int) error {
	return func(ctx context.Context, node, ip string, port int) error {
		_, err := run(ctx, "docker", "exec", node, "timeout", strconv.Itoa(dmsForwardProbe), "bash", "-c", dmsForwardScript, ip, strconv.Itoa(port))
		return err
	}
}

// waitForwarded probes ip:port from each node until every node has
// connected once, for up to bound; each probe is a new connection. It
// logs, through logf, how long it waited when the first round failed, and
// is an error naming the last failure when bound runs out.
func waitForwarded(ctx context.Context, nodes []string, ip string, port int,
	dial func(ctx context.Context, node, ip string, port int) error, bound time.Duration, logf func(string, ...any)) error {
	if len(nodes) == 0 {
		return errors.New("no node to probe the tunnel's Service from")
	}
	addr := ip + ":" + strconv.Itoa(port)
	start := time.Now()
	pending := append([]string(nil), nodes...)
	failed := 0
	var last error
	for {
		var still []string
		for _, n := range pending {
			if err := dial(ctx, n, ip, port); err != nil {
				failed++
				last = fmt.Errorf("node %s: %w", n, err)
				still = append(still, n)
			}
		}
		pending = still
		if len(pending) == 0 {
			if failed > 0 {
				logf("datamigration: the SSH tunnel's Service %s is forwarded on every node after %s (%d probe(s) failed first, the last: %v)",
					addr, time.Since(start).Round(time.Millisecond), failed, last)
			}
			return nil
		}
		if time.Since(start) >= bound {
			return fmt.Errorf("its Service %s is not forwarded on %s after %s (%d probe(s) failed): %w",
				addr, strings.Join(pending, ", "), bound, failed, last)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for its Service %s: %w", addr, ctx.Err())
		case <-time.After(dmsForwardInterval):
		}
	}
}
