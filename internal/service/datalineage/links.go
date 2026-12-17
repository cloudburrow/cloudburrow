package datalineage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"time"

	lpb "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Links are what lineage events record: "Links represent the data flow
// between source (upstream) and target (downstream) assets", "created when
// LineageEvents record data transformation between related assets" and
// "stored in the same project as the Lineage Events that create them". A
// link here is one (project, location, source entity, target entity),
// made by every event that records it; its start is the earliest of their
// starts, its end the latest of their ends (an event without an end ends
// at its start). Its ID is a digest of the four, so it is stable.
// UNVERIFIED: Google's link ID format.
// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/dataplex/docs/reference/data-lineage/rest

// SearchLineageStreaming's documented limits.
const (
	defaultMaxDepth      = 5
	maxMaxDepth          = 100
	defaultMaxResults    = 1000
	maxMaxResults        = 10000
	maxProcessesPerLink  = 100
	processFieldMaskPath = "links.processes.process"
)

// entityKey is an entity's identity: its FQN and field path.
func entityKey(e *lpb.EntityReference) string {
	return e.GetFullyQualifiedName() + "\x00" + strings.Join(e.GetField(), "\x00")
}

// link is one link and the events that make it.
type link struct {
	name, project, location string
	source, target          *lpb.EntityReference
	start, end              time.Time
	deps                    map[lpb.DependencyType]bool
	// processes are the processes whose events make the link, with each
	// one's own start and end.
	processes map[string]*[2]time.Time
}

func (l *link) proto() *lpb.Link {
	out := &lpb.Link{Name: l.name, Source: clone(l.source), Target: clone(l.target),
		StartTime: timestamppb.New(l.start), EndTime: timestamppb.New(l.end)}
	for _, d := range sortedDeps(l.deps) {
		out.DependencyInfo = append(out.DependencyInfo, &lpb.Link_DependencyInfo{DependencyType: d})
	}
	return out
}

func sortedDeps(m map[lpb.DependencyType]bool) []lpb.DependencyType {
	var out []lpb.DependencyType
	for d := range m {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func linkID(project, location string, source, target *lpb.EntityReference) string {
	h := sha256.Sum256([]byte(project + "\x01" + location + "\x01" + entityKey(source) + "\x01" + entityKey(target)))
	return hex.EncodeToString(h[:16])
}

// links derives every link from the stored lineage events; the caller
// holds mu. They are keyed by name.
func (s *Server) links() map[string]*link {
	out := map[string]*link{}
	for name, e := range s.events {
		m := locationOfRE.FindStringSubmatch(name)
		process := processOfEvent(name)
		start := e.GetStartTime().AsTime()
		end := start
		if e.GetEndTime() != nil {
			end = e.GetEndTime().AsTime()
		}
		for _, el := range e.GetLinks() {
			n := "projects/" + m[1] + "/locations/" + m[2] + "/links/" + linkID(m[1], m[2], el.GetSource(), el.GetTarget())
			l, ok := out[n]
			if !ok {
				l = &link{name: n, project: m[1], location: m[2], source: el.GetSource(), target: el.GetTarget(),
					start: start, end: end, deps: map[lpb.DependencyType]bool{}, processes: map[string]*[2]time.Time{}}
				out[n] = l
			}
			if start.Before(l.start) {
				l.start = start
			}
			if end.After(l.end) {
				l.end = end
			}
			if d := el.GetDependencyInfo(); d != nil {
				l.deps[d.GetDependencyType()] = true
			}
			if p := l.processes[process]; p == nil {
				l.processes[process] = &[2]time.Time{start, end}
			} else {
				if start.Before(p[0]) {
					p[0] = start
				}
				if end.After(p[1]) {
					p[1] = end
				}
			}
		}
	}
	return out
}

// processOfEvent is the process name of an event name.
func processOfEvent(event string) string {
	return event[:strings.Index(event, "/runs/")]
}

// checkMultiple checks a MultipleEntityReference: 1 to 20 entities of one
// fully qualified name.
func checkMultiple(what string, m *lpb.MultipleEntityReference) error {
	es := m.GetEntities()
	if len(es) == 0 {
		return apierror.InvalidArgument("%s.entities is empty", what)
	}
	if len(es) > maxMultipleEntities {
		return apierror.InvalidArgument("%s names %d entities; the maximum is %d", what, len(es), maxMultipleEntities)
	}
	for _, e := range es {
		if err := checkEntity(what+".entities", e); err != nil {
			return err
		}
		if e.GetFullyQualifiedName() != es[0].GetFullyQualifiedName() {
			return apierror.InvalidArgument("all entities within %s must have the same fully_qualified_name", what)
		}
	}
	return nil
}

func (s *Server) SearchLinks(_ context.Context, req *lpb.SearchLinksRequest) (*lpb.SearchLinksResponse, error) {
	_, location, err := s.checkParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	size, err := clampList(req.GetPageSize(), defaultLinksSize, maxLinksSize)
	if err != nil {
		return nil, err
	}
	var want map[string]bool
	bySource := true
	switch c := req.GetCriteria().(type) {
	case *lpb.SearchLinksRequest_Source:
		if err := checkEntity("source", c.Source); err != nil {
			return nil, err
		}
		want = map[string]bool{entityKey(c.Source): true}
	case *lpb.SearchLinksRequest_Target:
		if err := checkEntity("target", c.Target); err != nil {
			return nil, err
		}
		want, bySource = map[string]bool{entityKey(c.Target): true}, false
	case *lpb.SearchLinksRequest_Sources:
		if err := checkMultiple("sources", c.Sources); err != nil {
			return nil, err
		}
		want = map[string]bool{}
		for _, e := range c.Sources.GetEntities() {
			want[entityKey(e)] = true
		}
	case *lpb.SearchLinksRequest_Targets:
		if err := checkMultiple("targets", c.Targets); err != nil {
			return nil, err
		}
		want, bySource = map[string]bool{}, false
		for _, e := range c.Targets.GetEntities() {
			want[entityKey(e)] = true
		}
	default:
		return nil, apierror.InvalidArgument("one of source, target, sources or targets is required")
	}
	s.mu.Lock()
	all := s.links()
	s.mu.Unlock()
	var keys []string
	for n, l := range all {
		end := l.target
		if bySource {
			end = l.source
		}
		// Every project's links in the location: "You can retrieve links in
		// every project where you have the datalineage.events.get
		// permission."
		if l.location == location && want[entityKey(end)] {
			keys = append(keys, n)
		}
	}
	sort.Strings(keys)
	page, next, err := pageOf("links:"+req.String(), keys, req.GetPageToken(), size)
	if err != nil {
		return nil, err
	}
	out := &lpb.SearchLinksResponse{NextPageToken: next}
	for _, k := range page {
		out.Links = append(out.Links, all[k].proto())
	}
	return out, nil
}

func (s *Server) BatchSearchLinkProcesses(_ context.Context, req *lpb.BatchSearchLinkProcessesRequest) (*lpb.BatchSearchLinkProcessesResponse, error) {
	if _, _, err := s.checkParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	if len(req.GetLinks()) == 0 {
		return nil, apierror.InvalidArgument("links is required")
	}
	if len(req.GetLinks()) > maxBatchLinks {
		return nil, apierror.InvalidArgument("links names %d links; the maximum is %d", len(req.GetLinks()), maxBatchLinks)
	}
	names := make([]string, len(req.GetLinks()))
	for i, n := range req.GetLinks() {
		if !linkRE.MatchString(n) {
			return nil, apierror.InvalidArgument("link %q must be projects/{project}/locations/{location}/links/{link}", n)
		}
		c, err := s.checkName(linkRE, "link", n)
		if err != nil {
			return nil, err
		}
		names[i] = c
	}
	// UNVERIFIED: the default page size, which the proto does not give;
	// SearchLinks's 10.
	// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/dataplex/docs/reference/data-lineage/rest
	size, err := clampList(req.GetPageSize(), defaultLinksSize, maxLinksSize)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	all := s.links()
	s.mu.Unlock()
	byProcess := map[string][]*lpb.ProcessLinkInfo{}
	for _, n := range names {
		l, ok := all[n]
		if !ok {
			continue
		}
		for p, t := range l.processes {
			byProcess[p] = append(byProcess[p], &lpb.ProcessLinkInfo{Link: n, StartTime: timestamppb.New(t[0]), EndTime: timestamppb.New(t[1])})
		}
	}
	keys := make([]string, 0, len(byProcess))
	for p := range byProcess {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	page, next, err := pageOf("linkprocesses:"+req.GetParent()+"|"+strings.Join(req.GetLinks(), ","), keys, req.GetPageToken(), size)
	if err != nil {
		return nil, err
	}
	out := &lpb.BatchSearchLinkProcessesResponse{NextPageToken: next}
	for _, p := range page {
		infos := byProcess[p]
		sort.Slice(infos, func(i, j int) bool { return infos[i].GetLink() < infos[j].GetLink() })
		out.ProcessLinks = append(out.ProcessLinks, &lpb.ProcessLinks{Process: p, Links: infos})
	}
	return out, nil
}

// lineageSearch is a SearchLineageStreaming request, checked.
type lineageSearch struct {
	locations   map[string]bool
	roots       []*lpb.EntityReference
	downstream  bool
	deps        map[lpb.DependencyType]bool
	entities    bool
	from, until *time.Time
	maxDepth    int
	maxResults  int
	maxProcess  int
	fullProcess bool
}

func checkLimit(what string, v int32, def, max int) (int, error) {
	switch {
	case v < 0:
		return 0, apierror.InvalidArgument("%s must not be negative", what)
	case v == 0:
		return def, nil
	case int(v) > max:
		return 0, apierror.InvalidArgument("%s is %d; the maximum is %d", what, v, max)
	}
	return int(v), nil
}

func (s *Server) checkLineageSearch(req *lpb.SearchLineageStreamingRequest, fieldMask string) (*lineageSearch, error) {
	if _, _, err := s.checkParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	q := &lineageSearch{locations: map[string]bool{}}
	if len(req.GetLocations()) == 0 {
		return nil, apierror.InvalidArgument("locations is required")
	}
	for _, l := range req.GetLocations() {
		// A location ID, or projects/{p}/locations/{l}.
		if m := parentRE.FindStringSubmatch(l); m != nil {
			l = m[2]
		}
		if !locationRE.MatchString(l) {
			return nil, apierror.InvalidArgument("%q is not a location", l)
		}
		q.locations[l] = true
	}
	roots := req.GetRootCriteria().GetEntities()
	if roots == nil {
		return nil, apierror.InvalidArgument("root_criteria.entities is required")
	}
	if err := checkMultiple("root_criteria.entities", roots); err != nil {
		return nil, err
	}
	q.roots = roots.GetEntities()
	switch req.GetDirection() {
	case lpb.SearchLineageStreamingRequest_DOWNSTREAM:
		q.downstream = true
	case lpb.SearchLineageStreamingRequest_UPSTREAM:
	default:
		return nil, apierror.InvalidArgument("direction is required: DOWNSTREAM or UPSTREAM")
	}
	f := req.GetFilters()
	if len(f.GetDependencyTypes()) > 0 {
		q.deps = map[lpb.DependencyType]bool{}
		for _, d := range f.GetDependencyTypes() {
			q.deps[d] = true
		}
	}
	q.entities = f.GetEntitySet() == lpb.SearchLineageStreamingRequest_ENTITIES
	if tr := f.GetTimeRange(); tr != nil {
		if tr.GetStartTime() != nil && tr.GetEndTime() != nil {
			return nil, apierror.InvalidArgument("filters.time_range: at most one of start_time and end_time can be set")
		}
		if tr.GetStartTime() != nil {
			t := tr.GetStartTime().AsTime()
			q.from = &t
		}
		if tr.GetEndTime() != nil {
			t := tr.GetEndTime().AsTime()
			q.until = &t
		}
	}
	var err error
	lim := req.GetLimits()
	if q.maxDepth, err = checkLimit("limits.max_depth", lim.GetMaxDepth(), defaultMaxDepth, maxMaxDepth); err != nil {
		return nil, err
	}
	if q.maxResults, err = checkLimit("limits.max_results", lim.GetMaxResults(), defaultMaxResults, maxMaxResults); err != nil {
		return nil, err
	}
	if q.maxProcess, err = checkLimit("limits.max_process_per_link", lim.GetMaxProcessPerLink(), 0, maxProcessesPerLink); err != nil {
		return nil, err
	}
	for _, p := range strings.Split(fieldMask, ",") {
		if p = strings.TrimSpace(p); p == processFieldMaskPath || strings.HasPrefix(p, processFieldMaskPath+".") {
			q.fullProcess = true
		}
	}
	return q, nil
}

// matches reports whether e is matched by a root or frontier entity:
// the same FQN and fields, or the FQN with the wildcard field "*".
func matches(set map[string]bool, wildcard map[string]bool, e *lpb.EntityReference) bool {
	return set[entityKey(e)] || wildcard[e.GetFullyQualifiedName()]
}

// searchLineage runs a breadth-first search and returns the links of each
// depth in turn.
func (s *Server) searchLineage(q *lineageSearch) [][]*lpb.LineageLink {
	s.mu.Lock()
	all := s.links()
	processes := map[string]*lpb.Process{}
	for k, p := range s.processes {
		processes[k] = clone(p.P)
	}
	s.mu.Unlock()
	var cands []*link
	for _, l := range all {
		if !q.locations[l.location] {
			continue
		}
		if q.entities && (len(l.source.GetField()) > 0 || len(l.target.GetField()) > 0) {
			continue
		}
		if q.deps != nil {
			ok := false
			for d := range l.deps {
				ok = ok || q.deps[d]
			}
			if !ok {
				continue
			}
		}
		if q.from != nil && l.end.Before(*q.from) || q.until != nil && l.start.After(*q.until) {
			continue
		}
		cands = append(cands, l)
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].name < cands[j].name })
	frontier, wildcard := map[string]bool{}, map[string]bool{}
	for _, r := range q.roots {
		if len(r.GetField()) == 1 && r.GetField()[0] == "*" {
			wildcard[r.GetFullyQualifiedName()] = true
		} else {
			frontier[entityKey(r)] = true
		}
	}
	seenLink, seenEntity := map[string]bool{}, map[string]bool{}
	for k := range frontier {
		seenEntity[k] = true
	}
	var out [][]*lpb.LineageLink
	results := 0
	for depth := 1; depth <= q.maxDepth && (len(frontier) > 0 || len(wildcard) > 0) && results < q.maxResults; depth++ {
		next := map[string]bool{}
		var level []*lpb.LineageLink
		for _, l := range cands {
			from, to := l.target, l.source
			if q.downstream {
				from, to = l.source, l.target
			}
			if seenLink[l.name] || !matches(frontier, wildcard, from) {
				continue
			}
			if results >= q.maxResults {
				break
			}
			seenLink[l.name] = true
			results++
			ll := &lpb.LineageLink{Source: clone(l.source), Target: clone(l.target), Depth: int32(depth), Location: l.location}
			for _, d := range sortedDeps(l.deps) {
				ll.DependencyInfo = append(ll.DependencyInfo, &lpb.LineageLink_DependencyInfo{DependencyType: d})
			}
			if q.maxProcess > 0 {
				names := make([]string, 0, len(l.processes))
				for p := range l.processes {
					names = append(names, p)
				}
				sort.Strings(names)
				for i, p := range names {
					if i == q.maxProcess {
						break
					}
					pr := &lpb.Process{Name: p}
					if q.fullProcess && processes[p] != nil {
						pr = processes[p]
					}
					ll.Processes = append(ll.Processes, &lpb.LineageLink_LineageProcess{Process: pr})
				}
			}
			level = append(level, ll)
			if k := entityKey(to); !seenEntity[k] {
				seenEntity[k] = true
				next[k] = true
			}
		}
		if len(level) > 0 {
			out = append(out, level)
		}
		frontier, wildcard = next, nil
	}
	return out
}

// fieldMaskOf is a call's response field mask (the x-goog-fieldmask
// system parameter).
func fieldMaskOf(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	return strings.Join(md.Get("x-goog-fieldmask"), ",")
}

func (s *Server) SearchLineageStreaming(req *lpb.SearchLineageStreamingRequest, stream lpb.Lineage_SearchLineageStreamingServer) error {
	q, err := s.checkLineageSearch(req, fieldMaskOf(stream.Context()))
	if err != nil {
		return err
	}
	levels := s.searchLineage(q)
	if len(levels) == 0 {
		return stream.Send(&lpb.SearchLineageStreamingResponse{})
	}
	for _, level := range levels {
		if err := stream.Send(&lpb.SearchLineageStreamingResponse{Links: level}); err != nil {
			return err
		}
	}
	return nil
}
