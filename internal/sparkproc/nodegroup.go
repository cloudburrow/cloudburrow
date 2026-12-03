package sparkproc

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// Driver node groups (#2162): a cluster's auxiliary node groups of role
// DRIVER, whose nodes run its jobs' drivers
// (https://docs.cloud.google.com/dataproc/docs/guides/node-groups/dataproc-driver-node-groups,
// read 2026-11-22). Each node is a container of the cluster's image on its
// network, named and reached as its instance; a job placed on it
// (Job.DriverNode) runs its driver container in the node's network, so the
// driver's host is the node.

// driverNodeNetwork are the docker run arguments of a job's driver
// container, the driver's host name and the node container whose stop
// ends the driver ("": none). A job placed on a driver node group's node
// (Job.DriverNode) runs in that node's network. On a High Availability
// cluster a job's driver runs on a master, as a Dataproc job's driver does
// ("the master node that runs the corresponding job driver programs",
// Google's High Availability page): in the network of the first master of
// -m-0, -m-1 and -m-2 that is running, so a job submitted while -m-0 is
// stopped runs on -m-1. Other clusters' drivers run in a container of
// their own on the cluster's network, as driver.
func (c *Cluster) driverNodeNetwork(ctx context.Context, job Job, driver string) ([]string, string, string) {
	c.mu.Lock()
	node := c.groupNodes[job.DriverNode]
	c.mu.Unlock()
	if job.DriverNode != "" && node != "" {
		return append([]string{"--network", "container:" + node}, c.hostsMount()...), job.DriverNode, node
	}
	if c.ha() {
		for i := 0; i < 3; i++ {
			if c.nodeRunning(ctx, c.masterNode(i)) {
				return append([]string{"--network", "container:" + c.masterNode(i)}, c.hostsMount()...), c.masterAlias(i), c.masterNode(i)
			}
		}
	}
	return append([]string{"--hostname", driver, "--network", c.network}, c.nodeHosts()...), driver, ""
}

// nodeRunning says whether the node container is running.
func (c *Cluster) nodeRunning(ctx context.Context, node string) bool {
	out, err := c.d.docker(ctx, "inspect", "-f", "{{.State.Running}}", node)
	return err == nil && strings.TrimSpace(out) == "true"
}

// driverNodeStopped is a job's error when the node its driver ran on
// stopped, as a VM's stop ends its processes: the form of Dataproc's
// message for a driver a signal ended (Google's out-of-memory
// troubleshooting page, "Driver received SIGTERM/SIGKILL signal and exited
// with INT code"). UNVERIFIED (re-read 2026-12-02:
// https://docs.cloud.google.com/dataproc/docs/support/troubleshoot-oom-errors and
// https://docs.cloud.google.com/dataproc/docs/concepts/configuring-clusters/high-availability):
// Google documents that such a job is terminated, not the message its
// status then has.
func driverNodeStopped(code int) string {
	return fmt.Sprintf("Driver received SIGTERM/SIGKILL signal and exited with %d code", code)
}

// watchDriverNode ends the driver container when node, the node it runs
// on, stops, as the node's VM stopping ends the driver's process; the
// returned function stops watching and says whether the node stopped.
func (c *Cluster) watchDriverNode(node, driver string) func() bool {
	if node == "" {
		return func() bool { return false }
	}
	done := make(chan struct{})
	var stopped atomic.Bool
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			out, err := c.d.docker(ctx, "inspect", "-f", "{{.State.Running}}", node)
			cancel()
			if err == nil && strings.TrimSpace(out) == "true" {
				continue
			}
			if err != nil && !strings.Contains(strings.ToLower(out), "no such") {
				continue // the Docker daemon, not the node
			}
			stopped.Store(true)
			_, _ = c.d.docker(context.Background(), "kill", driver)
			return
		}
	}()
	// Once the driver ended: whether the node had stopped, also when the
	// driver ended (losing the node's network) before a poll saw it.
	return func() bool {
		close(done)
		if stopped.Load() {
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		out, err := c.d.docker(ctx, "inspect", "-f", "{{.State.Running}}", node)
		return strings.TrimSpace(out) == "false" || (err != nil && strings.Contains(strings.ToLower(out), "no such"))
	}
}

// SetNodeGroup makes the node group id's nodes the instances named:
// starting the missing ones and removing the rest.
func (c *Cluster) SetNodeGroup(ctx context.Context, id string, instances []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone {
		return fmt.Errorf("the cluster was deleted")
	}
	if c.groups == nil {
		c.groups, c.groupNodes = map[string][]string{}, map[string]string{}
	}
	want := map[string]bool{}
	for _, inst := range instances {
		want[inst] = true
	}
	var keep []string
	for _, inst := range c.groups[id] {
		if want[inst] {
			keep = append(keep, inst)
			continue
		}
		_, _ = c.d.docker(context.Background(), "rm", "-f", "-v", c.groupNodes[inst])
		delete(c.groupNodes, inst)
		c.releaseNode(inst)
	}
	have := map[string]bool{}
	for _, inst := range keep {
		have[inst] = true
	}
	for _, inst := range instances {
		if have[inst] {
			continue
		}
		name := c.master[:len(c.master)-2] + "-ng-" + strings.TrimPrefix(inst, c.spec.Name+"-")
		args := []string{"run", "-d", "--name", name, "--hostname", inst, "--network-alias", inst, "--label", c.label,
			"--label", "cloudburrow.dataproc.cluster=" + c.spec.ID, "--network", c.network}
		args = append(args, nodeLabel(inst)...)
		addr, err := c.allocNode(inst, -1)
		if err != nil {
			return err
		}
		args = append(append(args, addr...), "--entrypoint", "sleep", c.rt.Image, "infinity")
		if out, err := c.d.docker(ctx, args...); err != nil {
			c.releaseNode(inst)
			return &Unavailable{Msg: "start the node group's node " + inst + ": " + out}
		}
		c.groupNodes[inst] = name
		keep = append(keep, inst)
	}
	c.groups[id] = keep
	return nil
}

// groupContainersLocked are the node groups' containers.
func (c *Cluster) groupContainersLocked() []string {
	var out []string
	for _, id := range sortedGroupIDs(c.groups) {
		for _, inst := range c.groups[id] {
			out = append(out, c.groupNodes[inst])
		}
	}
	return out
}

func sortedGroupIDs(m map[string][]string) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j] < ids[j-1]; j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
	return ids
}
