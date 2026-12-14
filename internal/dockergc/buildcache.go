package dockergc

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// CacheRecord is one record of Docker's BuildKit build cache, as `docker
// buildx du --format json` lists it.
type CacheRecord struct {
	ID          string   `json:"ID"`
	Description string   `json:"Description"`
	Parents     []string `json:"Parents"`
	Type        string   `json:"Type"`
	// Reclaimable is false while a build uses the record.
	Reclaimable bool `json:"Reclaimable"`
}

// BuildCache is every record of the Docker daemon's build cache, by ID.
func BuildCache(ctx context.Context, r Runner) (map[string]CacheRecord, error) {
	out, err := r.Run(ctx, "docker", "buildx", "du", "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("docker buildx du: %w", err)
	}
	recs := map[string]CacheRecord{}
	for _, l := range lines(out) {
		var c CacheRecord
		if err := json.Unmarshal([]byte(l), &c); err != nil {
			return nil, fmt.Errorf("docker buildx du: %q: %w", l, err)
		}
		if c.ID != "" {
			recs[c.ID] = c
		}
	}
	return recs, nil
}

// OwnBuildCache are the build cache records the builds between before
// and after made (#2913), children before their parents, the order they
// can be pruned in: a record after lists that before did not, and that
// either descends (by Parents, through records old or new) from a base
// image one of those builds started from (bases: "pulled from <base>"),
// or is a cache mount whose id is one of mountIDs. A record a build is
// using now is left. Nothing else is: no other project's build starts
// from these bases or mounts these ids.
func OwnBuildCache(before, after map[string]CacheRecord, bases, mountIDs []string) []string {
	memo := map[string]bool{}
	var fromBase func(id string, depth int) bool
	fromBase = func(id string, depth int) bool {
		if v, ok := memo[id]; ok {
			return v
		}
		c, ok := after[id]
		if !ok {
			c, ok = before[id]
		}
		if !ok || depth > 512 {
			return false
		}
		memo[id] = false // a cycle reads as no base
		v := pulledFromBase(c.Description, bases)
		for _, p := range c.Parents {
			if !v && fromBase(p, depth+1) {
				v = true
			}
		}
		memo[id] = v
		return v
	}
	var own []string
	for id, c := range after {
		if _, old := before[id]; old || !c.Reclaimable {
			continue
		}
		if fromBase(id, 0) || ownMount(c, mountIDs) {
			own = append(own, id)
		}
	}
	depth := map[string]int{}
	var d func(id string, n int) int
	d = func(id string, n int) int {
		if v, ok := depth[id]; ok {
			return v
		}
		depth[id] = 0
		best := 0
		if n < 512 {
			for _, p := range after[id].Parents {
				if _, ok := after[p]; ok {
					best = max(best, d(p, n+1)+1)
				}
			}
		}
		depth[id] = best
		return best
	}
	sort.Slice(own, func(i, j int) bool {
		if di, dj := d(own[i], 0), d(own[j], 0); di != dj {
			return di > dj
		}
		return own[i] < own[j]
	})
	return own
}

// pulledFromBase reports whether a record's description is BuildKit's
// for one of bases' images ("pulled from docker.io/apache/spark@sha256:…").
func pulledFromBase(desc string, bases []string) bool {
	ref, ok := strings.CutPrefix(desc, "pulled from ")
	if !ok {
		return false
	}
	ref = strings.TrimSpace(ref)
	for _, b := range bases {
		if b == "" {
			continue
		}
		if _, dg, ok := strings.Cut(b, "@"); ok {
			if strings.HasSuffix(ref, "@"+dg) {
				return true
			}
			continue
		}
		if canonicalRef(ref) == canonicalRef(b) {
			return true
		}
	}
	return false
}

// canonicalRef is ref with Docker Hub's implied registry and library/
// spelled out.
func canonicalRef(ref string) string {
	first, rest, ok := strings.Cut(ref, "/")
	if !ok {
		return "docker.io/library/" + ref
	}
	if !strings.ContainsAny(first, ".:") && first != "localhost" {
		return "docker.io/" + ref
	}
	if first == "docker.io" && !strings.Contains(rest, "/") {
		return "docker.io/library/" + rest
	}
	return ref
}

// ownMount reports whether c is a BuildKit cache mount (RUN
// --mount=type=cache,id=…) with one of ids.
func ownMount(c CacheRecord, ids []string) bool {
	if c.Type != "exec.cachemount" {
		return false
	}
	for _, id := range ids {
		if id != "" && strings.Contains(c.Description, `with id "`+id+`"`) {
			return true
		}
	}
	return false
}

// PruneBuildCacheArgs is the docker command that removes the one build
// cache record id: --all, since a record an image shares is otherwise
// passed over (the image keeps its data either way), and by its ID alone.
func PruneBuildCacheArgs(id string) []string {
	return []string{"buildx", "prune", "--all", "--force", "--filter", "id=" + id}
}

// PruneBuildCache removes each of ids from the build cache, in order
// (children first, as OwnBuildCache gives them). A record docker refuses
// is reported and the rest still go.
func PruneBuildCache(ctx context.Context, r Runner, ids []string) (pruned int, errs []error) {
	for _, id := range ids {
		if out, err := r.Run(ctx, "docker", PruneBuildCacheArgs(id)...); err != nil {
			errs = append(errs, fmt.Errorf("docker buildx prune %s: %w: %s", id, err, strings.TrimSpace(out)))
			continue
		}
		pruned++
	}
	return pruned, errs
}

// CleanBuildCache removes the build cache records made since before by
// builds from bases or with mountIDs' cache mounts (OwnBuildCache).
func CleanBuildCache(ctx context.Context, r Runner, before map[string]CacheRecord, bases, mountIDs []string) (int, []error) {
	after, err := BuildCache(ctx, r)
	if err != nil {
		return 0, []error{err}
	}
	return PruneBuildCache(ctx, r, OwnBuildCache(before, after, bases, mountIDs))
}
