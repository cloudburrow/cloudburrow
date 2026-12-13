package prefetch

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// MirroredRegistries are the registries outside the machine whose pulls a
// kind node's containerd sends to the instance's image mirror first
// (#2754): each a directory of /etc/containerd/certs.d, whose hosts.toml
// (MirrorHostsTOML) names the mirror. They are every registry an image
// CloudBurrow pins, or a compat test deploys, is pulled from: Docker Hub,
// Kubernetes', GitHub's, Google's Container Registry (its own and its
// regional hosts and GKE's gke.gcr.io), Quay, Microsoft's and NVIDIA's
// (nvcr.io: the GPU node's device plugin, which `up` applies before the
// on-demand importer follows the nodes, #2696). Artifact Registry's
// {location}-docker.pkg.dev hosts are the instance's registry's when it
// serves one (cmd/cloudburrow's registryMirror), else the mirror's too.
// A registry on the machine (localhost, the kind network, the host's
// gateway) is never listed: those pulls never leave it.
var MirroredRegistries = []string{
	"docker.io", "registry.k8s.io", "k8s.gcr.io", "ghcr.io",
	"gcr.io", "us.gcr.io", "eu.gcr.io", "asia.gcr.io", "mirror.gcr.io",
	"gke.gcr.io", "quay.io", "mcr.microsoft.com", "nvcr.io",
}

// MirrorHostsTOML is a containerd hosts.toml that sends a node's pulls
// from one registry to the mirror at addr (host:port, plain HTTP), which
// containerd asks with the registry's name in the ns parameter. With
// localOnly the mirror is also the registry's server, so containerd never
// goes on to the registry itself: a pull of an image the mirror lacks
// fails at once, and the mirror logs it UNPREFETCHED (`up --offline`, or
// --local-image-pulls behind an egress block). Without it a miss goes on
// to the registry as before.
func MirrorHostsTOML(addr string, localOnly bool) string {
	host := fmt.Sprintf("[host.\"http://%s\"]\n  capabilities = [\"pull\", \"resolve\"]\n", addr)
	if localOnly {
		return fmt.Sprintf("server = \"http://%s\"\n\n%s", addr, host)
	}
	return host
}

// Mirror answers a registry's pull API (the Docker Registry HTTP API v2's
// GET and HEAD of manifests and blobs) from the image archives of the
// offline cache (#2754): those `cloudburrow prefetch` stores, under the
// cache's platform's directory (images/linux-<arch>/, #2641), and those of
// Dirs. Each archive is an OCI image layout as `ctr images export` and
// Docker's `docker save` write it, whose index.json names its image
// (io.containerd.image.name) and whose blobs are read where they lie in
// the tar, never extracted. A manifest is found by digest in any archive
// (content addressed, so the registry it was asked of does not matter),
// or by tag under the name the ns parameter and the path give.
//
// An archive added while the instance runs (an on-demand group prefetched
// later) is found on the first miss after it, which rescans at most every
// rescanEvery.
type Mirror struct {
	Cache Cache
	// Dirs are further directories of image archives, read as they are.
	Dirs []string
	// LocalOnly logs each manifest the mirror lacks as UNPREFETCHED, once:
	// containerd goes to no other host (MirrorHostsTOML).
	LocalOnly bool
	Out       io.Writer

	mu      sync.Mutex
	scanned time.Time
	files   map[string]archiveStamp
	blobs   map[string]blobAt
	tags    map[string]string // name:tag -> manifest digest
	logged  map[string]bool
}

// rescanEvery bounds how often a miss rescans the directories.
const rescanEvery = 2 * time.Second

type archiveStamp struct {
	size int64
	mod  time.Time
}

// blobAt is a blob's bytes in an archive.
type blobAt struct {
	path      string
	off, size int64
}

// mirrorDir is a directory of image archives, and whether the mirror
// answers a tag from its archives or only digests.
type mirrorDir struct {
	path string
	tags bool
}

// dirs are the directories the mirror reads: the cache's platform's, then
// Dirs, then the cache's other platforms' (#2696). An image published for
// one platform only (MySQL 5.7's server, XtraBackup 2.4) is stored under
// that platform's directory on any host (Artifact.Platform), and a node
// asks for it by its pinned digest, so those directories answer digests
// only: a tag always names the image of the node's own platform.
func (m *Mirror) dirs() []mirrorDir {
	var out []mirrorDir
	if m.Cache.Dir != "" {
		out = append(out, mirrorDir{m.Cache.imagesDir(), true})
	}
	for _, d := range m.Dirs {
		out = append(out, mirrorDir{d, true})
	}
	if m.Cache.Dir != "" && m.Cache.Arch != "" {
		others, _ := filepath.Glob(filepath.Join(m.Cache.Dir, "images", "linux-*"))
		sort.Strings(others)
		for _, d := range others {
			if d != m.Cache.imagesDir() {
				out = append(out, mirrorDir{d, false})
			}
		}
	}
	return out
}

// scan indexes every archive not indexed yet, or changed since.
func (m *Mirror) scan() {
	if m.files == nil {
		m.files, m.blobs, m.tags, m.logged = map[string]archiveStamp{}, map[string]blobAt{}, map[string]string{}, map[string]bool{}
	}
	m.scanned = time.Now()
	for _, dir := range m.dirs() {
		paths, _ := filepath.Glob(filepath.Join(dir.path, "*.tar"))
		for _, p := range paths {
			info, err := os.Stat(p)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			st := archiveStamp{info.Size(), info.ModTime()}
			if old, ok := m.files[p]; ok && old == st {
				continue
			}
			if err := m.index(p, dir.tags); err != nil {
				m.logf("image mirror: skipping %s: %v\n", p, err)
			}
			m.files[p] = st
		}
	}
}

// index reads one archive's blobs and index.json, and its images' tags
// when tags is set.
func (m *Mirror) index(path string, tags bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	var idx []byte
	blobs := map[string]blobAt{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(h.Name, "./")
		switch {
		case name == "index.json":
			if idx, err = io.ReadAll(io.LimitReader(tr, 4<<20)); err != nil {
				return err
			}
		case strings.HasPrefix(name, "blobs/") && h.Typeflag == tar.TypeReg:
			parts := strings.Split(name, "/")
			if len(parts) != 3 {
				continue
			}
			// The reader stops at a header's end: the file's position
			// is the entry's first byte.
			off, err := f.Seek(0, io.SeekCurrent)
			if err != nil {
				return err
			}
			blobs[parts[1]+":"+parts[2]] = blobAt{path: path, off: off, size: h.Size}
		}
	}
	if idx == nil {
		return fmt.Errorf("no index.json: not an OCI image layout")
	}
	var index struct {
		Manifests []struct {
			Digest      string            `json:"digest"`
			Annotations map[string]string `json:"annotations"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(idx, &index); err != nil {
		return fmt.Errorf("index.json: %w", err)
	}
	for d, b := range blobs {
		m.blobs[d] = b
	}
	for _, d := range index.Manifests {
		if _, ok := blobs[d.Digest]; !ok || !tags {
			continue
		}
		if repo, tag := mirrorTagOf(d.Annotations[annotationName]); repo != "" && tag != "" {
			m.tags[repo+":"+tag] = d.Digest
		}
	}
	return nil
}

// mirrorTagOf splits an image's name into its canonical repository and
// tag ("" without one): docker.io/library/postgres:15@sha256:… is
// docker.io/library/postgres and 15.
func mirrorTagOf(name string) (repo, tag string) {
	name, _, _ = strings.Cut(name, "@")
	if name == "" {
		return "", ""
	}
	repo = CanonicalName(name)
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		return repo[:i], repo[i+1:]
	}
	return repo, ""
}

// mirrorRepo is the canonical repository a request names: the registry of
// containerd's ns parameter and the path's name.
func mirrorRepo(ns, name string) string {
	switch strings.ToLower(ns) {
	case "", "docker.io", "registry-1.docker.io", "index.docker.io":
		if !strings.Contains(name, "/") {
			name = "library/" + name
		}
		return "docker.io/" + name
	}
	return strings.ToLower(ns) + "/" + name
}

var (
	mirrorManifestPath = regexp.MustCompile(`^/v2/(.+)/manifests/([^/]+)$`)
	mirrorBlobPath     = regexp.MustCompile(`^/v2/(.+)/blobs/(sha256:[a-f0-9]{64})$`)
	mirrorDigest       = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// lookup finds a blob, rescanning once on a miss.
func (m *Mirror) lookup(find func() (blobAt, string, bool)) (blobAt, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.files == nil {
		m.scan()
	}
	if b, d, ok := find(); ok {
		return b, d, ok
	}
	if time.Since(m.scanned) < rescanEvery {
		return blobAt{}, "", false
	}
	m.scan()
	return find()
}

func (m *Mirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	if r.URL.Path == "/v2" || r.URL.Path == "/v2/" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		mirrorFail(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "the image mirror serves pulls only")
		return
	}
	ns := r.URL.Query().Get("ns")
	if mm := mirrorManifestPath.FindStringSubmatch(r.URL.Path); mm != nil {
		repo, ref := mirrorRepo(ns, mm[1]), mm[2]
		b, d, ok := m.lookup(func() (blobAt, string, bool) {
			d := ref
			if !mirrorDigest.MatchString(ref) {
				if d = m.tags[repo+":"+ref]; d == "" {
					return blobAt{}, "", false
				}
			}
			b, ok := m.blobs[d]
			return b, d, ok
		})
		if !ok {
			m.missing(ns, repo, ref)
			mirrorFail(w, http.StatusNotFound, "MANIFEST_UNKNOWN", fmt.Sprintf("%s: %s is not in the offline cache", unprefetched, refString(repo, ref)))
			return
		}
		data, err := b.read()
		if err != nil {
			mirrorFail(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		w.Header().Set("Content-Type", manifestMediaType(data))
		w.Header().Set("Docker-Content-Digest", d)
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
		return
	}
	if mm := mirrorBlobPath.FindStringSubmatch(r.URL.Path); mm != nil {
		b, d, ok := m.lookup(func() (blobAt, string, bool) {
			b, ok := m.blobs[mm[2]]
			return b, mm[2], ok
		})
		if !ok {
			mirrorFail(w, http.StatusNotFound, "BLOB_UNKNOWN", fmt.Sprintf("%s: blob %s is not in the offline cache", unprefetched, mm[2]))
			return
		}
		f, err := os.Open(b.path)
		if err != nil {
			mirrorFail(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Docker-Content-Digest", d)
		http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(f, b.off, b.size))
		return
	}
	mirrorFail(w, http.StatusNotFound, "NAME_UNKNOWN", "not a pull the image mirror serves")
}

// unprefetched starts a miss's message: what kindblock's check names an
// image no cache holds.
const unprefetched = "UNPREFETCHED"

func refString(repo, ref string) string {
	if mirrorDigest.MatchString(ref) {
		return repo + "@" + ref
	}
	return repo + ":" + ref
}

// missing logs a manifest the mirror lacks, once, when it ends the pull.
// A request without ns is containerd's second try, at the server, of what
// it already asked with ns.
func (m *Mirror) missing(ns, repo, ref string) {
	if !m.LocalOnly || ns == "" {
		return
	}
	s := refString(repo, ref)
	m.mu.Lock()
	seen := m.logged[s]
	m.logged[s] = true
	m.mu.Unlock()
	if !seen {
		m.logf("image mirror: %s %s: a node asked for it and the offline cache does not hold it, so the pull fails "+
			"(nodes pull from no registry outside this machine). Run `cloudburrow prefetch` (with --on-demand for "+
			"an image a resource pulls when it asks for one) where the network is reachable, then pull again\n", unprefetched, s)
	}
}

func (b blobAt) read() ([]byte, error) {
	if b.size > 4<<20 {
		return nil, fmt.Errorf("manifest %s is %d bytes", b.path, b.size)
	}
	f, err := os.Open(b.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data := make([]byte, b.size)
	_, err = f.ReadAt(data, b.off)
	return data, err
}

// manifestMediaType is a manifest's own mediaType, or the OCI one its
// fields imply when it states none.
func manifestMediaType(data []byte) string {
	var doc struct {
		MediaType string            `json:"mediaType"`
		Manifests []json.RawMessage `json:"manifests"`
	}
	if json.Unmarshal(data, &doc) == nil && doc.MediaType != "" {
		return doc.MediaType
	}
	if doc.Manifests != nil {
		return "application/vnd.oci.image.index.v1+json"
	}
	return "application/vnd.oci.image.manifest.v1+json"
}

func mirrorFail(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": code, "message": msg}}})
}

func (m *Mirror) logf(format string, a ...any) {
	if m.Out != nil {
		fmt.Fprintf(m.Out, format, a...)
	}
}

// Held lists the tagged images the mirror holds, sorted, after a scan.
func (m *Mirror) Held() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scan()
	out := make([]string, 0, len(m.tags))
	for t := range m.tags {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
