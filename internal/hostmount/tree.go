package hostmount

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
)

// A Tree is a directory this machine keeps writing while containers on the
// compute host use it, and read back what they write: a Dataproc cluster's
// directory (its scripts, configuration, jobs and hosts file), or the Spark
// event logs a History Server reads and the Dataproc API copies to Cloud
// Storage. It is one writable volume on the host, kept between uses:
//
//   - Push sends what changed here since the last push (and removes what
//     was removed here), leaving what the containers wrote alone;
//   - Sync is Push, then mirrors the volume back here: what a container
//     wrote comes here, and what it removed of what the volume held goes;
//   - Sub mounts one entry of the tree (a file or a directory, with
//     volume-subpath) where a bind mount would name that path; at a file
//     Docker manages itself (/etc/hosts), a bind mount of the entry's file
//     in the volume's directory on the host;
//   - WriteInPlace rewrites one file without replacing it, so a container
//     that mounts that file alone (a node's /etc/hosts) sees the change, as
//     it does a bind-mounted file rewritten here.
//
// With local compute a Tree is the directory itself: Sub is a bind mount,
// Push and Sync do nothing, and WriteInPlace writes the file.

// Tree prepares local, a directory, as a Tree. except are top-level names
// under it the volume leaves out: other Trees' (a cluster's own history
// directory), or files only WriteInPlace writes.
func Tree(ctx context.Context, local string, except ...string) (*Mount, error) {
	m, err := prepare(ctx, local, "/", ReadWrite, false, except...)
	if err != nil || m.cfg == nil {
		return m, err
	}
	mp, err := m.docker(ctx, nil, nil, "volume", "inspect", "--format", "{{.Mountpoint}}", m.volume)
	if err != nil {
		return nil, fmt.Errorf("find %s's volume on the compute host: %w", local, err)
	}
	m.mountpoint = strings.TrimSpace(mp)
	return m, nil
}

// dockerManaged are the files Docker writes into every container itself:
// Docker 27 refuses a volume-subpath mount at one of them ("readdirent
// .../safe-mount...: not a directory"), and takes a bind mount there.
var dockerManaged = map[string]bool{"/etc/hosts": true, "/etc/hostname": true, "/etc/resolv.conf": true}

// excluded reports whether rel (slash-separated) is under one of the
// Tree's left-out names.
func (m *Mount) excluded(rel string) bool {
	if len(m.except) == 0 {
		return false
	}
	top, _, _ := strings.Cut(rel, "/")
	return m.except[top]
}

// Local is the path of this machine the mount holds.
func (m *Mount) Local() string { return m.local }

// Push sends what changed here since the last push. It does nothing for a
// bind mount.
func (m *Mount) Push(ctx context.Context) error {
	if m == nil || m.cfg == nil {
		return nil
	}
	l := lockFor(m.volume)
	l.Lock()
	defer l.Unlock()
	if err := m.push(ctx); err != nil {
		return fmt.Errorf("copy %s to the compute host: %w", m.local, err)
	}
	return nil
}

// Sync is Push, then the volume mirrored back here. It does nothing for a
// bind mount or a read-only one.
func (m *Mount) Sync(ctx context.Context) error {
	if m == nil || m.cfg == nil || m.mode == ReadOnly {
		return nil
	}
	l := lockFor(m.volume)
	l.Lock()
	defer l.Unlock()
	if err := m.push(ctx); err != nil {
		return fmt.Errorf("copy %s to the compute host: %w", m.local, err)
	}
	if err := m.pull(ctx); err != nil {
		return fmt.Errorf("copy %s back from the compute host: %w", m.local, err)
	}
	return nil
}

// cleanRel is rel inside the tree, slash-separated, "" for its root, or
// false when it would leave the tree.
func cleanRel(rel string) (string, bool) {
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == ".." {
			return "", false
		}
	}
	c := path.Clean("/" + filepath.ToSlash(rel))
	if c == "/" {
		return "", true
	}
	return strings.TrimPrefix(c, "/"), true
}

// Sub is the docker run arguments that mount the tree's entry rel (a file
// or a directory, "" the whole tree) at dst, read-only or not. The entry
// must be in the volume: pushed, or written with WriteInPlace.
func (m *Mount) Sub(rel, dst string, readonly bool) []string {
	rel, _ = cleanRel(rel)
	if m.cfg == nil {
		v := filepath.Join(m.local, filepath.FromSlash(rel)) + ":" + dst
		if readonly {
			v += ":ro"
		}
		return []string{"-v", v}
	}
	if dockerManaged[dst] && rel != "" && m.mountpoint != "" {
		// The entry's file on the host, bound where Docker would put its
		// own; a rewrite in place (WriteInPlace) reaches it the same way.
		v := path.Join(m.mountpoint, rel) + ":" + dst
		if readonly {
			v += ":ro"
		}
		return []string{"-v", v}
	}
	spec := "type=volume,src=" + m.volume + ",dst=" + dst
	if rel != "" {
		spec += ",volume-subpath=" + rel
	}
	if readonly {
		spec += ",readonly"
	}
	return []string{"--mount", spec}
}

// WriteInPlace writes data to the tree's file rel here and, on the compute
// host, into the file the volume already holds (truncated and rewritten,
// never replaced), so a container that mounts that one file sees it. rel
// should be one of the Tree's left-out names, which Push never replaces.
func (m *Mount) WriteInPlace(ctx context.Context, rel string, data []byte) error {
	rel, ok := cleanRel(rel)
	if !ok || rel == "" {
		return fmt.Errorf("write %q in place: not a file of %s", rel, m.local)
	}
	local := filepath.Join(m.local, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(local, data, 0o644); err != nil {
		return err
	}
	if m.cfg == nil {
		return nil
	}
	l := lockFor(m.volume)
	l.Lock()
	defer l.Unlock()
	// The helper's shell: `cat >` opens the file with O_TRUNC, keeping its
	// inode, which a container's mount of that file is bound to.
	full := append([]string{"run", "--rm", "-i", "--network", "none"}, dockergc.LabelArgs(m.cfg.Instance)...)
	full = append(full, "--mount", "type=volume,src="+m.volume+",dst=/d", "--entrypoint", "/bin/sh", m.cfg.Helper,
		"-c", `mkdir -p "$(dirname "/d/$1")" && cat > "/d/$1" && chmod 0644 "/d/$1"`, "sh", rel)
	if _, err := m.docker(ctx, bytes.NewReader(data), nil, full...); err != nil {
		return fmt.Errorf("write %s on the compute host: %w", local, err)
	}
	return nil
}

// DropUnder removes, on the compute host, the volume of every path at or
// under dir that a mount of this instance carried (a deleted cluster's
// directory and its nodes' disks), and their manifests here. It does
// nothing with local compute.
func DropUnder(ctx context.Context, dir string) error {
	cfg := current()
	if cfg == nil {
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	probe := &Mount{cfg: cfg}
	out, err := probe.docker(ctx, nil, nil, "volume", "ls", "--filter", "label="+dockergc.InstanceLabel+"="+cfg.Instance,
		"--filter", "label="+MountPathLabel, "--format", `{{.Name}}`+"\t"+`{{.Label "`+MountPathLabel+`"}}`)
	if err != nil {
		return err
	}
	var errs []string
	for _, line := range strings.Split(out, "\n") {
		name, p, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok || name == "" {
			continue
		}
		if p != abs && !strings.HasPrefix(p, abs+string(filepath.Separator)) {
			continue
		}
		if _, err := probe.docker(ctx, nil, nil, "volume", "rm", "-f", name); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		_ = os.Remove(filepath.Join(cfg.StateDir, "mounts", name+".json"))
	}
	if len(errs) > 0 {
		return fmt.Errorf("remove the volumes of %s on the compute host: %s", dir, strings.Join(errs, "; "))
	}
	return nil
}

// Usage is what the instance's mounts keep on the compute host, from their
// manifests here: the volumes, and the bytes of the files they hold as this
// machine last sent or received them.
type Usage struct {
	Volumes int   `json:"volumes"`
	Bytes   int64 `json:"bytes"`
}

// UsageOf reads the manifests under stateDir (Config.StateDir).
func UsageOf(stateDir string) Usage {
	var u Usage
	entries, err := os.ReadDir(filepath.Join(stateDir, "mounts"))
	if err != nil {
		return u
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		m := &Mount{cfg: &Config{StateDir: stateDir}, volume: strings.TrimSuffix(e.Name(), ".json")}
		mf := m.loadManifest()
		u.Volumes++
		for _, en := range mf.Entries {
			u.Bytes += en.Size
		}
	}
	return u
}

// CurrentUsage is UsageOf the remote compute host's mounts, or the zero
// Usage with local compute.
func CurrentUsage() Usage {
	cfg := current()
	if cfg == nil {
		return Usage{}
	}
	return UsageOf(cfg.StateDir)
}
