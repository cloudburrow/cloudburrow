package remotecompute

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A direct copy between two remote hosts (#2297). A move from one VM to
// another (an AWS VM to an Azure VM) carries the images and the volumes
// host to host, not through this machine: the relay (Carry.pipe) reads each
// stream into this process over one SSH connection and writes it out over
// the other, so every byte crossed the user's own internet link twice, at
// about 21 MB/s on the stand-ins. This machine only orchestrates, over the
// connections it already has to each host.
//
// The credential is the move's own, and gone when the move is:
//
//   - the dialing host (the source; the target when the source admits
//     nothing inbound) makes an ed25519 key in a directory of its own,
//     owner-only, with ssh-keygen. The private half never leaves that host
//     and never comes to this machine;
//   - the dialed host authorizes its public half for the move alone:
//     `restrict` (no forwarding, no pty, no agent), an expiry-time a few
//     hours on, and a forced command. The forced command runs the move's
//     one pending copy, which this machine writes just before each unit
//     with a fresh one-time token; anything else the key asks for is
//     refused, and a token works once;
//   - the dialer pins the dialed host's host keys, which this machine reads
//     over its own verified connection, and accepts no other;
//   - the VM's firewall, when the provisioner manages it, admits the
//     dialer's address for the move (DirectOptions.Admit);
//   - at the end, whatever the outcome, the key's line is removed from
//     authorized_keys, both hosts' move directories go, and the firewall's
//     move rule is revoked. A carry that was killed before that leaves a
//     key that expires by itself, and the next carry (resume, roll back,
//     cleanup) of the instance removes it.
//
// Nothing else is read or used: no cloud credential, no file of the user's,
// no key of the user's.
//
// The streams are the relay's (docker save, the helper's tar), compressed
// with gzip -1 as the relay compresses volumes, and checked as it checks
// them: every command's exit status in each pipeline on both hosts, gzip's
// CRC on the way in, and the image's ID on the target after the load.
//
// When the hosts cannot reach each other (no route between the clouds, a
// firewall, a host without ssh), the carry falls back to the relay and the
// move's steps say why.

// HostShell runs a shell command on a remote host over CloudBurrow's own
// connection to it (a Session).
type HostShell interface {
	Run(ctx context.Context, command string) (string, error)
}

// HostAddr is an address a host's sshd may be dialed at from another host.
type HostAddr struct {
	Host string
	Port int
}

func (a HostAddr) String() string {
	p := a.Port
	if p == 0 {
		p = 22
	}
	return net.JoinHostPort(a.Host, strconv.Itoa(p))
}

// DirectHost is one end of a direct copy.
type DirectHost struct {
	// Name is the host as the move's steps name it (the VM's name).
	Name  string
	Shell HostShell
	// User is the account the host's sshd signs the move's key in to.
	User string
	// Addrs are the addresses another host may reach its sshd at, best
	// first: its public address. The host's own global addresses (a VPC's,
	// a Docker network's) are added after, as it reports them.
	Addrs []HostAddr
	// NoInbound, when set, is why the host admits nothing inbound (an AWS
	// VM reached through Session Manager): it is never dialed.
	NoInbound string
}

// DirectOptions turn on the direct copy for a carry between two remote
// hosts.
type DirectOptions struct {
	From, To DirectHost
	// Admit, when set, opens the dialed host's firewall to the dialer's
	// address for the move; revoke closes it again. dialedIsTarget says
	// which end is dialed. An error is not fatal: the hosts may reach each
	// other anyway (the same network), and the probe says.
	Admit func(ctx context.Context, dialedIsTarget bool) (revoke func(context.Context) error, err error)
	// Expiry is how long the move's key is valid for at most; 0 is 4 hours.
	Expiry time.Duration
}

// direct is a direct copy's link, set up for one carry run.
type direct struct {
	c              *Carry
	push           bool // the source dials the target
	dialer, dialed DirectHost
	dDir, rDir     string // the move's directory on the dialer and the dialed host
	id             string
	addr           HostAddr
	gzip           bool
	revoke         func(context.Context) error
}

// moveTag names the move's key and directories for the instance.
func moveTag(instance string) string { return "cloudburrow-move-" + sanitize(instance) }

// directRelayReason is why a carry copies through this machine; the step
// the carry reports names it.
type directRelayReason struct{ why string }

func (r *directRelayReason) Error() string { return r.why }

// setupDirect makes the move's link, or says why there is none.
func (c *Carry) setupDirect(ctx context.Context) (*direct, error) {
	o := c.o.Direct
	d := &direct{c: c}
	switch {
	case o.To.NoInbound == "":
		d.push, d.dialer, d.dialed = true, o.From, o.To
	case o.From.NoInbound == "":
		d.push, d.dialer, d.dialed = false, o.To, o.From
	default:
		return nil, &directRelayReason{fmt.Sprintf("neither VM admits a connection from the other (%s: %s; %s: %s)",
			o.From.Name, o.From.NoInbound, o.To.Name, o.To.NoInbound)}
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	d.id = moveTag(c.o.Instance) + "-" + hex.EncodeToString(b[:])
	// Whatever an earlier, killed carry of the instance left on either host.
	d.cleanupStale(ctx)

	// The tools, on each host.
	need := func(h DirectHost, tools string) error {
		out, err := h.Shell.Run(ctx, "for t in "+tools+"; do command -v $t >/dev/null 2>&1 || echo $t; done")
		if err != nil {
			return &directRelayReason{fmt.Sprintf("%s could not be checked for %s: %v", h.Name, tools, err)}
		}
		if missing := strings.Fields(out); len(missing) > 0 {
			return &directRelayReason{fmt.Sprintf("%s has no %s", h.Name, strings.Join(missing, ", "))}
		}
		return nil
	}
	if err := need(d.dialer, "ssh ssh-keygen docker"); err != nil {
		return nil, err
	}
	if err := need(d.dialed, "docker"); err != nil {
		return nil, err
	}
	if d.dialed.User == "" {
		u, err := runLine(ctx, d.dialed.Shell, "id -un")
		if err != nil || u == "" {
			return nil, &directRelayReason{fmt.Sprintf("could not read %s's account name: %v", d.dialed.Name, err)}
		}
		d.dialed.User = u
	}
	d.gzip = need(d.dialer, "gzip") == nil && need(d.dialed, "gzip") == nil

	var err error
	mk := "umask 077 && mkdir -p ~/.cloudburrow && chmod 700 ~/.cloudburrow && mkdir ~/.cloudburrow/" + d.id + " && cd ~/.cloudburrow/" + d.id + " && pwd"
	if d.dDir, err = runLine(ctx, d.dialer.Shell, mk); err != nil {
		return nil, &directRelayReason{fmt.Sprintf("could not make the move's directory on %s: %v", d.dialer.Name, err)}
	}
	if d.rDir, err = runLine(ctx, d.dialed.Shell, mk); err != nil {
		d.teardown(context.WithoutCancel(ctx))
		return nil, &directRelayReason{fmt.Sprintf("could not make the move's directory on %s: %v", d.dialed.Name, err)}
	}
	if err := d.setupKeys(ctx); err != nil {
		d.teardown(context.WithoutCancel(ctx))
		return nil, err
	}
	if o.Admit != nil {
		revoke, err := o.Admit(ctx, d.push)
		if err != nil {
			c.progress("copy", "%s's firewall could not be opened to %s for the move (%v); trying anyway", d.dialed.Name, d.dialer.Name, err)
		}
		d.revoke = revoke
	}
	if err := d.probe(ctx); err != nil {
		d.teardown(context.WithoutCancel(ctx))
		return nil, err
	}
	return d, nil
}

func runLine(ctx context.Context, h HostShell, cmd string) (string, error) {
	out, err := h.Run(ctx, cmd)
	return strings.TrimSpace(out), err
}

// setupKeys makes the move's key on the dialer, authorizes it on the
// dialed host for the move's forced command alone, and pins the dialed
// host's host keys on the dialer.
func (d *direct) setupKeys(ctx context.Context) error {
	pub, err := runLine(ctx, d.dialer.Shell, "cd "+shellQuote(d.dDir)+" && ssh-keygen -q -t ed25519 -N '' -C "+shellQuote(d.id)+" -f key >/dev/null && cat key.pub")
	if err != nil || !strings.HasPrefix(pub, "ssh-ed25519 ") {
		return &directRelayReason{fmt.Sprintf("%s could not make the move's key: %v %s", d.dialer.Name, err, firstLine(pub))}
	}
	// The dialed host's time zone: expiry-time is read in it.
	zone, err := runLine(ctx, d.dialed.Shell, "date +%z")
	if err != nil {
		return &directRelayReason{fmt.Sprintf("could not read %s's clock: %v", d.dialed.Name, err)}
	}
	expiry := d.c.o.Direct.Expiry
	if expiry <= 0 {
		expiry = 4 * time.Hour
	}
	at := time.Now().Add(expiry)
	if t, err := time.Parse("-0700", zone); err == nil {
		at = at.In(t.Location())
	} else {
		at = at.UTC()
	}
	hostKeys, err := runLine(ctx, d.dialed.Shell, "cat /etc/ssh/ssh_host_*_key.pub")
	if err != nil || hostKeys == "" {
		return &directRelayReason{fmt.Sprintf("could not read %s's host keys: %v", d.dialed.Name, err)}
	}
	var known []string
	for _, l := range strings.Split(hostKeys, "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 {
			known = append(known, d.id+" "+f[0]+" "+f[1])
		}
	}
	line := "restrict,expiry-time=\"" + at.Format("200601021504") + "\",command=\"sh " + d.rDir + "/receive\" " + pub
	if strings.ContainsAny(d.rDir, "\"\n \t\\") {
		return &directRelayReason{fmt.Sprintf("%s's home directory %q cannot be named in authorized_keys", d.dialed.Name, d.rDir)}
	}
	auth := "umask 077 && cd " + shellQuote(d.rDir) + " && printf '%s\\n' " + shellQuote(receiveScript) + " > receive && " +
		"mkdir -p ~/.ssh && touch ~/.ssh/authorized_keys && printf '%s\\n' " + shellQuote(line) + " >> ~/.ssh/authorized_keys"
	if _, err := d.dialed.Shell.Run(ctx, auth); err != nil {
		return &directRelayReason{fmt.Sprintf("could not authorize the move's key on %s: %v", d.dialed.Name, err)}
	}
	pin := "cd " + shellQuote(d.dDir) + " && printf '%s\\n' " + shellQuote(strings.Join(known, "\n")) + " > known_hosts"
	if _, err := d.dialer.Shell.Run(ctx, pin); err != nil {
		return &directRelayReason{fmt.Sprintf("could not pin %s's host key on %s: %v", d.dialed.Name, d.dialer.Name, err)}
	}
	return nil
}

// receiveScript is the move key's forced command on the dialed host: the
// pending copy (op), once, for the one token (next) this machine wrote for
// it; anything else is refused.
const receiveScript = `#!/bin/sh
d=$(dirname "$0")
want=$(cat "$d/next" 2>/dev/null)
rm -f "$d/next"
if [ -z "$want" ] || [ "$SSH_ORIGINAL_COMMAND" != "$want" ]; then
  echo "cloudburrow: this key runs only the move's pending copy" >&2
  exit 97
fi
exec sh "$d/op"`

// ifaceSkip are interfaces whose addresses are the host's own containers'.
var ifaceSkip = regexp.MustCompile(`^(lo|docker|br-|veth|cni|flannel|kube|cali|vxlan|tun|wg)`)

// dialedAddrs is where the dialer may reach the dialed host: the
// addresses this machine knows (its public one), then the host's own.
func (d *direct) dialedAddrs(ctx context.Context) []HostAddr {
	var out []HostAddr
	seen := map[string]bool{}
	add := func(a HostAddr) {
		ip := net.ParseIP(a.Host)
		if a.Host == "" || a.Host == "localhost" || ip != nil && ip.IsLoopback() || seen[a.String()] {
			return
		}
		seen[a.String()] = true
		out = append(out, a)
	}
	for _, a := range d.dialed.Addrs {
		add(a)
	}
	if s, err := d.dialed.Shell.Run(ctx, "ip -4 -o addr show scope global 2>/dev/null || echo hostname $(hostname -i 2>/dev/null)"); err == nil {
		for _, l := range strings.Split(s, "\n") {
			f := strings.Fields(l)
			switch {
			case len(f) >= 4 && f[2] == "inet":
				// 2: eth0    inet 172.17.0.3/16 brd ... scope global eth0
				if ip, _, ok := strings.Cut(f[3], "/"); ok && !ifaceSkip.MatchString(f[1]) {
					add(HostAddr{Host: ip, Port: 22})
				}
			case len(f) > 1 && f[0] == "hostname":
				for _, a := range f[1:] {
					if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
						add(HostAddr{Host: a, Port: 22})
					}
				}
			}
		}
	}
	return out
}

// sshArgs is the dialer's ssh to the dialed host at a, with the move's key
// and pinned host keys and nothing of the host's own ssh configuration. A
// connection between two clouds' VMs comes up in well under a second; the
// probe of an address with no route (a private one, from another cloud)
// gives up after 4.
func (d *direct) sshArgs(a HostAddr, token string) string {
	port := a.Port
	if port == 0 {
		port = 22
	}
	dir := shellQuote(d.dDir)
	return "SSH_AUTH_SOCK= ssh -F /dev/null -T -p " + strconv.Itoa(port) +
		" -i " + dir + "/key -o IdentitiesOnly=yes -o BatchMode=yes -o PasswordAuthentication=no" +
		" -o StrictHostKeyChecking=yes -o HostKeyAlias=" + d.id + " -o UserKnownHostsFile=" + dir + "/known_hosts" +
		" -o GlobalKnownHostsFile=/dev/null -o ConnectTimeout=4 -o ServerAliveInterval=15 -o ServerAliveCountMax=4" +
		" -o Compression=no -o LogLevel=VERBOSE " + shellQuote(d.dialed.User+"@"+a.Host) + " " + token
}

// arm writes the dialed host's pending copy (op) and its one-time token.
func (d *direct) arm(ctx context.Context, op string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	token := "cb" + hex.EncodeToString(b[:])
	cmd := "umask 077 && cd " + shellQuote(d.rDir) + " && printf '%s\\n' " + shellQuote(op) + " > op && printf '%s\\n' " + token + " > next"
	if _, err := d.dialed.Shell.Run(ctx, cmd); err != nil {
		return "", fmt.Errorf("prepare the copy on %s: %w", d.dialed.Name, err)
	}
	return token, nil
}

// probe finds the first address the dialer reaches the dialed host at,
// signed in with the move's key.
func (d *direct) probe(ctx context.Context) error {
	addrs := d.dialedAddrs(ctx)
	if len(addrs) == 0 {
		return &directRelayReason{fmt.Sprintf("%s has no address %s could dial", d.dialed.Name, d.dialer.Name)}
	}
	var tried []string
	var last string
	for _, a := range addrs {
		token, err := d.arm(ctx, "echo cloudburrow-direct-ok")
		if err != nil {
			return &directRelayReason{err.Error()}
		}
		out, err := d.dialer.Shell.Run(ctx, "cd "+shellQuote(d.dDir)+" && "+d.sshArgs(a, token)+" 2>probe.err </dev/null; s=$?; "+
			"[ $s = 0 ] || grep -v '^Authenticated\\|^Transferred\\|^Bytes per second' probe.err | tail -n 2; exit $s")
		if err == nil && strings.Contains(out, "cloudburrow-direct-ok") {
			d.addr = a
			return nil
		}
		tried = append(tried, a.String())
		last = strings.TrimSpace(out)
		if last == "" && err != nil {
			last = err.Error()
		}
		last = strings.ReplaceAll(last, "\n", "; ")
	}
	return &directRelayReason{fmt.Sprintf("%s could not reach %s at %s (%s): no route between them, or a firewall",
		d.dialer.Name, d.dialed.Name, strings.Join(tried, ", "), last)}
}

// pipeline is cmds piped into each other in POSIX sh, exiting nonzero if
// any of them did: each one's status goes to a file under tmp.
func pipeline(tmp string, cmds ...string) string {
	if len(cmds) == 1 {
		return cmds[0]
	}
	var b strings.Builder
	for i, c := range cmds[:len(cmds)-1] {
		fmt.Fprintf(&b, "( ( %s ); echo $? > %s.%d ) | ", c, tmp, i)
	}
	fmt.Fprintf(&b, "( %s )", cmds[len(cmds)-1])
	b.WriteString("; s=$?")
	// The first command that failed, in the pipeline's order, is the
	// status; the last command's otherwise.
	fmt.Fprintf(&b, "; f=; do_last=$s; for i in")
	for i := range cmds[:len(cmds)-1] {
		fmt.Fprintf(&b, " %d", i)
	}
	fmt.Fprintf(&b, "; do x=$(cat %s.$i 2>/dev/null); rm -f %s.$i; [ -z \"$f\" ] && [ \"$x\" != 0 ] && f=${x:-1}; done; exit ${f:-$do_last}", tmp, tmp)
	return b.String()
}

// directLinkStatus is the dialer's exit status when its ssh to the dialed
// host failed (ssh's 255), told apart from this machine's own connection's.
const directLinkStatus = 86

// errLinkLost is a copy the link itself failed (ssh's own exit status):
// the carry goes on through this machine.
var errLinkLost = errors.New("the direct link between the hosts failed")

// stream copies one unit host to host: send runs on the source, its
// output piped into recv on the target. Both are lists of commands piped
// in turn.
func (d *direct) stream(ctx context.Context, what string, send, recv []string) error {
	var op, local string
	t := shellQuote(d.dDir) + "/st"
	if d.push {
		op = pipeline(shellQuote(d.rDir)+"/st", recv...)
	} else {
		op = pipeline(shellQuote(d.rDir)+"/st", send...)
	}
	token, err := d.arm(ctx, op)
	if err != nil {
		return err
	}
	// The ssh's own status goes to ssh.st: 255 is the link itself, which
	// the dialer reports as directLinkStatus.
	ssh := "( " + d.sshArgs(d.addr, token) + " 2>ssh.err; e=$?; echo $e > ssh.st; exit $e )"
	if d.push {
		local = pipeline(t, append(append([]string{}, send...), ssh)...)
	} else {
		local = pipeline(t, append([]string{ssh + " </dev/null"}, recv...)...)
	}
	script := "cd " + shellQuote(d.dDir) + " && rm -f ssh.st ssh.err && ( " + local + " ); s=$?; " +
		"sed -n 's/^Transferred: sent \\([0-9]*\\), received \\([0-9]*\\) bytes.*/bytes \\1 \\2/p' ssh.err; " +
		"if [ $s != 0 ]; then grep -v '^Authenticated\\|^Transferred\\|^Bytes per second\\|^Connection to' ssh.err | tail -n 3 >&2; " +
		"[ \"$(cat ssh.st 2>/dev/null)\" = 255 ] && exit " + strconv.Itoa(directLinkStatus) + "; fi; exit $s"
	stop := make(chan struct{})
	start := time.Now()
	go func() {
		tk := time.NewTicker(5 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				d.c.progress("copy", "Copying %s directly from %s to %s: %s so far", what, d.c.o.Direct.From.Name, d.c.o.Direct.To.Name, time.Since(start).Round(time.Second))
			}
		}
	}()
	out, err := d.dialer.Shell.Run(ctx, script)
	close(stop)
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) == 3 && f[0] == "bytes" {
			sent, _ := strconv.ParseInt(f[1], 10, 64)
			recvd, _ := strconv.ParseInt(f[2], 10, 64)
			d.c.bytes.Add(max(sent, recvd))
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.Contains(err.Error(), "exit status "+strconv.Itoa(directLinkStatus)) {
			return fmt.Errorf("%w (%s): %v", errLinkLost, what, err)
		}
		return fmt.Errorf("copy %s from %s to %s: %w", what, d.c.o.Direct.From.Name, d.c.o.Direct.To.Name, err)
	}
	return nil
}

// cleanupStale removes, on both hosts, the instance's move keys and
// directories that an earlier carry did not (it was killed).
func (d *direct) cleanupStale(ctx context.Context) {
	cleanupMoveCredentials(ctx, d.c.o.Instance, d.c.o.Direct)
}

// cleanupMoveCredentials removes every move key of instance from both
// hosts' authorized_keys and their move directories.
func cleanupMoveCredentials(ctx context.Context, instance string, o *DirectOptions) {
	if o == nil {
		return
	}
	tag := moveTag(instance) + "-"
	for _, h := range []DirectHost{o.From, o.To} {
		if h.Shell == nil {
			continue
		}
		_, _ = h.Shell.Run(ctx, revokeScript(tag))
	}
}

// revokeScript removes the authorized_keys lines whose comment starts with
// tag, and the move directories named so. The key's comment is its last
// field.
func revokeScript(tag string) string {
	q := shellQuote(tag)
	return "f=~/.ssh/authorized_keys; if [ -f $f ] && grep -q -- " + q + " $f; then " +
		"umask 077; awk -v t=" + q + " 'index($NF, t) != 1' $f > $f.cb-tmp && cat $f.cb-tmp > $f; rm -f $f.cb-tmp; fi; " +
		"for d in ~/.cloudburrow/" + tag + "*; do [ -d \"$d\" ] && rm -rf -- \"$d\"; done; true"
}

// teardown revokes the move's key, removes both directories and closes the
// firewall again.
func (d *direct) teardown(ctx context.Context) {
	for _, h := range []DirectHost{d.dialed, d.dialer} {
		if h.Shell != nil {
			_, _ = h.Shell.Run(ctx, revokeScript(d.id))
		}
	}
	if d.revoke != nil {
		if err := d.revoke(ctx); err != nil {
			d.c.progress("copy", "%s's firewall rule for the move could not be removed: %v", d.dialed.Name, err)
		}
		d.revoke = nil
	}
}
