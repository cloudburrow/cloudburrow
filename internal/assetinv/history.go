package assetinv

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

// Retention is how long history is kept: "Cloud Asset Inventory keeps a
// five-week history" and readTime and readTimeWindow reach back 35 days.
const Retention = 35 * 24 * time.Hour

// History is every asset's versions, as the inventory has observed them:
// each snapshot of a scope (a project, or the folders and organization)
// starts a version of each asset that is new or changed and ends the
// version of each that is gone, at the snapshot's time. Google records a
// change when it happens; here a version starts when a snapshot first
// sees it (any list, search, export, history read or feed poll takes one),
// so a window's start is at most one snapshot late.
type History struct {
	St store.Store
	mu sync.Mutex
}

// Version is one window of an asset.
type Version struct {
	Start   time.Time       `json:"start"`
	End     time.Time       `json:"end,omitempty"`
	Deleted bool            `json:"deleted,omitempty"`
	Asset   json.RawMessage `json:"asset"`
	Hash    string          `json:"hash"`
}

// Open is whether the version is current.
func (v Version) Open() bool { return v.End.IsZero() }

// Decode is the version's full asset.
func (v Version) Decode() (*assetpb.Asset, error) {
	a := &assetpb.Asset{}
	if err := protojson.Unmarshal(v.Asset, a); err != nil {
		return nil, err
	}
	return a, nil
}

type record struct {
	Versions []Version `json:"versions"`
}

// LogEntry is one change, in the order it was recorded.
type LogEntry struct {
	Key  string    `json:"-"`
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

const (
	versionsKey = "cloudasset/history/v/"
	indexKey    = "cloudasset/history/idx/"
	logKey      = "cloudasset/history/log/"
)

// versionKey is an asset's versions key. A name may hold an escaped
// slash (a tag binding's, #2366), which the store refuses in a key:
// its percent signs are escaped, so the key never holds one.
func versionKey(name string) string {
	return versionsKey + strings.ReplaceAll(name, "%", "%25")
}

func hashOf(a *assetpb.Asset) (string, []byte, error) {
	c := proto.Clone(a).(*assetpb.Asset)
	c.UpdateTime = nil
	b, err := protojson.Marshal(c)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256([]byte(Canonical(b)))
	return hex.EncodeToString(sum[:]), b, nil
}

func (h *History) get(name string) (record, error) {
	var r record
	b, err := h.St.Get(versionKey(name))
	if errors.Is(err, store.ErrNotFound) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r)
}

// Record takes a snapshot of scope (projects/ID, or "hierarchy") at at.
// covers is whether assets hold every asset of a type the scope has: the
// snapshot ends the versions of the assets it no longer has only for the
// types it covers, so a request filtered to some types (a history read of
// one asset, a filtered list or search) records the deletions of those
// types and leaves every other type's versions as they are, and a source
// that failed to read its service (#2366) deletes nothing. A nil covers
// covers no type.
//
// The scope's index keeps each asset's type, so a snapshot of a few types
// reads only the records of its own types' missing assets: a history
// read of one asset in a scope of thousands reads a handful (main CI
// 46893405408).
func (h *History) Record(scope string, assets []*assetpb.Asset, at time.Time, covers func(assetType string) bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	at = at.UTC()
	var ops []store.Op
	present := map[string]bool{}
	logged := 0
	addLog := func(name string) {
		e, _ := json.Marshal(LogEntry{Name: name, At: at})
		key := fmt.Sprintf("%s%020d-%06d", logKey, at.UnixNano(), logged)
		logged++
		ops = append(ops, store.Op{Kind: store.OpPut, Key: key, Value: e})
	}
	idx := h.index(scope)
	changed := false
	for _, a := range assets {
		present[a.GetName()] = true
		if t, ok := idx[a.GetName()]; !ok || t != a.GetAssetType() {
			idx[a.GetName()] = a.GetAssetType()
			changed = true
		}
		hash, _, err := hashOf(a)
		if err != nil {
			return err
		}
		r, err := h.get(a.GetName())
		if err != nil {
			return err
		}
		if n := len(r.Versions); n > 0 && r.Versions[n-1].Open() && !r.Versions[n-1].Deleted && r.Versions[n-1].Hash == hash {
			continue
		}
		if n := len(r.Versions); n > 0 && r.Versions[n-1].Open() {
			r.Versions[n-1].End = at
		}
		c := proto.Clone(a).(*assetpb.Asset)
		c.UpdateTime = timestamppb.New(at)
		b, err := protojson.Marshal(c)
		if err != nil {
			return err
		}
		r.Versions = append(prune(r.Versions, at), Version{Start: at, Asset: json.RawMessage(Canonical(b)), Hash: hash})
		rb, _ := json.Marshal(r)
		ops = append(ops, store.Op{Kind: store.OpPut, Key: versionKey(a.GetName()), Value: rb})
		addLog(a.GetName())
	}
	if covers != nil {
		missing := make([]string, 0, len(idx))
		for n, t := range idx {
			// A type the snapshot does not cover is passed over unread;
			// "" is an entry indexed before the index kept types.
			if !present[n] && (t == "" || covers(t)) {
				missing = append(missing, n)
			}
		}
		sort.Strings(missing)
		for _, n := range missing {
			r, err := h.get(n)
			if err != nil {
				return err
			}
			last := len(r.Versions) - 1
			if last < 0 || r.Versions[last].Deleted {
				delete(idx, n)
				changed = true
				continue
			}
			prior, err := r.Versions[last].Decode()
			if err != nil {
				return err
			}
			if idx[n] == "" {
				idx[n] = prior.GetAssetType()
				changed = true
				if !covers(prior.GetAssetType()) {
					continue
				}
			}
			delete(idx, n)
			changed = true
			r.Versions[last].End = at
			gone := &assetpb.Asset{Name: prior.GetName(), AssetType: prior.GetAssetType(), Ancestors: prior.GetAncestors(), UpdateTime: timestamppb.New(at)}
			b, _ := protojson.Marshal(gone)
			r.Versions = append(prune(r.Versions, at), Version{Start: at, Deleted: true, Asset: json.RawMessage(Canonical(b)), Hash: "deleted"})
			rb, _ := json.Marshal(r)
			ops = append(ops, store.Op{Kind: store.OpPut, Key: versionKey(n), Value: rb})
			addLog(n)
		}
	}
	if changed {
		ib, _ := json.Marshal(idx)
		ops = append(ops, store.Op{Kind: store.OpPut, Key: indexKey + scope, Value: ib})
	}
	if len(ops) == 0 {
		return nil
	}
	return h.St.Commit(ops)
}

// index is a scope's indexed assets, each name's asset type by name. An
// index written before it kept types (a list of names) reads with every
// type "", which Record fills in from the asset's versions.
func (h *History) index(scope string) map[string]string {
	idx := map[string]string{}
	b, err := h.St.Get(indexKey + scope)
	if err != nil {
		return idx
	}
	if json.Unmarshal(b, &idx) == nil {
		return idx
	}
	idx = map[string]string{}
	var names []string
	if json.Unmarshal(b, &names) == nil {
		for _, n := range names {
			idx[n] = ""
		}
	}
	return idx
}

// prune drops versions that ended before the retention.
func prune(vs []Version, now time.Time) []Version {
	cut := now.Add(-Retention)
	i := 0
	for i < len(vs)-1 && !vs[i].End.IsZero() && vs[i].End.Before(cut) {
		i++
	}
	return vs[i:]
}

// Versions are an asset's recorded versions, oldest first.
func (h *History) Versions(name string) ([]Version, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, err := h.get(name)
	return r.Versions, err
}

// At is the version of name current at t, ok false when none was.
func (h *History) At(name string, t time.Time) (Version, bool, error) {
	vs, err := h.Versions(name)
	if err != nil {
		return Version{}, false, err
	}
	for i := len(vs) - 1; i >= 0; i-- {
		v := vs[i]
		if !v.Start.After(t) && (v.Open() || v.End.After(t)) {
			return v, !v.Deleted, nil
		}
	}
	return Version{}, false, nil
}

// Indexed are the asset names a scope's snapshots have held, sorted.
func (h *History) Indexed(scope string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	idx := h.index(scope)
	out := make([]string, 0, len(idx))
	for n := range idx {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Type is a recorded asset's type, from its latest version; "" when the
// history has none of it.
func (h *History) Type(name string) (string, error) {
	vs, err := h.Versions(name)
	if err != nil || len(vs) == 0 {
		return "", err
	}
	a, err := vs[len(vs)-1].Decode()
	if err != nil {
		return "", err
	}
	return a.GetAssetType(), nil
}

// Names are every asset name with a version whose name starts with one
// of prefixes ("" for all).
func (h *History) Names() ([]string, error) {
	keys, err := h.St.List(versionsKey)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, strings.ReplaceAll(strings.TrimPrefix(k, versionsKey), "%25", "%"))
	}
	return out, nil
}

// Log is the changes recorded after the key after ("" for all), oldest
// first; entries older than the retention are removed.
func (h *History) Log(after string) ([]LogEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	keys, err := h.St.List(logKey)
	if err != nil {
		return nil, err
	}
	cut := fmt.Sprintf("%s%020d", logKey, time.Now().Add(-Retention).UnixNano())
	var out []LogEntry
	var stale []store.Op
	for _, k := range keys {
		if k < cut {
			stale = append(stale, store.Op{Kind: store.OpDelete, Key: k})
			continue
		}
		if k <= after {
			continue
		}
		b, err := h.St.Get(k)
		if err != nil {
			continue
		}
		var e LogEntry
		if json.Unmarshal(b, &e) == nil {
			e.Key = k
			out = append(out, e)
		}
	}
	if len(stale) > 0 {
		_ = h.St.Commit(stale)
	}
	return out, nil
}

// LastLogKey is the newest change's key, "" when there is none.
func (h *History) LastLogKey() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	keys, err := h.St.List(logKey)
	if err != nil || len(keys) == 0 {
		return ""
	}
	return keys[len(keys)-1]
}

// Window is the versions of name that overlap [start, end], projected
// to a content type: adjacent versions equal in that content are one
// window, and a version without the content (an asset with no allow
// policy, for IAM_POLICY) is left out.
func Window(vs []Version, start, end time.Time, ct assetpb.ContentType) ([]*assetpb.TemporalAsset, error) {
	type win struct {
		v     Version
		key   string
		end   time.Time
		asset *assetpb.Asset
	}
	var merged []win
	for _, v := range vs {
		a, err := v.Decode()
		if err != nil {
			return nil, err
		}
		key := ContentKey(a, ct, v.Deleted)
		if n := len(merged); n > 0 && merged[n-1].key == key {
			merged[n-1].end = v.End
			continue
		}
		merged = append(merged, win{v: v, key: key, end: v.End, asset: a})
	}
	var out []*assetpb.TemporalAsset
	for _, w := range merged {
		if w.key == "absent" {
			continue
		}
		if !start.IsZero() && !w.end.IsZero() && w.end.Before(start) {
			continue
		}
		if w.v.Start.After(end) {
			continue
		}
		ta := &assetpb.TemporalAsset{Deleted: w.v.Deleted, Window: &assetpb.TimeWindow{StartTime: timestamppb.New(w.v.Start)}}
		if !w.end.IsZero() {
			ta.Window.EndTime = timestamppb.New(w.end)
		}
		if w.v.Deleted {
			ta.Asset = w.asset
		} else {
			recs := Content(w.asset, ct, nil)
			if len(recs) == 0 {
				continue
			}
			ta.Asset = recs[0]
		}
		out = append(out, ta)
	}
	return out, nil
}
