// Package prefetch keeps the artifacts a first `up` downloads in the state
// directory, so `up` can run where the network cannot reach them (#604).
//
// A first `up` needs Docker Hub for the kind node image, the registries of
// every enabled backend, gcr.io for Knative's images and GitHub for
// Knative's release YAMLs. `cloudburrow prefetch` stores each of them under
// <state dir>/cache: images as archives written by `docker save`, and the
// YAMLs after checking them against their pinned sha256. `up` prefers a
// cached copy to a download, and `up --offline` refuses before creating a
// cluster when anything it needs is not cached, naming the first missing
// artifact.
//
// Nothing here resolves a reference: every image is the reference
// CloudBurrow already pins (dependencies.json), or the one a checksummed
// Knative YAML names.
package prefetch

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
)

// Kind is where an artifact is used.
type Kind int

const (
	// HostImage is an image the Docker daemon itself needs: the kind node
	// image, and the builtin storage server's locally built image.
	HostImage Kind = iota
	// NodeImage is an image the cluster's nodes run: a backend's or
	// Knative's. It is imported into the nodes rather than pulled by them.
	NodeImage
	// Manifest is a Knative release YAML, pinned by sha256.
	Manifest
)

func (k Kind) String() string {
	switch k {
	case HostImage, NodeImage:
		return "image"
	default:
		return "manifest"
	}
}

// Artifact is one thing `up` would otherwise download.
type Artifact struct {
	Kind Kind
	// What says what it is for, for a person: "kind node image".
	What string
	// Ref is the image reference, or the manifest's URL.
	Ref string
	// SHA256 is a manifest's pinned hash.
	SHA256 string
	// Name is a manifest's file name.
	Name string
	// Unpinned marks an image named by a tag alone. The one today is
	// Kourier's Envoy, which the checksummed kourier.yaml names by tag.
	Unpinned bool
	// Built marks an image this CLI builds rather than pulls: the builtin
	// storage server's, or with BigQuery set the BigQuery emulator's
	// (#1061), or with Spanner set the patched Spanner emulator's (#2029).
	Built bool
	// BigQuery marks the built image as the BigQuery emulator's.
	BigQuery bool
	// Spanner marks the built image as the patched Spanner emulator's.
	Spanner bool
	// Optional marks an artifact `up --offline` can start without: the
	// console terminal's image, which only the terminal drawer uses (#824).
	// It is prefetched and, when cached, imported by `up` in the
	// background rather than before anything starts.
	Optional bool
	// Group is an on-demand image's group (#2696): the name
	// `cloudburrow prefetch --on-demand` chooses it by.
	Group string
	// Platform, when set, is the one platform the image is published
	// for, which the cache stores and checks it for instead of its own:
	// Google's buildpacks builder and what it runs are linux/amd64 only,
	// and run under emulation on an arm64 Docker (#2696), as MySQL 5.6's
	// and 5.7's servers and XtraBackup 2.4 do on an arm64 node (#2768).
	Platform string
}

// ErrMissing means an artifact `up --offline` needs is not in the cache.
var ErrMissing = errors.New("not in the offline cache")

// Cache is the artifact store under the state directory.
type Cache struct {
	Dir string
	// Arch is the architecture of the Docker daemon whose images the
	// cache is read and written for (a kind node's: linux/<Arch>), as
	// `docker version` reports it. With it set, images are kept per
	// platform, under images/linux-<Arch>/, an archive is checked for
	// that platform before it is stored, and an archive of another
	// platform is never used for it (#2641): before, the cache was keyed
	// by reference alone, so a cache prefetched where Docker was arm64
	// gave an amd64 host arm64 images (a BYOC host of the other
	// architecture, a state directory copied between machines). Migrate
	// moves an older cache's archives where they belong. Empty: images/
	// itself, unchecked, as tools/sampleimage's and test/tools/kindblock's
	// caches are, which CI keys by the runner's architecture.
	Arch string
}

// CacheDir is where an instance's state directory keeps the cache. It is
// shared by every instance in that state directory, since the pins are the
// CLI's, not an instance's.
func CacheDir(stateDir string) string { return filepath.Join(stateDir, "cache") }

// Path is where an artifact is kept: an image under its platform's
// directory when the cache has an Arch. A manifest is the same on every
// platform.
func (c Cache) Path(a Artifact) string {
	if a.Kind == Manifest {
		return filepath.Join(c.Dir, "manifests", a.SHA256[:12]+"-"+a.Name)
	}
	if a.Platform != "" && c.Arch != "" {
		return filepath.Join(c.Dir, "images", platformDir(a.Platform), fileName(a.Ref)+".tar")
	}
	return filepath.Join(c.imagesDir(), fileName(a.Ref)+".tar")
}

// platformOf is the platform the cache keeps a's image for: its own
// Platform, or the cache's.
func (c Cache) platformOf(a Artifact) string {
	if a.Platform != "" {
		return a.Platform
	}
	return c.platform()
}

// imagesDir is where the cache's images are: images/linux-<Arch>/, or
// images/ itself without an Arch.
func (c Cache) imagesDir() string {
	if c.Arch == "" {
		return filepath.Join(c.Dir, "images")
	}
	return filepath.Join(c.Dir, "images", platformDir(c.platform()))
}

// platform is the platform the cache's images are for: linux/<Arch>.
func (c Cache) platform() string { return "linux/" + c.Arch }

// platformDir is a platform as a directory name: linux/arm64 is
// linux-arm64.
func platformDir(platform string) string {
	return strings.Trim(unsafeChars.ReplaceAllString(platform, "-"), "-")
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// fileName is a reference as a file name. A digest is kept whole, so two
// pins of one repository never share a file.
func fileName(ref string) string {
	return strings.Trim(unsafeChars.ReplaceAllString(ref, "_"), "_")
}

// Has reports whether the artifact is cached. A manifest is also checked
// against its pin, so a truncated or edited file counts as missing.
func (c Cache) Has(a Artifact) bool {
	if a.Ref == "" {
		return false
	}
	if a.Kind == Manifest {
		_, err := c.ReadManifest(a)
		return err == nil
	}
	info, err := os.Stat(c.Path(a))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// ReadManifest returns a cached manifest after checking its sha256.
func (c Cache) ReadManifest(a Artifact) ([]byte, error) {
	b, err := os.ReadFile(c.Path(a))
	if err != nil {
		return nil, err
	}
	if got := sha256Hex(b); got != a.SHA256 {
		return nil, fmt.Errorf("cached %s has sha256 %s, not the pinned %s", a.Name, got, a.SHA256)
	}
	return b, nil
}

// FirstMissing returns the first artifact `up --offline` needs that is not
// in the cache. An optional artifact is never missing.
func (c Cache) FirstMissing(arts []Artifact) (Artifact, bool) {
	for _, a := range arts {
		if !a.Optional && !c.Has(a) {
			return a, true
		}
	}
	return Artifact{}, false
}

// MissingError is the refusal `up --offline` prints. An image the cache
// holds for another platform only is named as such: it was prefetched
// where Docker is of another architecture (#2641). An image whose
// repository the cache holds at another tag or digest is named with the
// reference it holds: the cache was prefetched by another CloudBurrow
// version, which pinned the image at that tag, as every upgrade that moves
// an image leaves it (#3369), and prefetch is to run again with this one.
func (c Cache) MissingError(a Artifact) error {
	ref := a.Ref
	if ref == "" {
		ref = "(reference unknown)"
	}
	other := ""
	if others := c.otherPlatforms(a); len(others) > 0 {
		other = fmt.Sprintf(" The cache holds it for %s only, not for %s: it was prefetched where Docker is of "+
			"another architecture, and an image of another architecture does not run here.",
			strings.Join(others, " and "), c.platform())
	}
	advice := "Run `cloudburrow prefetch` with the same flags on a machine that can reach the network, against a " +
		"Docker of this architecture, and copy its state directory here"
	if olds := c.OtherTags(a); len(olds) > 0 {
		other += fmt.Sprintf(" The cache holds the same image repository at %s instead: it was prefetched by "+
			"another CloudBurrow version, which pinned the image at that tag, not this release's %s.",
			strings.Join(olds, " and "), ref)
		advice = "After an upgrade, run `cloudburrow prefetch` again with this release, with the same flags as " +
			"before, where the network is reachable (or on a machine that can reach it, against a Docker of this " +
			"architecture, and copy its state directory here)"
	}
	return fmt.Errorf("%w: %s %s (expected at %s).%s %s; see \"Offline and air-gapped use\" in docs/install.md",
		ErrMissing, a.What, ref, c.Path(a), other, advice)
}

// OtherTags are the references at which the cache holds, for a's platform,
// the repository of a's image at another tag or digest than a's: what a
// cache prefetched by another CloudBurrow version holds once this one pins
// the image at another tag (#3369). A file name does not keep a
// reference's punctuation, so each archive whose name starts with the
// repository's is confirmed by the name its index.json gives its image
// (Name writes it), and given with its tag, which the file name keeps
// when the name is pinned by digest. Nil for a manifest, or when the
// cache holds no such archive.
func (c Cache) OtherTags(a Artifact) []string {
	if a.Kind == Manifest || a.Ref == "" {
		return nil
	}
	repo, _ := mirrorTagOf(a.Ref)
	if repo == "" {
		return nil
	}
	own := c.Path(a)
	prefix := fileName(refRepository(a.Ref)) + "_"
	entries, err := os.ReadDir(filepath.Dir(own))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || name == filepath.Base(own) || !strings.HasPrefix(name, prefix) ||
			!strings.HasSuffix(name, ".tar") {
			continue
		}
		path := filepath.Join(filepath.Dir(own), name)
		if info, err := os.Stat(path); err != nil || info.Size() == 0 {
			continue
		}
		held, err := archiveImageName(path)
		if err != nil {
			continue
		}
		if r, _ := mirrorTagOf(held); r != repo {
			continue
		}
		out = append(out, withFileTag(held, strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".tar")))
	}
	sort.Strings(out)
	return out
}

// refRepository is a reference without its tag and digest, as written:
// kindest/node:v1@sha256:… is kindest/node.
func refRepository(ref string) string {
	name, _, _ := strings.Cut(ref, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return name
}

// withFileTag gives a name pinned by digest, which CanonicalName gives no
// tag, the tag its archive's file name keeps (rest, the file name after
// the repository's: v1_sha256_…), so a person sees which release's tag it
// is. A name with a tag, or a file name with none, is kept as it is.
func withFileTag(name, rest string) string {
	repo, digest, ok := strings.Cut(name, "@")
	if !ok {
		return name
	}
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		return name
	}
	alg, _, _ := strings.Cut(digest, ":")
	tag, _, found := strings.Cut(rest, "_"+alg+"_")
	if !found || tag == "" {
		return name
	}
	return repo + ":" + tag + "@" + digest
}

// archiveImageName is the name an archive in the cache gives its image:
// the io.containerd.image.name annotation of its index.json's image.
func archiveImageName(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var idx []byte
	if err := eachEntry(f, func(name string, r io.Reader) (bool, error) {
		if strings.TrimPrefix(name, "./") != "index.json" {
			return false, nil
		}
		idx, err = io.ReadAll(io.LimitReader(r, 4<<20))
		return true, err
	}); err != nil {
		return "", err
	}
	if idx == nil {
		return "", errors.New("the archive has no index.json")
	}
	var index struct {
		Manifests []struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(idx, &index); err != nil {
		return "", fmt.Errorf("index.json: %w", err)
	}
	for _, m := range index.Manifests {
		if n := m.Annotations[annotationName]; n != "" {
			return n, nil
		}
	}
	return "", errors.New("the archive's index.json names no image")
}

// otherPlatforms are the platforms other than the cache's that it holds
// an image's archive for, as their directories name them (linux-arm64).
func (c Cache) otherPlatforms(a Artifact) []string {
	if a.Kind == Manifest || c.Arch == "" || a.Ref == "" {
		return nil
	}
	dirs, err := os.ReadDir(filepath.Join(c.Dir, "images"))
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range dirs {
		if !d.IsDir() || d.Name() == platformDir(c.platform()) {
			continue
		}
		if info, err := os.Stat(filepath.Join(c.Dir, "images", d.Name(), fileName(a.Ref)+".tar")); err == nil && info.Mode().IsRegular() {
			out = append(out, d.Name())
		}
	}
	return out
}

// Migrate files the archives a cache written before #2641 keeps in images/
// itself, for no stated platform, under the directory of the platform each
// was saved for, read from its image's config: an archive of this cache's
// platform is used again, one of another platform is kept for a Docker of
// that platform and never used for this one, and the image is stored again
// for this platform by the next prefetch. Each archive is moved, never
// rewritten or deleted, but for one whose platform's directory already
// holds the same image, which is a duplicate. An archive whose platform
// cannot be read is left where it is and not used. Each move to another
// platform's directory is said on out. Without an Arch it does nothing.
func (c Cache) Migrate(out io.Writer) error {
	if c.Arch == "" {
		return nil
	}
	legacy := filepath.Join(c.Dir, "images")
	entries, err := os.ReadDir(legacy)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	say := func(format string, a ...any) {
		if out != nil {
			fmt.Fprintf(out, format, a...)
		}
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".tar") {
			continue
		}
		src := filepath.Join(legacy, e.Name())
		platform, err := ArchivePlatform(src)
		if err != nil {
			say("  offline cache: %s: %v; it is left where it is and not used, and prefetch stores the image again\n", src, err)
			continue
		}
		dir := filepath.Join(legacy, platformDir(platform))
		dst := filepath.Join(dir, e.Name())
		if _, err := os.Stat(dst); err == nil {
			if err := os.Remove(src); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.Rename(src, dst); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // another process moved it first
			}
			return err
		}
		if platform != c.platform() {
			say("  offline cache: %s is for %s, not this Docker's %s: moved to %s, for a Docker of its own architecture; "+
				"prefetch stores the %s image beside it\n", e.Name(), platform, c.platform(), dir, c.platform())
		}
	}
	return nil
}

// WrongPlatformError is an image archive of another platform than the
// cache's (#2641).
type WrongPlatformError struct {
	Ref, Got, Want string
}

func (e *WrongPlatformError) Error() string {
	return fmt.Sprintf("the archive of %s is for %s, not %s; not caching it", e.Ref, e.Got, e.Want)
}

// ArchivePlatform is the platform of the image an archive in the cache
// holds, os/architecture as its config gives them ("linux/arm64"), read
// from the archive's manifest.json and the config it lists. An archive
// with no such config, or with images of more than one platform, is an
// error. A variant (arm64's v8) is not part of it: the cache is keyed by
// Docker's architecture, which names none.
func ArchivePlatform(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var legacy []byte
	if err := eachEntry(f, func(name string, r io.Reader) (bool, error) {
		if name != "manifest.json" {
			return false, nil
		}
		legacy, err = io.ReadAll(io.LimitReader(r, 1<<20))
		return true, err
	}); err != nil {
		return "", fmt.Errorf("read the archive: %w", err)
	}
	if legacy == nil {
		return "", errors.New("the archive has no manifest.json to read its platform from")
	}
	var images []struct{ Config string }
	if err := json.Unmarshal(legacy, &images); err != nil {
		return "", fmt.Errorf("manifest.json: %w", err)
	}
	configs := map[string]bool{}
	for _, img := range images {
		if img.Config != "" {
			configs[img.Config] = true
		}
	}
	if len(configs) == 0 {
		return "", errors.New("the archive's manifest.json lists no image config")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	platforms := map[string]bool{}
	read := 0
	if err := eachEntry(f, func(name string, r io.Reader) (bool, error) {
		if !configs[name] {
			return false, nil
		}
		var cfg struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
		}
		if err := json.NewDecoder(io.LimitReader(r, 4<<20)).Decode(&cfg); err != nil {
			return true, fmt.Errorf("the image config %s: %w", name, err)
		}
		if cfg.OS == "" || cfg.Architecture == "" {
			return true, fmt.Errorf("the image config %s names no os and architecture", name)
		}
		platforms[cfg.OS+"/"+cfg.Architecture] = true
		read++
		return read == len(configs), nil
	}); err != nil {
		return "", err
	}
	if read < len(configs) {
		return "", errors.New("the archive lacks the image config its manifest.json lists")
	}
	if len(platforms) != 1 {
		var all []string
		for p := range platforms {
			all = append(all, p)
		}
		sort.Strings(all)
		return "", fmt.Errorf("the archive holds images of %s", strings.Join(all, " and "))
	}
	for p := range platforms {
		return p, nil
	}
	return "", nil
}

// eachEntry calls fn with each entry of a tar until fn reports it is
// done. A file's entries it does not read are skipped by seeking.
func eachEntry(r io.Reader, fn func(name string, r io.Reader) (bool, error)) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		done, err := fn(h.Name, tr)
		if err != nil || done {
			return err
		}
	}
}

// platformCheck checks an archive written for a, before it counts as
// cached, against the cache's platform: nil without an Arch.
func (c Cache) platformCheck(a Artifact) func(path string) error {
	if c.Arch == "" {
		return nil
	}
	return func(path string) error {
		got, err := ArchivePlatform(path)
		if err != nil {
			return fmt.Errorf("archive %s: %w", a.Ref, err)
		}
		if want := c.platformOf(a); got != want {
			return &WrongPlatformError{Ref: a.Ref, Got: got, Want: want}
		}
		return nil
	}
}

// Plan is what an instance needs, before the cache is consulted.
type Plan struct {
	// NodeImage is the pinned kind node image.
	NodeImage string
	// Storage is whether the builtin storage server is enabled.
	Storage bool
	// StorageImage is its image as this CLI builds it for Arch; empty when
	// this CLI has no storage server for Arch.
	StorageImage string
	// BigQuery is whether the BigQuery emulator is enabled (#1061).
	BigQuery bool
	// BigQueryImage is its image as this CLI builds it for Arch; empty
	// when this CLI embeds no emulator for Arch.
	BigQueryImage string
	// SpannerImage is the patched Spanner emulator's image as this CLI
	// builds it for Arch (#2029); empty when Spanner is off or this CLI
	// embeds no build for Arch, when Images has Google's image instead.
	SpannerImage string
	// Arch is the Docker daemon's architecture, which is a kind node's.
	Arch string
	// Images are the backend images, by the service names that use each.
	Images map[string][]string
	// Knative lists the release YAMLs when Cloud Run is enabled.
	Knative []KnativeManifest
	// Terminal is the console terminal's image when the console is
	// enabled (#824): internal/terminal's pinned Cloud SDK image.
	Terminal string
	// Releases are optional node images nothing `up` starts runs: the
	// Memorystore servers of each version and each line's previous
	// maintenance release (#2446, #2695), which only a resource put on
	// that version or release runs.
	Releases []string
	// OnDemand are the optional images a resource asks for, by group
	// (#2696): the kind nodes' (components.OnDemandNodeImages' Cloud SQL
	// versions, Kubernetes Engine's kubeadm images, Model Garden's
	// engines), imported into the node that asks for one as it asks, and
	// OnDemandHost's, which Docker runs. `cloudburrow prefetch --on-demand`
	// chooses which groups it stores; `up` imports what the cache holds.
	OnDemand map[string][]string
	// OnDemandHost are the optional images Docker runs, by group (#2696):
	// a Kubernetes Engine cluster's kind node image of the previous
	// version, loaded into Docker when a cluster or node asks for it.
	OnDemandHost map[string][]string
	// OnDemandHostPlatform is, by reference, the one platform an
	// on-demand host image is published for, when it is not the node's
	// (#2696): Artifact.Platform.
	OnDemandHostPlatform map[string]string
	// OnDemandNodePlatform is the same for the on-demand node images
	// (#2768): components.NodeImagePlatforms.
	OnDemandNodePlatform map[string]string
}

// ReleaseWhat is how a Memorystore version's or previous maintenance
// release's image is described.
const ReleaseWhat = "Memorystore server image of a version or previous maintenance release (optional)"

// ReleaseArtifacts are the plan's optional release images.
func ReleaseArtifacts(p Plan) []Artifact {
	var out []Artifact
	for _, ref := range p.Releases {
		out = append(out, Artifact{Kind: NodeImage, What: ReleaseWhat, Ref: ref, Optional: true})
	}
	return out
}

// OnDemandArtifacts are the plan's optional on-demand images (#2696),
// by group name, then reference.
func OnDemandArtifacts(p Plan) []Artifact {
	var out []Artifact
	for _, set := range []struct {
		kind   Kind
		groups map[string][]string
	}{{NodeImage, p.OnDemand}, {HostImage, p.OnDemandHost}} {
		names := make([]string, 0, len(set.groups))
		for g := range set.groups {
			names = append(names, g)
		}
		sort.Strings(names)
		for _, g := range names {
			for _, ref := range set.groups[g] {
				a := Artifact{Kind: set.kind, Ref: ref, Optional: true, Group: g,
					What: "on-demand image of the " + g + " group (optional; imported when a resource asks for it)"}
				if set.kind == HostImage {
					a.Platform = p.OnDemandHostPlatform[ref]
				} else {
					a.Platform = p.OnDemandNodePlatform[ref]
				}
				out = append(out, a)
			}
		}
	}
	return out
}

// TerminalWhat is how the terminal image is described in the cache's
// listings. The size is dependencies.json's measurement
// (consoleTerminal.cloudSdkImage.measured).
const TerminalWhat = "console terminal image (the Cloud SDK with kubectl, about 1 GB compressed; optional)"

// TerminalArtifact is the terminal image's artifact.
func TerminalArtifact(ref string) Artifact {
	return Artifact{Kind: NodeImage, What: TerminalWhat, Ref: ref, Optional: true}
}

// KnativeManifest is a pinned release YAML.
type KnativeManifest struct {
	Name, URL, SHA256 string
}

// Artifacts lists what the plan needs, in the order `up` needs it: the node
// image, the storage image, the backends, then Knative, then the optional
// release images (#2446) and terminal image. The images a
// Knative YAML names are known only from the YAML, so they are listed when
// it is cached; until then the YAML itself is the first thing missing.
func (c Cache) Artifacts(p Plan) []Artifact {
	var out []Artifact
	out = append(out, Artifact{Kind: HostImage, What: "kind node image", Ref: p.NodeImage})
	if p.Storage {
		out = append(out, Artifact{Kind: HostImage, Built: true,
			What: "builtin Cloud Storage server image (built by this CLI for linux/" + p.Arch + ")",
			Ref:  p.StorageImage})
	}
	if p.BigQuery {
		out = append(out, Artifact{Kind: HostImage, Built: true, BigQuery: true,
			What: "BigQuery emulator image (built by this CLI for linux/" + p.Arch + ")",
			Ref:  p.BigQueryImage})
	}
	if p.SpannerImage != "" {
		out = append(out, Artifact{Kind: HostImage, Built: true, Spanner: true,
			What: "patched Spanner emulator image (built by this CLI for linux/" + p.Arch + ")",
			Ref:  p.SpannerImage})
	}
	refs := make([]string, 0, len(p.Images))
	for ref := range p.Images {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	for _, ref := range refs {
		out = append(out, Artifact{Kind: NodeImage,
			What: "backend image for " + strings.Join(p.Images[ref], ", "), Ref: ref})
	}
	var named []string
	for _, m := range p.Knative {
		a := Artifact{Kind: Manifest, What: "Knative " + m.Name, Ref: m.URL, SHA256: m.SHA256, Name: m.Name}
		out = append(out, a)
		if b, err := c.ReadManifest(a); err == nil {
			named = append(named, ImagesIn(b)...)
		}
	}
	seen := map[string]bool{}
	for _, ref := range named {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, Artifact{Kind: NodeImage, What: "Knative image", Ref: ref,
			Unpinned: !strings.Contains(ref, "@sha256:")})
	}
	out = append(out, ReleaseArtifacts(p)...)
	out = append(out, OnDemandArtifacts(p)...)
	if p.Terminal != "" {
		out = append(out, TerminalArtifact(p.Terminal))
	}
	return out
}

var (
	// digestRef is any image reference pinned by digest, wherever it
	// appears: Knative names its queue-proxy image in a ConfigMap value,
	// not in an image: field.
	digestRef = regexp.MustCompile(`[a-z0-9]+(?:[._-][a-z0-9]+)*(?::[0-9]+)?(?:/[A-Za-z0-9._-]+)+(?::[A-Za-z0-9_][A-Za-z0-9._-]{0,127})?@sha256:[0-9a-f]{64}`)
	// imageField is a container's image: field with a value.
	imageField = regexp.MustCompile(`(?m)^[ \t]*(?:-[ \t]*)?image:[ \t]*["']?([^\s"'#]+)`)
)

// ImagesIn returns the image references a manifest names, in order of first
// appearance.
func ImagesIn(manifest []byte) []string {
	type hit struct {
		at  int
		ref string
	}
	var hits []hit
	for _, m := range digestRef.FindAllIndex(manifest, -1) {
		hits = append(hits, hit{m[0], string(manifest[m[0]:m[1]])})
	}
	for _, m := range imageField.FindAllSubmatchIndex(manifest, -1) {
		hits = append(hits, hit{m[2], string(manifest[m[2]:m[3]])})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].at < hits[j].at })
	var out []string
	seen := map[string]bool{}
	for _, h := range hits {
		if !seen[h.ref] {
			seen[h.ref] = true
			out = append(out, h.ref)
		}
	}
	return out
}

// Runner runs docker and kind. RunStdout streams a command's output, an
// image archive, to w.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
	RunStdout(ctx context.Context, w io.Writer, name string, args ...string) error
}

// Fetcher downloads a manifest.
type Fetcher func(ctx context.Context, url string) ([]byte, error)

// Prefetcher fills a cache.
type Prefetcher struct {
	Cache  Cache
	Runner Runner
	Fetch  Fetcher
	// BuildStorage builds the builtin storage image and returns its tag.
	BuildStorage func(ctx context.Context) (string, error)
	// BuildBigQuery builds the BigQuery emulator image and returns its tag.
	BuildBigQuery func(ctx context.Context) (string, error)
	// BuildSpanner builds the patched Spanner emulator image and returns
	// its tag.
	BuildSpanner func(ctx context.Context) (string, error)
	// Node starts a throwaway kind node from the pinned node image and
	// returns its container and a function that removes it. Node images
	// are pulled and exported by that node's containerd, the runtime that
	// imports them at `up`, rather than by `docker save`: Docker 29 saved
	// the Spanner emulator's image as its index and manifest with no
	// config or layers, and exited 0 (measured).
	Node func(ctx context.Context) (node string, stop func(), err error)
	// BuildOnDemand builds an on-demand host image this CLI builds rather
	// than pulls (a Compute Engine public image's systemd container,
	// #2696) and reports true, or reports false for one to pull; nil
	// pulls every one.
	BuildOnDemand func(ctx context.Context, ref string) (bool, error)
	// Platform is the nodes' platform, linux/<arch>.
	Platform string
	Out      io.Writer
	// DropImages removes from Docker each image this run pulled or built
	// into it, by its ID, once the image's archive is in the cache
	// (#2759): `up` loads it from there, so the machine does not hold it
	// twice (unpacked in Docker's image store, and archived). An image
	// whose ID Docker held when the run started, a pull or build that
	// came to an image already there included, is never removed.
	DropImages bool
	// DropLast are references whose removal waits for the end of the
	// run, with DropImages: the images this run's builds start from
	// (Dataproc's Spark images), which would be pulled again otherwise.
	DropLast map[string]bool
	// RefInstance is the instance whose reference tags
	// (dockergc.RefTag) this run's builds make, with DropImages (#2759):
	// an image a build made carries one, and Docker removes no image two
	// names point at. The one tag RefTag(RefInstance, the image's ID) is
	// removed first, when this run made it (it was not there when the
	// run started) and the image has no other name but the reference it
	// was stored by; no other tag is ever removed.
	RefInstance string
	// before is the image IDs Docker held when the run started, with
	// DropImages; nil when no image is to be removed.
	before map[string]bool
	// beforeRefs are RefInstance's reference tags when the run started.
	beforeRefs map[string]bool
	// last are the references DropLast held back.
	last []string
}

// Stored is one artifact in the cache after a prefetch.
type Stored struct {
	Artifact
	Path  string
	Bytes int64
	// Fresh is false when the artifact was already cached.
	Fresh bool
}

// Run stores every artifact of the plan: the Knative YAMLs first, since the
// images they name are part of the plan, then the Docker daemon's images,
// then the nodes'.
func (p *Prefetcher) Run(ctx context.Context, plan Plan) ([]Stored, error) {
	// had records what the cache held before this run wrote anything, by
	// path. Fresh comes from it, not from comparing a file's mtime with the
	// start time: a filesystem's mtime can be coarser than, or behind, the
	// clock time.Now reads, so a file written just now could read as older
	// than the run and be reported as already cached (#668).
	// An older cache's images go under their platforms' directories first
	// (#2641), so what is there for this platform counts as cached and
	// what is for another does not.
	if err := p.Cache.Migrate(p.Out); err != nil {
		return nil, fmt.Errorf("the offline cache's images: %w", err)
	}
	p.before, p.beforeRefs, p.last = nil, nil, nil
	if p.DropImages {
		// Recorded before anything is pulled or built, so what was there
		// is told from what this run added.
		before, err := p.imageIDs(ctx)
		var refs map[string]bool
		if err == nil {
			refs, err = p.refTags(ctx)
		}
		if err != nil {
			p.logf("  keeping every image in Docker: cannot list its images: %v\n", err)
		} else {
			p.before, p.beforeRefs = before, refs
		}
	}
	had := map[string]bool{}
	for _, m := range plan.Knative {
		a := Artifact{Kind: Manifest, What: "Knative " + m.Name, Ref: m.URL, SHA256: m.SHA256, Name: m.Name}
		if p.Cache.Has(a) {
			had[p.Cache.Path(a)] = true
			continue
		}
		p.logf("  fetching %s\n", m.URL)
		b, err := p.Fetch(ctx, m.URL)
		if err != nil {
			return nil, fmt.Errorf("download %s: %w", m.Name, err)
		}
		if got := sha256Hex(b); got != m.SHA256 {
			return nil, fmt.Errorf("%s has sha256 %s, not the pinned %s; not caching it", m.Name, got, m.SHA256)
		}
		if err := writeAtomic(p.Cache.Path(a), func(w io.Writer) error { _, err := w.Write(b); return err }); err != nil {
			return nil, err
		}
	}
	arts := p.Cache.Artifacts(plan)
	for _, a := range arts {
		// The manifests were recorded above, before they were fetched.
		if a.Kind != Manifest && p.Cache.Has(a) {
			had[p.Cache.Path(a)] = true
		}
	}
	for _, a := range arts {
		if a.Kind == HostImage && !p.Cache.Has(a) {
			if err := p.storeHost(ctx, a); err != nil {
				if !a.Optional || ctx.Err() != nil {
					return nil, err
				}
				// An on-demand image is optional (#2696): one that cannot
				// be had now (a registry's rate limit) is said and left
				// out, and a later prefetch stores it.
				p.logf("  not storing the on-demand %s: %v\n", a.Ref, err)
			}
		}
	}
	if err := p.StoreNodeImages(ctx, arts); err != nil {
		return nil, err
	}
	for _, ref := range p.last {
		p.drop(ctx, ref)
	}
	p.last = nil
	var stored []Stored
	for _, a := range arts {
		info, err := os.Stat(p.Cache.Path(a))
		if err != nil && a.Optional && errors.Is(err, os.ErrNotExist) {
			continue // left out above
		}
		if err != nil {
			return nil, err
		}
		stored = append(stored, Stored{Artifact: a, Path: p.Cache.Path(a), Bytes: info.Size(),
			Fresh: !had[p.Cache.Path(a)]})
	}
	return stored, nil
}

// storeHost saves an image the Docker daemon needs, pulling it first if
// the daemon lacks it.
func (p *Prefetcher) storeHost(ctx context.Context, a Artifact) error {
	if a.Ref == "" {
		return fmt.Errorf("%s: no reference to store", a.What)
	}
	built := a.Built
	if a.Built {
		p.logf("  building %s\n", a.Ref)
		build, name := p.BuildStorage, "storage"
		if a.BigQuery {
			build, name = p.BuildBigQuery, "BigQuery emulator"
		}
		if a.Spanner {
			build, name = p.BuildSpanner, "Spanner emulator"
		}
		if build == nil {
			return fmt.Errorf("no way to build the %s image", name)
		}
		ref, err := build(ctx)
		if err != nil {
			return fmt.Errorf("build the %s image: %w", name, err)
		}
		if ref != a.Ref {
			return fmt.Errorf("built %s, expected %s", ref, a.Ref)
		}
	} else if b, err := p.buildOnDemand(ctx, a); err != nil {
		return fmt.Errorf("build %s: %w", a.Ref, err)
	} else if b {
		built = true
		p.logf("  built %s\n", a.Ref)
	} else if _, err := p.Runner.Run(ctx, "docker", "image", "inspect", a.Ref); err != nil {
		p.logf("  pulling %s\n", a.Ref)
		args := []string{"pull", "--quiet"}
		if a.Platform != "" {
			args = append(args, "--platform", a.Platform)
		}
		if _, err := p.Runner.Run(ctx, "docker", append(args, a.Ref)...); err != nil {
			return fmt.Errorf("pull %s: %w", a.Ref, err)
		}
	}
	p.logf("  saving %s\n", a.Ref)
	err := p.save(ctx, a, "docker", "save", a.Ref)
	var wrong *WrongPlatformError
	// An image built here is for Docker's own platform; none is pulled.
	if built || !errors.As(err, &wrong) {
		if err == nil {
			p.dropImage(ctx, a.Ref)
		}
		return err
	}
	// The daemon held the image for another platform (pulled with
	// --platform before, or loaded from another machine): it is pulled
	// for the cache's and saved again (#2641).
	p.logf("  %s: Docker holds it for %s; pulling it for %s\n", a.Ref, wrong.Got, wrong.Want)
	if _, err := p.Runner.Run(ctx, "docker", "pull", "--quiet", "--platform", wrong.Want, a.Ref); err != nil {
		return fmt.Errorf("pull %s for %s: %w", a.Ref, wrong.Want, err)
	}
	if err := p.save(ctx, a, "docker", "save", a.Ref); err != nil {
		return err
	}
	p.dropImage(ctx, a.Ref)
	return nil
}

// dropOwnRef removes the reference tag this run's build made on the
// image id (RefInstance's, dockergc.RefTag), and only that exact tag:
// when the run made it, and when the image's only other name is ref, the
// one it was stored by (a build's tag; an image pulled by digest has
// none). Another instance's reference, a
// reference there before the run, or any other name keeps the image, and
// nothing is untagged.
func (p *Prefetcher) dropOwnRef(ctx context.Context, ref, id string) {
	if p.RefInstance == "" {
		return
	}
	own := dockergc.RefTag(p.RefInstance, id)
	if p.beforeRefs[own] {
		return
	}
	out, err := p.Runner.Run(ctx, "docker", "image", "inspect", "--format", "{{range .RepoTags}}{{println .}}{{end}}", id)
	if err != nil {
		return
	}
	has := false
	for _, t := range strings.Fields(out) {
		switch t {
		case own:
			has = true
		case ref:
			// The name it was stored by: a build's tag.
		default:
			return // another name: kept, and nothing untagged
		}
	}
	if !has {
		return
	}
	if _, err := p.Runner.Run(ctx, "docker", "image", "rm", own); err != nil {
		p.logf("  keeping %s's reference %s: %v\n", ref, own, err)
	}
}

// imageIDs are the IDs of every image Docker holds.
func (p *Prefetcher) imageIDs(ctx context.Context) (map[string]bool, error) {
	out, err := p.Runner.Run(ctx, "docker", "image", "ls", "--all", "--quiet", "--no-trunc")
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, id := range strings.Fields(out) {
		ids[id] = true
	}
	return ids, nil
}

// refTags are RefInstance's reference tags in Docker (none without one).
func (p *Prefetcher) refTags(ctx context.Context) (map[string]bool, error) {
	tags := map[string]bool{}
	if p.RefInstance == "" {
		return tags, nil
	}
	repo := dockergc.RefRepository + "/" + p.RefInstance
	out, err := p.Runner.Run(ctx, "docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}", repo)
	if err != nil {
		return nil, err
	}
	for _, t := range strings.Fields(out) {
		tags[t] = true
	}
	return tags, nil
}

// dropImage removes ref's image from Docker, with DropImages, once its
// archive is cached: at once, or at the end of the run for DropLast's.
func (p *Prefetcher) dropImage(ctx context.Context, ref string) {
	if p.before == nil {
		return
	}
	if p.DropLast[ref] {
		p.last = append(p.last, ref)
		return
	}
	p.drop(ctx, ref)
}

// drop removes ref's image from Docker by its ID, never by a name, unless
// Docker held that ID when the run started. Docker refuses to remove an
// image a container uses, or one another name also points at; it is then
// kept, and said.
func (p *Prefetcher) drop(ctx context.Context, ref string) {
	if p.before == nil {
		return
	}
	out, err := p.Runner.Run(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", ref)
	id := strings.TrimSpace(out)
	if err != nil || !strings.HasPrefix(id, "sha256:") || strings.ContainsAny(id, " \n") {
		return
	}
	if p.before[id] {
		return
	}
	p.dropOwnRef(ctx, ref, id)
	if _, err := p.Runner.Run(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", id); err != nil {
		// The reference was its last name besides ref's.
		p.logf("  removed %s from Docker (%s); up loads it from the cache\n", ref, strings.TrimPrefix(id, "sha256:")[:12])
		return
	}
	if _, err := p.Runner.Run(ctx, "docker", "image", "rm", id); err != nil {
		p.logf("  keeping %s in Docker: %v\n", ref, err)
		return
	}
	p.logf("  removed %s from Docker (%s); up loads it from the cache\n", ref, strings.TrimPrefix(id, "sha256:")[:12])
}

// buildOnDemand builds an on-demand host image BuildOnDemand builds.
func (p *Prefetcher) buildOnDemand(ctx context.Context, a Artifact) (bool, error) {
	if a.Group == "" || p.BuildOnDemand == nil {
		return false, nil
	}
	return p.BuildOnDemand(ctx, a.Ref)
}

// StoreHostImages stores each image of arts the cache lacks as a host
// image is stored: pulled into the Docker daemon when it lacks it, then
// saved from there, named and checked. scripts/remote-compute-shard.sh's
// stand-in images go into a cache this way (test/tools/standinimages,
// #2641).
func (p *Prefetcher) StoreHostImages(ctx context.Context, arts []Artifact) error {
	for _, a := range arts {
		if !p.Cache.Has(a) {
			if err := p.storeHost(ctx, a); err != nil {
				return err
			}
		}
	}
	return nil
}

// StoreNodeImages pulls each node image of arts the cache lacks in the
// node p.Node returns, a throwaway one for `cloudburrow prefetch`, and
// exports it from there into the cache. tools/sampleimage stores the test
// suites' sample images with it (#2339).
func (p *Prefetcher) StoreNodeImages(ctx context.Context, arts []Artifact) error {
	var missing []Artifact
	for _, a := range arts {
		if a.Kind == NodeImage && !p.Cache.Has(a) {
			missing = append(missing, a)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	// p.Node starts a throwaway node for `cloudburrow prefetch`, which
	// takes a while, so this is said first.
	p.logf("  getting a kind node to pull %d image(s) with\n", len(missing))
	node, stop, err := p.Node(ctx)
	if err != nil {
		return fmt.Errorf("start a node to pull images with: %w", err)
	}
	defer stop()
	for _, a := range missing {
		if err := p.storeNodeImage(ctx, node, a); err != nil {
			if !a.Optional || ctx.Err() != nil {
				return err
			}
			// An on-demand image is optional (#2696, #2768): one that
			// cannot be stored is said, in one line, and left out; the
			// rest of the plan is stored, and a later prefetch tries it
			// again.
			p.logf("  not storing the on-demand %s: %v\n", a.Ref, err)
		}
	}
	return nil
}

// storeNodeImage pulls one node image in node and exports it into the
// cache, for its own platform when it is published for one only
// (Artifact.Platform), else for the nodes'.
func (p *Prefetcher) storeNodeImage(ctx context.Context, node string, a Artifact) error {
	platform := p.Platform
	if a.Platform != "" {
		platform = a.Platform
	}
	// ctr takes only a fully qualified name.
	name := CanonicalName(a.Ref)
	p.logf("  pulling %s\n", a.Ref)
	if _, err := p.Runner.Run(ctx, "docker", "exec", node, "ctr", "--namespace=k8s.io", "images", "pull",
		"--platform", platform, name); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("pull %s: %w", a.Ref, err)
		}
		// The node pulls anonymously; Docker may be signed in to
		// the registry (Docker Hub's anonymous rate limit, #2696):
		// Docker pulls it by its digest and its archive is stored,
		// which a node imports as it does an export.
		herr := p.storeNodeFromDocker(ctx, a, platform)
		if herr == nil {
			return nil
		}
		return fmt.Errorf("pull %s: %w (with Docker: %v)", a.Ref, err, herr)
	}
	// The pull leaves the platform's layers out of the content store:
	// kind's containerd discards a layer once unpacked
	// (discard_unpacked_layers), and a pull that finds the image's
	// snapshots in place (the node image's own kube-proxy) fetches no
	// layer at all, so export failed on a missing blob (PR #2456's run
	// 47223988165: "content digest sha256:443d6222...: not found").
	// content fetch gets every blob of the platform's image the store
	// lacks, and only those.
	if _, err := p.Runner.Run(ctx, "docker", "exec", node, "ctr", "--namespace=k8s.io", "content", "fetch",
		"--platform", platform, name); err != nil {
		return fmt.Errorf("fetch %s's content: %w", a.Ref, err)
	}
	// An archive that comes out incomplete is exported and copied
	// again; the pull is not repeated. One of another platform than
	// the cache wants is that platform's every time.
	var err error
	var wrong *WrongPlatformError
	for try := 1; try <= exportTries; try++ {
		if err = p.exportFromNode(ctx, node, a, name, platform); err == nil || ctx.Err() != nil || errors.As(err, &wrong) {
			break
		}
		if try < exportTries {
			p.logf("  %v; exporting it again (%d of %d)\n", err, try+1, exportTries)
		}
	}
	return err
}

// storeNodeFromDocker stores a node image Docker pulls, for platform, as
// `docker save` archives it.
func (p *Prefetcher) storeNodeFromDocker(ctx context.Context, a Artifact, platform string) error {
	if !strings.Contains(a.Ref, "@sha256:") {
		return fmt.Errorf("%s is not pinned by digest", a.Ref)
	}
	if _, err := p.Runner.Run(ctx, "docker", "image", "inspect", a.Ref); err != nil {
		p.logf("  pulling %s with Docker\n", a.Ref)
		if _, err := p.Runner.Run(ctx, "docker", "pull", "--quiet", "--platform", platform, a.Ref); err != nil {
			return err
		}
	}
	if err := p.save(ctx, a, "docker", "save", "--platform", platform, a.Ref); err != nil {
		return err
	}
	p.dropImage(ctx, a.Ref)
	return nil
}

// exportTries is how many times StoreNodeImages exports and copies an
// image whose archive comes out incomplete. The copy lost its tail now and
// then, on a different image each time and with every command exiting 0:
// through docker exec's stdout (Offline #1805: "unexpected EOF", "the
// archive has no manifest.json"), and through docker cp too (PR #2456's
// run 47181621262: redis:4.0.14-alpine's archive ended cleanly after its
// blobs, before index.json, which ctr writes after them; the same images
// archived whole a run earlier, and do every time on a kind node of the
// pinned image, amd64 and arm64).
const exportTries = 3

// exportFromNode exports one image from the node to nodeExport and copies
// it into the cache, checked: docker cp must deliver every byte of the
// node's file, and the archive must be whole (Name, complete).
func (p *Prefetcher) exportFromNode(ctx context.Context, node string, a Artifact, name, platform string) error {
	// Exported to a file in the node and copied out with docker cp, not
	// streamed through docker exec's stdout, which lost its tail more
	// often; docker cp reads the file through the daemon's archive API.
	// The file is removed after, so the node's disk holds one archive at
	// a time.
	defer func() { _, _ = p.Runner.Run(ctx, "docker", "exec", node, "rm", "-f", nodeExport) }()
	if _, err := p.Runner.Run(ctx, "docker", "exec", node, "ctr", "--namespace=k8s.io", "images", "export",
		"--platform", platform, nodeExport, name); err != nil {
		return fmt.Errorf("export %s: %w", a.Ref, err)
	}
	out, err := p.Runner.Run(ctx, "docker", "exec", node, "stat", "-c", "%s", nodeExport)
	if err != nil {
		return fmt.Errorf("export %s: the archive's size in the node: %w", a.Ref, err)
	}
	size, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil || size <= 0 {
		return fmt.Errorf("export %s: the archive's size in the node is %q", a.Ref, out)
	}
	return p.saveCopied(ctx, a, size, "docker", "cp", node+":"+nodeExport, "-")
}

// nodeExport is where the throwaway node's ctr writes an image's archive:
// on the node's /var volume, not in /tmp, which kind mounts as tmpfs, so it
// would hold a gigabytes-large image in memory, and which docker cp cannot
// read ("Could not find the file", measured on a kind node).
const nodeExport = "/var/cloudburrow-prefetch-export.tar"

// saveCopied is save for `docker cp CONTAINER:FILE -`, which writes a tar
// holding the one file, of size bytes: its entry is the archive.
func (p *Prefetcher) saveCopied(ctx context.Context, a Artifact, size int64, name string, args ...string) error {
	return writeChecked(p.Cache.Path(a), p.Cache.platformCheck(a), func(w io.Writer) error {
		pr, pw := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := unwrapCopy(pr, w, CanonicalName(a.Ref), size)
			_, _ = io.Copy(io.Discard, pr)
			done <- err
		}()
		err := p.Runner.RunStdout(ctx, pw, name, args...)
		_ = pw.CloseWithError(err)
		if nerr := <-done; err == nil {
			err = nerr
		}
		if err != nil {
			return fmt.Errorf("archive %s: %w", a.Ref, err)
		}
		return nil
	})
}

// unwrapCopy names the archive docker cp's tar holds as its first entry,
// which must be size bytes long, the file's size in the node (0: unchecked).
func unwrapCopy(r io.Reader, w io.Writer, name string, size int64) error {
	tr := tar.NewReader(r)
	h, err := tr.Next()
	if err != nil {
		return fmt.Errorf("docker cp's tar: %w", err)
	}
	if h.Typeflag != tar.TypeReg {
		return fmt.Errorf("docker cp's tar holds %s, not a file", h.Name)
	}
	if size > 0 && h.Size != size {
		return fmt.Errorf("docker cp's copy is %d bytes, the archive in the node %d", h.Size, size)
	}
	// tr reads the entry's body, and ends with an unexpected EOF when the
	// copy is short of the size its header gives.
	return Name(tr, w, name)
}

// save streams an archive from a command into the cache, named and checked.
func (p *Prefetcher) save(ctx context.Context, a Artifact, name string, args ...string) error {
	return writeChecked(p.Cache.Path(a), p.Cache.platformCheck(a), func(w io.Writer) error {
		pr, pw := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := Name(pr, w, CanonicalName(a.Ref))
			// Drain, so the command never blocks on a reader that stopped.
			_, _ = io.Copy(io.Discard, pr)
			done <- err
		}()
		err := p.Runner.RunStdout(ctx, pw, name, args...)
		_ = pw.CloseWithError(err)
		if nerr := <-done; err == nil {
			err = nerr
		}
		if err != nil {
			return fmt.Errorf("archive %s: %w", a.Ref, err)
		}
		return nil
	})
}

func (p *Prefetcher) logf(format string, a ...any) {
	if p.Out != nil {
		fmt.Fprintf(p.Out, format, a...)
	}
}

// CanonicalName is the fully qualified name an archive gives its image:
// docker.io/library/ spelled out, and a tag dropped when a digest is
// present, which is how containerd names an image pulled by digest and
// how the CRI resolves the reference a pod names.
func CanonicalName(ref string) string {
	name, digest, hasDigest := strings.Cut(ref, "@")
	first, _, hasSlash := strings.Cut(name, "/")
	switch {
	case !hasSlash:
		name = "docker.io/library/" + name
	case !strings.ContainsAny(first, ".:") && first != "localhost":
		name = "docker.io/" + name
	}
	if hasDigest {
		if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
			name = name[:i]
		}
		return name + "@" + digest
	}
	return name
}

// annotationName is the index annotation containerd and Docker name an
// imported image by.
const annotationName = "io.containerd.image.name"

// Name copies a `docker save` archive from r to w with its image named.
//
// `docker save` of a reference pinned by digest writes an OCI index with no
// name: loaded back, the image has none, so neither `docker image inspect`
// by the pinned reference nor a pod naming it finds it (measured on Docker
// 29 with the containerd image store). Naming it in index.json is what
// makes both find it again.
func Name(r io.Reader, w io.Writer, name string) error {
	tr := tar.NewReader(r)
	tw := tar.NewWriter(w)
	sawIndex := false
	var read int64
	entries := map[string]bool{}
	var legacy []byte
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		entries[h.Name] = true
		read += h.Size
		if h.Name != "index.json" && h.Name != "manifest.json" {
			// Layers are streamed: one can be hundreds of megabytes.
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			if _, err := io.Copy(tw, tr); err != nil {
				return err
			}
			continue
		}
		body, err := io.ReadAll(io.LimitReader(tr, 1<<20))
		if err != nil {
			return err
		}
		if h.Name == "index.json" {
			sawIndex = true
			if body, err = nameIndex(body, name); err != nil {
				return err
			}
			h.Size = int64(len(body))
		} else {
			legacy = body
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := tw.Write(body); err != nil {
			return err
		}
	}
	if !sawIndex {
		// A Docker before 25 saves no index.json; an archive cut short
		// just after an entry ends cleanly without one too (ctr export
		// writes it after the blobs).
		return fmt.Errorf("the archive has no OCI index.json (it ended after %d entries, %d bytes): it was cut short, or saved by a Docker before 25", len(entries), read)
	}
	if err := complete(legacy, entries); err != nil {
		return err
	}
	return tw.Close()
}

// complete checks that the archive holds the config and every layer its
// manifest.json lists: an archive without them imports as an image that
// cannot run, and `docker save` has written one and exited 0.
func complete(legacy []byte, entries map[string]bool) error {
	if legacy == nil {
		return errors.New("the archive has no manifest.json to check it against")
	}
	var images []struct {
		Config string
		Layers []string
	}
	if err := json.Unmarshal(legacy, &images); err != nil {
		return fmt.Errorf("manifest.json: %w", err)
	}
	if len(images) == 0 {
		return errors.New("the archive holds no image")
	}
	for _, img := range images {
		for _, blob := range append([]string{img.Config}, img.Layers...) {
			if !entries[blob] {
				return fmt.Errorf("the archive is incomplete: it lacks %s, which its manifest lists", blob)
			}
		}
	}
	return nil
}

func nameIndex(b []byte, name string) ([]byte, error) {
	var index map[string]json.RawMessage
	if err := json.Unmarshal(b, &index); err != nil {
		return nil, fmt.Errorf("index.json: %w", err)
	}
	var manifests []map[string]any
	if err := json.Unmarshal(index["manifests"], &manifests); err != nil {
		return nil, fmt.Errorf("index.json manifests: %w", err)
	}
	// An attestation manifest beside the image (`docker save --platform`
	// of an image with provenance, #2696) names its image as its subject
	// and is no image of its own: it is kept, unnamed.
	image := -1
	for i, m := range manifests {
		ann, _ := m["annotations"].(map[string]any)
		if _, ok := ann["io.containerd.manifest.subject"]; ok || ann["vnd.docker.reference.type"] == "attestation-manifest" {
			continue
		}
		if image >= 0 {
			return nil, fmt.Errorf("index.json has more than one image, want 1")
		}
		image = i
	}
	if image < 0 {
		return nil, fmt.Errorf("index.json has no image, want 1")
	}
	ann, _ := manifests[image]["annotations"].(map[string]any)
	if ann == nil {
		ann = map[string]any{}
	}
	ann[annotationName] = name
	manifests[image]["annotations"] = ann
	m, err := json.Marshal(manifests)
	if err != nil {
		return nil, err
	}
	index["manifests"] = m
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(index); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// writeAtomic writes a file through a temporary beside it, so an
// interrupted prefetch never leaves a partial artifact that counts as
// cached.
func writeAtomic(path string, write func(io.Writer) error) error {
	return writeChecked(path, nil, write)
}

// writeChecked is writeAtomic with check, when not nil, run on the
// temporary file once it is written: the file counts as cached only if
// check passes.
func writeChecked(path string, check func(path string) error, write func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".partial-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := write(f); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if check != nil {
		if err := check(tmp); err != nil {
			return err
		}
	}
	return os.Rename(tmp, path)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
