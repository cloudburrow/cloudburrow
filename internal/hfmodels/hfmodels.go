// Package hfmodels downloads Hugging Face models for Model Garden's
// Hugging Face deploy flow (#1840), from huggingface.co's public API.
//
// Google offers no local runtime for a Hugging Face deployment, so the
// files come from Hugging Face itself, as Google's deploy pulls them. A
// model's licence and gated status are read from its model info before
// anything is fetched. A gated model needs the HF_TOKEN environment variable
// of the CloudBurrow process: the token is never accepted from the console,
// never stored and never shown. A download is refused when it would leave
// less than MinFree bytes on the disk, every LFS file is checked against
// its SHA-256, and a downloaded model can be deleted to free the space.
package hfmodels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/httpfetch"
)

// DefaultBase is Hugging Face's public endpoint.
const DefaultBase = "https://huggingface.co"

// TokenEnv names the environment variable a gated model's token is read
// from, in the CloudBurrow process only.
const TokenEnv = "HF_TOKEN"

// DefaultMinFree is the space a download must leave free: 50 GB.
const DefaultMinFree = 50 << 30

var (
	// ErrBadID is an ID that is not {author}/{name}.
	ErrBadID = errors.New("not a Hugging Face model ID")
	// ErrGated is a gated model with no token in the environment.
	ErrGated = errors.New("gated model")
	// ErrDiskSpace is a download that would leave too little free space.
	ErrDiskSpace = errors.New("not enough free disk space")
	// ErrBusy is an action on a model that is downloading.
	ErrBusy = errors.New("download in progress")
	// ErrNotFound is a model that is neither on Hugging Face nor downloaded.
	ErrNotFound = errors.New("model not found")
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}/[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

// File is one file of a model's repository.
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

// Info is what Hugging Face says about a model.
type Info struct {
	ID          string `json:"id"`
	Revision    string `json:"revision"`
	License     string `json:"license"`
	Gated       string `json:"gated"` // "", "auto" or "manual"
	PipelineTag string `json:"pipelineTag,omitempty"`
	Files       []File `json:"files"`
	Bytes       int64  `json:"bytes"`
}

// State is a model's local state.
type State struct {
	Info
	// State is downloading, downloaded or failed.
	State      string `json:"state"`
	Downloaded int64  `json:"downloaded"`
	Error      string `json:"error,omitempty"`
}

// Manager downloads, lists and deletes Hugging Face models under Dir.
type Manager struct {
	Dir     string
	Base    string // DefaultBase when empty
	Client  *http.Client
	MinFree int64 // DefaultMinFree when zero
	// FreeBytes reports the free space at a path; statfs when nil.
	FreeBytes func(string) (int64, error)
	// Token returns the gated-model token; os.Getenv(TokenEnv) when nil.
	Token func() string

	mu     sync.Mutex
	active map[string]*State
	cancel map[string]context.CancelFunc
}

func (m *Manager) base() string {
	if m.Base != "" {
		return strings.TrimSuffix(m.Base, "/")
	}
	return DefaultBase
}

func (m *Manager) client() *http.Client {
	if m.Client != nil {
		return m.Client
	}
	return &http.Client{Timeout: 0}
}

func (m *Manager) token() string {
	if m.Token != nil {
		return m.Token()
	}
	return os.Getenv(TokenEnv)
}

func (m *Manager) minFree() int64 {
	if m.MinFree > 0 {
		return m.MinFree
	}
	return DefaultMinFree
}

func (m *Manager) free(p string) (int64, error) {
	if m.FreeBytes != nil {
		return m.FreeBytes(p)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(p, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// CheckID validates a model ID.
func CheckID(id string) error {
	if !idPattern.MatchString(id) || strings.Contains(id, "..") {
		return fmt.Errorf("%w: %q; want {author}/{model}, as huggingface.co/{author}/{model}", ErrBadID, id)
	}
	return nil
}

func (m *Manager) get(ctx context.Context, u string, auth bool) (*http.Response, error) {
	token := ""
	if auth {
		token = m.token()
	}
	return m.send(ctx, http.MethodGet, u, token, true)
}

// APIFetch tunes every read of the Hub's API and of a resolve URL that is
// not a file download (model info, search, a card's README, a small file,
// an access check), through httpfetch.Do (#3247): a transient failure
// (429, 408, a 5xx, a reset, a timeout) is retried with backoff, honouring
// Retry-After up to MaxRetryAfter, within Attempts and Budget; any other
// answer, a 404 above all, is returned at once. Hugging Face answers a
// burst of anonymous API reads from one address (a CI runner's) with 429
// (main run 50423423497's mgtimesfm1, its first lookup). Its Client is the
// Manager's. Tests shorten its waits.
var APIFetch = httpfetch.Options{Attempts: 6, Budget: 90 * time.Second, MaxRetryAfter: 20 * time.Second}

// send makes one Hub request with APIFetch's retries, with token as its
// bearer when not empty; follow false returns a redirect as the answer.
func (m *Manager) send(ctx context.Context, method, u, token string, follow bool) (*http.Response, error) {
	o := APIFetch
	o.Client = m.client()
	if !follow {
		c := *o.Client
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		o.Client = &c
	}
	resp, err := httpfetch.Do(ctx, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return req, nil
	}, o)
	if err != nil {
		return nil, hubError(err, token)
	}
	return resp, nil
}

// hubError is a failed Hub request's error: "HTTP 429 (after 6 attempts)"
// when the Hub's last answer was a status, the transport's error
// otherwise, with token scrubbed. It wraps err.
func hubError(err error, token string) error {
	var se *httpfetch.StatusError
	if !errors.As(err, &se) {
		return &scrubbed{msg: Scrub(err.Error(), token), err: err}
	}
	msg := fmt.Sprintf("HTTP %d", se.StatusCode)
	var fe *httpfetch.Error
	if errors.As(err, &fe) && fe.Attempts > 1 {
		msg += fmt.Sprintf(" (after %d attempts)", fe.Attempts)
	}
	return &scrubbed{msg: msg, err: err}
}

type scrubbed struct {
	msg string
	err error
}

func (e *scrubbed) Error() string { return e.msg }
func (e *scrubbed) Unwrap() error { return e.err }

// Lookup reads a model's licence, gated status, revision and files.
func (m *Manager) Lookup(ctx context.Context, id string) (Info, error) {
	if err := CheckID(id); err != nil {
		return Info{}, err
	}
	resp, err := m.get(ctx, m.base()+"/api/models/"+id+"?blobs=true", true)
	if err != nil {
		return Info{}, fmt.Errorf("read %s from Hugging Face: %w", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized {
		return Info{}, fmt.Errorf("%w: %s is not a public model on huggingface.co", ErrNotFound, id)
	}
	if resp.StatusCode != http.StatusOK {
		return Info{}, fmt.Errorf("read %s from Hugging Face: HTTP %d", id, resp.StatusCode)
	}
	var raw struct {
		ID          string          `json:"id"`
		SHA         string          `json:"sha"`
		Gated       json.RawMessage `json:"gated"`
		PipelineTag string          `json:"pipeline_tag"`
		Tags        []string        `json:"tags"`
		CardData    struct {
			License any `json:"license"`
		} `json:"cardData"`
		Siblings []struct {
			RFilename string `json:"rfilename"`
			Size      int64  `json:"size"`
			LFS       *struct {
				SHA256 string `json:"sha256"`
				Size   int64  `json:"size"`
			} `json:"lfs"`
		} `json:"siblings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&raw); err != nil {
		return Info{}, fmt.Errorf("decode %s's model info: %w", id, err)
	}
	info := Info{ID: id, Revision: raw.SHA, PipelineTag: raw.PipelineTag}
	if g := strings.Trim(string(raw.Gated), `"`); g != "" && g != "false" && g != "null" {
		info.Gated = g
	}
	switch l := raw.CardData.License.(type) {
	case string:
		info.License = l
	case []any:
		parts := []string{}
		for _, v := range l {
			parts = append(parts, fmt.Sprint(v))
		}
		info.License = strings.Join(parts, ", ")
	}
	if info.License == "" {
		for _, t := range raw.Tags {
			if l, ok := strings.CutPrefix(t, "license:"); ok {
				info.License = l
			}
		}
	}
	if info.License == "" {
		info.License = "not stated"
	}
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(info.Revision) {
		return Info{}, fmt.Errorf("%s's model info has no commit revision", id)
	}
	for _, s := range raw.Siblings {
		if !safePath(s.RFilename) {
			return Info{}, fmt.Errorf("%s lists an unsafe file name %q", id, s.RFilename)
		}
		f := File{Path: s.RFilename, Size: s.Size}
		if s.LFS != nil {
			f.SHA256, f.Size = s.LFS.SHA256, s.LFS.Size
		}
		info.Files = append(info.Files, f)
		info.Bytes += f.Size
	}
	return info, nil
}

func safePath(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && !strings.Contains(p, "\\") &&
		path.Clean(p) == p && !strings.HasPrefix(p, "../") && p != ".." && !strings.Contains(p, "/../")
}

// dirOf is where a model's files are kept.
func (m *Manager) dirOf(id string) string {
	return filepath.Join(m.Dir, strings.ReplaceAll(id, "/", "--"))
}

// Start checks the model and the disk, then downloads in the background.
func (m *Manager) Start(ctx context.Context, id string) (State, error) {
	info, err := m.Lookup(ctx, id)
	if err != nil {
		return State{}, err
	}
	if info.Gated != "" && m.token() == "" {
		return State{}, fmt.Errorf("%w: %s is gated on Hugging Face (%s approval). Accept its licence on "+
			"huggingface.co/%s, then set %s in the environment CloudBurrow runs in and restart it; "+
			"the console never asks for the token", ErrGated, id, info.Gated, id, TokenEnv)
	}
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return State{}, err
	}
	free, err := m.free(m.Dir)
	if err != nil {
		return State{}, fmt.Errorf("check free disk space: %w", err)
	}
	if free-info.Bytes < m.minFree() {
		return State{}, fmt.Errorf("%w: %s needs %s, and %s is free; a download must leave %s free. "+
			"Delete a downloaded model or free disk space first", ErrDiskSpace, id,
			gb(info.Bytes), gb(free), gb(m.minFree()))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		m.active, m.cancel = map[string]*State{}, map[string]context.CancelFunc{}
	}
	if st, ok := m.active[id]; ok && st.State == "downloading" {
		return *st, fmt.Errorf("%w: %s", ErrBusy, id)
	}
	st := &State{Info: info, State: "downloading"}
	m.active[id] = st
	dctx, cancel := context.WithCancel(context.Background())
	m.cancel[id] = cancel
	go m.download(dctx, st)
	return *st, nil
}

func gb(n int64) string { return fmt.Sprintf("%.2f GB", float64(n)/1e9) }

func (m *Manager) download(ctx context.Context, st *State) {
	dir := m.dirOf(st.ID)
	tmp := dir + ".partial"
	err := func() error {
		if err := os.RemoveAll(tmp); err != nil {
			return err
		}
		for _, f := range st.Files {
			if err := m.fetch(ctx, st, tmp, f); err != nil {
				return err
			}
		}
		b, _ := json.MarshalIndent(st.Info, "", "  ")
		if err := os.WriteFile(filepath.Join(tmp, ".cloudburrow-model.json"), b, 0o644); err != nil {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		return os.Rename(tmp, dir)
	}()
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.cancel, st.ID)
	if err != nil {
		_ = os.RemoveAll(tmp)
		st.State, st.Error = "failed", err.Error()
		if ctx.Err() != nil {
			st.Error = "cancelled"
		}
		return
	}
	st.State = "downloaded"
	delete(m.active, st.ID)
}

func (m *Manager) fetch(ctx context.Context, st *State, dir string, f File) error {
	return m.fetchWith(ctx, st, dir, f, m.token())
}

// FileFetch tunes each file's download (httpfetch.File, #2329): a
// transient failure (5xx, 408, 429, a reset, a timeout, a body cut
// short) is retried, honouring Retry-After, and a file cut short is
// resumed with a Range request. Its Client is the Manager's. Tests
// shorten its waits.
var FileFetch httpfetch.Options

// fetchWith downloads one file with token (none when empty), checked
// against its listed size and SHA-256 before it is moved into place.
func (m *Manager) fetchWith(ctx context.Context, st *State, dir string, f File, token string) error {
	u := m.base() + "/" + st.ID + "/resolve/" + st.Revision + "/" + (&url.URL{Path: f.Path}).EscapedPath()
	o := httpfetch.FileOptions{Options: FileFetch, SHA256: f.SHA256, Size: f.Size}
	o.Client = m.client()
	if token != "" {
		o.Header = http.Header{"Authorization": {"Bearer " + token}}
	}
	o.Progress = func(d int64) {
		m.mu.Lock()
		st.Downloaded += d
		m.mu.Unlock()
	}
	if _, err := httpfetch.File(ctx, u, filepath.Join(dir, filepath.FromSlash(f.Path)), o); err != nil {
		var se *httpfetch.StatusError
		switch {
		case errors.As(err, &se):
			return fmt.Errorf("fetch %s: HTTP %d", f.Path, se.StatusCode)
		case errors.Is(err, httpfetch.ErrChecksum):
			return fmt.Errorf("%s does not match its SHA-256 on Hugging Face", f.Path)
		case errors.Is(err, httpfetch.ErrTooLarge):
			return fmt.Errorf("%s is larger than its listed %d bytes", f.Path, f.Size)
		}
		return fmt.Errorf("fetch %s: %s", f.Path, Scrub(err.Error(), token))
	}
	return nil
}

// FetchFiles downloads files of model id at revision into dir, each
// checked against its size and SHA-256, for a deployment that runs on the
// host (#2155): into dir.partial, renamed to dir once every file is there,
// so dir is complete or absent. token, a gated model's, is sent to the Hub
// and nowhere else; empty, the instance's HF_TOKEN is used. progress, when
// set, is told the bytes fetched so far, about once a second. A download
// must leave the free-disk floor.
func (m *Manager) FetchFiles(ctx context.Context, id, revision string, files []File, dir, token string,
	progress func(done, total int64)) error {
	if err := CheckID(id); err != nil {
		return err
	}
	if !revisionPattern.MatchString(revision) {
		return fmt.Errorf("%w: revision %q of %s", ErrNotFound, revision, id)
	}
	var total int64
	for _, f := range files {
		if !safePath(f.Path) {
			return fmt.Errorf("%s: unsafe path %q", id, f.Path)
		}
		total += f.Size
	}
	if token == "" {
		token = m.token()
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	if free, err := m.free(parent); err == nil && free-total < m.minFree() {
		return fmt.Errorf("%w: %s needs %s, and %s is free; a download must leave %s free", ErrDiskSpace, id,
			gb(total), gb(free), gb(m.minFree()))
	}
	tmp := dir + ".partial"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	st := &State{Info: Info{ID: id, Revision: revision, Files: files, Bytes: total}}
	stop := make(chan struct{})
	if progress != nil {
		go func() {
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					m.mu.Lock()
					n := st.Downloaded
					m.mu.Unlock()
					progress(n, total)
				}
			}
		}()
	}
	err := func() error {
		for _, f := range files {
			if err := m.fetchWith(ctx, st, tmp, f, token); err != nil {
				return err
			}
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		return os.Rename(tmp, dir)
	}()
	close(stop)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return errors.New(Scrub(err.Error(), token))
	}
	return nil
}

// Cancel stops a download.
func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.cancel[id]
	if !ok {
		return fmt.Errorf("%w: %s is not downloading", ErrNotFound, id)
	}
	c()
	return nil
}

// Delete removes a downloaded model's files.
func (m *Manager) Delete(id string) error {
	if err := CheckID(id); err != nil {
		return err
	}
	m.mu.Lock()
	if st, ok := m.active[id]; ok {
		if st.State == "downloading" {
			m.mu.Unlock()
			return fmt.Errorf("%w: cancel %s first", ErrBusy, id)
		}
		delete(m.active, id)
	}
	m.mu.Unlock()
	dir := m.dirOf(id)
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("%w: %s is not downloaded", ErrNotFound, id)
	}
	return os.RemoveAll(dir)
}

// States lists every downloaded, downloading or failed model.
func (m *Manager) States() []State {
	out := map[string]State{}
	entries, _ := os.ReadDir(m.Dir)
	for _, e := range entries {
		if !e.IsDir() || strings.HasSuffix(e.Name(), ".partial") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(m.Dir, e.Name(), ".cloudburrow-model.json"))
		if err != nil {
			continue
		}
		var info Info
		if json.Unmarshal(b, &info) == nil && info.ID != "" {
			out[info.ID] = State{Info: info, State: "downloaded", Downloaded: info.Bytes}
		}
	}
	m.mu.Lock()
	for id, st := range m.active {
		out[id] = *st
	}
	m.mu.Unlock()
	list := make([]State, 0, len(out))
	for _, s := range out {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list
}

// Free reports the free space where models are kept, and the floor a
// download must leave.
func (m *Manager) Free() (free, floor int64) {
	_ = os.MkdirAll(m.Dir, 0o755)
	f, err := m.free(m.Dir)
	if err != nil {
		return -1, m.minFree()
	}
	return f, m.minFree()
}

// Downloaded returns the directory a downloaded model's files are in, and
// its recorded details; ok is false when it is not (fully) downloaded.
func (m *Manager) Downloaded(id string) (dir string, info Info, ok bool) {
	if CheckID(id) != nil {
		return "", Info{}, false
	}
	dir = m.dirOf(id)
	b, err := os.ReadFile(filepath.Join(dir, ".cloudburrow-model.json"))
	if err != nil || json.Unmarshal(b, &info) != nil || info.ID != id {
		return "", Info{}, false
	}
	return dir, info, true
}

// StateOf returns one model's state: downloading, failed or downloaded.
func (m *Manager) StateOf(id string) (State, bool) {
	m.mu.Lock()
	st, ok := m.active[id]
	m.mu.Unlock()
	if ok {
		return *st, true
	}
	if _, info, ok := m.Downloaded(id); ok {
		return State{Info: info, State: "downloaded", Downloaded: info.Bytes}, true
	}
	return State{}, false
}
