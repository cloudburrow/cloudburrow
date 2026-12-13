package redisadmin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// ResetProject deletes every instance CreateInstance made in project, its
// servers and its kept record, at once (#1540): what Google drops with a
// purged project. An instance with an operation in progress is deleted too,
// and the operation fails. The instance `cloudburrow up` runs is not one
// CreateInstance made, and stays.
func (s *Server) ResetProject(ctx context.Context, project string) error {
	if project == "" {
		return nil
	}
	// Redis clusters and Valkey instances (#2401).
	var errs []error
	for _, cs := range []*clusters{s.clusters, s.valkey} {
		if cs != nil {
			if err := cs.resetProject(ctx, project); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err := s.resetInstances(ctx, project); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// resetBusyPoll is how often a reset looks whether the operations it
// waits for are done.
var resetBusyPoll = 200 * time.Millisecond

// resetProject removes project's Redis clusters or Valkey instances, at
// once: their nodes' Deployments, Services and volumes, a standalone
// instance's primary and reader Services and endpoints, their
// replication links, attachments and kept records (#2401). An operation
// in progress on one is waited for first, so the nodes it starts go too.
func (c *clusters) resetProject(ctx context.Context, project string) error {
	prefix := "projects/" + project + "/"
	for {
		c.mu.Lock()
		busy := false
		for name := range c.busy {
			busy = busy || strings.HasPrefix(name, prefix)
		}
		if !busy {
			break // locked
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(resetBusyPoll):
		}
	}
	var gone []*clusterRecord
	var errs []error
	for name, r := range c.byName {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		gone = append(gone, r)
		delete(c.byName, name)
		c.closeDiscovery(name)
		c.api.dropAttachments(name)
		c.dropAutoEndpoints(name)
		if e := c.eps[name]; e != nil {
			e.close()
			delete(c.eps, name)
		}
		if c.db != nil {
			if err := c.db.Delete(c.prefix() + clusterKey(name)); err != nil && !errors.Is(err, store.ErrNotFound) {
				errs = append(errs, fmt.Errorf("forget %s: %w", name, err))
			}
		}
	}
	c.mu.Unlock()
	rr, roles := c.rt.(RoleRouter)
	for _, r := range gone {
		c.crossClusterUnlink(r.Name)
		c.removeNodes(r.Nodes)
		if c.valkey && roles {
			if err := rr.RemoveRoles(ctx, ValkeyServerBase(r.Name)); err != nil {
				errs = append(errs, fmt.Errorf("remove %s's primary and reader Services: %w", r.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// resetInstances deletes the Redis instances CreateInstance made in
// project.
func (s *Server) resetInstances(ctx context.Context, project string) error {
	c := s.created
	if c == nil {
		return nil
	}
	prefix := "projects/" + project + "/"
	c.mu.Lock()
	var gone []*record
	var ops []string
	for name, r := range c.byID {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		gone = append(gone, r)
		delete(c.byID, name)
		if op, ok := c.busy[name]; ok {
			ops = append(ops, op)
			delete(c.busy, name)
			if cancel, ok := c.cancels[op]; ok {
				cancel()
				delete(c.cancels, op)
			}
		}
	}
	c.mu.Unlock()
	for _, op := range ops {
		if c.ops != nil {
			_ = c.ops.Fail(op, apierror.Aborted("the instance's project was deleted"))
		}
	}
	var errs []error
	for _, r := range gone {
		if err := c.removeServers(ctx, *r); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", r.Name, err))
		}
		if c.db != nil {
			if err := c.db.Delete(recordPrefix + r.Server); err != nil && !errors.Is(err, store.ErrNotFound) {
				errs = append(errs, fmt.Errorf("forget %s: %w", r.Name, err))
			}
		}
		c.mu.Lock()
		r.closeEndpoints()
		c.mu.Unlock()
	}
	return errors.Join(errs...)
}
