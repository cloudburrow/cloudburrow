package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/asset/apiv1/assetpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// Cloud Asset Inventory's feeds (#2361): create, get, list, patch and
// delete under a project, folder or the organization, and their delivery:
// each poll takes a snapshot of every feed's scope, and each change the
// history records since the feed's last delivery that the feed selects
// (its asset names or types, its content type changed, its condition
// true) is published to its Pub/Sub topic as a TemporalAsset's JSON, with
// its prior asset and state, as
// https://docs.cloud.google.com/asset-inventory/docs/monitoring-asset-changes
// shows (read 2026-12-01). Google publishes within minutes; here within one
// poll (CLOUDBURROW_ASSET_FEED_INTERVAL, 10s by default).

const (
	feedKey           = "cloudasset/feeds/"
	maxFeedsPerParent = 200
)

// feedID is a client-assigned feed ID. Google publishes no rule beyond
// "a unique asset feed identifier" (UNVERIFIED, re-read 2026-12-01:
// https://docs.cloud.google.com/asset-inventory/docs/monitor-asset-changes
// and the feeds.create reference): letters, digits, - and _, at most 100,
// starting with a letter or digit.
var feedID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)

var feedTopic = regexp.MustCompile(`^projects/[^/]+/topics/[^/]+$`)

type storedFeed struct {
	Feed json.RawMessage `json:"feed"`
	// Cursor is the history log key the feed has delivered through.
	Cursor string `json:"cursor"`
}

// feedRunner is the poller's state.
type feedRunner struct {
	once sync.Once
	mu   sync.Mutex
	// send replaces Pub/Sub in unit tests.
	send func(topic string, data []byte) error
}

func (a iamAnalysis) loadFeed(st store.Store, name string) (*assetpb.Feed, storedFeed, error) {
	b, err := st.Get(feedKey + name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, storedFeed{}, apierror.NotFound("Feed %s does not exist.", name)
	}
	if err != nil {
		return nil, storedFeed{}, apierror.Internal(err, "read the feed")
	}
	var sf storedFeed
	if err := json.Unmarshal(b, &sf); err != nil {
		return nil, sf, apierror.Internal(err, "decode the feed")
	}
	f := &assetpb.Feed{}
	if err := protojson.Unmarshal(sf.Feed, f); err != nil {
		return nil, sf, apierror.Internal(err, "decode the feed")
	}
	return f, sf, nil
}

func putFeed(st store.Store, f *assetpb.Feed, cursor string) error {
	b, err := protojson.Marshal(f)
	if err != nil {
		return apierror.Internal(err, "encode the feed")
	}
	sb, _ := json.Marshal(storedFeed{Feed: b, Cursor: cursor})
	if err := st.Put(feedKey+f.GetName(), sb); err != nil {
		return apierror.Internal(err, "store the feed")
	}
	return nil
}

// feedName splits {parent}/feeds/{id}, the parent made canonical.
func (a iamAnalysis) feedName(p string) (parent, id string, err error) {
	i := strings.Index(p, feedsPart)
	parent, rest := p[:i], strings.TrimPrefix(p[i+len(feedsPart):], "/")
	canon, err := a.canonicalParent(parent)
	if err != nil {
		return "", "", err
	}
	return canon, rest, nil
}

func (a iamAnalysis) serveFeeds(r *http.Request, p string) (any, error) {
	st, err := a.store()
	if err != nil {
		return nil, err
	}
	parent, id, err := a.feedName(p)
	if err != nil {
		return nil, err
	}
	switch {
	case id == "" && r.Method == http.MethodPost:
		return a.createFeed(r, st, parent)
	case id == "" && r.Method == http.MethodGet:
		keys, err := st.List(feedKey + parent + feedsPart + "/")
		if err != nil {
			return nil, apierror.Internal(err, "list the feeds")
		}
		resp := &assetpb.ListFeedsResponse{}
		for _, k := range keys {
			f, _, err := a.loadFeed(st, strings.TrimPrefix(k, feedKey))
			if err == nil {
				resp.Feeds = append(resp.Feeds, f)
			}
		}
		return resp, nil
	case id != "" && r.Method == http.MethodGet:
		f, _, err := a.loadFeed(st, parent+feedsPart+"/"+id)
		return f, err
	case id != "" && r.Method == http.MethodPatch:
		return a.updateFeed(r, st, parent+feedsPart+"/"+id)
	case id != "" && r.Method == http.MethodDelete:
		name := parent + feedsPart + "/" + id
		if _, _, err := a.loadFeed(st, name); err != nil {
			return nil, err
		}
		if err := st.Delete(feedKey + name); err != nil {
			return nil, apierror.Internal(err, "delete the feed")
		}
		return &emptypb.Empty{}, nil
	}
	return nil, apierror.NotFound("%s %s is not served", r.Method, r.URL.Path)
}

// checkFeed is a feed's validation, as Google's reference states it.
func (a iamAnalysis) checkFeed(f *assetpb.Feed, parent string) error {
	if len(f.GetAssetNames()) == 0 && len(f.GetAssetTypes()) == 0 {
		return apierror.InvalidArgument("A feed must specify asset_names, asset_types or both.")
	}
	want, err := assetinv.ParseTypes(f.GetAssetTypes(), a.out.inventory().reg.Types())
	if err != nil {
		return apierror.InvalidArgument("%v", err)
	}
	topic := f.GetFeedOutputConfig().GetPubsubDestination().GetTopic()
	if topic == "" {
		return apierror.InvalidArgument("feed_output_config.pubsub_destination.topic is required.")
	}
	if !feedTopic.MatchString(topic) {
		return apierror.InvalidArgument("Invalid Pub/Sub topic %q: it must be projects/PROJECT_ID/topics/TOPIC_ID.", topic)
	}
	if err := checkContent(f.GetContentType(), parent, f.GetRelationshipTypes()); err != nil {
		return err
	}
	// The asset names' types count as asset types do: a known asset's
	// type must have the relationships asked for (Feed.relationship_types).
	relTypes := append([]string(nil), f.GetAssetTypes()...)
	if f.GetContentType() == assetpb.ContentType_RELATIONSHIP && len(f.GetAssetNames()) > 0 {
		if hist, err := a.history(); err == nil {
			for _, n := range f.GetAssetNames() {
				if t, err := hist.Type(n); err == nil && t != "" {
					relTypes = append(relTypes, regexp.QuoteMeta(t))
				}
			}
		}
	}
	if _, err := checkRelationships(f.GetContentType(), f.GetRelationshipTypes(), relTypes, want); err != nil {
		return err
	}
	if e := f.GetCondition().GetExpression(); e != "" {
		// "Condition expressions are limited to 3,000 characters."
		// (monitor-asset-changes, read 2026-12-02).
		if n := utf8.RuneCountInString(e); n > assetinv.MaxConditionLength {
			return apierror.InvalidArgument("Invalid condition expression: it is %d characters long; condition expressions are limited to %d characters.", n, assetinv.MaxConditionLength)
		}
		if _, err := assetinv.CompileCondition(e); err != nil {
			return apierror.InvalidArgument("%v", err)
		}
	}
	return nil
}

func (a iamAnalysis) createFeed(r *http.Request, st store.Store, parent string) (any, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, apierror.InvalidArgument("The request body could not be read: %v", err)
	}
	req := &assetpb.CreateFeedRequest{}
	if err := (protojson.UnmarshalOptions{}).Unmarshal(b, req); err != nil {
		return nil, apierror.InvalidArgument("Invalid JSON payload received. %v", err)
	}
	// The fields the body leaves out may be query parameters, as Google's
	// transcoding takes them: hashicorp/google sends ?feedId=.
	if req.FeedId == "" {
		req.FeedId = r.URL.Query().Get("feedId")
	}
	if req.GetFeedId() == "" {
		return nil, apierror.InvalidArgument("feed_id is required.")
	}
	if !feedID.MatchString(req.GetFeedId()) {
		return nil, apierror.InvalidArgument("Invalid feed_id %q.", req.GetFeedId())
	}
	f := req.GetFeed()
	if f == nil {
		return nil, apierror.InvalidArgument("feed is required.")
	}
	name := parent + feedsPart + "/" + req.GetFeedId()
	if f.GetName() != "" && f.GetName() != name {
		if _, id, err := a.feedName(f.GetName()); err != nil || id != req.GetFeedId() {
			return nil, apierror.InvalidArgument("feed.name %q does not match the parent and feed_id.", f.GetName())
		}
	}
	f.Name = name
	if err := a.checkFeed(f, parent); err != nil {
		return nil, err
	}
	a.out.inventory().feeds.mu.Lock()
	defer a.out.inventory().feeds.mu.Unlock()
	if _, _, err := a.loadFeed(st, name); err == nil {
		return nil, apierror.AlreadyExists("Feed %s already exists.", name)
	}
	keys, _ := st.List(feedKey + parent + feedsPart + "/")
	if len(keys) >= maxFeedsPerParent {
		return nil, &apierror.Error{Code: codes.ResourceExhausted, Reason: "rateLimitExceeded",
			Message: fmt.Sprintf("%s already has %d feeds, the most a parent may have.", parent, maxFeedsPerParent)}
	}
	// A baseline: the feed publishes what changes after it is made.
	s, err := a.scope(parent)
	if err != nil {
		return nil, err
	}
	hist, err := a.history()
	if err != nil {
		return nil, err
	}
	if _, err := a.snapshot(r.Context(), s, a.feedTypes(hist, f)); err != nil {
		return nil, err
	}
	if err := putFeed(st, f, hist.LastLogKey()); err != nil {
		return nil, err
	}
	// "The first message published to the Pub/Sub topic is a welcome
	// message in the format of a string", not a TemporalAsset; Google does
	// not give its text (UNVERIFIED, re-read 2026-12-01:
	// https://docs.cloud.google.com/asset-inventory/docs/monitor-asset-changes).
	_ = a.publish(r.Context(), f.GetFeedOutputConfig().GetPubsubDestination().GetTopic(),
		[]byte(fmt.Sprintf("You have successfully configured real time feed '%s' with Pub/Sub topic '%s'.", name,
			f.GetFeedOutputConfig().GetPubsubDestination().GetTopic())))
	return f, nil
}

// feedMaskFields are the fields a patch may update.
var feedMaskFields = map[string]string{"asset_names": "asset_names", "assetNames": "asset_names", "asset_types": "asset_types",
	"assetTypes": "asset_types", "content_type": "content_type", "contentType": "content_type",
	"feed_output_config": "feed_output_config", "feedOutputConfig": "feed_output_config", "condition": "condition",
	"relationship_types": "relationship_types", "relationshipTypes": "relationship_types"}

func (a iamAnalysis) updateFeed(r *http.Request, st store.Store, name string) (any, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, apierror.InvalidArgument("The request body could not be read: %v", err)
	}
	// The mask's paths may be snake_case, as gcloud sends them
	// ("asset_types") and Google takes them, which protojson's FieldMask
	// refuses: the mask is read apart from the rest.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, apierror.InvalidArgument("Invalid JSON payload received. %v", err)
	}
	mask := r.URL.Query().Get("updateMask") // hashicorp/google's ?updateMask=a,b
	for _, k := range []string{"updateMask", "update_mask"} {
		if m, ok := raw[k]; ok {
			if err := json.Unmarshal(m, &mask); err != nil {
				return nil, apierror.InvalidArgument("Invalid value at 'update_mask' (type.googleapis.com/google.protobuf.FieldMask): %s", m)
			}
			delete(raw, k)
		}
	}
	rest, _ := json.Marshal(raw)
	req := &assetpb.UpdateFeedRequest{}
	if err := (protojson.UnmarshalOptions{}).Unmarshal(rest, req); err != nil {
		return nil, apierror.InvalidArgument("Invalid JSON payload received. %v", err)
	}
	if mask != "" {
		req.UpdateMask = &fieldmaskpb.FieldMask{Paths: strings.Split(mask, ",")}
	}
	inv := a.out.inventory()
	inv.feeds.mu.Lock()
	defer inv.feeds.mu.Unlock()
	f, sf, err := a.loadFeed(st, name)
	if err != nil {
		return nil, err
	}
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		return nil, apierror.InvalidArgument("update_mask is required and must not be empty.")
	}
	in := req.GetFeed()
	before := proto.Clone(f).(*assetpb.Feed)
	for _, p := range paths {
		switch feedMaskFields[p] {
		case "asset_names":
			f.AssetNames = in.GetAssetNames()
		case "asset_types":
			f.AssetTypes = in.GetAssetTypes()
		case "content_type":
			f.ContentType = in.GetContentType()
		case "feed_output_config":
			f.FeedOutputConfig = in.GetFeedOutputConfig()
		case "condition":
			f.Condition = in.GetCondition()
		case "relationship_types":
			f.RelationshipTypes = in.GetRelationshipTypes()
		default:
			return nil, apierror.InvalidArgument("update_mask path %q is not a field a feed update may change.", p)
		}
	}
	parent := name[:strings.Index(name, feedsPart)]
	if err := a.checkFeed(f, parent); err != nil {
		return nil, err
	}
	cursor := sf.Cursor
	if !slices.Equal(before.GetAssetNames(), f.GetAssetNames()) || !slices.Equal(before.GetAssetTypes(), f.GetAssetTypes()) {
		// The polls snapshot only the types the feeds select, so a type
		// the update adds may not be recorded yet: it is recorded now,
		// with the changes before the update delivered as the feed was,
		// and the feed publishes what changes after it, as it does after
		// its creation.
		s, err := a.scope(parent)
		if err != nil {
			return nil, err
		}
		hist, err := a.history()
		if err != nil {
			return nil, err
		}
		if _, err := a.snapshot(r.Context(), s, assetinv.Union(a.feedTypes(hist, before), a.feedTypes(hist, f))); err != nil {
			return nil, err
		}
		cursor, _ = a.deliverFeed(r.Context(), hist, before, s, cursor)
	}
	if err := putFeed(st, f, cursor); err != nil {
		return nil, err
	}
	return f, nil
}

// ---- delivery ----

func feedInterval() time.Duration {
	if v := os.Getenv("CLOUDBURROW_ASSET_FEED_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= time.Second {
			return d
		}
	}
	return 10 * time.Second
}

// runFeeds polls every feed until ctx ends.
func (a iamAnalysis) runFeeds(ctx context.Context) {
	t := time.NewTicker(feedInterval())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.pollFeeds(ctx)
		}
	}
}

// pollFeeds delivers each feed's changes once.
func (a iamAnalysis) pollFeeds(ctx context.Context) {
	st, err := a.store()
	if err != nil {
		return
	}
	keys, err := st.List(feedKey)
	if err != nil || len(keys) == 0 {
		return
	}
	inv := a.out.inventory()
	inv.feeds.mu.Lock()
	defer inv.feeds.mu.Unlock()
	hist, err := a.history()
	if err != nil {
		return
	}
	// Each parent's snapshot covers the types its feeds select, which
	// records every change a feed of it publishes without reading the
	// services no feed watches.
	type loaded struct {
		f      *assetpb.Feed
		cursor string
		parent string
	}
	var feeds []loaded
	selects := map[string][]*assetinv.TypeFilter{}
	for _, k := range keys {
		name := strings.TrimPrefix(k, feedKey)
		f, sf, err := a.loadFeed(st, name)
		if err != nil {
			continue
		}
		parent := name[:strings.Index(name, feedsPart)]
		feeds = append(feeds, loaded{f, sf.Cursor, parent})
		selects[parent] = append(selects[parent], a.feedTypes(hist, f))
	}
	scoped := map[string]assetScope{}
	for parent, fs := range selects {
		s, err := a.scope(parent)
		if err != nil {
			continue
		}
		if _, err := a.snapshot(ctx, s, assetinv.Union(fs...)); err != nil {
			continue
		}
		scoped[parent] = s
	}
	for _, l := range feeds {
		s, ok := scoped[l.parent]
		if !ok {
			continue
		}
		if cursor, _ := a.deliverFeed(ctx, hist, l.f, s, l.cursor); cursor != l.cursor {
			_ = putFeed(st, l.f, cursor)
		}
	}
}

// deliverFeed publishes a feed's changes after cursor: the cursor it has
// delivered through, and whether that is the log's end (false when the
// topic is unreachable: delivery resumes from the cursor).
func (a iamAnalysis) deliverFeed(ctx context.Context, hist *assetinv.History, f *assetpb.Feed, s assetScope, cursor string) (string, bool) {
	log, err := hist.Log(cursor)
	if err != nil {
		return cursor, false
	}
	for _, e := range log {
		for _, msg := range a.feedMessages(hist, f, s, e) {
			if err := a.publish(ctx, f.GetFeedOutputConfig().GetPubsubDestination().GetTopic(), msg); err != nil {
				return cursor, false
			}
		}
		cursor = e.Key
	}
	return cursor, true
}

// feedTypes are the asset types a feed selects: its asset_types and each
// of its asset_names' recorded type; nil, every type, when it names an
// asset the history has not held, whose type is not known yet.
func (a iamAnalysis) feedTypes(hist *assetinv.History, f *assetpb.Feed) *assetinv.TypeFilter {
	var fs []*assetinv.TypeFilter
	if len(f.GetAssetTypes()) > 0 {
		want, err := assetinv.ParseTypes(f.GetAssetTypes(), a.out.inventory().reg.Types())
		if err != nil {
			return nil
		}
		fs = append(fs, want)
	}
	var types []string
	for _, n := range f.GetAssetNames() {
		t, err := hist.Type(canonicalAssetName(a, n))
		if err != nil || t == "" {
			return nil
		}
		types = append(types, t)
	}
	if len(types) > 0 {
		fs = append(fs, assetinv.ForTypes(types, nil))
	}
	return assetinv.Union(fs...)
}

// feedMessages are a change's TemporalAsset JSON messages when the feed
// selects it, none when not: one for every content type but
// RELATIONSHIP, whose records are one per relationship (as ListAssets
// gives them), so a change publishes one message for each relationship it
// adds (prior DOES_NOT_EXIST) or ends (deleted, the relationship as its
// prior asset). Google does not say how a relationship feed splits a
// change into messages (UNVERIFIED, re-read 2026-12-02:
// https://docs.cloud.google.com/asset-inventory/docs/monitor-asset-changes).
func (a iamAnalysis) feedMessages(hist *assetinv.History, f *assetpb.Feed, s assetScope, e assetinv.LogEntry) [][]byte {
	if f.GetContentType() == assetpb.ContentType_RELATIONSHIP {
		return a.relationshipMessages(hist, f, s, e)
	}
	if m := a.feedMessage(hist, f, s, e); m != nil {
		return [][]byte{m}
	}
	return nil
}

// feedVersion is the change's version of the asset, and its index in
// vs, when the feed selects the asset; i < 0 when not.
func (a iamAnalysis) feedVersion(hist *assetinv.History, f *assetpb.Feed, s assetScope, e assetinv.LogEntry) ([]assetinv.Version, int, *assetpb.Asset) {
	vs, err := hist.Versions(e.Name)
	if err != nil {
		return nil, -1, nil
	}
	i := -1
	for j := len(vs) - 1; j >= 0; j-- {
		if vs[j].Start.Equal(e.At) {
			i = j
			break
		}
	}
	if i < 0 {
		return nil, -1, nil
	}
	cur, err := vs[i].Decode()
	if err != nil || !inScope(cur.GetAncestors(), s) || !assetinv.Monitored(cur.GetAssetType()) {
		return nil, -1, nil
	}
	named := false
	for _, n := range f.GetAssetNames() {
		if canonicalAssetName(a, n) == e.Name {
			named = true
		}
	}
	if !named {
		if len(f.GetAssetTypes()) == 0 {
			return nil, -1, nil
		}
		want, err := assetinv.ParseTypes(f.GetAssetTypes(), nil)
		if err != nil || !want.Matches(cur.GetAssetType()) {
			return nil, -1, nil
		}
	}
	return vs, i, cur
}

func feedRelTypes(f *assetpb.Feed) map[string]bool {
	if len(f.GetRelationshipTypes()) == 0 {
		return nil
	}
	rels := map[string]bool{}
	for _, r := range f.GetRelationshipTypes() {
		rels[r] = true
	}
	return rels
}

// relationshipMessages are a RELATIONSHIP feed's messages for a change:
// the relationships it adds and ends, each its own TemporalAsset.
func (a iamAnalysis) relationshipMessages(hist *assetinv.History, f *assetpb.Feed, s assetScope, e assetinv.LogEntry) [][]byte {
	vs, i, cur := a.feedVersion(hist, f, s, e)
	if i < 0 {
		return nil
	}
	rels := feedRelTypes(f)
	key := func(x *assetpb.Asset) string {
		r := x.GetRelatedAsset()
		return r.GetRelationshipType() + "\x00" + r.GetAsset()
	}
	var prior []*assetpb.Asset
	if i > 0 && !vs[i-1].Deleted {
		if p, err := vs[i-1].Decode(); err == nil {
			prior = assetinv.Content(p, assetpb.ContentType_RELATIONSHIP, rels)
		}
	}
	var now []*assetpb.Asset
	if !vs[i].Deleted {
		now = assetinv.Content(cur, assetpb.ContentType_RELATIONSHIP, rels)
	}
	had := map[string]bool{}
	for _, x := range prior {
		had[key(x)] = true
	}
	has := map[string]bool{}
	for _, x := range now {
		has[key(x)] = true
	}
	var tas []*assetpb.TemporalAsset
	at := timestamppb.New(vs[i].Start)
	for _, x := range now {
		if !had[key(x)] {
			x.UpdateTime = at
			tas = append(tas, &assetpb.TemporalAsset{Window: &assetpb.TimeWindow{StartTime: at}, Asset: x,
				PriorAssetState: assetpb.TemporalAsset_DOES_NOT_EXIST})
		}
	}
	for _, x := range prior {
		if !has[key(x)] {
			gone := proto.Clone(x).(*assetpb.Asset)
			gone.UpdateTime = at
			tas = append(tas, &assetpb.TemporalAsset{Window: &assetpb.TimeWindow{StartTime: at}, Asset: gone, Deleted: true,
				PriorAssetState: assetpb.TemporalAsset_PRESENT, PriorAsset: x})
		}
	}
	var cond *assetinv.Condition
	if e := f.GetCondition().GetExpression(); e != "" {
		c, err := assetinv.CompileCondition(e)
		if err != nil {
			return nil
		}
		cond = c
	}
	var out [][]byte
	for _, ta := range tas {
		if cond != nil && !cond.Eval(ta) {
			continue
		}
		if b, err := protojson.Marshal(ta); err == nil {
			out = append(out, []byte(assetinv.Canonical(b)))
		}
	}
	return out
}

// feedMessage is a change's TemporalAsset JSON when the feed selects it,
// nil when not.
func (a iamAnalysis) feedMessage(hist *assetinv.History, f *assetpb.Feed, s assetScope, e assetinv.LogEntry) []byte {
	vs, err := hist.Versions(e.Name)
	if err != nil {
		return nil
	}
	i := -1
	for j := len(vs) - 1; j >= 0; j-- {
		if vs[j].Start.Equal(e.At) {
			i = j
			break
		}
	}
	if i < 0 {
		return nil
	}
	cur, err := vs[i].Decode()
	if err != nil || !inScope(cur.GetAncestors(), s) || !assetinv.Monitored(cur.GetAssetType()) {
		return nil
	}
	named := false
	for _, n := range f.GetAssetNames() {
		if canonicalAssetName(a, n) == e.Name {
			named = true
		}
	}
	if !named {
		if len(f.GetAssetTypes()) == 0 {
			return nil
		}
		want, err := assetinv.ParseTypes(f.GetAssetTypes(), nil)
		if err != nil || !want.Matches(cur.GetAssetType()) {
			return nil
		}
	}
	ct := f.GetContentType()
	rels := map[string]bool(nil)
	if len(f.GetRelationshipTypes()) > 0 {
		rels = map[string]bool{}
		for _, r := range f.GetRelationshipTypes() {
			rels[r] = true
		}
	}
	project := func(x *assetpb.Asset) *assetpb.Asset {
		if recs := assetinv.Content(x, ct, rels); len(recs) > 0 {
			return recs[0]
		}
		return assetinv.Content(x, assetpb.ContentType_CONTENT_TYPE_UNSPECIFIED, nil)[0]
	}
	ta := &assetpb.TemporalAsset{Window: &assetpb.TimeWindow{StartTime: timestamppb.New(vs[i].Start)}, Deleted: vs[i].Deleted}
	if vs[i].Deleted {
		ta.Asset = cur
	} else {
		ta.Asset = project(cur)
	}
	switch {
	case i == 0:
		ta.PriorAssetState = assetpb.TemporalAsset_DOES_NOT_EXIST
		if !vs[i].Deleted && ct != assetpb.ContentType_CONTENT_TYPE_UNSPECIFIED && assetinv.ContentKey(cur, ct, false) == "absent" {
			return nil
		}
	case vs[i-1].Deleted:
		ta.PriorAssetState = assetpb.TemporalAsset_DELETED
	default:
		prior, err := vs[i-1].Decode()
		if err != nil {
			ta.PriorAssetState = assetpb.TemporalAsset_INVALID
			break
		}
		if !vs[i].Deleted && assetinv.ContentKey(prior, ct, false) == assetinv.ContentKey(cur, ct, false) {
			// Nothing of the feed's content changed.
			return nil
		}
		ta.PriorAssetState = assetpb.TemporalAsset_PRESENT
		ta.PriorAsset = project(prior)
	}
	if e := f.GetCondition().GetExpression(); e != "" {
		c, err := assetinv.CompileCondition(e)
		if err != nil || !c.Eval(ta) {
			return nil
		}
	}
	b, err := protojson.Marshal(ta)
	if err != nil {
		return nil
	}
	return []byte(assetinv.Canonical(b))
}

// publish sends one message to a topic of the instance's Pub/Sub.
func (a iamAnalysis) publish(ctx context.Context, topic string, data []byte) error {
	if send := a.out.inventory().feeds.send; send != nil {
		return send(topic, data)
	}
	addr := a.out.remoteAddr("pubsub")
	if addr == "" {
		return errors.New("Pub/Sub is not served")
	}
	conn, err := a.out.conn(addr)
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err = pubsubpb.NewPublisherClient(conn).Publish(pctx, &pubsubpb.PublishRequest{Topic: topic,
		Messages: []*pubsubpb.PubsubMessage{{Data: data}}})
	return err
}

// sortedFeeds is for tests.
func sortedFeeds(fs []*assetpb.Feed) []*assetpb.Feed {
	sort.Slice(fs, func(i, j int) bool { return fs[i].GetName() < fs[j].GetName() })
	return fs
}
