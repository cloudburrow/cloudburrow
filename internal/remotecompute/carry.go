package remotecompute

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
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/procpipe"
)

// Carrying an instance's Docker state from one Docker to another (#2209):
// `cloudburrow cloud move` stops the instance, carries what its compute
// holds (the kind nodes, their volumes, every container and volume labelled
// for the instance, and the networks they join) to the other Docker,
// starts the instance there and checks it, and rolls back on a failure.
//
// Each container is carried whole: `docker commit` keeps its writable layer
// (a kind node's /etc/kubernetes and /kind), `docker save | docker load`
// takes the image across, each volume's content goes as a tar stream
// between two helper containers, and the container is created again from
// its own `docker inspect` with the same name, labels, privileges, mounts,
// published ports, networks and addresses. A kind node keeps its IP, which
// its certificates name, as its network is made with the same subnets. A
// bind mount of a path of the source machine becomes a volume filled with
// the path's content (as internal/hostmount does); a system path (/lib/modules,
// /dev, the Docker socket) stays the target host's own.
//
// Nothing is removed from the source until the caller has checked the
// instance on the target: Rollback removes what the carry made on the
// target and starts the source's containers again, and RemoveSource
// removes the source's once the move is done.
//
// With a Journal, the carry records each unit it finishes (an image
// loaded, a volume copied, a container made) as it goes, so a carry that
// was interrupted (the process killed, the laptop asleep, ^C) is resumed
// by ResumeCarry from the first unfinished unit, or undone by OpenCarry's
// Rollback. A carry that fails (rather than is interrupted) rolls back.

// DockerEndpoint is one Docker the carry reaches: Host is the DOCKER_HOST
// value, "" for this process's own environment.
type DockerEndpoint struct {
	Host string
	// Helper is an image there with tar, used to read and write volumes.
	Helper string
}

// CarryOptions say what to carry, from where to where.
type CarryOptions struct {
	Instance string
	// Clusters are the kind clusters whose nodes are the instance's.
	Clusters []string
	From, To DockerEndpoint
	// Progress receives each step in words a console can show.
	Progress func(step, message string)
	// Docker is the docker CLI; empty is "docker".
	Docker string
	// An empty To.Helper is the first carried container's image once it is
	// loaded: a kind control plane's, which has tar.

	// Journal, when set, is the file the carry records its progress in,
	// owner-only, so an interrupted carry resumes (ResumeCarry) or is
	// undone (OpenCarry, then Rollback).
	Journal string

	// Direct, when set, is a carry between two remote hosts that copies
	// the images and volumes from one host to the other directly, with a
	// key made for the move (direct.go), and through this machine only
	// when the hosts cannot reach each other (#2297).
	Direct *DirectOptions
}

// Carry is one carry, its record of what it did on each side.
type Carry struct {
	o CarryOptions

	mu sync.Mutex
	// source
	containers []containerInfo
	wasRunning []string
	committed  []string // image refs committed on From
	volumes    []string // volumes on From that were carried
	// target
	madeContainers []string
	madeVolumes    []string
	madeNetworks   []string
	loadedImages   []string // image IDs loaded on To
	// What is finished, for a resume: the image ref loaded on To per
	// source container ID, the volumes (and bind copies) whose content is
	// whole on To, and the container made on To per source container ID.
	images  map[string]string
	copied  map[string]bool
	created map[string]string
	// resumed is a carry ResumeCarry continues.
	resumed bool
	// Bytes is how much was copied, for the progress.
	bytes atomic.Int64
	// dl is the direct link between the two hosts, once set up; relay is
	// set once the carry copies through this machine instead.
	dl    *direct
	relay bool
	// Path is how the carry copied: "direct", "relay" (with RelayReason)
	// or "" before the first copy.
	path, relayReason string
	// tools is what each helper has for a compressed copy, by endpoint and
	// image (helperTools).
	tools map[string]helperTools
	// compressedSave is savesCompressed's answer, by endpoint.
	compressedSave map[string]bool
}

// carryJournal is what CarryOptions.Journal holds.
type carryJournal struct {
	Instance       string            `json:"instance"`
	Containers     []containerInfo   `json:"containers"`
	WasRunning     []string          `json:"was_running"`
	Committed      []string          `json:"committed"`
	Volumes        []string          `json:"volumes"`
	MadeContainers []string          `json:"made_containers"`
	MadeVolumes    []string          `json:"made_volumes"`
	MadeNetworks   []string          `json:"made_networks"`
	LoadedImages   []string          `json:"loaded_images"`
	Images         map[string]string `json:"images"`
	Copied         map[string]bool   `json:"copied"`
	Created        map[string]string `json:"created"`
	Helper         string            `json:"helper,omitempty"`
	Bytes          int64             `json:"bytes"`
}

// save records the carry's progress in its journal; with no journal it
// does nothing. The caller holds no lock.
func (c *Carry) save() error {
	if c.o.Journal == "" {
		return nil
	}
	j := carryJournal{Instance: c.o.Instance, Containers: c.containers, WasRunning: c.wasRunning, Committed: c.committed,
		Volumes: c.volumes, MadeContainers: c.madeContainers, MadeVolumes: c.madeVolumes, MadeNetworks: c.madeNetworks,
		LoadedImages: c.loadedImages, Images: c.images, Copied: c.copied, Created: c.created, Helper: c.o.To.Helper, Bytes: c.bytes.Load()}
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	tmp := c.o.Journal + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("record the move's progress: %w", err)
	}
	return os.Rename(tmp, c.o.Journal)
}

// load reads the carry's journal.
func (c *Carry) load() error {
	b, err := os.ReadFile(c.o.Journal)
	if err != nil {
		return fmt.Errorf("read the move's progress: %w", err)
	}
	var j carryJournal
	if err := json.Unmarshal(b, &j); err != nil {
		return fmt.Errorf("read the move's progress %s: %w", c.o.Journal, err)
	}
	if j.Instance != c.o.Instance {
		return fmt.Errorf("the move's progress %s is instance %s's, not %s's", c.o.Journal, j.Instance, c.o.Instance)
	}
	c.containers, c.wasRunning, c.committed, c.volumes = j.Containers, j.WasRunning, j.Committed, j.Volumes
	c.madeContainers, c.madeVolumes, c.madeNetworks, c.loadedImages = j.MadeContainers, j.MadeVolumes, j.MadeNetworks, j.LoadedImages
	c.images, c.copied, c.created = j.Images, j.Copied, j.Created
	if c.o.To.Helper == "" {
		c.o.To.Helper = j.Helper
	}
	c.bytes.Store(j.Bytes)
	c.init()
	return nil
}

func (c *Carry) init() {
	if c.images == nil {
		c.images = map[string]string{}
	}
	if c.copied == nil {
		c.copied = map[string]bool{}
	}
	if c.created == nil {
		c.created = map[string]string{}
	}
}

// Interrupted reports whether err is an interruption (the context ended)
// rather than a failure: such a carry keeps its journal and is resumed.
func Interrupted(ctx context.Context, err error) bool {
	return err != nil && (ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

// RemoveJournal removes the carry's journal once the move is done or
// undone.
func (c *Carry) RemoveJournal() {
	if c.o.Journal != "" {
		_ = os.Remove(c.o.Journal)
	}
}

type containerInfo struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Config struct {
		Hostname   string            `json:"Hostname"`
		User       string            `json:"User"`
		Env        []string          `json:"Env"`
		Labels     map[string]string `json:"Labels"`
		Tty        bool              `json:"Tty"`
		OpenStdin  bool              `json:"OpenStdin"`
		WorkingDir string            `json:"WorkingDir"`
		StopSignal string            `json:"StopSignal"`
		Image      string            `json:"Image"`
	} `json:"Config"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
	HostConfig struct {
		Privileged    bool                     `json:"Privileged"`
		SecurityOpt   []string                 `json:"SecurityOpt"`
		Tmpfs         map[string]string        `json:"Tmpfs"`
		PortBindings  map[string][]portBinding `json:"PortBindings"`
		RestartPolicy struct {
			Name              string `json:"Name"`
			MaximumRetryCount int    `json:"MaximumRetryCount"`
		} `json:"RestartPolicy"`
		CgroupnsMode string   `json:"CgroupnsMode"`
		Init         *bool    `json:"Init"`
		ShmSize      int64    `json:"ShmSize"`
		CapAdd       []string `json:"CapAdd"`
		ExtraHosts   []string `json:"ExtraHosts"`
		NetworkMode  string   `json:"NetworkMode"`
		ReadonlyRoot bool     `json:"ReadonlyRootfs"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAMConfig *struct {
				IPv4Address string `json:"IPv4Address"`
				IPv6Address string `json:"IPv6Address"`
			} `json:"IPAMConfig"`
			IPAddress         string   `json:"IPAddress"`
			GlobalIPv6Address string   `json:"GlobalIPv6Address"`
			Aliases           []string `json:"Aliases"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type networkInfo struct {
	Name string `json:"Name"`
	// Containers are the network's running endpoints, by container ID.
	Containers map[string]struct {
		Name        string `json:"Name"`
		IPv4Address string `json:"IPv4Address"`
		IPv6Address string `json:"IPv6Address"`
	} `json:"Containers"`
	Driver     string            `json:"Driver"`
	Internal   bool              `json:"Internal"`
	EnableIPv6 bool              `json:"EnableIPv6"`
	Labels     map[string]string `json:"Labels"`
	Options    map[string]string `json:"Options"`
	IPAM       struct {
		Config []struct {
			Subnet  string `json:"Subnet"`
			Gateway string `json:"Gateway"`
		} `json:"Config"`
	} `json:"IPAM"`
}

func (c *Carry) progress(step, format string, args ...any) {
	if c.o.Progress != nil {
		c.o.Progress(step, fmt.Sprintf(format, args...))
	}
}

func (c *Carry) cmd(ctx context.Context, side DockerEndpoint, args ...string) *exec.Cmd {
	bin := c.o.Docker
	if bin == "" {
		bin = "docker"
	}
	cmd := hostdocker.CommandContext(ctx, bin, args...)
	env := make([]string, 0, len(os.Environ())+1)
	for _, e := range os.Environ() {
		if side.Host != "" && (strings.HasPrefix(e, "DOCKER_HOST=") || strings.HasPrefix(e, "DOCKER_CONTEXT=")) {
			continue
		}
		env = append(env, e)
	}
	if side.Host != "" {
		env = append(env, "DOCKER_HOST="+side.Host)
	}
	cmd.Env = hostdocker.Env(env)
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

func (c *Carry) run(ctx context.Context, side DockerEndpoint, args ...string) (string, error) {
	cmd := c.cmd(ctx, side, args...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errOut.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		return out.String(), fmt.Errorf("docker %s: %v: %s", args[0], err, msg)
	}
	return strings.TrimSpace(out.String()), nil
}

// pipe runs from's command into to's, counting the bytes.
func (c *Carry) pipe(ctx context.Context, what string, from []string, to []string) error {
	src := c.cmd(ctx, c.o.From, from...)
	dst := c.cmd(ctx, c.o.To, to...)
	var srcErr, dstErr bytes.Buffer
	src.Stderr = &srcErr
	dst.Stderr = &dstErr
	var dstOut bytes.Buffer
	dst.Stdout = &dstOut
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				c.progress("copy", "Copying %s: %s so far", what, humanBytes(c.bytes.Load()))
			}
		}
	}()
	// procpipe.Feed: a target that ends before the source does (the move
	// cancelled, or the target failing) fails the copy of the source's
	// output, so src.Run returns instead of waiting for good on a pipe
	// nothing reads (#3092). The source, its output no longer read, ends
	// with a broken pipe.
	ended := false
	serr, derr := procpipe.Feed(dst, func(w io.Writer) error {
		src.Stdout = &countingWriter{w: endedWriter{w: w, ended: &ended}, n: &c.bytes}
		return src.Run()
	})
	close(stop)
	if derr != nil && ended {
		// The target ended first: its error is the cause, the source's
		// broken pipe only what followed.
		return fmt.Errorf("write %s: %v: %s", what, derr, strings.TrimSpace(dstErr.String()))
	}
	if serr != nil {
		return fmt.Errorf("read %s: %v: %s", what, serr, strings.TrimSpace(srcErr.String()))
	}
	if derr != nil {
		return fmt.Errorf("write %s: %v: %s", what, derr, strings.TrimSpace(dstErr.String()))
	}
	return nil
}

type countingWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// endedWriter notes a write that met the target's exit (procpipe.ErrEnded).
type endedWriter struct {
	w     io.Writer
	ended *bool
}

func (e endedWriter) Write(p []byte) (int, error) {
	n, err := e.w.Write(p)
	if errors.Is(err, procpipe.ErrEnded) {
		*e.ended = true
	}
	return n, err
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KiB", n>>10)
}

// Bytes is how much the carry has copied.
func (c *Carry) Bytes() int64 { return c.bytes.Load() }

// Path is how the carry copied: "direct" (host to host), "relay" (through
// this machine; RelayReason says why, for a carry between two remote
// hosts) or "" when it copied nothing.
func (c *Carry) Path() string { return c.path }

// RelayReason is why a carry between two remote hosts copied through this
// machine.
func (c *Carry) RelayReason() string { return c.relayReason }

// transfer copies one unit from From to To: host to host when the carry
// has a direct link (send and recv give each host's commands, gz whether
// both hosts have gzip), through this machine (pipe, from's docker
// arguments into to's) otherwise. A direct copy whose link fails goes on
// through this machine.
func (c *Carry) transfer(ctx context.Context, what string, from, to []string, direct func(gz bool) (send, recv []string)) error {
	if c.useDirect(ctx) {
		send, recv := direct(c.dl.gzip)
		err := c.dl.stream(ctx, what, send, recv)
		if err == nil || !errors.Is(err, errLinkLost) {
			return err
		}
		c.progress("copy", "The direct link from %s to %s failed (%v); the rest goes through this machine", c.o.Direct.From.Name, c.o.Direct.To.Name, err)
		c.closeDirect(ctx)
		c.relay, c.path, c.relayReason = true, "relay", "the direct link failed: "+err.Error()
	} else if c.path == "" {
		c.path = "relay"
	}
	return c.pipe(ctx, what, from, to)
}

// useDirect reports whether the carry copies host to host, setting the
// link up on its first copy.
func (c *Carry) useDirect(ctx context.Context) bool {
	if c.o.Direct == nil || c.relay {
		return false
	}
	if c.dl != nil {
		return true
	}
	from, to := c.o.Direct.From.Name, c.o.Direct.To.Name
	c.progress("copy", "Setting up a direct copy from %s to %s, with an SSH key for this move alone", from, to)
	dl, err := c.setupDirect(ctx)
	if err != nil {
		c.relay, c.path, c.relayReason = true, "relay", err.Error()
		c.progress("copy", "Copying through this machine, not directly from %s to %s: %v", from, to, err)
		return false
	}
	c.dl, c.path = dl, "direct"
	dir := "pushes to"
	if !dl.push {
		dir = "pulls from"
	}
	c.progress("copy", "Copying directly from %s to %s (%s %s %s at %s); this machine only follows the copy", from, to, dl.dialer.Name, dir, dl.dialed.Name, dl.addr)
	return true
}

// closeDirect revokes the direct link's key and firewall rule.
func (c *Carry) closeDirect(ctx context.Context) {
	if c.dl != nil {
		c.dl.teardown(context.WithoutCancel(ctx))
		c.dl = nil
	}
}

// dockerShell is a docker command as a host's shell runs it.
func dockerShell(args ...string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = shellQuote(a)
	}
	return "docker " + strings.Join(q, " ")
}

// systemBind is a bind mount of the host's own, which stays the target's.
func systemBind(src string) bool {
	for _, p := range []string{"/lib/modules", "/dev", "/sys", "/proc", "/run", "/var/run/docker.sock", "/etc/localtime"} {
		if src == p || strings.HasPrefix(src, p+"/") {
			return true
		}
	}
	return false
}

// StartCarry stops the instance's containers on From and carries them, with
// their volumes and networks, to To, created but not started. On an error
// it has rolled back already.
//
// With a Journal, an interruption (ctx ended) does not roll back: the
// journal stays, and ResumeCarry continues the carry, or OpenCarry's
// Rollback undoes it. The error then satisfies Interrupted.
func StartCarry(ctx context.Context, o CarryOptions) (*Carry, error) {
	c := &Carry{o: o}
	c.init()
	return c.finish(ctx, c.carry(ctx))
}

// ResumeCarry continues the carry o.Journal records from its first
// unfinished unit: the images already loaded on To, the volumes already
// copied and the containers already made are not done again, and a unit
// cut off half way is done again from its start.
func ResumeCarry(ctx context.Context, o CarryOptions) (*Carry, error) {
	if o.Journal == "" {
		return nil, errors.New("no journal to resume the carry from")
	}
	c := &Carry{o: o, resumed: true}
	if err := c.load(); err != nil {
		return nil, err
	}
	c.progress("resume", "Resuming the move of %s: %d of %d containers made on the target, %s copied before",
		o.Instance, len(c.created), len(c.containers), humanBytes(c.bytes.Load()))
	return c.finish(ctx, c.carry(ctx))
}

// OpenCarry is the carry o.Journal records, to roll back or to finish
// (StartTarget, RemoveSource) without carrying anything.
func OpenCarry(o CarryOptions) (*Carry, error) {
	c := &Carry{o: o, resumed: true}
	if err := c.load(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Carry) finish(ctx context.Context, err error) (*Carry, error) {
	if err == nil {
		return c, c.save()
	}
	if c.o.Journal != "" && Interrupted(ctx, err) {
		_ = c.save()
		return nil, fmt.Errorf("the move was interrupted; resume it, or roll it back: %w", err)
	}
	c.Rollback(context.WithoutCancel(ctx))
	return nil, err
}

func (c *Carry) list(ctx context.Context) ([]string, error) {
	filters := []string{"label=io.cloudburrow.instance=" + c.o.Instance, "label=cloudburrow.instance=" + c.o.Instance}
	for _, cl := range c.o.Clusters {
		filters = append(filters, "label=io.x-k8s.kind.cluster="+cl)
	}
	seen := map[string]bool{}
	var ids []string
	for _, f := range filters {
		out, err := c.run(ctx, c.o.From, "ps", "-a", "-q", "--no-trunc", "--filter", f)
		if err != nil {
			return nil, err
		}
		for _, id := range strings.Fields(out) {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids, nil
}

func (c *Carry) carry(ctx context.Context) error {
	defer c.closeDirect(ctx)
	if !c.resumed {
		ids, err := c.list(ctx)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return fmt.Errorf("instance %s has no containers on this Docker to move", c.o.Instance)
		}
		out, err := c.run(ctx, c.o.From, append([]string{"inspect"}, ids...)...)
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(out), &c.containers); err != nil {
			return fmt.Errorf("read the containers' configuration: %w", err)
		}
		// Nodes first: the kind control plane's image is To's helper.
		sort.SliceStable(c.containers, func(i, j int) bool {
			return c.containers[i].Config.Labels["io.x-k8s.kind.role"] == "control-plane" && c.containers[j].Config.Labels["io.x-k8s.kind.role"] != "control-plane"
		})
		for _, ct := range c.containers {
			if _, err := c.run(ctx, c.o.To, "container", "inspect", strings.TrimPrefix(ct.Name, "/")); err == nil {
				return fmt.Errorf("the target already has a container named %s; it would be replaced, so nothing was moved", strings.TrimPrefix(ct.Name, "/"))
			}
		}
		// A container that keeps its address needs it free on the target.
		for _, ct := range c.containers {
			if ct.kindNode() {
				continue // a kind node takes another (create)
			}
			for _, n := range sortedKeys(ct.NetworkSettings.Networks) {
				if holder, ip := c.addressHolder(ctx, ct, n); holder != "" {
					return fmt.Errorf("the target's network %s gives %s to %s, the address %s keeps: stop or remove that container there, then move again; nothing was moved",
						n, ip, holder, strings.TrimPrefix(ct.Name, "/"))
				}
			}
		}
		for _, ct := range c.containers {
			if ct.State.Running {
				c.wasRunning = append(c.wasRunning, ct.ID)
			}
		}
		// From here the journal is the carry's: a resume trusts it.
		if err := c.save(); err != nil {
			return err
		}
	}

	if c.o.From.Helper == "" && len(c.containers) > 0 {
		// A remote source: the control plane's image is there, and has tar.
		c.o.From.Helper = c.containers[0].Config.Image
	}
	c.progress("stop", "Stopping %d containers of %s", len(c.containers), c.o.Instance)
	for _, id := range c.wasRunning {
		if c.resumed {
			// Stopped already, unless the interruption came first.
			if st, err := c.run(ctx, c.o.From, "inspect", "--format", "{{.State.Running}}", id); err == nil && st != "true" {
				continue
			}
		}
		c.quiesce(ctx, id)
		if _, err := c.run(ctx, c.o.From, "stop", "-t", "30", id); err != nil {
			return err
		}
	}

	if err := c.networks(ctx); err != nil {
		return err
	}
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	for _, ct := range c.containers {
		name := strings.TrimPrefix(ct.Name, "/")
		if ref := c.images[ct.ID]; ref != "" {
			if _, err := c.run(ctx, c.o.To, "image", "inspect", "--format", "{{.Id}}", ref); err == nil {
				c.progress("image", "%s's image is on the target already", name)
				continue
			}
		}
		ref := "cloudburrow.local/move-" + sanitize(c.o.Instance) + "-" + sanitize(name) + ":" + stamp
		c.progress("image", "Saving %s's filesystem", name)
		// The label is how stop, delete and the end of this move or the
		// next find the image again once nothing runs from it (#2259).
		if _, err := c.run(ctx, c.o.From, moveCommitArgs(c.o.Instance, ct.ID, ref)...); err != nil {
			return err
		}
		c.committed = append(c.committed, ref)
		if err := c.save(); err != nil {
			return err
		}
		c.progress("image", "Copying %s's image to the target", name)
		if err := c.transfer(ctx, name+"'s image", []string{"save", ref}, []string{"load", "-q"}, func(gz bool) ([]string, []string) {
			if gz && !c.savesCompressed(ctx, c.o.From) {
				return []string{dockerShell("save", ref), c.imageCompressor(ctx)}, []string{"gzip -dc", dockerShell("load", "-q")}
			}
			return []string{dockerShell("save", ref)}, []string{dockerShell("load", "-q")}
		}); err != nil {
			return err
		}
		id, err := c.run(ctx, c.o.To, "image", "inspect", "--format", "{{.Id}}", ref)
		if err != nil {
			return err
		}
		c.loadedImages = append(c.loadedImages, id)
		c.images[ct.ID] = ref
		if c.o.To.Helper == "" {
			c.o.To.Helper = ref
		}
		if err := c.save(); err != nil {
			return err
		}
	}
	if err := c.volumesAcross(ctx); err != nil {
		return err
	}
	for _, ct := range c.containers {
		if c.created[ct.ID] != "" {
			continue
		}
		if err := c.create(ctx, ct, c.images[ct.ID]); err != nil {
			return err
		}
		if err := c.save(); err != nil {
			return err
		}
	}
	c.progress("carried", "Carried %d containers and %d volumes (%s)", len(c.containers), len(c.volumes), humanBytes(c.bytes.Load()))
	return nil
}

// moveCommitArgs commits container id into the move's image ref, labelled
// for the instance (dockergc.MoveLabel).
func moveCommitArgs(instance, id, ref string) []string {
	return []string{"commit", "--pause=false", "--change", "LABEL " + dockergc.MoveLabel + "=" + strconv.Quote(instance), id, ref}
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// networks makes each network the containers join on To, with the same
// subnets, so each keeps its address.
func (c *Carry) networks(ctx context.Context) error {
	names := map[string]bool{}
	for _, ct := range c.containers {
		for n := range ct.NetworkSettings.Networks {
			if n != "bridge" && n != "host" && n != "none" {
				names[n] = true
			}
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		var src []networkInfo
		out, err := c.run(ctx, c.o.From, "network", "inspect", n)
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(out), &src); err != nil || len(src) != 1 {
			return fmt.Errorf("read network %s: %v", n, err)
		}
		want := src[0]
		if out, err := c.run(ctx, c.o.To, "network", "inspect", n); err == nil {
			var have []networkInfo
			if err := json.Unmarshal([]byte(out), &have); err != nil || len(have) != 1 {
				return fmt.Errorf("read the target's network %s: %v", n, err)
			}
			if subnets(have[0]) != subnets(want) {
				return fmt.Errorf("the target's network %s has subnets %s, not %s: the containers could not keep their addresses (a kind node's certificates name its address)",
					n, subnets(have[0]), subnets(want))
			}
			continue
		}
		args := []string{"network", "create", "--driver", want.Driver}
		if want.Internal {
			args = append(args, "--internal")
		}
		if want.EnableIPv6 {
			args = append(args, "--ipv6")
		}
		for _, cfg := range want.IPAM.Config {
			if cfg.Subnet != "" {
				args = append(args, "--subnet", cfg.Subnet)
			}
			if cfg.Gateway != "" {
				args = append(args, "--gateway", cfg.Gateway)
			}
		}
		for _, k := range sortedKeys(want.Labels) {
			args = append(args, "--label", k+"="+want.Labels[k])
		}
		for _, k := range sortedKeys(want.Options) {
			if strings.HasPrefix(k, "com.docker.network.") {
				args = append(args, "-o", k+"="+want.Options[k])
			}
		}
		c.progress("network", "Making network %s on the target (%s)", n, subnets(want))
		if _, err := c.run(ctx, c.o.To, append(args, n)...); err != nil {
			return err
		}
		c.madeNetworks = append(c.madeNetworks, n)
	}
	return nil
}

func subnets(n networkInfo) string {
	var s []string
	for _, cfg := range n.IPAM.Config {
		s = append(s, cfg.Subnet)
	}
	sort.Strings(s)
	return strings.Join(s, ",")
}

func sortedKeys[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for key := range m {
		k = append(k, key)
	}
	sort.Strings(k)
	return k
}

// volumesAcross carries every volume the containers mount, and every
// volume labelled for the instance.
func (c *Carry) volumesAcross(ctx context.Context) error {
	set := map[string]bool{}
	var vols []string
	add := func(v string) {
		if v != "" && !set[v] {
			set[v] = true
			vols = append(vols, v)
		}
	}
	for _, ct := range c.containers {
		for _, m := range ct.Mounts {
			if m.Type == "volume" {
				add(m.Name)
			}
		}
	}
	for _, key := range []string{"io.cloudburrow.instance", "cloudburrow.instance"} {
		out, err := c.run(ctx, c.o.From, "volume", "ls", "-q", "--filter", "label="+key+"="+c.o.Instance)
		if err != nil {
			return err
		}
		for _, v := range strings.Fields(out) {
			add(v)
		}
	}
	helper := c.o.From.Helper
	// The volumes go compressed when both helpers can (gzipTar): a move
	// between two VMs carries them through this machine twice over SSH,
	// about 21 MB/s, and a kind node's 4 GiB of containerd data shrinks to
	// a fraction (CI run 46314075305: 3m20s for one volume).
	var codec tarCodec
	if len(vols) > 0 && !allCopied(vols, c.copied) {
		from, to := c.helperTools(ctx, c.o.From, helper), c.helperTools(ctx, c.o.To, c.o.To.Helper)
		codec = tarCodec{gzip: from.gzip && to.gzip}
		codec.pigzRead, codec.pigzWrite = codec.gzip && from.pigz, codec.gzip && to.pigz
	}
	for _, v := range vols {
		if c.copied[v] {
			continue
		}
		if _, err := c.run(ctx, c.o.To, "volume", "inspect", v); err == nil {
			if !c.resumed || !contains(c.madeVolumes, v) {
				return fmt.Errorf("the target already has a volume named %s; it would be overwritten, so nothing was moved", v)
			}
			// Cut off half way: copied again from the start.
			if _, err := c.run(ctx, c.o.To, "volume", "rm", "-f", v); err != nil {
				return err
			}
			c.madeVolumes = remove(c.madeVolumes, v)
		}
		var info []struct {
			Labels map[string]string `json:"Labels"`
			Driver string            `json:"Driver"`
		}
		out, err := c.run(ctx, c.o.From, "volume", "inspect", v)
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(out), &info); err != nil || len(info) != 1 {
			return fmt.Errorf("read volume %s: %v", v, err)
		}
		args := []string{"volume", "create"}
		for _, k := range sortedKeys(info[0].Labels) {
			args = append(args, "--label", k+"="+info[0].Labels[k])
		}
		if _, err := c.run(ctx, c.o.To, append(args, v)...); err != nil {
			return err
		}
		c.madeVolumes = append(c.madeVolumes, v)
		if !contains(c.volumes, v) {
			c.volumes = append(c.volumes, v)
		}
		if err := c.save(); err != nil {
			return err
		}
		c.progress("volume", "Copying volume %s", short(v))
		read, write := volumeTarArgs(codec)
		readArgs := append(helperRun("--network", "none", "-v", v+":/v:ro", "--entrypoint", "tar", helper), read...)
		writeArgs := append(helperRun("-i", "--network", "none", "-v", v+":/v", "--entrypoint", "tar", c.o.To.Helper), write...)
		if err := c.transfer(ctx, "volume "+short(v), readArgs, writeArgs, func(bool) ([]string, []string) {
			return []string{dockerShell(readArgs...)}, []string{dockerShell(writeArgs...)}
		}); err != nil {
			return err
		}
		c.copied[v] = true
		if err := c.save(); err != nil {
			return err
		}
	}
	return nil
}

// gzipProbe makes an empty archive with gzip -1 and reads it back: the
// helper's tar is GNU tar, which runs gzip itself and fails when gzip
// does, so a compressed copy fails as a plain one does when a byte is
// lost (gzip -d checks the stream's CRC-32 and length).
const gzipProbe = `tar -C / -cf - --use-compress-program='gzip -1' -T /dev/null | tar -tzf - && tar --version | grep -q 'GNU tar'`

// pigzProbe checks the helper's pigz, gzip's parallel implementation (a
// kind node image has it): what it writes gzip reads, what gzip writes it
// reads, and GNU tar runs it both ways. pigz -d checks the CRC-32 and the
// length as gzip -d does, so a cut stream fails the copy all the same.
const pigzProbe = `printf 'cloudburrow\n' | pigz -1 | gzip -dc | grep -qx cloudburrow && ` +
	`printf 'cloudburrow\n' | gzip -1 | pigz -dc | grep -qx cloudburrow && ` +
	`tar -C / -cf - --use-compress-program='pigz -1' -T /dev/null | tar --use-compress-program=pigz -tf -`

// helperTools is what a helper image has for a compressed copy.
type helperTools struct {
	gzip bool // GNU tar and gzip (gzipProbe)
	pigz bool // and pigz (pigzProbe)
}

// helperRun is `docker run --rm` for a helper container, with args after
// it. A helper runs the carried node's image, and the image `docker
// commit` makes of a kind node keeps the node's labels: a helper would
// carry io.x-k8s.kind.cluster and io.x-k8s.kind.role, and while it ran,
// kind (`kind get nodes`), this carry's own listing of the instance's
// nodes (by that label) and anything else that finds a cluster's nodes by
// them would take a tar container for one of the cluster's nodes (#2641:
// the CI egress block's watch did). Both are set empty on a helper.
//
// A helper logs nothing (--log-driver none): what it writes to its stdout
// is a volume's tar stream or an image, which `docker run` hands on
// attached, and which Docker's default json-file driver would also encode
// as JSON, line by line, into a log file on that host as it went. That
// copy was the move's bottleneck (#2858): a helper's tar read a volume at
// 94 MiB/s logged and 305 MiB/s not, on an M-series Mac, and a CI runner's
// four vCPUs, shared with both Dockers, ssh and pigz, copied at 14 MiB/s.
// The attached stream is the same either way.
func helperRun(args ...string) []string {
	return append([]string{"run", "--rm", "--log-driver", "none", "--label", "io.x-k8s.kind.cluster=", "--label", "io.x-k8s.kind.role="}, args...)
}

// helperTools probes helper on side once, in one container, and keeps the
// answer for the carry.
func (c *Carry) helperTools(ctx context.Context, side DockerEndpoint, helper string) helperTools {
	if helper == "" {
		return helperTools{}
	}
	key := side.Host + "\x00" + helper
	c.mu.Lock()
	t, ok := c.tools[key]
	c.mu.Unlock()
	if ok {
		return t
	}
	out, err := c.run(ctx, side, helperRun("--network", "none", "--entrypoint", "sh", helper, "-c",
		gzipProbe+" && echo cloudburrow-gzip && { ( "+pigzProbe+" ) >/dev/null 2>&1 && echo cloudburrow-pigz || true; }")...)
	if err == nil {
		t.gzip = strings.Contains(out, "cloudburrow-gzip")
		t.pigz = t.gzip && strings.Contains(out, "cloudburrow-pigz")
	}
	if ctx.Err() == nil {
		c.mu.Lock()
		if c.tools == nil {
			c.tools = map[string]helperTools{}
		}
		c.tools[key] = t
		c.mu.Unlock()
	}
	return t
}

// tarCodec is how a volume's tar stream is compressed: not at all, with
// gzip -1, or with pigz on the side whose helper has it. pigz writes and
// reads gzip's format, so each side picks its own.
type tarCodec struct {
	gzip                bool
	pigzRead, pigzWrite bool
}

// volumeTarArgs are the arguments of the helpers' tar that read a volume
// on the source and write it on the target, compressed with gzip -1 when
// codec.gzip (pigz -1, which compresses on every CPU, when the source's
// helper has it; pigz -d on the target when its helper has it).
func volumeTarArgs(codec tarCodec) (read, write []string) {
	if !codec.gzip {
		return []string{"-C", "/v", "-cf", "-", "."}, []string{"-C", "/v", "-xpf", "-"}
	}
	compress := "gzip -1"
	if codec.pigzRead {
		compress = "pigz -1"
	}
	read = []string{"-C", "/v", "--use-compress-program", compress, "-cf", "-", "."}
	write = []string{"-C", "/v", "-xpzf", "-"}
	if codec.pigzWrite {
		// GNU tar runs the program with -d to extract.
		write = []string{"-C", "/v", "--use-compress-program", "pigz", "-xpf", "-"}
	}
	return read, write
}

// savesCompressed reports whether side's Docker keeps images in
// containerd's image store, whose `docker save` writes each layer as it is
// stored: compressed, as it was pulled or committed. Docker 29, which a VM
// `cloudburrow cloud create` makes runs, uses that store by default. Its
// save gains nothing from gzip (a kind node image: 351.7 MB saved, 349.9 MB
// gzipped), so a direct copy sends it as it is rather than spend the two
// hosts' CPUs compressing it again (#2858). The classic store's save writes
// each layer uncompressed, and is compressed as before.
func (c *Carry) savesCompressed(ctx context.Context, side DockerEndpoint) bool {
	c.mu.Lock()
	v, ok := c.compressedSave[side.Host]
	c.mu.Unlock()
	if ok {
		return v
	}
	out, err := c.run(ctx, side, "info", "--format", "{{json .DriverStatus}}")
	v = err == nil && strings.Contains(out, "io.containerd.snapshotter")
	if err == nil {
		c.mu.Lock()
		if c.compressedSave == nil {
			c.compressedSave = map[string]bool{}
		}
		c.compressedSave[side.Host] = v
		c.mu.Unlock()
	}
	return v
}

// imageCompressor is the source host's command that compresses a direct
// copy's docker save: pigz -1 in the source's helper container when it has
// pigz (a kind node image does), so every CPU of the VM compresses, and
// the host's gzip -1 otherwise. The target's gzip -dc reads either.
func (c *Carry) imageCompressor(ctx context.Context) string {
	if h := c.o.From.Helper; h != "" && c.helperTools(ctx, c.o.From, h).pigz {
		return dockerShell(helperRun("-i", "--network", "none", "--entrypoint", "pigz", h, "-1")...)
	}
	return "gzip -1"
}

// quiesce stops a running kind node's pods before the node itself stops:
// systemd in the node otherwise waits up to 90 s for each pod's scope (the
// Knative activator, kube-apiserver and the Pub/Sub emulator outlast a
// SIGTERM), so `docker stop -t 30` always ran its 30 s and killed the
// node. Here the kubelet stops, so nothing is restarted, then every
// container is stopped at once with the 10 s `cloudburrow stop` gives a
// node, killed after that, and their pods' sandboxes; the node then stops
// in well under a second. A node without crictl, or any failure, leaves the
// stop to docker stop as before.
func (c *Carry) quiesce(ctx context.Context, id string) {
	var node, own bool
	for _, ct := range c.containers {
		if ct.ID == id {
			node = ct.kindNode()
			own = node && len(c.o.Clusters) > 0 && ct.Config.Labels["io.x-k8s.kind.cluster"] == c.o.Clusters[0]
		}
	}
	if !node {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	_, _ = c.run(qctx, c.o.From, "exec", id, "sh", "-c", quiesceScript)
	if own {
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		c.discardLayers(dctx, id)
	}
}

// discardLayers drops, from a node of the instance's own cluster (the
// first of CarryOptions.Clusters) whose pods quiesce has stopped, the
// compressed copy of each image layer that containerd has unpacked
// already, so the move does not carry it in the node's /var (#3222). The
// node runs its images from their unpacked snapshots and never reads
// those copies again: kind's containerd drops them after every pull
// itself (discard_unpacked_layers), and the copies left were those of
// the images up imports from the offline cache (ctr import keeps them)
// and the kind node image's own. A default instance's node held 978 MiB
// of them beside 2.5 GiB of snapshots, 48% of the volume's compressed
// stream (1.71 GB, 0.89 GB without them), and each move carried them
// incompressible at 13 MB/s on a loaded CI runner (main run 50360006132).
// containerd's own `ctr content prune references` drops the manifests'
// references to the layers, and its garbage collection the layers, so its
// metadata stays whole; nothing is dropped when an image is not unpacked,
// as its layers are all it has. A Kubernetes Engine node pool's cluster
// is left as it is: an upgrade exports the images loaded into its nodes
// (internal/cluster's gkeupgrade.go), which needs their layers.
func (c *Carry) discardLayers(ctx context.Context, id string) {
	out, err := c.run(ctx, c.o.From, "exec", id, "sh", "-c", discardLayersScript)
	if err != nil {
		return
	}
	f := strings.Fields(out)
	if len(f) == 3 && f[0] == "discarded" {
		before, _ := strconv.ParseInt(f[1], 10, 64)
		after, _ := strconv.ParseInt(f[2], 10, 64)
		if before > after {
			c.progress("stop", "Left out %s of image layers the node has unpacked already; it runs its images from the unpacked copies", humanBytes((before-after)<<10))
		}
	}
}

// discardLayersScript is discardLayers', run in the node: it prints
// "discarded <KiB before> <KiB after>" of the content store, or why it
// discarded nothing. ctr's images check ends each image's line with
// whether it is unpacked.
const discardLayersScript = `command -v ctr >/dev/null 2>&1 || { echo kept: no ctr; exit 0; }
d=/var/lib/containerd/io.containerd.content.v1.content
images=$(ctr -n k8s.io images check 2>/dev/null) || { echo kept: images check failed; exit 0; }
if printf '%s\n' "$images" | awk 'NR > 1 && NF > 0 && $NF != "true" { packed = 1 } END { exit !packed }'; then
  echo kept: an image is not unpacked; exit 0
fi
before=$(du -sk "$d" | cut -f1)
ctr -n k8s.io content prune references >/dev/null 2>&1 || { echo kept: prune failed; exit 0; }
echo discarded "$before" "$(du -sk "$d" | cut -f1)"`

// quiesceScript is quiesce's, run in the node.
const quiesceScript = `command -v crictl >/dev/null 2>&1 || exit 0
systemctl stop kubelet >/dev/null 2>&1 || true
for i in $(crictl ps -q 2>/dev/null); do crictl stop --timeout 10 "$i" >/dev/null 2>&1 & done
wait
for p in $(crictl pods -q 2>/dev/null); do crictl stopp "$p" >/dev/null 2>&1 & done
wait
sync`

func allCopied(vols []string, copied map[string]bool) bool {
	for _, v := range vols {
		if !copied[v] {
			return false
		}
	}
	return true
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func remove(list []string, s string) []string {
	out := list[:0]
	for _, x := range list {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}

func short(v string) string {
	if len(v) == 64 {
		return v[:12]
	}
	return v
}

// create makes the container again on To from its own configuration.
// dockerDesktopLabel reports a label Docker Desktop adds to a container it
// makes (desktop.docker.io/ports/6443/tcp: the address a port is published
// on; hidden from the container's inspect, kept in a committed image).
func dockerDesktopLabel(k string) bool {
	return strings.HasPrefix(k, "desktop.docker.io/")
}

// desktopPortLabels is, for each desktop.docker.io/ports/<port> label in
// labels, the address the container's own binding of that port publishes
// it on (127.0.0.1:52220), or "" (kind then reads the bindings) for a port
// it does not publish. A Mac's value carried to a Linux VM (Docker Desktop
// lists a binding twice: "127.0.0.1:52220,127.0.0.1:52220") would be a
// wrong API server address, and an empty one carried back to Docker
// Desktop, which keeps a value given at create, too.
func desktopPortLabels(bindings map[string][]portBinding, labels map[string]string) map[string]string {
	const prefix = "desktop.docker.io/ports/"
	out := map[string]string{}
	for k := range labels {
		port, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		out[k] = ""
		for _, b := range bindings[port] {
			if b.HostPort == "" {
				continue
			}
			ip := b.HostIP
			if ip == "" || ip == "0.0.0.0" {
				ip = "127.0.0.1"
			}
			out[k] = net.JoinHostPort(ip, b.HostPort)
			break
		}
	}
	return out
}

// publishSpecs is a container's port bindings as --publish values, each
// once: Docker Desktop records a binding given once twice in
// HostConfig.PortBindings, and a Linux dockerd refuses the second (its own
// first holds the address), so a node carried from a Mac to a Linux VM
// would not start.
func publishSpecs(bindings map[string][]portBinding) []string {
	ports := make([]string, 0, len(bindings))
	for p := range bindings {
		ports = append(ports, p)
	}
	sort.Strings(ports)
	var specs []string
	seen := map[string]bool{}
	for _, p := range ports {
		for _, b := range bindings[p] {
			spec := p
			if b.HostPort != "" || b.HostIP != "" {
				spec = b.HostPort + ":" + p
				if ip := b.HostIP; strings.Contains(ip, ":") {
					spec = "[" + ip + "]:" + spec // an IPv6 address, as --publish takes it
				} else if ip != "" {
					spec = ip + ":" + spec
				}
			}
			if !seen[spec] {
				seen[spec] = true
				specs = append(specs, spec)
			}
		}
	}
	return specs
}

func (c *Carry) create(ctx context.Context, ct containerInfo, image string) error {
	name := strings.TrimPrefix(ct.Name, "/")
	args := []string{"create", "--name", name}
	if ct.Config.Hostname != "" && ct.Config.Hostname != ct.ID[:12] {
		args = append(args, "--hostname", ct.Config.Hostname)
	}
	// Docker Desktop hides its own labels from a container's inspect, but
	// `docker commit` writes them into the image, which the new container
	// inherits. kind trusts desktop.docker.io/ports/<port> over the
	// bindings, and Docker Desktop keeps a value given at create: each is
	// set from the container's own bindings, right on either Docker.
	desktop := map[string]string{}
	if out, err := c.run(ctx, c.o.To, "image", "inspect", "--format", "{{json .Config.Labels}}", image); err == nil {
		var labels map[string]string
		if json.Unmarshal([]byte(strings.TrimSpace(out)), &labels) == nil {
			for k, v := range labels {
				if dockerDesktopLabel(k) {
					desktop[k] = v
				}
			}
		}
	}
	for k, v := range ct.Config.Labels {
		if dockerDesktopLabel(k) {
			desktop[k] = v
		}
	}
	for k, v := range desktopPortLabels(ct.HostConfig.PortBindings, desktop) {
		desktop[k] = v
	}
	for _, k := range sortedKeys(desktop) {
		args = append(args, "--label", k+"="+desktop[k])
	}
	for _, k := range sortedKeys(ct.Config.Labels) {
		if _, ok := desktop[k]; !ok {
			args = append(args, "--label", k+"="+ct.Config.Labels[k])
		}
	}
	if ct.Config.User != "" {
		args = append(args, "--user", ct.Config.User)
	}
	if ct.Config.Tty {
		args = append(args, "--tty")
	}
	if ct.Config.OpenStdin {
		args = append(args, "--interactive")
	}
	if ct.Config.WorkingDir != "" {
		args = append(args, "--workdir", ct.Config.WorkingDir)
	}
	if ct.Config.StopSignal != "" {
		args = append(args, "--stop-signal", ct.Config.StopSignal)
	}
	hc := ct.HostConfig
	if hc.Privileged {
		args = append(args, "--privileged")
	}
	for _, o := range hc.SecurityOpt {
		args = append(args, "--security-opt", o)
	}
	for _, k := range sortedKeys(hc.Tmpfs) {
		spec := k
		if hc.Tmpfs[k] != "" {
			spec += ":" + hc.Tmpfs[k]
		}
		args = append(args, "--tmpfs", spec)
	}
	for _, spec := range publishSpecs(hc.PortBindings) {
		args = append(args, "--publish", spec)
	}
	if r := hc.RestartPolicy; r.Name != "" && r.Name != "no" {
		pol := r.Name
		if r.Name == "on-failure" && r.MaximumRetryCount > 0 {
			pol += ":" + strconv.Itoa(r.MaximumRetryCount)
		}
		args = append(args, "--restart", pol)
	}
	if hc.CgroupnsMode != "" {
		args = append(args, "--cgroupns", hc.CgroupnsMode)
	}
	if hc.Init != nil && *hc.Init {
		args = append(args, "--init")
	}
	if hc.ShmSize > 0 && hc.ShmSize != 64<<20 {
		args = append(args, "--shm-size", strconv.FormatInt(hc.ShmSize, 10))
	}
	for _, cp := range hc.CapAdd {
		args = append(args, "--cap-add", cp)
	}
	for _, h := range hc.ExtraHosts {
		args = append(args, "--add-host", h)
	}
	if hc.ReadonlyRoot {
		args = append(args, "--read-only")
	}
	for _, m := range ct.Mounts {
		switch m.Type {
		case "volume":
			spec := "type=volume,src=" + m.Name + ",dst=" + m.Destination
			if !m.RW {
				spec += ",readonly"
			}
			args = append(args, "--mount", spec)
		case "bind":
			if systemBind(m.Source) {
				// -v, as kind gives it: a path the host lacks is made
				// (/lib/modules on a host without modules), where --mount
				// would refuse.
				spec := m.Source + ":" + m.Destination
				if !m.RW {
					spec += ":ro"
				}
				args = append(args, "-v", spec)
				continue
			}
			v, err := c.bindVolume(ctx, m.Source)
			if err != nil {
				return err
			}
			spec := "type=volume,src=" + v + ",dst=" + m.Destination
			if !m.RW {
				spec += ",readonly"
			}
			args = append(args, "--mount", spec)
		}
	}
	// A kind node going to a host whose Docker runs the NVIDIA runtime by
	// default gets the GPU devices mount it would have had if it had been
	// made there (#2209 round 8): `up` on the target then sets its GPUs up.
	// A node leaving such a host keeps its mount, which nothing reads
	// without the runtime.
	if ct.kindNode() && !ct.mounts(cluster.GPUDevicesMount) && c.targetGPUs(ctx) {
		c.progress("container", "%s gets the target's GPUs", name)
		args = append(args, "-v", "/dev/null:"+cluster.GPUDevicesMount)
	}
	// The first network at create, the rest connected after, each with its
	// address.
	nets := make([]string, 0, len(ct.NetworkSettings.Networks))
	for n := range ct.NetworkSettings.Networks {
		nets = append(nets, n)
	}
	sort.Strings(nets)
	if mode := hc.NetworkMode; mode != "" && mode != "default" && !ct.hasNetwork(mode) {
		args = append(args, "--network", mode)
		nets = nil
	}
	netArgs := func(n string) []string {
		var a []string
		ip4, ip6 := ct.addresses(n)
		if holder, ip := c.addressHolder(ctx, ct, n); holder != "" {
			// Another container came to hold the address while the
			// instance was away (another kind cluster made on that Docker
			// is given the lowest free one, #2259). A kind node starts with
			// a new one: its entrypoint finds the change and renews its
			// certificates and configuration for it. (Any other container
			// was refused before the carry began.)
			c.progress("container", "%s's address %s on %s is %s's on the target now: %s gets a new one, and kind renews its certificates for it as it starts",
				name, ip, n, holder, name)
			ip4, ip6 = "", ""
		}
		if n != "bridge" {
			if ip4 != "" {
				a = append(a, "--ip", ip4)
			}
			if ip6 != "" {
				a = append(a, "--ip6", ip6)
			}
			for _, al := range ct.NetworkSettings.Networks[n].Aliases {
				if al != name && al != ct.ID[:12] {
					a = append(a, "--alias", al)
				}
			}
		}
		return a
	}
	if len(nets) > 0 {
		args = append(args, "--network", nets[0])
		args = append(args, netArgs(nets[0])...)
	}
	for _, e := range ct.Config.Env {
		args = append(args, "-e", e)
	}
	args = append(args, image)
	if c.resumed {
		// A container made just before the interruption, not yet recorded:
		// the name was free when the carry began, so it is the carry's.
		if id, err := c.run(ctx, c.o.To, "container", "inspect", "--format", "{{.Id}}", name); err == nil {
			if _, err := c.run(ctx, c.o.To, "rm", "-f", "-v", id); err != nil {
				return err
			}
		}
	}
	id, err := c.run(ctx, c.o.To, args...)
	if err != nil {
		return fmt.Errorf("create %s on the target: %w", name, err)
	}
	c.madeContainers = append(c.madeContainers, id)
	c.created[ct.ID] = id
	for _, n := range nets[min(1, len(nets)):] {
		a := append([]string{"network", "connect"}, netArgs(n)...)
		if _, err := c.run(ctx, c.o.To, append(a, n, id)...); err != nil {
			return fmt.Errorf("connect %s to %s on the target: %w", name, n, err)
		}
	}
	c.progress("container", "Made %s on the target", name)
	return nil
}

// addresses is the container's IPv4 and IPv6 address on network n, its
// configured ones first.
func (ct containerInfo) addresses(n string) (ip4, ip6 string) {
	e := ct.NetworkSettings.Networks[n]
	ip4, ip6 = e.IPAddress, e.GlobalIPv6Address
	if e.IPAMConfig != nil {
		if e.IPAMConfig.IPv4Address != "" {
			ip4 = e.IPAMConfig.IPv4Address
		}
		if e.IPAMConfig.IPv6Address != "" {
			ip6 = e.IPAMConfig.IPv6Address
		}
	}
	return ip4, ip6
}

// kindNode reports whether the container is a kind cluster's node.
// mounts says ct has a mount at dst.
func (ct containerInfo) mounts(dst string) bool {
	for _, m := range ct.Mounts {
		if m.Destination == dst {
			return true
		}
	}
	return false
}

// targetGPUs says the target's Docker runs the NVIDIA runtime by default,
// which gives a node with the GPU devices mount the host's GPUs.
func (c *Carry) targetGPUs(ctx context.Context) bool {
	out, err := c.run(ctx, c.o.To, "info", "--format", "{{.DefaultRuntime}}")
	return err == nil && strings.TrimSpace(out) == "nvidia"
}

func (ct containerInfo) kindNode() bool {
	return ct.Config.Labels["io.x-k8s.kind.cluster"] != ""
}

// addressHolder is the container on the target's network n, other than
// the ones this carry made, that runs with an address ct keeps there, and
// that address; "" when the network is not there or the address is free.
func (c *Carry) addressHolder(ctx context.Context, ct containerInfo, n string) (holder, ip string) {
	if n == "bridge" || n == "host" || n == "none" {
		return "", ""
	}
	ip4, ip6 := ct.addresses(n)
	if ip4 == "" && ip6 == "" {
		return "", ""
	}
	out, err := c.run(ctx, c.o.To, "network", "inspect", n)
	if err != nil {
		return "", ""
	}
	var have []networkInfo
	if json.Unmarshal([]byte(out), &have) != nil || len(have) != 1 {
		return "", ""
	}
	for id, e := range have[0].Containers {
		if contains(c.madeContainers, id) {
			continue
		}
		a4, _, _ := strings.Cut(e.IPv4Address, "/")
		a6, _, _ := strings.Cut(e.IPv6Address, "/")
		switch {
		case ip4 != "" && a4 == ip4:
			return strings.TrimPrefix(e.Name, "/"), ip4
		case ip6 != "" && a6 == ip6:
			return strings.TrimPrefix(e.Name, "/"), ip6
		}
	}
	return "", ""
}

func (ct containerInfo) hasNetwork(n string) bool {
	_, ok := ct.NetworkSettings.Networks[n]
	return ok
}

// bindVolume carries a path of the source machine into a volume on To.
func (c *Carry) bindVolume(ctx context.Context, src string) (string, error) {
	sum := sha256.Sum256([]byte(c.o.Instance + "\x00" + src))
	v := "cb-mount-" + sanitize(c.o.Instance) + "-moved-" + hex.EncodeToString(sum[:8])
	if _, err := c.run(ctx, c.o.To, "volume", "inspect", v); err == nil {
		if !contains(c.madeVolumes, v) || c.copied[v] {
			return v, nil
		}
		// Cut off half way: copied again.
		if _, err := c.run(ctx, c.o.To, "volume", "rm", "-f", v); err != nil {
			return "", err
		}
		c.madeVolumes = remove(c.madeVolumes, v)
	}
	if _, err := c.run(ctx, c.o.To, "volume", "create", "--label", "io.cloudburrow.instance="+c.o.Instance, v); err != nil {
		return "", err
	}
	c.madeVolumes = append(c.madeVolumes, v)
	if err := c.save(); err != nil {
		return "", err
	}
	if c.o.From.Host != "" {
		// The source is a remote host: the path is that host's, read there
		// through a helper container.
		c.progress("volume", "Copying %s of the source host into volume %s", src, v)
		readArgs := helperRun("--network", "none", "-v", src+":/v:ro", "--entrypoint", "tar", c.o.From.Helper, "-C", "/v", "-cf", "-", ".")
		writeArgs := helperRun("-i", "--network", "none", "-v", v+":/v", "--entrypoint", "tar", c.o.To.Helper, "-C", "/v", "-xpf", "-")
		if err := c.transfer(ctx, src, readArgs, writeArgs, func(gz bool) ([]string, []string) {
			if gz {
				return []string{dockerShell(readArgs...), "gzip -1"}, []string{"gzip -dc", dockerShell(writeArgs...)}
			}
			return []string{dockerShell(readArgs...)}, []string{dockerShell(writeArgs...)}
		}); err != nil {
			return "", err
		}
		c.copied[v] = true
		return v, c.save()
	}
	c.progress("volume", "Copying %s of this machine into volume %s", src, v)
	cmd := c.cmd(ctx, c.o.To, helperRun("-i", "--network", "none", "-v", v+":/v", "--entrypoint", "tar", c.o.To.Helper, "-C", "/v", "-xpf", "-")...)
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	// procpipe.Feed: a helper that ends before the tar does (the move
	// cancelled, or the helper failing) fails the tar's write instead of
	// leaving it blocked on a pipe nothing reads (#3092).
	werr, err := procpipe.Feed(cmd, func(w io.Writer) error {
		return tarPath(&countingWriter{w: w, n: &c.bytes}, localBindPath(src))
	})
	if err != nil {
		if werr != nil && !errors.Is(werr, procpipe.ErrEnded) {
			return "", fmt.Errorf("copy %s: %w", src, werr)
		}
		return "", fmt.Errorf("copy %s: %v: %s", src, err, strings.TrimSpace(errOut.String()))
	}
	if werr != nil {
		return "", werr
	}
	c.copied[v] = true
	return v, c.save()
}

// localBindPath is a bind mount's source as this machine's path. Docker
// Desktop on macOS reports a shared path of the Mac under /host_mnt (its
// VM's view: /host_mnt/private/var/... for /private/var/...), which does
// not exist here; Linux's Docker reports the path itself.
func localBindPath(src string) string {
	if _, err := os.Lstat(src); err != nil && strings.HasPrefix(src, "/host_mnt/") {
		if p := strings.TrimPrefix(src, "/host_mnt"); p != "" {
			if _, err := os.Lstat(p); err == nil {
				return p
			}
		}
	}
	return src
}

// tarPath writes a directory's tree, or a file, as a tar.
func tarPath(w io.Writer, root string) error {
	tw := tar.NewWriter(w)
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	base := root
	if !info.IsDir() {
		base = filepath.Dir(root)
	}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(base, p)
		if rel == "." {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if fi.Mode()&fs.ModeSymlink != 0 {
			link, _ = os.Readlink(p)
		}
		h, err := tar.FileInfoHeader(fi, link)
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		if fi.IsDir() {
			h.Name += "/"
		}
		h.Uid, h.Gid, h.Uname, h.Gname = 0, 0, "", ""
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			f.Close()
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// StartTarget starts the carried containers on To that ran on From.
func (c *Carry) StartTarget(ctx context.Context) error {
	running := map[string]bool{}
	for _, id := range c.wasRunning {
		running[id] = true
	}
	for _, ct := range c.containers {
		id := c.created[ct.ID]
		if !running[ct.ID] || id == "" {
			continue
		}
		if _, err := c.run(ctx, c.o.To, "start", id); err != nil {
			return err
		}
	}
	return nil
}

// Rollback removes everything the carry made on To, and starts again the
// containers it stopped on From.
func (c *Carry) Rollback(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.progress("rollback", "Rolling back: removing what was made on the target")
	for _, id := range c.madeContainers {
		_, _ = c.run(ctx, c.o.To, "rm", "-f", "-v", id)
	}
	for _, v := range c.madeVolumes {
		_, _ = c.run(ctx, c.o.To, "volume", "rm", "-f", v)
	}
	for _, id := range c.loadedImages {
		_, _ = c.run(ctx, c.o.To, "rmi", "-f", id)
	}
	for _, n := range c.madeNetworks {
		_, _ = c.run(ctx, c.o.To, "network", "rm", n)
	}
	for _, ref := range c.committed {
		_, _ = c.run(ctx, c.o.From, "rmi", ref)
	}
	c.madeContainers, c.madeVolumes, c.loadedImages, c.madeNetworks, c.committed = nil, nil, nil, nil, nil
	c.images, c.copied, c.created = map[string]string{}, map[string]bool{}, map[string]string{}
	for _, id := range c.wasRunning {
		_, _ = c.run(ctx, c.o.From, "start", id)
	}
	c.cleanMoveImages(ctx, c.o.To)
	c.cleanMoveImages(ctx, c.o.From)
	cleanupMoveCredentials(ctx, c.o.Instance, c.o.Direct)
	c.RemoveJournal()
	c.progress("rollback", "Rolled back: the instance's containers are on the source again")
}

// endpointRunner is dockergc's Runner on one end of the carry.
type endpointRunner struct {
	c    *Carry
	side DockerEndpoint
}

func (r endpointRunner) Run(ctx context.Context, _ string, args ...string) (string, error) {
	return r.c.run(ctx, r.side, args...)
}

// cleanMoveImages removes, on side, every image a move committed for the
// instance that no container there runs from: what this move or an
// earlier one left (a move back to this machine left a 1.3 GB
// cloudburrow.local/move-* image per move, #2259). The image the
// instance's own containers run from stays until they go: the next move
// away or `cloudburrow delete` removes it.
func (c *Carry) cleanMoveImages(ctx context.Context, side DockerEndpoint) {
	res, err := dockergc.CleanMoveImages(ctx, endpointRunner{c, side}, c.o.Instance)
	if err != nil {
		c.progress("cleanup", "The move's images could not be listed: %v", err)
		return
	}
	for _, e := range res.Errors {
		c.progress("cleanup", "A move image was not removed: %v", e)
	}
}

// RemoveSource removes the carried containers and volumes from From, and
// the images the carry committed there, once the instance runs on To. The
// networks stay (kind's is shared by every cluster on that Docker).
func (c *Carry) RemoveSource(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	for _, ct := range c.containers {
		if _, err := c.run(ctx, c.o.From, "rm", "-f", "-v", ct.ID); err != nil {
			errs = append(errs, err)
		}
	}
	for _, v := range c.volumes {
		if _, err := c.run(ctx, c.o.From, "volume", "rm", "-f", v); err != nil {
			errs = append(errs, err)
		}
	}
	for _, ref := range c.committed {
		_, _ = c.run(ctx, c.o.From, "rmi", ref)
	}
	c.committed = nil
	// A source that an earlier move made runs from that move's images; they
	// go with it.
	for _, ct := range c.containers {
		if strings.HasPrefix(ct.Config.Image, "cloudburrow.local/move-") {
			_, _ = c.run(ctx, c.o.From, "rmi", ct.Config.Image)
		}
	}
	// And whatever else a move left on either end that nothing runs from.
	c.cleanMoveImages(ctx, c.o.From)
	c.cleanMoveImages(ctx, c.o.To)
	cleanupMoveCredentials(ctx, c.o.Instance, c.o.Direct)
	if len(errs) == 0 {
		c.RemoveJournal()
	}
	return errors.Join(errs...)
}

// Containers is the names of the carried containers.
func (c *Carry) Containers() []string {
	var n []string
	for _, ct := range c.containers {
		n = append(n, strings.TrimPrefix(ct.Name, "/"))
	}
	return n
}

// PublishedPorts is the TCP ports of the target's host that the carried
// containers publish on a loopback or wildcard address (kind's API server,
// the ingress), each once: what must be free there before they start.
func (c *Carry) PublishedPorts() []int {
	seen := map[int]bool{}
	for _, ct := range c.containers {
		for spec, bs := range ct.HostConfig.PortBindings {
			if strings.HasSuffix(spec, "/udp") || strings.HasSuffix(spec, "/sctp") {
				continue
			}
			for _, b := range bs {
				if b.HostIP != "" && b.HostIP != "127.0.0.1" && b.HostIP != "0.0.0.0" {
					continue
				}
				if p, err := strconv.Atoi(b.HostPort); err == nil && p > 0 {
					seen[p] = true
				}
			}
		}
	}
	out := make([]int, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}
