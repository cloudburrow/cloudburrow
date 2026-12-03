// Package assetinv is Cloud Asset Inventory's inventory (#2361): the
// registry the served services feed their resources into, the asset model
// built from them, the search query language, and the change history that
// batchGetAssetsHistory, a past readTime and feeds read.
//
// A service registers a Source, which reports a project's resources as
// they are now, from the service's own state: its data is the service's
// own REST representation, as Cloud Asset Inventory's resource.data is
// (https://docs.cloud.google.com/asset-inventory/docs/supported-asset-types,
// read 2026-12-01). Nothing is kept per test or seeded: an asset exists
// exactly while its resource does.
package assetinv

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
)

// Resource is one asset as its service reports it.
type Resource struct {
	// Name is the full resource name: //compute.googleapis.com/projects/p/zones/z/instances/i.
	Name string
	// AssetType is Google's asset type: compute.googleapis.com/Instance.
	AssetType string
	// Project is the owning project's ID, "" for a folder, the
	// organization or an asset of theirs.
	Project string
	// Location is global, a region or a zone; "" where Google gives none.
	Location string
	// Parent is the parent's full resource name, ParentType its asset type.
	Parent, ParentType string
	// Data is the resource's REST representation.
	Data map[string]any
	// Version, DiscoveryName and DiscoveryURI name the API Data is the
	// representation of; ResourceURL is its REST URL, where Google gives
	// one.
	Version, DiscoveryName, DiscoveryURI, ResourceURL string
	// IAMPolicy is the resource's own allow policy, nil when it keeps none
	// or has none set.
	IAMPolicy *iampolicy.Stored
	// OrgPolicies are the v1 organization policies set on a project,
	// folder or the organization, as JSON (google.cloud.orgpolicy.v1.Policy).
	OrgPolicies []map[string]any
	// Related are the assets this one has a relationship with, by
	// relationship type (COMPUTE_INSTANCE_USE_DISK, ...).
	Related map[string][]Related
	// Ancestors are filled by the inventory, not the source: projects/N,
	// folders/N..., organizations/N, nearest first.
	Ancestors []string

	// The search fields. A source may leave them empty: Derive fills them
	// from Data where Data has them.
	DisplayName, Description, State string
	Labels                          map[string]string
	NetworkTags, KMSKeys            []string
	CreateTime, UpdateTime          time.Time
	Additional                      map[string]any
}

// Related is one related asset.
type Related struct {
	AssetType, Name string
}

// Source is a service's resources.
type Source struct {
	// Service names it, compute.googleapis.com.
	Service string
	// Types are the asset types it reports.
	Types []string
	// List is a project's resources now, by project ID. It is nil-safe
	// to return nothing when the service is not running.
	List func(ctx context.Context, project string) []Resource
	// ListErr is List for a source that can fail to read its service
	// (a request that timed out, a service still starting): with an
	// error the resources it did read are kept, and the history ends
	// none of its types' versions, so a failed read is never recorded
	// as a deletion (#2366). A source sets List, ListErr or ListWant.
	ListErr func(ctx context.Context, project string) ([]Resource, error)
	// ListWant is ListErr for a source that reads only the asset types
	// a request keeps (want, nil for every type): a Kubernetes Engine
	// cluster's Kubernetes objects, whose watches start per type (#2395).
	// It returns the kept types' resources, and may return others.
	ListWant func(ctx context.Context, project string, want func(assetType string) bool) ([]Resource, error)
	// Container is a folder's or the organization's resources of this
	// source ("folders/N", "organizations/N"), nil for a source with
	// none: hierarchical firewall policies, for one.
	Container func(ctx context.Context, container string) ([]Resource, error)
}

// Registry is the sources of one instance.
type Registry struct {
	mu      sync.RWMutex
	sources []Source
}

// Register adds a source. A service registers once, at start.
func (r *Registry) Register(s Source) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sources = append(r.sources, s)
}

// Types are every asset type a source reports, sorted.
func (r *Registry) Types() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := map[string]bool{}
	var out []string
	for _, s := range r.sources {
		for _, t := range s.Types {
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	sort.Strings(out)
	return out
}

// SourceTimeout bounds one source's listing of one project.
const SourceTimeout = 30 * time.Second

// sourceParallelism is how many sources read their services at once.
const sourceParallelism = 8

// Project is a project's resources from every source whose types want
// keeps (nil keeps every type), sorted by name, each derived.
func (r *Registry) Project(ctx context.Context, project string, want func(assetType string) bool) []Resource {
	out, _ := r.ProjectStatus(ctx, project, want)
	return out
}

// ProjectStatus is Project with the asset types whose source failed to
// read them: their absence from the result is not a deletion.
func (r *Registry) ProjectStatus(ctx context.Context, project string, want func(assetType string) bool) ([]Resource, map[string]bool) {
	return r.collect(ctx, want, func(ctx context.Context, s Source) ([]Resource, error) {
		switch {
		case s.ListWant != nil:
			return s.ListWant(ctx, project, want)
		case s.ListErr != nil:
			return s.ListErr(ctx, project)
		case s.List != nil:
			return s.List(ctx, project), nil
		}
		return nil, nil
	}, project)
}

// ContainerStatus is a folder's or the organization's resources from
// every source with a Container listing, and the types that failed.
func (r *Registry) ContainerStatus(ctx context.Context, container string, want func(assetType string) bool) ([]Resource, map[string]bool) {
	return r.collect(ctx, want, func(ctx context.Context, s Source) ([]Resource, error) {
		if s.Container == nil {
			return nil, nil
		}
		return s.Container(ctx, container)
	}, "")
}

func (r *Registry) collect(ctx context.Context, want func(assetType string) bool,
	list func(context.Context, Source) ([]Resource, error), project string) ([]Resource, map[string]bool) {
	r.mu.RLock()
	srcs := append([]Source(nil), r.sources...)
	r.mu.RUnlock()
	// The sources read their services at once, a few at a time: each
	// waits on its own service, and one at a time the slowest add up.
	type result struct {
		rs  []Resource
		err error
	}
	results := make([]result, len(srcs))
	sem := make(chan struct{}, sourceParallelism)
	var wg sync.WaitGroup
	for i, s := range srcs {
		if want != nil {
			any := false
			for _, t := range s.Types {
				if want(t) {
					any = true
					break
				}
			}
			if !any {
				continue
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			lctx, cancel := context.WithTimeout(ctx, SourceTimeout)
			defer cancel()
			rs, err := list(lctx, s)
			if err == nil && lctx.Err() != nil {
				// A source that ran out of time read only part of its
				// service, whatever it says.
				err = lctx.Err()
			}
			// Relationships a source's resources have by name (a Bigtable
			// instance's clusters, tables and app profiles), before the
			// request's types are kept: one type's relationships need
			// the others' resources.
			RelateByName(rs)
			results[i] = result{rs, err}
		}()
	}
	wg.Wait()
	var out []Resource
	failed := map[string]bool{}
	for i, s := range srcs {
		if results[i].err != nil {
			for _, t := range s.Types {
				failed[t] = true
			}
		}
		for _, res := range results[i].rs {
			if want != nil && !want(res.AssetType) {
				continue
			}
			if res.Project == "" {
				res.Project = project
			}
			out = append(out, Derive(res))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, failed
}

// Derive fills a resource's empty search fields from its data: the
// display name, description, state, labels, network tags, keys and
// times its REST representation carries under the names Google's APIs
// use.
func Derive(r Resource) Resource {
	d := r.Data
	if r.DisplayName == "" {
		for _, k := range []string{"displayName", "friendlyName"} {
			if s, ok := d[k].(string); ok && s != "" {
				r.DisplayName = s
				break
			}
		}
		if r.DisplayName == "" {
			r.DisplayName = lastSegment(r.Name)
		}
	}
	if r.Description == "" {
		r.Description, _ = d["description"].(string)
	}
	if r.State == "" {
		for _, k := range []string{"state", "status", "lifecycleState"} {
			if s, ok := d[k].(string); ok && s != "" {
				r.State = s
				break
			}
		}
	}
	if r.Labels == nil {
		r.Labels = stringMap(d["labels"])
		if r.Labels == nil {
			if md, ok := d["metadata"].(map[string]any); ok {
				r.Labels = stringMap(md["labels"])
			}
		}
	}
	if r.NetworkTags == nil {
		if t, ok := d["tags"].(map[string]any); ok {
			r.NetworkTags = stringList(t["items"])
		}
	}
	if r.KMSKeys == nil {
		r.KMSKeys = kmsKeys(d)
	}
	if r.CreateTime.IsZero() {
		r.CreateTime = firstTime(d, "createTime", "creationTimestamp", "timeCreated", "creationTime")
		if r.CreateTime.IsZero() {
			if md, ok := d["metadata"].(map[string]any); ok {
				r.CreateTime = firstTime(md, "creationTimestamp")
			}
		}
	}
	if r.UpdateTime.IsZero() {
		r.UpdateTime = firstTime(d, "updateTime", "updated", "lastModifiedTime")
	}
	return r
}

func lastSegment(full string) string {
	if i := strings.LastIndex(full, "/"); i >= 0 {
		return full[i+1:]
	}
	return full
}

func stringMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, x := range m {
		s, _ := x.(string)
		out[k] = s
	}
	return out
}

func stringList(v any) []string {
	l, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, x := range l {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// kmsKeys are the customer-managed keys a representation names, where
// Google's APIs name them: a bucket's encryption.defaultKmsKeyName, a
// disk's diskEncryptionKey.kmsKeyName, a dataset's
// defaultEncryptionConfiguration.kmsKeyName, a topic's kmsKeyName, a
// Cloud SQL instance's diskEncryptionConfiguration.kmsKeyName, a cluster's
// databaseEncryption.keyName, a Cloud Run service's encryptionKey.
func kmsKeys(d map[string]any) []string {
	var out []string
	add := func(v any) {
		s, _ := v.(string)
		if s == "" {
			return
		}
		if i := strings.Index(s, "/cryptoKeyVersions/"); i >= 0 {
			s = s[:i]
		}
		for _, x := range out {
			if x == s {
				return
			}
		}
		out = append(out, s)
	}
	sub := func(k, f string) {
		if m, ok := d[k].(map[string]any); ok {
			add(m[f])
		}
	}
	add(d["kmsKeyName"])
	add(d["encryptionKey"])
	sub("encryption", "defaultKmsKeyName")
	sub("diskEncryptionKey", "kmsKeyName")
	sub("defaultEncryptionConfiguration", "kmsKeyName")
	sub("encryptionConfiguration", "kmsKeyName")
	sub("diskEncryptionConfiguration", "kmsKeyName")
	sub("databaseEncryption", "keyName")
	if disks, ok := d["disks"].([]any); ok {
		for _, x := range disks {
			if m, ok := x.(map[string]any); ok {
				if k, ok := m["diskEncryptionKey"].(map[string]any); ok {
					add(k["kmsKeyName"])
				}
			}
		}
	}
	return out
}

func firstTime(d map[string]any, keys ...string) time.Time {
	for _, k := range keys {
		switch v := d[k].(type) {
		case string:
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				return t.UTC()
			}
		}
	}
	return time.Time{}
}
