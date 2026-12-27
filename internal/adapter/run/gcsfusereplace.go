package run

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// Replacing a mounter's pod (#2620).
//
// A pod's spec cannot change, and a gcsfuse pod outlives the version of
// CloudBurrow that made it: the cluster, and its pods, are kept when an
// instance stops, and the kubelet restarts them as they were when it starts
// again. A mounter made before spec version 2 (gcsFuseSpec) runs gcsfuse
// with Google's Cloud Trace exporter, which finds the project at the
// instance's metadata server and dials cloudtrace.googleapis.com. So when
// the adapter starts (RefreshGCSFuse), and whenever a workload that mounts
// the bucket is written (ensureGCSFusePod), a mounter whose spec is older,
// or whose relay address is not the relay's now, is replaced by one of the
// current spec, under the same name: the same node directory, which every
// workload that mounts the bucket names.
//
// The hand-off: the old pod is deleted and waited for. gcsfuse writes what
// it holds of a file to the bucket as it stops (its SIGTERM; what a
// workload wrote is the bucket's), but cannot unmount, as the image has no
// fusermount, so the node keeps a dead FUSE mount at the directory, which
// the kubelet refuses as the next pod's hostPath and every workload sees
// as "Transport endpoint is not connected". The node's mount is unmounted
// (NodeUnmount, lazily, so a workload's open file does not hold it), the
// new pod mounts the bucket there, and then the workloads' pods that mount
// it are restarted by their controllers (restartMountUsers): a container
// started on the old mount holds that mount itself, and HostToContainer
// propagation brings it the new one only under it, never in its place.

// NodeUnmount unmounts whatever is mounted at path on the cluster's nodes,
// lazily, and does nothing where nothing is.
type NodeUnmount func(ctx context.Context, path string) error

// WithNodeUnmount lets a mounter's pod be replaced: without it a dead
// mount stays on the node.
func (s *Server) WithNodeUnmount(f NodeUnmount) *Server {
	s.nodeUnmount = f
	return s
}

// gcsFuseState is a mounter's pod as far as replacing it reads it.
type gcsFuseState struct {
	Metadata struct {
		Name              string            `json:"name"`
		Labels            map[string]string `json:"labels"`
		Annotations       map[string]string `json:"annotations"`
		DeletionTimestamp string            `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		Containers []struct {
			Name string   `json:"name"`
			Args []string `json:"args"`
			Env  []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"env"`
		} `json:"containers"`
	} `json:"spec"`
}

// stale reports whether the pod must be replaced given relay, the relay
// mounters are given now (nil: none).
func (p *gcsFuseState) stale(relay *TraceRelayConfig) bool {
	if p.Metadata.Labels[labelGCSFuseSpec] != gcsFuseSpec || p.Metadata.DeletionTimestamp != "" {
		return true
	}
	return relay != nil && p.Metadata.Annotations[annTraceRelay] != relay.IP
}

// shared reports whether the pod is a mounter of before #3413, or one
// RefreshGCSFuse re-made for that one's users: its account is not in its
// name, and is worked out at each start (gcsfusemigrate.go).
func (p *gcsFuseState) shared() bool {
	return p.Metadata.Annotations[annGCSAccount] == "" || p.Metadata.Annotations[annGCSShared] == "true"
}

// serves reports whether the pod is of the current spec, for relay, and
// reads the bucket as account.
func (p *gcsFuseState) serves(relay *TraceRelayConfig, account string) bool {
	return !p.stale(relay) && strings.EqualFold(p.Metadata.Annotations[annGCSAccount], account)
}

// gcsfuse is the pod's gcsfuse container's args and the storage server's
// URL: its STORAGE_EMULATOR_HOST, which an anonymous mounter has, or else
// what its --custom-endpoint names (an account's mounter, #3413).
func (p *gcsFuseState) gcsfuse() (args []string, endpoint string) {
	for _, c := range p.Spec.Containers {
		if c.Name != "gcsfuse" {
			continue
		}
		for _, e := range c.Env {
			if e.Name == "STORAGE_EMULATOR_HOST" {
				endpoint = e.Value
			}
		}
		if endpoint == "" {
			for _, a := range c.Args {
				if v, ok := strings.CutPrefix(a, "--custom-endpoint="); ok {
					endpoint = strings.TrimSuffix(v, "/storage/v1/")
					break
				}
			}
		}
		return c.Args, endpoint
	}
	return nil, ""
}

// mount reads back the mount the pod serves: the bucket, gcsfuse's flags
// from the volume's options (gcsFuseArgs), and the account it reads the
// bucket as ("": anonymous). Every version since #1474 lays out its args
// as the instance's flags, the options, the bucket and the mount point;
// version 2 adds the project's flag first among the options, and stdout's
// exporter last, when it set them. The instance's flags are six before
// #3413, --anonymous-access second, and five since, for a pod whose
// annotation names its account; any other mix is not read back.
func (p *gcsFuseState) mount() (bucket string, opts []string, account string, ok bool) {
	a, _ := p.gcsfuse()
	account = p.Metadata.Annotations[annGCSAccount]
	fixed := []string{"--foreground", "--anonymous-access"}
	if account != "" {
		fixed = fixed[:1]
	}
	n := len(fixed) + 4
	if len(a) < n+2 || a[len(a)-1] != "/mnt/gcsfuse/"+p.Metadata.Name {
		return "", nil, "", false
	}
	for i, f := range fixed {
		if a[i] != f {
			return "", nil, "", false
		}
	}
	if rest := a[len(fixed):n]; !strings.HasPrefix(rest[0], "--custom-endpoint=") || rest[1] != "--implicit-dirs" ||
		rest[2] != "-o" || rest[3] != "allow_other" {
		return "", nil, "", false
	}
	bucket = a[len(a)-2]
	opts = append([]string(nil), a[n:len(a)-2]...)
	if p.Metadata.Labels[labelGCSFuseSpec] == gcsFuseSpec {
		if proj := p.Metadata.Annotations[annGCSProject]; proj != "" && len(opts) > 0 && opts[0] == "--trace-project-id="+proj {
			opts = opts[1:]
		}
		if n := len(opts); n > 0 && p.Metadata.Annotations[annTraceRelay] == "" && opts[n-1] == "--trace-exporters=stdout" {
			opts = opts[:n-1]
		}
	}
	return bucket, opts, account, bucket != ""
}

// getGCSFuse reads the mounter's pod name; nil when there is none.
func (s *Server) getGCSFuse(ctx context.Context, name string) (*gcsFuseState, error) {
	out, err := s.kn.Kube.Do(ctx, "", "get", resPod, name, "-o", "json", "--ignore-not-found")
	if err != nil {
		return nil, apierror.Internal(err, "read Cloud Storage FUSE pod %s", name)
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	var p gcsFuseState
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		return nil, apierror.Internal(err, "decode Cloud Storage FUSE pod %s", name)
	}
	return &p, nil
}

// ensureGCSFusePod makes the mounter's pod name the manifest's, of the
// current spec. A pod of the current spec is kept as it is, made for
// another workload of the project that mounts the same bucket with the
// same options (another project's has a pod of its own, #2677). An older one, or one
// being deleted, is replaced. Where there is none, a dead mount an earlier
// pod left on the node goes first.
//
// It reports whether a running pod was replaced, whose workloads then need
// restarting (restartMountUsers) once the new one has mounted the bucket.
func (s *Server) ensureGCSFusePod(ctx context.Context, name, manifest string, relay *TraceRelayConfig) (bool, error) {
	s.gcsMu.Lock()
	defer s.gcsMu.Unlock()
	cur, err := s.getGCSFuse(ctx, name)
	if err != nil {
		return false, err
	}
	if cur != nil && !cur.stale(relay) {
		return false, nil
	}
	return cur != nil, s.replaceGCSFuse(ctx, name, manifest, cur != nil)
}

// replaceGCSFuse deletes the pod name, when there is one, and waits for it
// to go; unmounts what it leaves on the node; and applies manifest.
func (s *Server) replaceGCSFuse(ctx context.Context, name, manifest string, exists bool) error {
	if exists {
		// Its grace (10 s) lets gcsfuse write what it holds.
		if _, err := s.kn.Kube.Do(ctx, "", "delete", resPod, name, "--ignore-not-found", "--wait=true", "--timeout=2m"); err != nil {
			return apierror.Internal(err, "replace Cloud Storage FUSE pod %s", name)
		}
	}
	if s.nodeUnmount != nil {
		if err := s.nodeUnmount(ctx, GCSFuseHostRoot+"/"+name); err != nil {
			return apierror.Internal(err, "unmount the node's %s/%s", GCSFuseHostRoot, name)
		}
	}
	return s.kn.Apply(ctx, manifest)
}

// RefreshGCSFuse replaces every mounter's pod of this instance whose spec
// is older than the current one, whose relay is not the relay now, or
// which is shared (before #3413) and whose identity is not the one its
// users need now (gcsfusemigrate.go), and waits for each to mount its bucket again; then the workloads' pods on
// those mounts are started again. It returns how many it replaced.
//
// It runs as the adapter starts, before the cluster's API may answer
// (awaitGCSFuseList waits for it), and beside Cloud Trace, whose relay may
// not be published yet. Then an older mounter, whose gcsfuse may be dialing
// Google, is stopped at once, and its replacement applied only once the
// relay is published (gcsTraceRelayStartWait at most), so that it exports
// to the relay from its start; without Cloud Trace served, or the relay
// not published in time, the replacement's exporter is stdout's. A pod
// whose mount cannot be read back is deleted, and its node directory
// unmounted, without one in its place: the next workload written that
// mounts the bucket makes it again; it is never left running.
//
// Each of its calls is made again until the API server answers it
// (k8s.UntilAnswered): the first `up` after an upgrade restarts the API
// server to encrypt the Secrets (#3385), under this pass. One refused call
// used to end the pass where it was, with the old mounter deleted, none in
// its place for a later pass to find, and its workloads on a dead mount
// (#3450). It does not wait for that restart to be over instead
// (cluster.Component.Settled), as an older mounter must not run that long.
func (s *Server) RefreshGCSFuse(ctx context.Context) (int, error) {
	ctx = k8s.UntilAnswered(ctx)
	type mount struct {
		name, bucket, account string
		apply                 func(*TraceRelayConfig) string
	}
	owned := labelOwned + "=true," + labelInstance + "=" + s.instance + "," + labelGCSFuse
	if err := s.awaitGCSFuseList(ctx, owned); err != nil {
		return 0, err
	}
	relay := s.gcsTraceRelay(ctx, 0)
	var pending []mount
	err := func() error {
		// No collection in between: it could take a replaced pod as unused.
		s.volumeMu.RLock()
		defer s.volumeMu.RUnlock()
		out, err := s.kn.Kube.Do(ctx, "", "get", resPod, "-l", owned, "-o", "json")
		if err != nil {
			return apierror.Internal(err, "list Cloud Storage FUSE pods")
		}
		var list struct {
			Items []gcsFuseState `json:"items"`
		}
		if err := json.Unmarshal([]byte(out), &list); err != nil {
			return apierror.Internal(err, "decode Cloud Storage FUSE pods")
		}
		// Read once, and only for a shared mounter.
		var users map[string]*gcsMountUsers
		early := relay == nil && s.traceRelay != nil
		for i := range list.Items {
			p := &list.Items[i]
			name := p.Metadata.Name
			// A current pod made without the relay (stdout's exporter) is
			// replaced too once the relay is published.
			late := early && p.Metadata.Annotations[annTraceRelay] == ""
			if !volumeObject(name) || p.Metadata.DeletionTimestamp != "" {
				continue
			}
			bucket, opts, account, ok := p.mount()
			_, endpoint := p.gcsfuse()
			project := p.Metadata.Annotations[annGCSProject]
			had, shared := account, p.shared()
			if ok && shared {
				if users == nil {
					if users, err = s.gcsUsersByMount(ctx); err != nil {
						return err
					}
				}
				account = s.gcsSharedIdentity(name, bucket, project, users[name])
				if err := s.useSharedIdentity(ctx, project, account); err != nil {
					return err
				}
			}
			moved := !strings.EqualFold(had, account)
			if !(p.stale(relay) || late || moved) {
				continue
			}
			if !ok || endpoint == "" {
				slog.Warn("Cloud Run: a Cloud Storage FUSE pod of an older spec, whose mount cannot be read back, is removed; the next workload that mounts its bucket makes it again", "pod", name)
				if err := s.removeGCSFuse(ctx, name, had, relay); err != nil {
					return err
				}
				continue
			}
			if early && (p.stale(nil) || (moved && had != "")) {
				// The relay is not published yet: an older pod, whose
				// gcsfuse may be dialing Google, goes now, and so does
				// one with an account its users no longer all have.
				if err := s.removeGCSFuse(ctx, name, account, relay); err != nil {
					return err
				}
			}
			pending = append(pending, mount{name: name, bucket: bucket, account: account, apply: func(r *TraceRelayConfig) string {
				return gcsFuseManifest(s.kn.namespace(), s.instance, endpoint, project, account, name, bucket, opts, shared, r)
			}})
		}
		return nil
	}()
	if err != nil || len(pending) == 0 {
		return 0, err
	}
	if relay == nil && s.traceRelay != nil {
		// Cloud Trace starts beside the adapter: the replacements wait
		// for its relay, so that they export to it at once.
		relay = s.gcsTraceRelay(ctx, gcsTraceRelayStartWait)
	}
	s.volumeMu.RLock()
	defer s.volumeMu.RUnlock()
	var names []string
	for _, m := range pending {
		manifest, err := s.gateMounter(ctx, m.apply(relay))
		if err != nil {
			return len(names), err
		}
		done, err := s.applyGCSFuse(ctx, m.name, m.account, manifest, relay)
		if err != nil {
			return len(names), err
		}
		if done {
			names = append(names, m.name)
		}
	}
	for i, n := range names {
		bucket := ""
		for _, m := range pending {
			if m.name == n {
				bucket = m.bucket
			}
		}
		if err := s.awaitGCSMount(ctx, n, bucket); err != nil {
			return i, err
		}
	}
	return len(names), s.restartMountUsers(ctx, names)
}

// gcsKubePoll is how long awaitGCSFuseList waits before asking again,
// doubling up to gcsKubePollMax.
const (
	gcsKubePoll    = time.Second
	gcsKubePollMax = 10 * time.Second
)

// awaitGCSFuseList waits until the mounters can be listed. RefreshGCSFuse
// runs as the adapter starts, and when an instance starts again after a
// stop, the kind node's API server answers only some seconds later: the
// first lists are refused, and giving up then would leave an older
// mounter running, dialing Google (#2620). It asks until ctx ends, more
// and more rarely, and then returns the last refusal.
func (s *Server) awaitGCSFuseList(ctx context.Context, owned string) error {
	wait := gcsKubePoll
	for {
		_, err := s.kn.Kube.Do(ctx, "", "get", resPod, "-l", owned, "-o", "json")
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return apierror.Internal(err, "list Cloud Storage FUSE pods")
		case <-time.After(wait):
		}
		wait = min(2*wait, gcsKubePollMax)
	}
}

// applyGCSFuse makes the mounter name the manifest's, of account, unless a workload
// written meanwhile already made a current one; it reports whether it
// applied it.
func (s *Server) applyGCSFuse(ctx context.Context, name, account, manifest string, relay *TraceRelayConfig) (bool, error) {
	s.gcsMu.Lock()
	defer s.gcsMu.Unlock()
	cur, err := s.getGCSFuse(ctx, name)
	if err != nil || (cur != nil && cur.serves(relay, account)) {
		return false, err
	}
	return true, s.replaceGCSFuse(ctx, name, manifest, cur != nil)
}

// mountUser is a workload's pod as far as restartMountUsers reads it.
type mountUser struct {
	Metadata struct {
		Name              string `json:"name"`
		DeletionTimestamp string `json:"deletionTimestamp"`
		OwnerReferences   []struct {
			Controller bool `json:"controller"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		Volumes podVolumes `json:"volumes"`
	} `json:"spec"`
}

// restartMountUsers deletes the running pods that mount one of the mounts
// names (its node directory, or a service's claim of it), so that their
// controllers start them again on the new mount: a container that started
// while the old pod's bucket was mounted holds that mount itself, which
// the new one, mounted at the node directory, does not replace. A pod no
// controller starts again is left as it is.
func (s *Server) restartMountUsers(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	out, err := s.kn.Kube.Do(ctx, "", "get", resPod, "-o", "json")
	if err != nil {
		return apierror.Internal(err, "list the pods that mount a replaced Cloud Storage FUSE mount")
	}
	var list struct {
		Items []mountUser `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return apierror.Internal(err, "decode pods")
	}
	for _, p := range list.Items {
		if p.Metadata.DeletionTimestamp != "" || volumeObject(p.Metadata.Name) {
			continue
		}
		owned := false
		for _, o := range p.Metadata.OwnerReferences {
			owned = owned || o.Controller
		}
		refs := map[string]bool{}
		p.Spec.Volumes.addRefs(refs)
		uses := false
		for _, n := range names {
			uses = uses || refs[refMount+n]
		}
		if !uses {
			continue
		}
		if !owned {
			slog.Warn("Cloud Run: a pod that mounts a replaced Cloud Storage FUSE mount has no controller to start it again; it keeps the old mount", "pod", p.Metadata.Name)
			continue
		}
		if _, err := s.kn.Kube.Do(ctx, "", "delete", resPod, p.Metadata.Name, "--ignore-not-found", "--wait=false"); err != nil {
			return apierror.Internal(err, "restart pod %s on the new Cloud Storage FUSE mount", p.Metadata.Name)
		}
	}
	return nil
}

// removeGCSFuse removes the pod name and what it mounted on the node,
// unless a workload written meanwhile already replaced it with a current
// one that reads the bucket as account, or it is gone.
func (s *Server) removeGCSFuse(ctx context.Context, name, account string, relay *TraceRelayConfig) error {
	s.gcsMu.Lock()
	defer s.gcsMu.Unlock()
	cur, err := s.getGCSFuse(ctx, name)
	if err != nil || cur == nil || cur.serves(relay, account) {
		return err
	}
	if _, err := s.kn.Kube.Do(ctx, "", "delete", resPod, name, "--ignore-not-found", "--wait=true", "--timeout=2m"); err != nil {
		return apierror.Internal(err, "remove Cloud Storage FUSE pod %s", name)
	}
	if s.nodeUnmount != nil {
		return s.nodeUnmount(ctx, GCSFuseHostRoot+"/"+name)
	}
	return nil
}
