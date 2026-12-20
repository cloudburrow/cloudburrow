// Package dockergc keeps the host's Docker free of what CloudBurrow
// instances leave behind (#2152).
//
// Every image CloudBurrow builds or loads into the host's Docker for an
// instance (the builtin storage and BigQuery images, Compute Engine VM
// images, Cloud Run source and Cloud Build outputs, Dataproc custom
// containers) carries the label io.cloudburrow.instance=<name>, and so does
// every volume it creates, anonymous ones included. `cloudburrow stop` and
// `cloudburrow delete` then remove that instance's images and volumes by the
// label (CleanInstance), unless a container or another running instance
// still uses them.
//
// The label names only the instance that built an image first. A shared,
// content-addressed image (the on-premises site routers', a Compute Engine
// VM's, the builtin storage server's, ...) is reused by every other
// instance that wants the same content, so each instance that uses one
// records a reference to it as well: the tag
// cloudburrow.local/ref/<instance>:<image ID> (Reference, Use). Stop and
// delete untag their own instance's references and never remove an image
// another instance references (#2597). `cloudburrow gc` lists, and with --yes removes, what
// builds older than the label left: images under CloudBurrow's known
// repository prefixes that carry no instance label (Collect). Nothing
// without one of CloudBurrow's labels or prefixes is ever touched.
package dockergc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// InstanceLabel is the label naming the instance an image, volume or
// container was made for.
const InstanceLabel = "io.cloudburrow.instance"

// MoveLabel names the instance a move's image was committed for (#2209,
// #2259): `cloudburrow cloud move` commits each of the instance's
// containers (its kind nodes among them) into cloudburrow.local/move-*
// and carries the image to the destination, where the container runs
// from it. It is not InstanceLabel, which the container created from the
// image inherits, and a container with InstanceLabel is a workload's that
// stop and delete remove (removeWorkloadContainers): a node's must never
// be one. Stop and delete remove the instance's move images by this label
// like its other images, once no container uses them, and a move removes
// those it no longer needs (CleanMoveImages). A node that internal/cluster
// made again on this Docker with a new API server port, because another
// process took its fixed one (#3273), runs from such an image too.
const MoveLabel = "io.cloudburrow.move-instance"

// legacyVolumeLabel is the label Cloud Build's host workspace volumes have
// carried since #1382; they are CloudBurrow's too.
const legacyVolumeLabel = "cloudburrow.instance"

// ownedLabel marks what CloudBurrow builds with no instance in mind
// (config.OwnerLabels), the Compute Engine VM images before #2152 among
// them.
const ownedLabel = "cloudburrow.dev/owned"

// kindClusterLabel is the label kind puts on a cluster's node containers.
const kindClusterLabel = "io.x-k8s.kind.cluster"

// RefRepository is the repository under which each instance's references
// to the images it uses are tagged: RefRepository/<instance>:<image ID>.
const RefRepository = "cloudburrow.local/ref"

// RefTag is the tag recording that instance uses the image id.
func RefTag(instance, id string) string {
	return RefRepository + "/" + instance + ":" + strings.TrimPrefix(id, "sha256:")
}

// refInstance is the instance a reference tag names, or "".
func refInstance(tag string) string {
	rest, ok := strings.CutPrefix(tag, RefRepository+"/")
	if !ok {
		return ""
	}
	inst, _, ok := strings.Cut(rest, ":")
	if !ok || strings.Contains(inst, "/") {
		return ""
	}
	return inst
}

// Docker runs docker with args and returns its output; each image builder
// has one.
type Docker func(ctx context.Context, args ...string) (string, error)

// DockerOf is r's docker.
func DockerOf(r Runner) Docker {
	return func(ctx context.Context, args ...string) (string, error) { return r.Run(ctx, "docker", args...) }
}

// ErrNoImage means the image to reference is not in Docker.
var ErrNoImage = errors.New("no such image")

// Reference records that instance uses the image ref, by tagging the
// image RefTag(instance, its ID): while the tag is there, no other
// instance's stop or delete removes the image (#2597). With no instance it
// only checks the image is there. An error wrapping ErrNoImage means it is
// not.
func Reference(ctx context.Context, docker Docker, instance, ref string) error {
	out, err := docker(ctx, "image", "inspect", "--format", "{{.Id}}", ref)
	id := strings.TrimSpace(out)
	if err != nil || !strings.HasPrefix(id, "sha256:") {
		return fmt.Errorf("%w: %s", ErrNoImage, ref)
	}
	if instance == "" {
		return nil
	}
	if out, err := docker(ctx, "tag", id, RefTag(instance, id)); err != nil {
		// The image went between the two calls (another instance's
		// cleanup): the caller builds it again.
		if _, ierr := docker(ctx, "image", "inspect", "--format", "{{.Id}}", id); ierr != nil {
			return fmt.Errorf("%w: %s", ErrNoImage, ref)
		}
		return fmt.Errorf("docker tag %s %s: %w: %s", ref, RefTag(instance, id), err, strings.TrimSpace(out))
	}
	return nil
}

// Use makes sure the image ref is in Docker and referenced by instance:
// it references the image when it is there, or runs build, which makes ref,
// and references what it made. A cached image another instance's cleanup
// or `cloudburrow gc` removed is built again rather than failing (#2597).
func Use(ctx context.Context, docker Docker, instance, ref string, build func() error) error {
	err := Reference(ctx, docker, instance, ref)
	if err == nil || !errors.Is(err, ErrNoImage) {
		return err
	}
	if err := build(); err != nil {
		return err
	}
	return Reference(ctx, docker, instance, ref)
}

// Label is the label=value pair for an instance.
func Label(instance string) string { return InstanceLabel + "=" + instance }

// LabelArgs is the --label flag docker build, run and volume create take
// for an instance, or nothing for no instance.
func LabelArgs(instance string) []string {
	if instance == "" {
		return nil
	}
	return []string{"--label", Label(instance)}
}

// LabelDockerfile is a Dockerfile that only labels from for an instance:
// no layer is added, so the image's filesystem is from's.
func LabelDockerfile(from, instance string) string {
	return "FROM " + from + "\nLABEL " + InstanceLabel + "=" + quoteLabel(instance) + "\n"
}

func quoteLabel(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ClusterName is the kind cluster an instance runs, as config.ClusterName
// names it: "cloudburrow" for the default instance, cloudburrow-<name>
// otherwise.
func ClusterName(instance string) string {
	if instance == "cloudburrow" {
		return instance
	}
	return "cloudburrow-" + instance
}

// Runner runs docker; injected for tests.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// Image is one image in the host's Docker.
type Image struct {
	ID     string
	Tags   []string
	Labels map[string]string
	Size   int64
	// Reason is why it is removable, for gc's listing.
	Reason string
}

// Instance is the instance the image is labelled for, if any: its
// InstanceLabel, or the MoveLabel of a move's image.
func (i Image) Instance() string {
	if v := i.Labels[InstanceLabel]; v != "" {
		return v
	}
	return i.Labels[MoveLabel]
}

// Refs is the instances whose reference tags (RefTag) the image carries.
func (i Image) Refs() []string {
	var out []string
	for _, t := range i.Tags {
		if inst := refInstance(t); inst != "" {
			out = append(out, inst)
		}
	}
	sort.Strings(out)
	return uniq(out)
}

// otherRefs is the instances other than instance that reference the image.
func (i Image) otherRefs(instance string) []string {
	var out []string
	for _, r := range i.Refs() {
		if r != instance {
			out = append(out, r)
		}
	}
	return out
}

// cloudBurrows reports whether the image is one CloudBurrow made: labelled
// for an instance or a move, or as CloudBurrow's, or tagged only under its
// repositories. A reference alone never makes an image removable.
func (i Image) cloudBurrows() bool {
	if i.Instance() != "" || i.Labels[ownedLabel] == "true" {
		return true
	}
	var tags []string
	for _, t := range i.Tags {
		if refInstance(t) == "" {
			tags = append(tags, t)
		}
	}
	return len(tags) > 0 && allKnown(tags)
}

// Short is the image's ID as docker images prints it.
func (i Image) Short() string {
	id := strings.TrimPrefix(i.ID, "sha256:")
	if len(id) > 12 {
		id = id[:12]
	}
	return id
}

// Kept is an image left in place, and why.
type Kept struct {
	Image  Image
	Reason string
}

// Result is what a cleanup removed and left.
type Result struct {
	Removed []Image
	Kept    []Kept
	Volumes []string
	// Errors are removals docker refused; the rest still ran.
	Errors []error
}

// lines splits output into its non-empty trimmed lines.
func lines(out string) []string {
	var l []string
	for _, s := range strings.Split(out, "\n") {
		if s = strings.TrimSpace(s); s != "" {
			l = append(l, s)
		}
	}
	return l
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// inspectImages reads ids' tags, labels and sizes.
func inspectImages(ctx context.Context, r Runner, ids []string) ([]Image, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// .Config, not .Config.Labels: Docker 29 leaves out a Config's empty
	// Labels, and the template then fails on the missing key.
	args := append([]string{"image", "inspect", "--format", "{{json .Id}}\t{{json .RepoTags}}\t{{json .Config}}\t{{.Size}}"}, ids...)
	out, err := r.Run(ctx, "docker", args...)
	if err != nil {
		return nil, fmt.Errorf("docker image inspect: %w", err)
	}
	var imgs []Image
	for _, l := range lines(out) {
		f := strings.Split(l, "\t")
		if len(f) != 4 {
			continue
		}
		var img Image
		if json.Unmarshal([]byte(f[0]), &img.ID) != nil || img.ID == "" {
			continue
		}
		_ = json.Unmarshal([]byte(f[1]), &img.Tags)
		var cfg struct{ Labels map[string]string }
		_ = json.Unmarshal([]byte(f[2]), &cfg)
		img.Labels = cfg.Labels
		fmt.Sscan(f[3], &img.Size)
		imgs = append(imgs, img)
	}
	return imgs, nil
}

// labelledImages is every image carrying the instance label or a move's,
// and every image instance references (RefTag).
func labelledImages(ctx context.Context, r Runner, instance string) ([]Image, error) {
	var ids []string
	for _, filter := range []string{"label=" + InstanceLabel, "label=" + MoveLabel, "reference=" + RefRepository + "/" + instance} {
		out, err := r.Run(ctx, "docker", "image", "ls", "-q", "--no-trunc", "--filter", filter)
		if err != nil {
			return nil, fmt.Errorf("docker image ls: %w", err)
		}
		ids = append(ids, lines(out)...)
	}
	return inspectImages(ctx, r, uniq(ids))
}

// CleanMoveImages removes the images a move committed for instance
// (MoveLabel) that no container on r's Docker uses: run on each end of a
// move once it is done or rolled back, it leaves only the images the
// instance's containers run from. Never forced.
func CleanMoveImages(ctx context.Context, r Runner, instance string) (Result, error) {
	var res Result
	if instance == "" {
		return res, errors.New("no instance name")
	}
	out, err := r.Run(ctx, "docker", "image", "ls", "-q", "--no-trunc", "--filter", "label="+MoveLabel+"="+instance)
	if err != nil {
		return res, fmt.Errorf("docker image ls: %w", err)
	}
	imgs, err := inspectImages(ctx, r, uniq(lines(out)))
	if err != nil || len(imgs) == 0 {
		return res, err
	}
	containers, err := containerImages(ctx, r)
	if err != nil {
		return res, err
	}
	for _, img := range imgs {
		if img.Labels[MoveLabel] != instance {
			continue
		}
		if containers.uses(img) {
			res.Kept = append(res.Kept, Kept{img, "a container uses it"})
			continue
		}
		if err := RemoveImage(ctx, r, img); err != nil {
			res.Errors = append(res.Errors, err)
			continue
		}
		res.Removed = append(res.Removed, img)
	}
	return res, nil
}

// inUse is what containers on the host use: image IDs and the references
// they were created from.
type inUse map[string]bool

func containerImages(ctx context.Context, r Runner) (inUse, error) {
	out, err := r.Run(ctx, "docker", "ps", "-a", "-q", "--no-trunc")
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	used := inUse{}
	ids := lines(out)
	if len(ids) == 0 {
		return used, nil
	}
	out, err = r.Run(ctx, "docker", append([]string{"container", "inspect", "--format", "{{.Image}}\t{{.Config.Image}}"}, ids...)...)
	if err != nil {
		// A container removed between the two calls fails the inspect;
		// that is no reason to remove what the others use, so give up.
		return nil, fmt.Errorf("docker container inspect: %w", err)
	}
	for _, l := range lines(out) {
		for _, f := range strings.Split(l, "\t") {
			if f = strings.TrimSpace(f); f != "" {
				used[f] = true
			}
		}
	}
	return used, nil
}

func (u inUse) uses(img Image) bool {
	if u[img.ID] {
		return true
	}
	for _, t := range img.Tags {
		if u[t] {
			return true
		}
	}
	return false
}

// RunningClusters is the CloudBurrow kind clusters with a running node, by
// name, each with its running node containers.
func RunningClusters(ctx context.Context, r Runner) (map[string][]string, error) {
	out, err := r.Run(ctx, "docker", "ps", "--filter", "label="+kindClusterLabel,
		"--format", "{{.Label \""+kindClusterLabel+"\"}}\t{{.Names}}")
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	clusters := map[string][]string{}
	for _, l := range lines(out) {
		c, node, ok := strings.Cut(l, "\t")
		if !ok || !(c == "cloudburrow" || strings.HasPrefix(c, "cloudburrow-")) {
			continue
		}
		clusters[c] = append(clusters[c], node)
	}
	return clusters, nil
}

// existingClusters is every CloudBurrow kind cluster with a node container,
// running or not.
func existingClusters(ctx context.Context, r Runner) (map[string]bool, error) {
	out, err := r.Run(ctx, "docker", "ps", "-a", "--filter", "label="+kindClusterLabel,
		"--format", "{{.Label \""+kindClusterLabel+"\"}}")
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	c := map[string]bool{}
	for _, l := range lines(out) {
		c[l] = true
	}
	return c, nil
}

// NodeImages is what a cluster's nodes' container runtime holds: image IDs,
// tags and repo digests. A node that cannot be read contributes nothing.
func NodeImages(ctx context.Context, r Runner, nodes []string) map[string]bool {
	have := map[string]bool{}
	for _, n := range nodes {
		out, err := r.Run(ctx, "docker", "exec", n, "crictl", "images", "-o", "json")
		if err != nil {
			continue
		}
		var doc struct {
			Images []struct {
				ID          string   `json:"id"`
				RepoTags    []string `json:"repoTags"`
				RepoDigests []string `json:"repoDigests"`
			} `json:"images"`
		}
		if json.Unmarshal([]byte(out), &doc) != nil {
			continue
		}
		for _, i := range doc.Images {
			have[i.ID] = true
			for _, t := range i.RepoTags {
				have[t] = true
			}
			for _, d := range i.RepoDigests {
				if _, dg, ok := strings.Cut(d, "@"); ok {
					have[dg] = true
				}
			}
		}
	}
	return have
}

// held reports whether a node image set has img.
func held(have map[string]bool, img Image) bool {
	if have[img.ID] {
		return true
	}
	for _, t := range img.Tags {
		if have[t] || have["docker.io/library/"+t] {
			return true
		}
	}
	return false
}

// otherInstanceHolder is the running CloudBurrow cluster, other than
// instance's own and its Kubernetes Engine clusters, whose nodes hold img,
// or "".
func otherInstanceHolder(img Image, instance string, nodeImages map[string]map[string]bool) string {
	own := ClusterName(instance)
	names := make([]string, 0, len(nodeImages))
	for c := range nodeImages {
		names = append(names, c)
	}
	sort.Strings(names)
	for _, c := range names {
		if c == own || strings.HasPrefix(c, own+"-gke-") {
			continue
		}
		if held(nodeImages[c], img) {
			return c
		}
	}
	return ""
}

// instanceRunning reports whether instance's cluster has a running node.
func instanceRunning(instance string, running map[string][]string) bool {
	_, ok := running[ClusterName(instance)]
	return ok
}

// CleanInstance removes the images and volumes labelled for instance, once
// its cluster is stopped or gone: every image labelled for it, and every
// image labelled for no instance or one that no longer runs that this
// instance references (RefTag) or its nodes held (used, read before they
// stopped; a shared, content-addressed image another instance built, which
// that instance left because this one still used it). An image another
// instance references, any container uses, or another running instance's
// nodes hold, stays, and so does one labelled for another running
// instance; each loses only this instance's reference (#2597). Volumes
// labelled for the instance go unless a container still mounts them, which
// docker refuses.
func CleanInstance(ctx context.Context, r Runner, instance string, used map[string]bool) (Result, error) {
	var res Result
	if instance == "" {
		return res, errors.New("no instance name")
	}
	imgs, err := labelledImages(ctx, r, instance)
	if err != nil {
		return res, err
	}
	running, err := RunningClusters(ctx, r)
	if err != nil {
		return res, err
	}
	var candidates []Image
	for _, img := range imgs {
		mine := slices.Contains(img.Refs(), instance)
		switch owner := img.Instance(); {
		case owner == instance:
			candidates = append(candidates, img)
		case (mine || held(used, img)) && (owner == "" || !instanceRunning(owner, running)):
			candidates = append(candidates, img)
		case mine:
			// Another running instance built it, and may use it
			// without referencing it (a CLI before #2597): it stays,
			// less this instance's reference.
			if err := unreference(ctx, r, instance, img); err != nil {
				res.Errors = append(res.Errors, err)
			}
		}
	}
	if len(candidates) > 0 {
		containers, err := containerImages(ctx, r)
		if err != nil {
			return res, err
		}
		nodeImages := map[string]map[string]bool{}
		for c, nodes := range running {
			if c != ClusterName(instance) && !strings.HasPrefix(c, ClusterName(instance)+"-gke-") {
				nodeImages[c] = NodeImages(ctx, r, nodes)
			}
		}
		keep := func(img Image, reason string) {
			res.Kept = append(res.Kept, Kept{img, reason})
			if err := unreference(ctx, r, instance, img); err != nil {
				res.Errors = append(res.Errors, err)
			}
		}
		for _, img := range candidates {
			if others := img.otherRefs(instance); len(others) > 0 {
				keep(img, "instance "+strings.Join(others, ", ")+" uses it")
				continue
			}
			if containers.uses(img) {
				keep(img, "a container uses it")
				continue
			}
			if c := otherInstanceHolder(img, instance, nodeImages); c != "" {
				keep(img, "cluster "+c+" uses it")
				continue
			}
			if !img.cloudBurrows() {
				keep(img, "not CloudBurrow's")
				continue
			}
			// Another instance may have referenced it since it was
			// listed: read its tags again just before removing it.
			now, err := inspectImages(ctx, r, []string{img.ID})
			if err != nil || len(now) != 1 {
				continue // gone already
			}
			img.Tags = now[0].Tags
			if others := img.otherRefs(instance); len(others) > 0 {
				keep(img, "instance "+strings.Join(others, ", ")+" uses it")
				continue
			}
			if err := RemoveImage(ctx, r, img); err != nil {
				res.Errors = append(res.Errors, err)
				continue
			}
			res.Removed = append(res.Removed, img)
		}
	}
	vols, errs := removeVolumes(ctx, r, instance)
	res.Volumes, res.Errors = vols, append(res.Errors, errs...)
	return res, nil
}

// unreference removes instance's reference to img, if it has one, unless
// the reference is the image's last tag: untagging that would remove the
// image, which is kept.
func unreference(ctx context.Context, r Runner, instance string, img Image) error {
	ref := RefTag(instance, img.ID)
	if !slices.Contains(img.Tags, ref) || len(img.Tags) < 2 {
		return nil
	}
	if out, err := r.Run(ctx, "docker", "image", "rm", ref); err != nil {
		return fmt.Errorf("docker image rm %s: %w: %s", ref, err, strings.TrimSpace(out))
	}
	return nil
}

// removeVolumes removes the volumes labelled for instance, by either of
// CloudBurrow's instance labels.
func removeVolumes(ctx context.Context, r Runner, instance string) ([]string, []error) {
	var names []string
	for _, key := range []string{InstanceLabel, legacyVolumeLabel} {
		out, err := r.Run(ctx, "docker", "volume", "ls", "-q", "--filter", "label="+key+"="+instance)
		if err != nil {
			return nil, []error{fmt.Errorf("docker volume ls: %w", err)}
		}
		names = append(names, lines(out)...)
	}
	var removed []string
	var errs []error
	for _, v := range uniq(names) {
		if out, err := r.Run(ctx, "docker", "volume", "rm", v); err != nil {
			errs = append(errs, fmt.Errorf("docker volume rm %s: %w: %s", v, err, strings.TrimSpace(out)))
			continue
		}
		removed = append(removed, v)
	}
	return removed, errs
}

// RemoveImage removes img: each of its tags, then its ID if that is still
// there. Never forced, so docker refuses an image a container uses.
func RemoveImage(ctx context.Context, r Runner, img Image) error {
	for _, t := range img.Tags {
		if out, err := r.Run(ctx, "docker", "image", "rm", t); err != nil {
			return fmt.Errorf("docker image rm %s: %w: %s", t, err, strings.TrimSpace(out))
		}
	}
	if _, err := r.Run(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", img.ID); err != nil {
		return nil // its last tag took it
	}
	if out, err := r.Run(ctx, "docker", "image", "rm", img.ID); err != nil {
		return fmt.Errorf("docker image rm %s: %w: %s", img.Short(), err, strings.TrimSpace(out))
	}
	return nil
}

// KnownRepository reports whether ref is under one of the repositories
// CloudBurrow's own builds are tagged in: dev.local/cloudburrow-* (the
// storage and BigQuery images, test probes), cloudburrow.local/* (Dataproc
// custom containers), cloudburrow-vm-* (Compute Engine VM images), and
// dev.local/<Google registry>/... (Cloud Run source builds and Cloud Build
// outputs, under Artifact Registry's {location}-docker.pkg.dev or Container
// Registry's [region.]gcr.io). A user's own dev.local/<name> is not one.
func KnownRepository(ref string) bool {
	switch {
	case strings.HasPrefix(ref, "dev.local/cloudburrow-"),
		strings.HasPrefix(ref, "cloudburrow.local/"),
		strings.HasPrefix(ref, "cloudburrow-vm-"):
		return true
	}
	rest, ok := strings.CutPrefix(ref, "dev.local/")
	if !ok {
		return false
	}
	host, path, ok := strings.Cut(rest, "/")
	if !ok || path == "" {
		return false
	}
	return strings.HasSuffix(host, "-docker.pkg.dev") || strings.HasSuffix(host, ".pkg.dev") ||
		host == "gcr.io" || strings.HasSuffix(host, ".gcr.io")
}

// Collect lists what `cloudburrow gc` removes:
//   - images without the instance label whose every tag is under a
//     KnownRepository, or that carry CloudBurrow's cloudburrow.dev/owned
//     label: leftovers of builds older than the label;
//   - images labelled for an instance whose cluster no longer exists, which
//     its stop or delete never removed (killed, or a CLI before #2152).
//
// It skips any image a container (running or not) uses, and any a running
// CloudBurrow cluster's nodes hold. An image with no tag and no CloudBurrow
// label is never listed: nothing shows it is CloudBurrow's.
func Collect(ctx context.Context, r Runner) ([]Image, error) {
	out, err := r.Run(ctx, "docker", "image", "ls", "-q", "--no-trunc")
	if err != nil {
		return nil, fmt.Errorf("docker image ls: %w", err)
	}
	all, err := inspectImages(ctx, r, uniq(lines(out)))
	if err != nil {
		return nil, err
	}
	clusters, err := existingClusters(ctx, r)
	if err != nil {
		return nil, err
	}
	var candidates []Image
	for _, img := range all {
		switch owner := img.Instance(); {
		case owner != "":
			if !clusters[ClusterName(owner)] {
				img.Reason = "instance " + owner + " no longer exists"
				candidates = append(candidates, img)
			}
		case img.Labels[ownedLabel] == "true":
			img.Reason = "built by CloudBurrow (" + ownedLabel + ")"
			candidates = append(candidates, img)
		case len(img.Tags) > 0 && allKnown(img.Tags):
			img.Reason = "unlabelled CloudBurrow build"
			candidates = append(candidates, img)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	containers, err := containerImages(ctx, r)
	if err != nil {
		return nil, err
	}
	running, err := RunningClusters(ctx, r)
	if err != nil {
		return nil, err
	}
	nodeImages := map[string]map[string]bool{}
	for c, nodes := range running {
		nodeImages[c] = NodeImages(ctx, r, nodes)
	}
	var keep []Image
	for _, img := range candidates {
		if containers.uses(img) || otherInstanceHolder(img, "", nodeImages) != "" || referencedByExisting(img, clusters) {
			continue
		}
		keep = append(keep, img)
	}
	sort.Slice(keep, func(i, j int) bool {
		a, b := keep[i], keep[j]
		if len(a.Tags) > 0 && len(b.Tags) > 0 && a.Tags[0] != b.Tags[0] {
			return a.Tags[0] < b.Tags[0]
		}
		return a.ID < b.ID
	})
	return keep, nil
}

// referencedByExisting reports whether an instance whose cluster exists
// references img: a reference of an instance that is gone protects
// nothing.
func referencedByExisting(img Image, clusters map[string]bool) bool {
	for _, inst := range img.Refs() {
		if clusters[ClusterName(inst)] {
			return true
		}
	}
	return false
}

func allKnown(tags []string) bool {
	for _, t := range tags {
		if !KnownRepository(t) {
			return false
		}
	}
	return true
}

// OrphanVolumes is the volumes labelled for an instance whose cluster no
// longer exists, which gc removes too.
func OrphanVolumes(ctx context.Context, r Runner) ([]string, error) {
	clusters, err := existingClusters(ctx, r)
	if err != nil {
		return nil, err
	}
	var orphans []string
	for _, key := range []string{InstanceLabel, legacyVolumeLabel} {
		out, err := r.Run(ctx, "docker", "volume", "ls", "--filter", "label="+key,
			"--format", "{{.Name}}\t{{.Label \""+key+"\"}}")
		if err != nil {
			return nil, fmt.Errorf("docker volume ls: %w", err)
		}
		for _, l := range lines(out) {
			name, owner, _ := strings.Cut(l, "\t")
			if owner != "" && !clusters[ClusterName(owner)] {
				orphans = append(orphans, name)
			}
		}
	}
	return uniq(orphans), nil
}
