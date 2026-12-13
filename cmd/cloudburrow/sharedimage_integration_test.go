//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
)

// TestStopKeepsSharedImageAnotherInstanceUses is #2597 end to end. Two
// instances run on one machine and make an on-premises site each, from
// the one routers' image (cloudburrow-onprem:<hash>, labelled for the
// instance that built it first). With no router of the second running,
// the first stops: the image must stay, and the second must make another
// site from it. Then, with the image gone from Docker (as `cloudburrow gc`
// or a CLI before #2597 left it), the second's next site must build it
// again rather than fail with "Unable to find image". The second's stop
// then removes it, since no instance references it any more.
//
// CLOUDBURROW_TEST_NAME_PREFIX names the instances (<prefix>-a and
// <prefix>-b), so a shared machine can reserve them first;
// CLOUDBURROW_TEST_PORT_BASE pins the first's port base (the second's is
// 100 above). The routers' image is built from Compute Engine's debian-12
// VM image and GoBGP's: on a machine with neither, the first site builds
// both, and the VM image's build alone can take over ten minutes, so CI
// loads it ahead (cli-integration.yml's vm-image job, CLOUDBURROW_VM_IMAGES,
// #2727).
func TestStopKeepsSharedImageAnotherInstanceUses(t *testing.T) {
	bin := integrationCLI(t)
	prefix := os.Getenv("CLOUDBURROW_TEST_NAME_PREFIX")
	if prefix == "" {
		prefix = fmt.Sprintf("si%d", time.Now().UnixNano()%1e6)
	}
	base := 20000 + int(time.Now().UnixNano()%110)*100
	if v, err := strconv.Atoi(os.Getenv("CLOUDBURROW_TEST_PORT_BASE")); err == nil {
		base = v
	}
	type instance struct{ name, stateDir string }
	a := instance{prefix + "-a", t.TempDir()}
	b := instance{prefix + "-b", t.TempDir()}
	flags := func(in instance) []string {
		pb := base
		if in == b {
			pb += 100
		}
		return []string{"--name", in.name, "--state-dir", in.stateDir, "--port-base", strconv.Itoa(pb),
			"--cloudsql-connector", "127.0.0.1:" + strconv.Itoa(pb+95),
			"--alloydb-connector", "127.0.0.1:" + strconv.Itoa(pb+96),
			"--services", "compute", "--mode", "ephemeral"}
	}
	for _, in := range []instance{a, b} {
		t.Cleanup(func() {
			_ = exec.Command(bin, append([]string{"delete"}, flags(in)...)...).Run()
			_ = exec.Command("kind", "delete", "cluster", "--name", dockergc.ClusterName(in.name)).Run()
		})
	}
	cb := func(in instance, args ...string) (string, error) {
		out, err := exec.Command(bin, append(args, flags(in)...)...).CombinedOutput()
		return string(out), err
	}
	must := func(in instance, args ...string) string {
		t.Helper()
		out, err := cb(in, args...)
		if err != nil {
			t.Fatalf("cloudburrow %s (%s): %v\n%s", strings.Join(args, " "), in.name, err, out)
		}
		return out
	}
	docker := func(args ...string) (string, error) {
		out, err := exec.Command("docker", args...).Output()
		return strings.TrimSpace(string(out)), err
	}
	// upLog is the tail of an instance's up.log: where its Compute Engine
	// says which image it is loading or building (#2727).
	upLog := func(in instance) string {
		raw, err := os.ReadFile(filepath.Join(in.stateDir, in.name, "up.log"))
		if err != nil {
			return err.Error()
		}
		l := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		if len(l) > 40 {
			l = l[len(l)-40:]
		}
		return strings.Join(l, "\n")
	}
	// site applies a site and waits for its router to run, answering the
	// router container's image ID. The wait ends a minute and a half
	// before the test binary's own -test.timeout, so a site that never
	// runs fails here with its last status and the instance's log rather
	// than in the binary's panic, which shows neither (main run
	// 49052439730, #2727).
	site := func(in instance, name, network string) string {
		t.Helper()
		f := filepath.Join(t.TempDir(), name+".json")
		raw, _ := json.Marshal(map[string]any{"name": name, "interfaces": []string{"198.51.100.10"}, "network": network})
		if err := os.WriteFile(f, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		must(in, "onprem", "apply", "-f", f)
		start := time.Now()
		deadline := start.Add(20 * time.Minute)
		if d, ok := t.Deadline(); ok && d.Add(-90*time.Second).Before(deadline) {
			deadline = d.Add(-90 * time.Second)
		}
		var st OnPremSiteStatus
		last := ""
		for time.Now().Before(deadline) {
			out, err := cb(in, "onprem", "get", name)
			if err == nil && json.Unmarshal([]byte(out), &st) == nil && st.State == "RUNNING" && st.Container != "" {
				id, err := docker("container", "inspect", "--format", "{{.Image}}", st.Container)
				if err != nil {
					t.Fatalf("site %s of %s: its router %s: %v", name, in.name, st.Container, err)
				}
				t.Logf("site %s of %s ran in %s", name, in.name, time.Since(start).Round(time.Second))
				return id
			}
			if st.State == "ERROR" && strings.Contains(st.Error, "Unable to find image") {
				t.Fatalf("site %s of %s: %s", name, in.name, st.Error)
			}
			if now := st.State + " " + st.Error; now != last {
				t.Logf("site %s of %s after %s: %s", name, in.name, time.Since(start).Round(time.Second), now)
				last = now
			}
			time.Sleep(5 * time.Second)
		}
		t.Fatalf("site %s of %s never ran in %s: %+v\n%s's up.log:\n%s", name, in.name, time.Since(start).Round(time.Second), st, in.name, upLog(in))
		return ""
	}
	gone := func(in instance, name string) {
		t.Helper()
		must(in, "onprem", "delete", name)
		c := "cloudburrow-" + in.name + "-onprem-" + name
		for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			if _, err := docker("container", "inspect", c); err != nil {
				return
			}
		}
		t.Fatalf("site %s of %s: its router %s is still there", name, in.name, c)
	}
	refs := func(id string) []string {
		out, err := docker("image", "inspect", "--format", "{{json .RepoTags}}", id)
		if err != nil {
			return nil
		}
		var tags []string
		_ = json.Unmarshal([]byte(out), &tags)
		return tags
	}

	must(a, "up", "--detach", "--detach-timeout", "30m")
	must(b, "up", "--detach", "--detach-timeout", "30m")

	idA := site(a, "sa", "192.168.71.0/24")
	idB := site(b, "sb", "192.168.72.0/24")
	if idA != idB {
		t.Fatalf("the instances' routers run from %s and %s, not one shared image", idA, idB)
	}
	for _, in := range []instance{a, b} {
		if !slices.Contains(refs(idA), dockergc.RefTag(in.name, idA)) {
			t.Errorf("%s does not reference the routers' image: %v", in.name, refs(idA))
		}
	}
	builtByTest := false
	if l, err := docker("image", "inspect", "--format", "{{index .Config.Labels \""+dockergc.InstanceLabel+"\"}}", idA); err == nil {
		builtByTest = l == a.name || l == b.name
	}
	// No router of b's runs from the image now, so nothing but b's
	// reference keeps it when a stops.
	gone(b, "sb")
	stop := must(a, "stop")
	if _, err := docker("image", "inspect", idA); err != nil {
		t.Fatalf("a's stop removed the routers' image b uses:\n%s", stop)
	}
	if slices.Contains(refs(idA), dockergc.RefTag(a.name, idA)) {
		t.Errorf("a's stop left its reference: %v", refs(idA))
	}
	if id := site(b, "sb2", "192.168.73.0/24"); id != idA {
		t.Errorf("b's next site runs from %s, not the shared %s", id, idA)
	}

	// The image gone from Docker under b: removed here only when this test
	// built it and no other instance references it.
	gone(b, "sb2")
	others := false
	for _, tag := range refs(idA) {
		if strings.HasPrefix(tag, dockergc.RefRepository+"/") && tag != dockergc.RefTag(b.name, idA) {
			others = true
		}
	}
	if builtByTest && !others {
		for _, tag := range refs(idA) {
			if out, err := exec.Command("docker", "image", "rm", tag).CombinedOutput(); err != nil {
				t.Fatalf("docker image rm %s: %v\n%s", tag, err, out)
			}
		}
		if _, err := docker("image", "inspect", idA); err == nil {
			t.Fatal("the routers' image is still there")
		}
		id := site(b, "sb3", "192.168.74.0/24")
		if !slices.Contains(refs(id), dockergc.RefTag(b.name, id)) {
			t.Errorf("b does not reference the rebuilt image: %v", refs(id))
		}
		idA = id
	} else {
		t.Logf("the routers' image was not built by this test (or another instance references it): its removal is not tried")
	}

	stop = must(b, "stop")
	_, err := docker("image", "inspect", idA)
	switch {
	case builtByTest && !others && err == nil:
		t.Errorf("b's stop left the routers' image no instance references:\n%s", stop)
	case (!builtByTest || others) && err != nil:
		t.Errorf("b's stop removed a routers' image this test did not build:\n%s", stop)
	}
}
