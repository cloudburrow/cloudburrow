package dockergc

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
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
// can be pruned in. A record is theirs when after lists it, before did
// not, no build is using it, and it is one of:
//   - a record that descends (by Parents, through records old or new)
//     from a base image one of those builds started from, as BuildKit
//     names an image it pulled ("pulled from <base>");
//   - a record of one of steps, the builds' own Dockerfile instructions
//     (COPY, ADD, RUN, as written, ${ARG}s standing for any value), or a
//     record that descends from one: BuildKit gives no "pulled from"
//     record to a base the image store already holds, and prefetch pulls
//     the Spark images before it builds from them;
//   - a new record such a record descends from, unless another build's
//     record also does: the layers of a base the image store held, which
//     BuildKit records, unnamed, for the build;
//   - a file one of steps' ADD fetched ("http url <URL>");
//   - a cache mount whose id is one of mountIDs.
//
// Nothing else is: no other project's build starts from these bases,
// runs these instructions or mounts these ids, and a record from before
// is never one.
func OwnBuildCache(before, after map[string]CacheRecord, bases, mountIDs, steps []string) []string {
	pats, urls := stepPatterns(steps)
	isNew := func(id string) bool {
		c, ok := after[id]
		_, old := before[id]
		return ok && !old && c.Reclaimable
	}
	memo := map[string]bool{}
	var fromOwn func(id string, depth int) bool
	fromOwn = func(id string, depth int) bool {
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
		memo[id] = false // a cycle reads as not ours
		v := pulledFromBase(c.Description, bases)
		if !v && isNew(id) {
			v = ownStep(c.Description, pats)
		}
		for _, p := range c.Parents {
			if !v && fromOwn(p, depth+1) {
				v = true
			}
		}
		memo[id] = v
		return v
	}
	set := map[string]bool{}
	for id, c := range after {
		if isNew(id) && (fromOwn(id, 0) || ownMount(c, mountIDs) || ownURL(c, urls)) {
			set[id] = true
		}
	}
	// The new, unnamed layers below them.
	below := map[string]bool{}
	var up func(id string, n int)
	up = func(id string, n int) {
		if n > 512 {
			return
		}
		for _, p := range after[id].Parents {
			if isNew(p) && !set[p] && !below[p] {
				below[p] = true
				up(p, n+1)
			}
		}
	}
	for id := range set {
		up(id, 0)
	}
	// Less any another build also stands on: a record with a child that
	// is not pruned stays, and so then do the layers below it.
	for changed := true; changed; {
		changed = false
		for p := range below {
			for id, c := range after {
				if slices.Contains(c.Parents, p) && !set[id] && !below[id] {
					delete(below, p)
					changed = true
					break
				}
			}
		}
	}
	for id := range below {
		set[id] = true
	}
	own := make([]string, 0, len(set))
	for id := range set {
		own = append(own, id)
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

// stepPatterns are the descriptions BuildKit gives the records of steps,
// Dockerfile instructions as written ("COPY a-${V}.txt /opt/"), and the
// URLs their ADDs fetch. BuildKit describes a COPY or ADD as "[<stage>
// i/n] COPY …" with its ${ARG}s expanded, and a RUN's layer as "mount /
// from exec /bin/sh -c <command>" with them as written, its line
// continuations joined: whitespace is compared collapsed, and an ${ARG}
// matches any word.
func stepPatterns(steps []string) ([]*regexp.Regexp, map[string]bool) {
	var pats []*regexp.Regexp
	urls := map[string]bool{}
	for _, s := range steps {
		f := strings.Fields(s)
		if len(f) < 2 {
			continue
		}
		kw := strings.ToUpper(f[0])
		rest := f[1:]
		for len(rest) > 0 && strings.HasPrefix(rest[0], "--") {
			rest = rest[1:]
		}
		if len(rest) == 0 {
			continue
		}
		body := argRef.ReplaceAllString(regexp.QuoteMeta(strings.Join(rest, " ")), `\S*`)
		switch kw {
		case "COPY", "ADD":
			pats = append(pats, regexp.MustCompile(`^\[[^\]]*\d+/\d+\] `+kw+` (?:--\S+ )*`+body+`$`))
			if kw == "ADD" {
				for _, w := range rest {
					if strings.HasPrefix(w, "https://") || strings.HasPrefix(w, "http://") {
						urls[w] = true
					}
				}
			}
		case "RUN":
			pats = append(pats, regexp.MustCompile(`^(?:mount / from exec /bin/sh -c |\[[^\]]*\d+/\d+\] RUN (?:--\S+ )*)`+body+`$`))
		}
	}
	return pats, urls
}

// argRef is a Dockerfile ${ARG}, as regexp.QuoteMeta writes it.
var argRef = regexp.MustCompile(`\\\$\\\{[A-Za-z_][A-Za-z0-9_]*\\\}`)

// ownStep reports whether desc is BuildKit's for one of the steps pats
// stand for.
func ownStep(desc string, pats []*regexp.Regexp) bool {
	if desc == "" {
		return false
	}
	desc = strings.Join(strings.Fields(desc), " ")
	for _, p := range pats {
		if p.MatchString(desc) {
			return true
		}
	}
	return false
}

// ownURL reports whether c is the file one of the steps' ADDs fetched.
func ownURL(c CacheRecord, urls map[string]bool) bool {
	u, ok := strings.CutPrefix(c.Description, "http url ")
	return ok && len(c.Parents) == 0 && urls[strings.TrimSpace(u)]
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
		// BuildKit writes the id with a leading "/" (`with id
		// "/cloudburrow-ranger-apt-lists"`), seen on Docker 29.
		if id != "" && (strings.Contains(c.Description, `with id "`+id+`"`) || strings.Contains(c.Description, `with id "/`+id+`"`)) {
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
// builds from bases, of steps or with mountIDs' cache mounts
// (OwnBuildCache).
func CleanBuildCache(ctx context.Context, r Runner, before map[string]CacheRecord, bases, mountIDs, steps []string) (int, []error) {
	after, err := BuildCache(ctx, r)
	if err != nil {
		return 0, []error{err}
	}
	return PruneBuildCache(ctx, r, OwnBuildCache(before, after, bases, mountIDs, steps))
}
