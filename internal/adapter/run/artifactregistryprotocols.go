package run

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	arpb "cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"github.com/cloudburrow/cloudburrow/internal/registry"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/emptypb"
)

// arServer is the Artifact Registry server the protocols record
// operations on.
var arServer atomic.Pointer[ArtifactRegistryServer]

// Each package format's own protocol (#1531), on the registry's port, at
// the endpoints Google documents for it:
//
//   - PYTHON: {base}/simple/ is the PEP 503 simple index pip reads with
//     --index-url, and a POST to {base}/ is the upload twine makes;
//   - NPM: {base}/ is an npm registry: `npm publish` PUTs a package
//     document, `npm install` GETs it and its tarballs, and
//     /-/package/{name}/dist-tags/ serves `npm dist-tag`;
//   - MAVEN: {base}/ is a Maven repository layout `mvn deploy` PUTs to and
//     dependency resolution GETs from, with maven-metadata.xml and
//     checksums computed for what was not uploaded;
//   - GENERIC: the API's media upload,
//     /upload/v1/{repository}/genericArtifacts:create, and every format's
//     /v1/{file}:download?alt=media.
//
// {base} is {location}-{format}.pkg.dev/{project}/{repository}: the host,
// or {location}-{format}.pkg.localhost, names it, or a client that can
// only reach this port by address puts the host first in the path,
// http://127.0.0.1:PORT/{location}-{format}.pkg.dev/{project}/{repository}/.
// A VIRTUAL repository serves the reads from its upstream repositories,
// highest priority first, and refuses writes, as Google's does; a REMOTE
// one serves them from its cache, then its upstream, keeping what it read
// (#1546, artifactregistryremote.go).

var pkgHostRE = regexp.MustCompile(`^([a-z0-9-]+)-(python|npm|maven|apt|yum|go|kfp)\.pkg\.(dev|localhost)$`)

// pkgRequest is a protocol request resolved to its repository.
type pkgRequest struct {
	repo *arpb.Repository
	// prefix is the URL up to {base}, for absolute links back.
	prefix string
	// rest is the escaped path after {base}/.
	rest string
}

func hostOnly(h string) string {
	if i := strings.LastIndex(h, ":"); i >= 0 && !strings.Contains(h[i:], "]") {
		return h[:i]
	}
	return h
}

// requestScheme is the scheme r came by: the Run port speaks TLS beside
// plain HTTP (#3435), and a link back keeps the client's.
func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// resolvePkgRequest finds the format repository a protocol request names.
func resolvePkgRequest(r *http.Request) (*pkgRequest, string, bool) {
	p := r.URL.EscapedPath()
	host := strings.ToLower(hostOnly(r.Host))
	prefix := requestScheme(r) + "://" + r.Host
	var m []string
	if m = pkgHostRE.FindStringSubmatch(host); m == nil {
		seg, rest, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
		if m = pkgHostRE.FindStringSubmatch(strings.ToLower(seg)); m == nil {
			return nil, "", false
		}
		prefix += "/" + seg
		// A Dataflow launcher's relay (internal/beamrun's relay.py, #2362)
		// ends the TLS of the client's https://{seg}/ URL and sends it by
		// address, naming seg in X-Forwarded-Host: the links name the
		// host and scheme the client used.
		if strings.EqualFold(r.Header.Get("X-Forwarded-Host"), seg) {
			scheme := "http"
			if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
				scheme = "https"
			}
			prefix = scheme + "://" + strings.ToLower(seg)
		}
		p = "/" + rest
	}
	switch m[2] {
	case "apt":
		return resolveAptRequest(m[1], prefix, p)
	case "yum":
		return resolveYumRequest(m[1], prefix, p)
	}
	parts := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 3)
	if len(parts) < 2 {
		return nil, "repository path must be /{project}/{repository}/", true
	}
	name := "projects/" + parts[0] + "/locations/" + m[1] + "/repositories/" + parts[1]
	repo, ok := repoFormat(name)
	if !ok || servedFormats[repo.GetFormat()] != m[2] {
		return nil, fmt.Sprintf("repository %s was not found, or is not a %s repository", name, strings.ToUpper(m[2])), true
	}
	pr := &pkgRequest{repo: repo, prefix: prefix + "/" + parts[0] + "/" + parts[1]}
	if len(parts) == 3 {
		pr.rest = parts[2]
	}
	return pr, "", true
}

// servePackages serves a format protocol or generic upload or download
// request, and reports whether it was one.
func servePackages(w http.ResponseWriter, r *http.Request) bool {
	if handled := serveMediaAPI(w, r); handled {
		return true
	}
	pr, msg, ok := resolvePkgRequest(r)
	if !ok {
		return false
	}
	// Every format request needs a credential the instance issued, but a
	// read of a repository allUsers may read (#3413, pkgauth.go).
	repoName := ""
	if pr != nil {
		repoName = pr.repo.GetName()
	}
	if !packageAllowed(w, r, repoName) {
		return true
	}
	if pr == nil {
		http.Error(w, msg, http.StatusNotFound)
		return true
	}
	switch pr.repo.GetFormat() {
	case arpb.Repository_PYTHON:
		servePython(w, r, pr)
	case arpb.Repository_NPM:
		serveNpm(w, r, pr)
	case arpb.Repository_MAVEN:
		serveMaven(w, r, pr)
	case arpb.Repository_APT:
		serveApt(w, r, pr)
	case arpb.Repository_YUM:
		serveYum(w, r, pr)
	case arpb.Repository_GO:
		serveGo(w, r, pr)
	case arpb.Repository_KFP:
		serveKfp(w, r, pr)
	}
	return true
}

func serveBlob(w http.ResponseWriter, r *http.Request, f fmtFile, contentType string) {
	st := RegistryStore()
	if st == nil {
		http.Error(w, "this instance has no registry store", http.StatusServiceUnavailable)
		return
	}
	rc, err := f.blob(st)
	if errors.Is(err, registry.ErrKeyUnavailable) {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if err != nil {
		http.Error(w, "file content is missing", http.StatusNotFound)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, "", f.Uploaded, rc)
}

func readBody(r *http.Request) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r.Body, maxImportObject))
}

// Python.

var pyNormRE = regexp.MustCompile(`[-_.]+`)

// normalizePython is PEP 503's normalized project name.
func normalizePython(n string) string { return strings.ToLower(pyNormRE.ReplaceAllString(n, "-")) }

func servePython(w http.ResponseWriter, r *http.Request, p *pkgRequest) {
	rest, _ := url.PathUnescape(p.rest)
	switch {
	case r.Method == http.MethodPost && (rest == "" || rest == "legacy/" || rest == "legacy"):
		if p.writable(w) {
			pythonUpload(w, r, p)
		}
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	case rest == "simple" || rest == "simple/":
		names := map[string]bool{}
		for _, repo := range p.readRepos() {
			for _, f := range repoFilesOf(repo) {
				if f.Package != "" { // a file UploadFile stored belongs to no package
					names[f.Package] = true
				}
			}
		}
		sorted := make([]string, 0, len(names))
		for n := range names {
			sorted = append(sorted, n)
		}
		sort.Strings(sorted)
		var b strings.Builder
		b.WriteString("<!DOCTYPE html>\n<html><head><meta name=\"pypi:repository-version\" content=\"1.0\"><title>Simple index</title></head><body>\n")
		for _, n := range sorted {
			fmt.Fprintf(&b, "<a href=\"%s/simple/%s/\">%s</a><br>\n", p.prefix, html.EscapeString(n), html.EscapeString(n))
		}
		b.WriteString("</body></html>\n")
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, b.String())
	case strings.HasPrefix(rest, "simple/"):
		want := normalizePython(strings.Trim(strings.TrimPrefix(rest, "simple/"), "/"))
		if dst := strings.Trim(strings.TrimPrefix(rest, "simple/"), "/"); dst != want {
			http.Redirect(w, r, p.prefix+"/simple/"+want+"/", http.StatusMovedPermanently)
			return
		}
		var b strings.Builder
		fmt.Fprintf(&b, "<!DOCTYPE html>\n<html><head><meta name=\"pypi:repository-version\" content=\"1.0\"><title>Links for %s</title></head><body>\n<h1>Links for %s</h1>\n", want, want)
		n := 0
		for _, repo := range p.readRepos() {
			for _, f := range repoFilesOf(repo) {
				if f.Package != want {
					continue
				}
				n++
				attr := ""
				if rp := f.Meta["requires_python"]; rp != "" {
					attr = ` data-requires-python="` + html.EscapeString(rp) + `"`
				}
				fmt.Fprintf(&b, "<a href=\"%s/%s/%s#sha256=%s\"%s>%s</a><br>\n", p.prefix, want, url.PathEscape(f.ID),
					strings.TrimPrefix(f.Digest, "sha256:"), attr, html.EscapeString(f.ID))
			}
		}
		if n == 0 {
			http.Error(w, "project "+want+" was not found", http.StatusNotFound)
			return
		}
		b.WriteString("</body></html>\n")
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, b.String())
	default:
		pkg, file, ok := strings.Cut(rest, "/")
		if ok {
			for _, repo := range p.readRepos() {
				if f, found := fileByID(repo, file); found && f.Package == normalizePython(pkg) {
					p.serveFile(w, r, repo, f, "application/octet-stream")
					return
				}
			}
		}
		http.NotFound(w, r)
	}
}

func pythonUpload(w http.ResponseWriter, r *http.Request, p *pkgRequest) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, "the upload must be multipart/form-data: "+err.Error(), http.StatusBadRequest)
		return
	}
	if a := r.FormValue(":action"); a != "" && a != "file_upload" {
		http.Error(w, "unsupported :action "+a, http.StatusBadRequest)
		return
	}
	name, version := r.FormValue("name"), r.FormValue("version")
	fh, hdr, err := r.FormFile("content")
	if name == "" || version == "" || err != nil {
		http.Error(w, "name, version and content are required", http.StatusBadRequest)
		return
	}
	defer fh.Close()
	b, err := io.ReadAll(fh)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if d := r.FormValue("sha256_digest"); d != "" && !strings.EqualFold(d, sha256Hex(b)) {
		http.Error(w, "sha256_digest does not match the content", http.StatusBadRequest)
		return
	}
	if _, exists := fileByID(p.repo.GetName(), hdr.Filename); exists {
		http.Error(w, "file "+hdr.Filename+" already exists", http.StatusConflict)
		return
	}
	meta := map[string]string{}
	if rp := r.FormValue("requires_python"); rp != "" {
		meta["requires_python"] = rp
	}
	if _, err := addFile(p.repo.GetName(), hdr.Filename, normalizePython(name), version, b, meta); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// npm.

func npmDocs(repo, pkg string) map[string]json.RawMessage {
	fmtState.mu.Lock()
	defer fmtState.mu.Unlock()
	out := map[string]json.RawMessage{}
	if r := fmtState.repos[repo]; r != nil {
		for v, d := range r.Docs[pkg] {
			out[v] = d
		}
	}
	return out
}

func npmTarballID(pkg, version string) string {
	base := pkg
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	return pkg + "/-/" + base + "-" + version + ".tgz"
}

func jsonReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func npmError(w http.ResponseWriter, status int, msg string) {
	jsonReply(w, status, map[string]string{"error": msg})
}

func serveNpm(w http.ResponseWriter, r *http.Request, p *pkgRequest) {
	rest := p.rest
	if t, ok := strings.CutPrefix(rest, "-/package/"); ok {
		npmDistTags(w, r, p, t)
		return
	}
	if strings.HasPrefix(rest, "-/") {
		npmError(w, http.StatusNotFound, "not found")
		return
	}
	escPkg, file, hasFile := strings.Cut(rest, "/-/")
	pkg, err := url.PathUnescape(escPkg)
	if err != nil || pkg == "" {
		npmError(w, http.StatusBadRequest, "invalid package name")
		return
	}
	switch {
	case hasFile && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		f, _ := url.PathUnescape(file)
		for _, repo := range p.readRepos() {
			if x, ok := fileByID(repo, pkg+"/-/"+f); ok {
				p.serveFile(w, r, repo, x, "application/octet-stream")
				return
			}
		}
		npmError(w, http.StatusNotFound, "not found")
	case hasFile:
		npmError(w, http.StatusMethodNotAllowed, "method not allowed")
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		npmPackument(w, p, pkg)
	case r.Method == http.MethodPut:
		if p.writable(w) {
			npmPublish(w, r, p, pkg)
		}
	default:
		npmError(w, http.StatusMethodNotAllowed, "method not allowed: unpublish with the API's DeleteVersion")
	}
}

func npmPackument(w http.ResponseWriter, p *pkgRequest, pkg string) {
	versions := map[string]any{}
	times := map[string]string{}
	tags := map[string]string{}
	for _, repo := range p.readRepos() {
		docs := npmDocs(repo, pkg)
		for _, v := range versionsOf(repo) {
			if v.Package != pkg {
				continue
			}
			if _, ok := versions[v.Version]; ok {
				continue
			}
			var doc map[string]any
			if json.Unmarshal(docs[v.Version], &doc) != nil || doc == nil {
				doc = map[string]any{"name": pkg, "version": v.Version}
			}
			dist, _ := doc["dist"].(map[string]any)
			if dist == nil {
				dist = map[string]any{}
			}
			id := npmTarballID(pkg, v.Version)
			dist["tarball"] = p.prefix + "/" + strings.Replace(url.PathEscape(pkg), "%2F", "/", 1) + "/-/" + id[strings.Index(id, "/-/")+3:]
			doc["dist"] = dist
			versions[v.Version] = doc
			times[v.Version] = v.First.Format(time.RFC3339)
		}
		for t, v := range tagsOf(repo, pkg) {
			if _, ok := tags[t]; !ok {
				tags[t] = v
			}
		}
	}
	if len(versions) == 0 {
		npmError(w, http.StatusNotFound, "not found")
		return
	}
	jsonReply(w, http.StatusOK, map[string]any{"_id": pkg, "name": pkg, "versions": versions, "dist-tags": tags, "time": times})
}

func npmPublish(w http.ResponseWriter, r *http.Request, p *pkgRequest, pkg string) {
	b, err := readBody(r)
	if err != nil {
		npmError(w, http.StatusBadRequest, err.Error())
		return
	}
	var body struct {
		Name        string                     `json:"name"`
		Versions    map[string]json.RawMessage `json:"versions"`
		DistTags    map[string]string          `json:"dist-tags"`
		Attachments map[string]struct {
			Data string `json:"data"`
		} `json:"_attachments"`
	}
	if err := json.Unmarshal(b, &body); err != nil || body.Name != pkg {
		npmError(w, http.StatusBadRequest, "the body must be a package document named "+pkg)
		return
	}
	if len(body.Versions) == 0 || len(body.Attachments) == 0 {
		npmError(w, http.StatusBadRequest, "nothing to publish: no versions or attachments")
		return
	}
	repo := p.repo.GetName()
	for v, doc := range body.Versions {
		if _, ok := findVersion(repo, pkg, v); ok {
			npmError(w, http.StatusForbidden, "cannot publish over the previously published version "+v)
			return
		}
		id := npmTarballID(pkg, v)
		var data []byte
		for _, a := range body.Attachments {
			data, err = base64.StdEncoding.DecodeString(a.Data)
			break
		}
		if err != nil || len(data) == 0 {
			npmError(w, http.StatusBadRequest, "the attachment is not base64")
			return
		}
		if _, err := addFile(repo, id, pkg, v, data, nil); err != nil {
			npmError(w, http.StatusInternalServerError, err.Error())
			return
		}
		fmtState.mu.Lock()
		fr := fmtRepoLocked(repo)
		if fr.Docs == nil {
			fr.Docs = map[string]map[string]json.RawMessage{}
		}
		if fr.Docs[pkg] == nil {
			fr.Docs[pkg] = map[string]json.RawMessage{}
		}
		fr.Docs[pkg][v] = doc
		saveFormatsLocked()
		fmtState.mu.Unlock()
	}
	for t, v := range body.DistTags {
		setFmtTag(repo, pkg, t, v)
	}
	jsonReply(w, http.StatusOK, map[string]any{"ok": true})
}

// npmDistTags serves /-/package/{pkg}/dist-tags[/{tag}].
func npmDistTags(w http.ResponseWriter, r *http.Request, p *pkgRequest, rest string) {
	escPkg, tail, _ := strings.Cut(rest, "/dist-tags")
	pkg, err := url.PathUnescape(escPkg)
	if err != nil || pkg == "" {
		npmError(w, http.StatusBadRequest, "invalid package name")
		return
	}
	tag := strings.TrimPrefix(tail, "/")
	repo := p.repo.GetName()
	switch {
	case r.Method == http.MethodGet && tag == "":
		tags := map[string]string{}
		for _, rn := range p.readRepos() {
			for t, v := range tagsOf(rn, pkg) {
				if _, ok := tags[t]; !ok {
					tags[t] = v
				}
			}
		}
		jsonReply(w, http.StatusOK, tags)
	case (r.Method == http.MethodPut || r.Method == http.MethodPost) && tag != "":
		if !p.writable(w) {
			return
		}
		b, _ := readBody(r)
		var v string
		if json.Unmarshal(b, &v) != nil {
			npmError(w, http.StatusBadRequest, "the body must be a JSON string, the version")
			return
		}
		if _, ok := findVersion(repo, pkg, v); !ok {
			npmError(w, http.StatusNotFound, "version "+v+" was not found")
			return
		}
		setFmtTag(repo, pkg, tag, v)
		jsonReply(w, http.StatusCreated, map[string]any{"ok": true})
	case r.Method == http.MethodDelete && tag != "":
		if !p.writable(w) {
			return
		}
		setFmtTag(repo, pkg, tag, "")
		jsonReply(w, http.StatusOK, map[string]any{"ok": true})
	default:
		npmError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// Maven.

var mavenChecksums = map[string]func() hash.Hash{".sha1": sha1.New, ".md5": md5.New, ".sha256": sha256.New, ".sha512": sha512.New}

// mavenCoordinates are the package and version a Maven repository path
// holds: {group path}/{artifactId}/{version}/{artifactId}-{version}...;
// ok is false for metadata, checksums and anything else.
func mavenCoordinates(p string) (pkg, version string, ok bool) {
	segs := strings.Split(p, "/")
	n := len(segs)
	if n < 4 {
		return "", "", false
	}
	file, ver, art := segs[n-1], segs[n-2], segs[n-3]
	if strings.HasPrefix(file, "maven-metadata") {
		return "", "", false
	}
	for ext := range mavenChecksums {
		if strings.HasSuffix(file, ext) {
			return "", "", false
		}
	}
	stem := art + "-" + strings.TrimSuffix(ver, "-SNAPSHOT")
	if !strings.HasPrefix(file, stem) {
		return "", "", false
	}
	return strings.Join(segs[:n-3], ".") + ":" + art, ver, true
}

func serveMaven(w http.ResponseWriter, r *http.Request, p *pkgRequest) {
	path, err := url.PathUnescape(p.rest)
	if err != nil || path == "" || strings.Contains(path, "..") {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if !p.writable(w) {
			return
		}
		b, err := readBody(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pkg, ver, ok := mavenCoordinates(path)
		if ok && !strings.HasSuffix(ver, "-SNAPSHOT") {
			if _, exists := fileByID(p.repo.GetName(), path); exists {
				http.Error(w, "the release "+pkg+":"+ver+" already holds "+path+": release versions cannot be overwritten", http.StatusConflict)
				return
			}
		}
		if _, err := addFile(p.repo.GetName(), path, pkg, ver, b, nil); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
	case http.MethodGet, http.MethodHead:
		for _, repo := range p.readRepos() {
			if f, ok := fileByID(repo, path); ok {
				p.serveFile(w, r, repo, f, mavenType(path))
				return
			}
		}
		for ext, h := range mavenChecksums {
			if base, ok := strings.CutSuffix(path, ext); ok {
				if b, found := mavenBytes(p, base); found {
					x := h()
					x.Write(b)
					_, _ = io.WriteString(w, hex.EncodeToString(x.Sum(nil)))
					return
				}
			}
		}
		if b, found := mavenBytes(p, path); found {
			w.Header().Set("Content-Type", mavenType(path))
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func mavenType(p string) string {
	switch {
	case strings.HasSuffix(p, ".pom"), strings.HasSuffix(p, ".xml"):
		return "text/xml"
	case strings.HasSuffix(p, ".jar"):
		return "application/java-archive"
	}
	return "application/octet-stream"
}

// mavenBytes is a stored file's content, or a maven-metadata.xml made
// from the artifact's versions when none was uploaded.
func mavenBytes(p *pkgRequest, path string) ([]byte, bool) {
	for _, repo := range p.readRepos() {
		if f, ok := fileByID(repo, path); ok {
			if st := RegistryStore(); st != nil {
				if b, err := f.bytes(st); err == nil {
					return b, true
				}
			}
		}
	}
	dir, ok := strings.CutSuffix(path, "/maven-metadata.xml")
	segs := strings.Split(dir, "/")
	if !ok || len(segs) < 2 {
		return nil, false
	}
	pkg := strings.Join(segs[:len(segs)-1], ".") + ":" + segs[len(segs)-1]
	var vs []*pkgVersion
	for _, repo := range p.readRepos() {
		for _, v := range versionsOf(repo) {
			if v.Package == pkg {
				vs = append(vs, v)
			}
		}
	}
	if len(vs) == 0 {
		return nil, false
	}
	sort.Slice(vs, func(i, j int) bool { return vs[i].First.Before(vs[j].First) })
	group, art, _ := strings.Cut(pkg, ":")
	var b bytes.Buffer
	fmt.Fprintf(&b, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<metadata>\n  <groupId>%s</groupId>\n  <artifactId>%s</artifactId>\n  <versioning>\n", group, art)
	latest, release := vs[len(vs)-1].Version, ""
	for _, v := range vs {
		if !strings.HasSuffix(v.Version, "-SNAPSHOT") {
			release = v.Version
		}
	}
	fmt.Fprintf(&b, "    <latest>%s</latest>\n", latest)
	if release != "" {
		fmt.Fprintf(&b, "    <release>%s</release>\n", release)
	}
	b.WriteString("    <versions>\n")
	for _, v := range vs {
		fmt.Fprintf(&b, "      <version>%s</version>\n", html.EscapeString(v.Version))
	}
	fmt.Fprintf(&b, "    </versions>\n    <lastUpdated>%s</lastUpdated>\n  </versioning>\n</metadata>\n", vs[len(vs)-1].Last.UTC().Format("20060102150405"))
	return b.Bytes(), true
}

// Generic upload, and every format's download.

var (
	genericUploadRE = regexp.MustCompile(`^(?:/resumable)?/upload/v1/(projects/[^/]+/locations/[^/]+/repositories/[^/]+)/genericArtifacts:create$`)
	fileUploadRE    = regexp.MustCompile(`^(?:/resumable)?/upload/v1/(projects/[^/]+/locations/[^/]+/repositories/[^/]+)/files:upload$`)
	downloadRE      = regexp.MustCompile(`^(?:/download)?/v1/(projects/[^/]+/locations/[^/]+/repositories/[^/]+/files/[^/]+):download$`)
	genericIDRE     = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,126}[a-z0-9])?$`)
)

func apiError(w http.ResponseWriter, status int, code, msg string) {
	jsonReply(w, status, map[string]any{"error": map[string]any{"code": status, "message": msg, "status": code}})
}

func serveMediaAPI(w http.ResponseWriter, r *http.Request) bool {
	if serveFormatUploads(w, r) {
		return true
	}
	if m := genericUploadRE.FindStringSubmatch(r.URL.Path); m != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
		genericUpload(w, r, m[1])
		return true
	}
	if m := fileUploadRE.FindStringSubmatch(r.URL.Path); m != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
		fileUpload(w, r, m[1])
		return true
	}
	if m := downloadRE.FindStringSubmatch(r.URL.EscapedPath()); m != nil && r.Method == http.MethodGet {
		downloadFile(w, r, m[1])
		return true
	}
	return false
}

// uploadSessions are media uploads begun with uploadType=resumable, by
// upload ID, until their content arrives.
var uploadSessions = struct {
	sync.Mutex
	m map[string]*uploadSession
}{m: map[string]*uploadSession{}}

type uploadSession struct {
	meta   []byte
	buf    bytes.Buffer
	finish func(w http.ResponseWriter, meta, content []byte)
}

type genericMeta struct {
	PackageID string `json:"packageId"`
	VersionID string `json:"versionId"`
	Filename  string `json:"filename"`
}

// genericUpload is UploadGenericArtifact's media upload.
func genericUpload(w http.ResponseWriter, r *http.Request, repoName string) {
	repo, ok := repoFormat(repoName)
	if !ok {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "Requested entity was not found.")
		return
	}
	if repo.GetFormat() != arpb.Repository_GENERIC {
		apiError(w, http.StatusBadRequest, "FAILED_PRECONDITION", repoName+" is not a GENERIC repository")
		return
	}
	mediaUpload(w, r, "packageId, versionId and filename", func(w http.ResponseWriter, raw, b []byte) {
		var meta genericMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "the metadata must be JSON: packageId, versionId and filename")
			return
		}
		finishGenericUpload(w, repoName, meta, b)
	})
}

// mediaUpload reads a Google API media upload, as gcloud's apitools sends
// it: uploadType=multipart (the JSON metadata, then the content), or
// uploadType=resumable (the metadata, then the content PUT, whole or in
// chunks, to the session URL the first response's Location names), and
// calls finish with the metadata and the content once it has both. what
// names the metadata's fields, for the refusal of a body that is none.
func mediaUpload(w http.ResponseWriter, r *http.Request, what string, finish func(w http.ResponseWriter, meta, content []byte)) {
	q := r.URL.Query()
	if id := q.Get("upload_id"); id != "" {
		uploadSessions.Lock()
		sess := uploadSessions.m[id]
		uploadSessions.Unlock()
		if sess == nil {
			apiError(w, http.StatusNotFound, "NOT_FOUND", "upload session "+id+" was not found")
			return
		}
		if _, err := io.Copy(&sess.buf, io.LimitReader(r.Body, maxImportObject)); err != nil {
			apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
			return
		}
		// Content-Range: bytes S-E/T, or bytes */T for a status query.
		if cr := r.Header.Get("Content-Range"); cr != "" {
			var start, end, total int64
			if n, _ := fmt.Sscanf(cr, "bytes %d-%d/%d", &start, &end, &total); n == 3 && end+1 < total {
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", sess.buf.Len()-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
		}
		uploadSessions.Lock()
		delete(uploadSessions.m, id)
		uploadSessions.Unlock()
		sess.finish(w, sess.meta, sess.buf.Bytes())
		return
	}
	switch q.Get("uploadType") {
	case "resumable":
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil || !json.Valid(bytes.TrimSpace(orEmptyJSON(raw))) {
			apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "the body must be the JSON metadata: "+what)
			return
		}
		id := uuid.NewString()
		uploadSessions.Lock()
		uploadSessions.m[id] = &uploadSession{meta: orEmptyJSON(raw), finish: finish}
		uploadSessions.Unlock()
		u := *r.URL
		q.Set("upload_id", id)
		u.RawQuery = q.Encode()
		w.Header().Set("Location", requestScheme(r)+"://"+r.Host+u.RequestURI())
		w.WriteHeader(http.StatusOK)
		return
	}
	boundary, ok := multipartBoundary(r.Header.Get("Content-Type"))
	if !ok {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "the upload must be uploadType=multipart (metadata, then the file) or uploadType=resumable")
		return
	}
	mr := multipart.NewReader(r.Body, boundary)
	part, err := mr.NextPart()
	if err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "the first part must be the JSON metadata")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(part, 1<<20))
	if err != nil || !json.Valid(orEmptyJSON(raw)) {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "the first part must be the JSON metadata")
		return
	}
	part, err = mr.NextPart()
	if err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "the second part must be the file")
		return
	}
	b, err := io.ReadAll(io.LimitReader(part, maxImportObject))
	if err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	finish(w, orEmptyJSON(raw), b)
}

// orEmptyJSON is b, or {} when b is blank: a request with no metadata.
func orEmptyJSON(b []byte) []byte {
	if len(bytes.TrimSpace(b)) == 0 {
		return []byte("{}")
	}
	return b
}

// fileUpload is UploadFile's media upload, POST
// /upload/v1/{parent}/files:upload, which `gcloud artifacts attachments
// create` sends each of its --files with before CreateAttachment names
// them (https://docs.cloud.google.com/artifact-registry/docs/reference/rest/v1/projects.locations.repositories.files/upload,
// read 2026-11-22): its one field, fileId, is "The ID of the file. If
// left empty will default to sha256 digest of the content uploaded", and
// the response's operation completes once the file is stored, its
// response the File. A DOCKER repository's files are its blobs, named by
// their digest, so a fileId there must be the digest.
func fileUpload(w http.ResponseWriter, r *http.Request, repoName string) {
	repo, ok := repoFormat(repoName)
	if !ok {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "Requested entity was not found.")
		return
	}
	mediaUpload(w, r, "fileId", func(w http.ResponseWriter, raw, b []byte) { finishFileUpload(w, repo, raw, b) })
}

var fileIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:~+=@-]{0,255}$`)

func finishFileUpload(w http.ResponseWriter, repo *arpb.Repository, raw, b []byte) {
	var meta struct {
		FileID string `json:"fileId"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "the metadata must be JSON: fileId")
		return
	}
	repoName, digest := repo.GetName(), registry.Digest(b)
	id := strings.TrimSpace(meta.FileID)
	switch {
	case repo.GetFormat() == arpb.Repository_DOCKER && id != "" && id != digest:
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid fileId "+strconv.Quote(id)+": a DOCKER repository's files are named by their digest, "+digest)
		return
	case id == "":
		id = digest
	case !fileIDRE.MatchString(id):
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid fileId "+strconv.Quote(id))
		return
	}
	if _, exists := fileByID(repoName, id); exists {
		apiError(w, http.StatusConflict, "ALREADY_EXISTS", "the file "+id+" already exists in "+repoName)
		return
	}
	if _, err := addFile(repoName, id, "", "", b, nil); err != nil {
		apiError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	name := fmtFileName(repoName, id)
	if repo.GetFormat() == arpb.Repository_DOCKER {
		name = repoName + "/files/" + digest
	}
	a := arServer.Load()
	if a == nil || a.s == nil {
		apiError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the Artifact Registry API is not served")
		return
	}
	f, err := a.GetFile(context.Background(), &arpb.GetFileRequest{Name: name})
	if err != nil {
		apiError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	loc := repoName[:strings.Index(repoName, "/repositories/")]
	op := a.s.ops.Create(loc, name)
	_ = a.s.ops.SetMetadata(op.Name, &arpb.OperationMetadata{})
	_ = a.s.ops.Succeed(op.Name, f)
	pop, err := a.s.toProtoOperation(op.Name)
	if err != nil {
		apiError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	ob, err := protojson.Marshal(pop)
	if err != nil {
		apiError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"operation":%s}`, ob)
}

func finishGenericUpload(w http.ResponseWriter, repoName string, meta genericMeta, b []byte) {
	if !genericIDRE.MatchString(meta.PackageID) || meta.VersionID == "" || meta.Filename == "" || strings.ContainsAny(meta.Filename, "/:") {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "packageId, versionId and filename are required; packageId is lower case letters, digits, '.', '_' and '-'")
		return
	}
	id := meta.PackageID + ":" + meta.VersionID + ":" + meta.Filename
	if _, exists := fileByID(repoName, id); exists {
		apiError(w, http.StatusConflict, "ALREADY_EXISTS", "the file "+meta.Filename+" already exists in "+meta.PackageID+" "+meta.VersionID)
		return
	}
	if _, err := addFile(repoName, id, meta.PackageID, meta.VersionID, b, nil); err != nil {
		apiError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	// The operation is stored, done, so a client that waits on it (gcloud
	// does) reads it back through google.longrunning.Operations.
	opName := repoName[:strings.Index(repoName, "/repositories/")] + "/operations/" + uuid.NewString()
	if a := arServer.Load(); a != nil && a.s != nil {
		op := a.s.ops.Create(repoName[:strings.Index(repoName, "/repositories/")], repoName)
		_ = a.s.ops.SetMetadata(op.Name, &arpb.OperationMetadata{})
		_ = a.s.ops.Succeed(op.Name, &emptypb.Empty{})
		opName = op.Name
	}
	jsonReply(w, http.StatusOK, map[string]any{"operation": map[string]any{"name": opName, "done": true,
		"response": map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"}}})
}

func downloadFile(w http.ResponseWriter, r *http.Request, name string) {
	repoName := repoNameOf(name)
	repo, ok := repoFormat(repoName)
	if !ok {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "Requested entity was not found.")
		return
	}
	if repo.GetFormat() == arpb.Repository_DOCKER {
		_, id, _ := splitChild(name, "files")
		st := RegistryStore()
		if st == nil {
			apiError(w, http.StatusNotFound, "NOT_FOUND", "Requested entity was not found.")
			return
		}
		rc, err := st.OpenRepoBlob(repoOf(repoName), id)
		if err != nil {
			apiError(w, http.StatusNotFound, "NOT_FOUND", "Requested entity was not found.")
			return
		}
		defer rc.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.Copy(w, rc)
		return
	}
	_, id, err := fmtFileID(name)
	if err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	f, ok := fileByID(repoName, id)
	if !ok {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "Requested entity was not found.")
		return
	}
	serveBlob(w, r, f, "application/octet-stream")
}

// multipartBoundary is a multipart Content-Type's boundary. gcloud's
// apitools quotes it with single quotes, which mime.ParseMediaType
// refuses, so a refused one is read by hand.
func multipartBoundary(ct string) (string, bool) {
	if mt, params, err := mime.ParseMediaType(ct); err == nil {
		return params["boundary"], strings.HasPrefix(mt, "multipart/") && params["boundary"] != ""
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "multipart/") {
		return "", false
	}
	_, b, ok := strings.Cut(ct, "boundary=")
	if !ok {
		return "", false
	}
	if i := strings.Index(b, ";"); i >= 0 {
		b = b[:i]
	}
	b = strings.Trim(strings.TrimSpace(b), `'"`)
	return b, b != ""
}

// Apt (#1531): an APT repository's archive, as Google's
// {location}-apt.pkg.dev/projects/{project} serves it to
// `deb [trusted=yes] URL REPOSITORY main`: dists/{repository}/Release,
// dists/{repository}/main/binary-{arch}/Packages[.gz] from the imported
// packages' control files, and their pool files. The Release is not
// signed, so apt needs [trusted=yes].

// resolveAptRequest reads /projects/{project}/dists/{repository}/... and
// /projects/{project}/pool/{repository}/....
func resolveAptRequest(location, prefix, p string) (*pkgRequest, string, bool) {
	parts := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 5)
	if len(parts) < 4 || parts[0] != "projects" || (parts[2] != "dists" && parts[2] != "pool") {
		return nil, "the apt archive is /projects/{project}/dists/{repository}/ and /projects/{project}/pool/{repository}/", true
	}
	name := "projects/" + parts[1] + "/locations/" + location + "/repositories/" + parts[3]
	repo, ok := repoFormat(name)
	if !ok || repo.GetFormat() != arpb.Repository_APT {
		return nil, fmt.Sprintf("repository %s was not found, or is not an APT repository", name), true
	}
	pr := &pkgRequest{repo: repo, prefix: prefix + "/projects/" + parts[1], rest: parts[2] + "/"}
	if len(parts) == 5 {
		pr.rest += parts[4]
	}
	return pr, "", true
}

func aptPackages(repoName, repoID, arch string) []byte {
	var b bytes.Buffer
	for _, f := range repoFilesOf(repoName) {
		if f.Meta["arch"] != arch && f.Meta["arch"] != "all" {
			continue
		}
		b.WriteString(strings.TrimRight(f.Meta["control"], "\n"))
		fmt.Fprintf(&b, "\nFilename: pool/%s/%s\nSize: %d\nMD5sum: %s\nSHA256: %s\n\n",
			repoID, strings.TrimPrefix(f.ID, "pool/"), f.Size, f.MD5, strings.TrimPrefix(f.Digest, "sha256:"))
	}
	return b.Bytes()
}

func aptArchitectures(repoName string) []string {
	seen := map[string]bool{}
	for _, f := range repoFilesOf(repoName) {
		if a := f.Meta["arch"]; a != "" && a != "all" {
			seen[a] = true
		}
	}
	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

func serveApt(w http.ResponseWriter, r *http.Request, p *pkgRequest) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "an apt archive is read-only: import packages with ImportAptArtifacts", http.StatusMethodNotAllowed)
		return
	}
	repoName := p.repo.GetName()
	repoID := repoName[strings.LastIndex(repoName, "/")+1:]
	rest, _ := url.PathUnescape(p.rest)
	if f, ok := strings.CutPrefix(rest, "pool/"); ok {
		if x, found := fileByID(repoName, "pool/"+f); found {
			serveBlob(w, r, x, "application/vnd.debian.binary-package")
			return
		}
		http.NotFound(w, r)
		return
	}
	idx, _ := strings.CutPrefix(rest, "dists/")
	if idx == "Release" {
		var b strings.Builder
		archs := aptArchitectures(repoName)
		fmt.Fprintf(&b, "Origin: Artifact Registry\nLabel: %s\nSuite: %s\nCodename: %s\nDate: %s\nArchitectures: %s\nComponents: main\nSHA256:\n",
			repoID, repoID, repoID, time.Now().UTC().Format(time.RFC1123), strings.Join(archs, " "))
		for _, a := range archs {
			body := aptPackages(repoName, repoID, a)
			fmt.Fprintf(&b, " %s %d main/binary-%s/Packages\n", sha256Hex(body), len(body), a)
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, b.String())
		return
	}
	if comp, ok := strings.CutPrefix(idx, "main/binary-"); ok {
		arch, file, _ := strings.Cut(comp, "/")
		body := aptPackages(repoName, repoID, arch)
		switch file {
		case "Packages":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(body)
			return
		case "Packages.gz":
			w.Header().Set("Content-Type", "application/gzip")
			zw := gzip.NewWriter(w)
			_, _ = zw.Write(body)
			_ = zw.Close()
			return
		}
	}
	http.NotFound(w, r)
}
