package remotecompute

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// envMoveSpeedImage names the image TestStandInMoveSpeed carries: a kind
// node image (kindest/node), which has the tar, gzip and pigz a move's
// helpers use. Unset, the test is skipped: it copies a few GiB, so CI's
// stand-in step leaves it out, and it is run by hand to time a move.
const envMoveSpeedImage = "CLOUDBURROW_TEST_MOVE_SPEED_IMAGE"

// TestStandInMoveSpeed times a move as the walk-throughs make one (#2858):
// a container from a kind node image, with a volume holding about what a
// kind node's /var holds (binaries that compress, and blobs that do not),
// carried from this machine's Docker to stand-in a (through this machine),
// then from a to stand-in b (directly). It logs each stage's time and
// rate; the carry's own checks (each copy's exit status, gzip's CRC) are
// what it asserts, with the volume's checksum on b.
func TestStandInMoveSpeed(t *testing.T) {
	image := os.Getenv(envMoveSpeedImage)
	if image == "" {
		t.Skipf("%s names no kind node image to carry", envMoveSpeedImage)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	sa, sb, ta, tb := twoStandIns(t, ctx)
	instance := "movespeed"
	name := "cloudburrow-movespeed-node"
	vol := "cloudburrow-movespeed-var"
	local := DockerEndpoint{Helper: image}
	a, b := DockerEndpoint{Host: sa.DockerHost()}, DockerEndpoint{Host: sb.DockerHost()}
	docker := func(side DockerEndpoint, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Env = os.Environ()
		if side.Host != "" {
			cmd.Env = append(cmd.Env, "DOCKER_HOST="+side.Host)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	cleanup := func(side DockerEndpoint) {
		cmd := exec.Command("docker", "rm", "-f", "-v", name)
		cmd.Env = os.Environ()
		if side.Host != "" {
			cmd.Env = append(cmd.Env, "DOCKER_HOST="+side.Host)
		}
		_ = cmd.Run()
		cmd = exec.Command("docker", "volume", "rm", "-f", vol)
		cmd.Env = cmd.Environ()
		if side.Host != "" {
			cmd.Env = append(cmd.Env, "DOCKER_HOST="+side.Host)
		}
		_ = cmd.Run()
		out, _ := exec.Command("sh", "-c", "DOCKER_HOST="+shellQuote(side.Host)+" docker images -q --filter label=io.cloudburrow.move-instance="+instance+" | sort -u | xargs -r docker rmi -f").CombinedOutput()
		_ = out
	}
	for _, side := range []DockerEndpoint{local, a, b} {
		cleanup(side)
		defer cleanup(side)
	}
	docker(local, "volume", "create", "--label", "io.cloudburrow.instance="+instance, vol)
	// About 1 GiB: the image's /usr twice (binaries, as containerd's
	// snapshots hold) and 400 MiB of random bytes (as its compressed blobs).
	docker(local, "run", "--rm", "--log-driver", "none", "--network", "none", "-v", vol+":/v", "--entrypoint", "sh", image, "-c",
		"mkdir -p /v/a /v/b /v/blobs && cp -a /usr /v/a/ && cp -a /usr /v/b/ && head -c 419430400 /dev/urandom > /v/blobs/random && sync")
	sum := "cd /v && find . -type f | sort | xargs md5sum | md5sum"
	want := docker(local, "run", "--rm", "--log-driver", "none", "--network", "none", "-v", vol+":/v:ro", "--entrypoint", "sh", image, "-c", sum)
	docker(local, "create", "--name", name, "--label", "io.cloudburrow.instance="+instance, "-v", vol+":/var", "--entrypoint", "sleep", image, "infinity")

	var last time.Time
	var lastBytes int64
	var c *Carry
	stage := func(where string) func(step, msg string) {
		return func(step, msg string) {
			now := time.Now()
			if step != "copy" || !strings.Contains(msg, "so far") {
				if !last.IsZero() && c != nil {
					d := now.Sub(last)
					n := c.Bytes() - lastBytes
					t.Logf("%s: %.1fs, %s (%.0f MiB/s) before: %s", where, d.Seconds(), humanBytes(n), float64(n)/(1<<20)/max(d.Seconds(), 0.001), msg)
				} else {
					t.Logf("%s: %s", where, msg)
				}
				last = now
				if c != nil {
					lastBytes = c.Bytes()
				}
			}
		}
	}
	run := func(where string, o CarryOptions) {
		t.Helper()
		start := time.Now()
		last, lastBytes = time.Time{}, 0
		c = &Carry{o: o}
		c.init()
		o.Progress = stage(where)
		c.o = o
		got, err := c.finish(ctx, c.carry(ctx))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: the carry took %.1fs, %s copied (%s)", where, time.Since(start).Seconds(), humanBytes(got.Bytes()), got.Path())
		if err := got.RemoveSource(ctx); err != nil {
			t.Fatal(err)
		}
	}
	run("local to a (relay)", CarryOptions{Instance: instance, From: local, To: a})
	run("a to b (direct)", CarryOptions{Instance: instance, From: a, To: b,
		Direct: &DirectOptions{From: DirectHost{Name: "host a", Shell: sa, Addrs: []HostAddr{{Host: ta.Host, Port: ta.Port}}},
			To: DirectHost{Name: "host b", Shell: sb, Addrs: []HostAddr{{Host: tb.Host, Port: tb.Port}}}}})
	helper := docker(b, "inspect", "--format", "{{.Config.Image}}", name)
	if got := docker(b, "run", "--rm", "--log-driver", "none", "--network", "none", "-v", vol+":/v:ro", "--entrypoint", "sh", helper, "-c", sum); got != want {
		t.Fatalf("the volume's checksum on b is %s, not %s", got, want)
	}
}
