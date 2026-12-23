package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/ipsec"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/third_party/gobgp"
)

// Cloud Router's BGP speakers (#2140, internal/service/compute/
// bgpspeakers.go). Every few seconds the loop below:
//   - asks the compute API for the speakers its routers have (one per
//     subnetwork interface with BGP peers) and their gobgpd configuration;
//   - runs one pod for each, named for its configuration, so a change to
//     the router makes a new pod: the VM image's own vpc agent, which joins
//     the network's VXLAN segment at the interface's address, beside
//     GoBGP's gobgpd, reading the configuration from a Secret (it holds the
//     MD5 keys) — and deletes the pods and Secrets no speaker wants;
//   - puts the prefixes the speaker advertises in gobgpd's RIB (`gobgp
//     global rib add`), its export policy deciding which peer is sent
//     which, and takes the rest out;
//   - reads each session's state and what each peer advertised (`gobgp
//     neighbor -j`, `gobgp neighbor ADDR adj-in -j`) and gives them to the
//     compute API (SetBGPState), which getRouterStatus and the VMs' dynamic
//     routes come from.
//
// gobgpd and gobgp are GoBGP v3.37.0 (Apache-2.0), built from that
// version's module (checked against sum.golang.org) in a pinned golang
// image the first time a router needs a speaker, into an image tagged by
// the build context's hash and loaded into the kind cluster; gobgpd with
// CloudBurrow's patches (third_party/gobgp, gobgpPatchFiles) applied. Nothing
// of GoBGP is in CloudBurrow's binary but those patches (dependencies.json,
// "gobgp").
//
// The same image holds cbvpnd, Cloud VPN's IKEv2 and ESP daemon (#2383,
// round 2): CloudBurrow's own internal/ipsec, standard library only, whose
// sources this binary embeds and the build compiles beside GoBGP. An
// IKEv2 tunnel's endpoint pod runs it in a third container, "ike", sharing
// /run/cbvpn with the vpc agent, which writes its configuration there; the
// loop reads its state file back (SetIKEState). The image's tag hashes
// those sources too.

const bgpSpeakerLabel = "cloudburrow.dev/bgp-speaker"

// gobgpDockerfile builds GoBGP's daemon and CLI, statically, into an
// image of nothing else.
const gobgpDockerfile = `# GoBGP v3.37.0 (Apache-2.0, https://github.com/osrg/gobgp): Cloud Router's
# BGP speaker (#2140). Built by CloudBurrow at first use; see dependencies.json.
# cbvpnd: Cloud VPN's IKEv2 and ESP daemon (#2383), CloudBurrow's own code.
FROM golang:1.24-alpine@sha256:8bee1901f1e530bfb4a7850aa7a479d17ae3a18beb6e09064ed54cfd245b7191 AS build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-trimpath GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org
RUN go install -ldflags=-s github.com/osrg/gobgp/v3/cmd/gobgp@v3.37.0
# gobgpd: v3.37.0's module as sum.golang.org checks it, with CloudBurrow's
# patches (third_party/gobgp) applied in order by their own
# strict applier (the image has no patch(1)).
COPY gobgp-patches /patches
RUN go mod download github.com/osrg/gobgp/v3@v3.37.0 && \
    cp -R "$(go env GOMODCACHE)/github.com/osrg/gobgp/v3@v3.37.0" /gobgp && chmod -R u+w /gobgp && \
    GOPROXY=off go run /patches/apply/main.go -dir /gobgp /patches/*.patch && \
    cd /gobgp && go build -ldflags=-s -o /go/bin/gobgpd ./cmd/gobgpd
COPY cbvpnd /src
RUN cd /src && GOPROXY=off GOFLAGS=-trimpath go build -ldflags=-s -o /go/bin/cbvpnd ./cmd/cbvpnd
FROM scratch
COPY --from=build /go/bin/gobgpd /go/bin/gobgp /go/bin/cbvpnd /usr/bin/
ENTRYPOINT ["/usr/bin/gobgpd"]
`

// cbvpndMain is cbvpnd's main package in the build context.
const cbvpndMain = `// Command cbvpnd is Cloud VPN's IKEv2 and ESP daemon (#2383).
package main

import "github.com/cloudburrow/cloudburrow/internal/ipsec"

func main() { ipsec.Main() }
`

// cbvpndContext is cbvpnd's build context, by path: a module of its own
// named as CloudBurrow's (so internal/ipsec may be imported), the daemon's
// sources but their tests, and its main package.
func cbvpndContext() map[string][]byte {
	out := map[string][]byte{"go.mod": []byte("module github.com/cloudburrow/cloudburrow\n\ngo 1.24\n"), "cmd/cbvpnd/main.go": []byte(cbvpndMain)}
	entries, _ := fs.ReadDir(ipsec.Sources, ".")
	for _, e := range entries {
		if n := e.Name(); strings.HasSuffix(n, ".go") && !strings.HasSuffix(n, "_test.go") {
			if b, err := fs.ReadFile(ipsec.Sources, n); err == nil {
				out["internal/ipsec/"+n] = b
			}
		}
	}
	return out
}

// gobgpPatchFiles are CloudBurrow's patches to GoBGP and their applier
// (third_party/gobgp), which gobgpDockerfile runs before it builds
// gobgpd: 0001 takes a peer's connection during the routine idle hold
// time instead of closing it (main run 47643502032: Cloud Router's and the
// site's sessions each sat in Idle for 5 minutes, connecting only while
// the other held).
var gobgpPatchFiles fs.FS = gobgp.Files

// gobgpBuildContext is the GoBGP image's build context but its
// Dockerfile, by path: cbvpnd's (under cbvpnd/), and the patches and
// their applier (under gobgp-patches/).
func gobgpBuildContext() map[string][]byte {
	out := map[string][]byte{}
	for p, b := range cbvpndContext() {
		out["cbvpnd/"+p] = b
	}
	_ = fs.WalkDir(gobgpPatchFiles, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, err := fs.ReadFile(gobgpPatchFiles, p); err == nil {
				out["gobgp-patches/"+strings.TrimPrefix(p, "patches/")] = b
			}
		}
		return nil
	})
	return out
}

// gobgpImageRef is the GoBGP image's tag: the hash of the Dockerfile,
// cbvpnd's sources and the GoBGP patches.
func gobgpImageRef() string {
	h := sha256.New()
	h.Write([]byte(gobgpDockerfile))
	ctx := gobgpBuildContext()
	paths := make([]string, 0, len(ctx))
	for p := range ctx {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		fmt.Fprintf(h, "\x00%s\x00%d\x00", p, len(ctx[p]))
		h.Write(ctx[p])
	}
	return "cloudburrow-gobgp:" + hex.EncodeToString(h.Sum(nil))[:12]
}

type routerSpeakers struct {
	svc *computeService
}

func (s *computeService) startRouterBGP(ctx context.Context) {
	b := &routerSpeakers{svc: s}
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if err := b.sync(ctx); err != nil && ctx.Err() == nil {
				fmt.Println("cloudburrow: Cloud Router BGP:", err)
			}
		}
	}()
}

// bgpPodName is the pod (and Secret) of speaker sp: its token and its
// sessions' configuration's hash (bgpSessionConfig). What each peer is
// advertised (the prefix sets' entries) is left out: the loop changes it
// in the running gobgpd (syncPrefixSets), as Cloud Router changes a
// session's advertised routes without resetting it. A new pod drops the
// sessions with no NOTIFICATION, and for a Cloud VPN tunnel's endpoint the
// tunnel's SA too: the peer holds the old session until its hold timer
// and its idle hold time (PR #2456's run 47207823942, vpcvms 5 and 10:
// TestCloudDNSOverVPNToAnOnPremSite2383's custom advertisement and
// TestNCCHybridSpokeOverHAVPN2400's VPC spoke left the on-premises site's
// session IDLE past their two minutes).
func bgpPodName(sp compute.BGPSpeaker) string {
	h := sha256.Sum256([]byte(bgpSessionConfig(sp.Config) + "\n" + sp.IP))
	return "cb-bgp-" + sp.Token[3:13] + "-" + hex.EncodeToString(h[:])[:8]
}

// The lines of a prefix set's entry in gobgpdConfig's TOML.
const (
	prefixListLine = "  [[defined-sets.prefix-sets.prefix-list]]"
	prefixSetLine  = "  prefix-set-name = "
	ipPrefixLine   = "    ip-prefix = "
	maskRangeLine  = "    masklength-range = "
)

// bgpSessionConfig is a gobgpd configuration without its prefix sets'
// entries.
func bgpSessionConfig(config string) string {
	var b strings.Builder
	skip := false
	for _, l := range strings.SplitAfter(config, "\n") {
		t := strings.TrimRight(l, "\n")
		switch {
		case t == prefixListLine:
			skip = true
			continue
		case skip && (strings.HasPrefix(t, ipPrefixLine) || strings.HasPrefix(t, maskRangeLine)):
			continue
		}
		skip = false
		b.WriteString(l)
	}
	return b.String()
}

// bgpPrefixSets are a gobgpd configuration's prefix sets: by name, each
// entry as `gobgp policy prefix add` takes it (prefix, mask range).
func bgpPrefixSets(config string) map[string]map[string]string {
	out := map[string]map[string]string{}
	set, prefix := "", ""
	for _, l := range strings.Split(config, "\n") {
		switch {
		case strings.HasPrefix(l, prefixSetLine):
			set, _ = strconv.Unquote(strings.TrimPrefix(l, prefixSetLine))
			out[set] = map[string]string{}
		case strings.HasPrefix(l, ipPrefixLine) && set != "":
			prefix, _ = strconv.Unquote(strings.TrimPrefix(l, ipPrefixLine))
			out[set][prefix] = ""
		case strings.HasPrefix(l, maskRangeLine) && set != "" && prefix != "":
			r, _ := strconv.Unquote(strings.TrimPrefix(l, maskRangeLine))
			out[set][prefix] = r
			prefix = ""
		case strings.HasPrefix(l, "[") && !strings.HasPrefix(l, "  "):
			set, prefix = "", ""
		}
	}
	return out
}

// bgpSetNeighbors are the neighbor each neighbor set of a gobgpd
// configuration names (gobgpdConfig names a peer's prefix set as its
// neighbor set).
func bgpSetNeighbors(config string) map[string]string {
	out := map[string]string{}
	set := ""
	for _, l := range strings.Split(config, "\n") {
		switch {
		case strings.HasPrefix(l, "  neighbor-set-name = "):
			set, _ = strconv.Unquote(strings.TrimPrefix(l, "  neighbor-set-name = "))
		case strings.HasPrefix(l, "  neighbor-info-list = [") && set != "":
			v := strings.TrimSuffix(strings.TrimPrefix(l, "  neighbor-info-list = ["), "]")
			if a, err := strconv.Unquote(strings.TrimSpace(v)); err == nil {
				out[set] = strings.TrimSuffix(a, "/32")
			}
			set = ""
		}
	}
	return out
}

// parsePrefixSets are the entries of `gobgp policy prefix -j`, by set:
// each prefix and its mask range ("24..24").
func parsePrefixSets(raw string) map[string]map[string]string {
	var list []struct {
		Name     string `json:"name"`
		Prefixes []struct {
			IPPrefix string `json:"ip_prefix"`
			Min      int    `json:"mask_length_min"`
			Max      int    `json:"mask_length_max"`
		} `json:"prefixes"`
	}
	_ = json.Unmarshal([]byte(raw), &list)
	out := map[string]map[string]string{}
	for _, d := range list {
		m := map[string]string{}
		for _, p := range d.Prefixes {
			m[p.IPPrefix] = fmt.Sprintf("%d..%d", p.Min, p.Max)
		}
		out[d.Name] = m
	}
	return out
}

// syncPrefixSets makes the running gobgpd's prefix sets sp's
// configuration's, adding before removing, and has each peer whose set
// changed sent its routes again under the policy (a soft reset out: an
// UPDATE, the session kept).
func (b *routerSpeakers) syncPrefixSets(ctx context.Context, pod string, sp compute.BGPSpeaker) error {
	want := bgpPrefixSets(sp.Config)
	if len(want) == 0 {
		return nil
	}
	raw, err := b.gobgp(ctx, pod, "policy", "prefix", "-j")
	if err != nil {
		return fmt.Errorf("read %s's prefix sets: %w", pod, err)
	}
	have := parsePrefixSets(raw)
	peers := bgpSetNeighbors(sp.Config)
	names := make([]string, 0, len(want))
	for n := range want {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		changed := false
		for p, r := range want[n] {
			if hr, ok := have[n][p]; ok && hr == r {
				continue
			}
			if _, err := b.gobgp(ctx, pod, "policy", "prefix", "add", n, p, r); err != nil {
				return fmt.Errorf("advertise %s to %s's peer %s: %w", p, pod, n, err)
			}
			changed = true
		}
		for p, r := range have[n] {
			if wr, ok := want[n][p]; ok && wr == r {
				continue
			}
			if _, err := b.gobgp(ctx, pod, "policy", "prefix", "del", n, p, r); err != nil {
				return fmt.Errorf("withdraw %s from %s's peer %s: %w", p, pod, n, err)
			}
			changed = true
		}
		if a := peers[n]; changed && a != "" {
			if _, err := b.gobgp(ctx, pod, "neighbor", a, "softresetout"); err != nil {
				return fmt.Errorf("send %s's peer %s its routes: %w", pod, a, err)
			}
		}
	}
	return nil
}

// bgpPod is a speaker pod as kubectl lists it.
type bgpPod struct {
	name, phase string
	ready       bool
}

func bgpPods(kubectlJSON string) map[string]bgpPod {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Phase             string `json:"phase"`
				ContainerStatuses []struct {
					Name  string `json:"name"`
					Ready bool   `json:"ready"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	out := map[string]bgpPod{}
	if json.Unmarshal([]byte(kubectlJSON), &list) != nil {
		return out
	}
	for _, it := range list.Items {
		p := bgpPod{name: it.Metadata.Name, phase: it.Status.Phase}
		for _, c := range it.Status.ContainerStatuses {
			if c.Name == "bgp" {
				p.ready = c.Ready
			}
		}
		out[p.name] = p
	}
	return out
}

func (b *routerSpeakers) sync(ctx context.Context) error {
	api, vms := b.svc.API(), b.svc.vms
	if api == nil || vms == nil {
		return nil
	}
	speakers := api.BGPSpeakers()
	out, err := vms.kubectl(ctx, "get", "pods", "-l", bgpSpeakerLabel, "-o", "json")
	if err != nil {
		return err
	}
	pods := bgpPods(out)
	want := map[string]compute.BGPSpeaker{}
	for _, sp := range speakers {
		want[bgpPodName(sp)] = sp
	}
	var errs []string
	for name, sp := range want {
		if _, ok := pods[name]; ok {
			continue
		}
		if err := b.start(ctx, name, sp); err != nil {
			errs = append(errs, err.Error())
		}
	}
	for name := range pods {
		if _, ok := want[name]; !ok {
			_, _ = vms.kubectl(ctx, "delete", "pod", name, "--wait=false", "--ignore-not-found")
		}
	}
	if secrets, err := vms.kubectl(ctx, "get", "secrets", "-l", bgpSpeakerLabel, "-o", "name"); err == nil {
		for _, s := range strings.Fields(secrets) {
			if _, ok := want[strings.TrimPrefix(s, "secret/")]; !ok {
				_, _ = vms.kubectl(ctx, "delete", s, "--wait=false", "--ignore-not-found")
			}
		}
	}
	for name, sp := range want {
		if p, ok := pods[name]; ok && p.phase == "Running" && sp.IPsec {
			// The tunnel's IKE daemon's state (#2383, round 2).
			if st, err := b.ikeState(ctx, name); err == nil {
				api.SetIKEState(sp.Key, st)
			}
		}
		if p, ok := pods[name]; !ok || p.phase != "Running" || !p.ready {
			continue
		}
		st, err := b.speak(ctx, name, sp)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		api.SetBGPState(sp.Key, st)
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// start makes speaker sp's Secret and pod.
func (b *routerSpeakers) start(ctx context.Context, name string, sp compute.BGPSpeaker) error {
	vms := b.svc.vms
	img, ok := gatewayImage()
	if !ok {
		return fmt.Errorf("no Debian image to run Cloud Router's speakers")
	}
	vmRef, err := vms.ensureImage(ctx, img)
	if err != nil {
		return err
	}
	bgpRef, err := ensureGoBGPImage(ctx, vms)
	if err != nil {
		return err
	}
	if err := vms.installer.Apply(ctx, bgpSecretManifest(vms.ns(), name, sp)); err != nil {
		return err
	}
	guest := ""
	if vms.guestBase != nil {
		if base := vms.guestBase(); base != "" {
			guest = base + compute.GuestPrefix + sp.Token
		}
	}
	return vms.installer.Apply(ctx, bgpPodManifest(vms.ns(), name, sp, vmRef, bgpRef, guest))
}

func bgpSecretManifest(ns, name string, sp compute.BGPSpeaker) string {
	m := map[string]any{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": name, "namespace": ns,
			"labels": map[string]string{"cloudburrow.dev/owned": "true", bgpSpeakerLabel: sp.Token}},
		"stringData": map[string]string{"gobgpd.toml": sp.Config}}
	raw, _ := json.Marshal(m)
	return string(raw)
}

func bgpPodManifest(ns, name string, sp compute.BGPSpeaker, vmRef, bgpRef, guest string) string {
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": ns,
			"labels":      map[string]string{"cloudburrow.dev/owned": "true", bgpSpeakerLabel: sp.Token},
			"annotations": map[string]string{"cloudburrow.dev/bgp-speaker-key": sp.Key}},
		"spec": map[string]any{"restartPolicy": "Always", "terminationGracePeriodSeconds": 1,
			"automountServiceAccountToken": false, "enableServiceLinks": false,
			"containers": []any{
				map[string]any{"name": "vpc", "image": vmRef, "imagePullPolicy": "Never",
					"command":         []string{"/usr/lib/cloudburrow/vpc"},
					"securityContext": map[string]any{"privileged": true},
					"env": []any{map[string]string{"name": "CLOUDBURROW_GUEST_METADATA", "value": guest},
						map[string]string{"name": "CLOUDBURROW_INTERNAL_IP", "value": sp.IP}},
					"resources": map[string]any{"requests": map[string]string{"cpu": "10m", "memory": "16Mi"}}},
				map[string]any{"name": "bgp", "image": bgpRef, "imagePullPolicy": "Never",
					"args":            []string{"-f", "/etc/gobgp/gobgpd.toml", "-t", "toml", "--api-hosts", "127.0.0.1:50051"},
					"securityContext": map[string]any{"capabilities": map[string]any{"add": []string{"NET_ADMIN", "NET_BIND_SERVICE"}}},
					"volumeMounts":    []any{map[string]any{"name": "config", "mountPath": "/etc/gobgp", "readOnly": true}},
					"readinessProbe": map[string]any{"exec": map[string]any{"command": []string{"/usr/bin/gobgp", "global"}},
						"periodSeconds": 2},
					"resources": map[string]any{"requests": map[string]string{"cpu": "10m", "memory": "32Mi"}}}},
			"volumes": []any{map[string]any{"name": "config", "secret": map[string]any{"secretName": name}}}}}
	if sp.IPsec {
		// cbvpnd (#2383, round 2): it makes vpn0, a TUN device, so it is
		// privileged; /run/cbvpn is shared with the vpc agent.
		spec := pod["spec"].(map[string]any)
		cs := spec["containers"].([]any)
		mount := map[string]any{"name": "cbvpn", "mountPath": "/run/cbvpn"}
		vpc := cs[0].(map[string]any)
		vpc["volumeMounts"] = []any{mount}
		spec["containers"] = append(cs, map[string]any{"name": "ike", "image": bgpRef, "imagePullPolicy": "Never",
			"command":         []string{"/usr/bin/cbvpnd", "-config", "/run/cbvpn/config.json", "-state", "/run/cbvpn/state.json"},
			"securityContext": map[string]any{"privileged": true},
			"volumeMounts":    []any{mount},
			"resources":       map[string]any{"requests": map[string]string{"cpu": "10m", "memory": "16Mi"}}})
		spec["volumes"] = append(spec["volumes"].([]any), map[string]any{"name": "cbvpn", "emptyDir": map[string]any{"medium": "Memory"}})
	}
	raw, _ := json.Marshal(pod)
	return string(raw)
}

// ensureGoBGPImage builds the GoBGP image when this machine has not got
// it, and loads it into the cluster.
func ensureGoBGPImage(ctx context.Context, b *computeVMs) (string, error) {
	ref := gobgpImageRef()
	b.build.Lock()
	defer b.build.Unlock()
	// The on-premises sites' routers are built from this machine's copy,
	// which may be gone since it was loaded (#2597).
	if b.built[ref] && hostHasImage(ctx, ref) {
		return ref, nil
	}
	if !hostHasImage(ctx, ref) {
		dir, err := os.MkdirTemp("", "cloudburrow-gobgp-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(dir)
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(gobgpDockerfile), 0o644); err != nil {
			return "", err
		}
		for p, b := range gobgpBuildContext() {
			f := filepath.Join(dir, filepath.FromSlash(p))
			if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(f, b, 0o644); err != nil {
				return "", err
			}
		}
		if _, err := vmDocker(ctx, "build", "--platform", "linux/"+runtime.GOARCH,
			"--label", "cloudburrow.dev/owned=true", "--label", "cloudburrow.dev/gobgp=v3.37.0", "-t", ref, dir); err != nil {
			return "", fmt.Errorf("build the GoBGP image: %w", err)
		}
	}
	if out, err := hostdocker.CommandContext(ctx, "kind", "load", "docker-image", ref, "--name", b.cfg.ClusterName()).CombinedOutput(); err != nil {
		return "", fmt.Errorf("load the GoBGP image into the cluster: %w: %s", err, vmTail(string(out), 3))
	}
	b.built[ref] = true
	return ref, nil
}

// ikeState reads a tunnel endpoint's cbvpnd state file (through the vpc
// container: the daemon's image has no shell) and returns its tunnel's.
func (b *routerSpeakers) ikeState(ctx context.Context, pod string) (compute.IKEState, error) {
	out, err := b.svc.vms.kubectl(ctx, "exec", pod, "-c", "vpc", "--", "cat", "/run/cbvpn/state.json")
	if err != nil {
		return compute.IKEState{}, err
	}
	return parseIKEState(out)
}

// parseIKEState is the one tunnel of a cbvpnd state file.
func parseIKEState(raw string) (compute.IKEState, error) {
	var st ipsec.State
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return compute.IKEState{}, err
	}
	for _, t := range st.Tunnels {
		return compute.IKEState{Status: t.Status, Detail: t.Detail, Remote: t.Remote, IKE: t.IKE, ESP: t.ESP,
			InPackets: t.InPackets, OutPackets: t.OutPackets, InBytes: t.InBytes, OutBytes: t.OutBytes}, nil
	}
	return compute.IKEState{}, errors.New("no tunnel in cbvpnd's state")
}

// gobgp runs the GoBGP CLI in pod's gobgpd container.
func (b *routerSpeakers) gobgp(ctx context.Context, pod string, args ...string) (string, error) {
	return b.svc.vms.kubectl(ctx, append([]string{"exec", pod, "-c", "bgp", "--", "/usr/bin/gobgp"}, args...)...)
}

// speak puts sp's prefixes in its RIB and reads its sessions.
func (b *routerSpeakers) speak(ctx context.Context, pod string, sp compute.BGPSpeaker) (compute.BGPState, error) {
	if err := b.syncPrefixSets(ctx, pod, sp); err != nil {
		return compute.BGPState{}, err
	}
	rib, err := b.gobgp(ctx, pod, "global", "rib", "-a", "ipv4", "-j")
	if err != nil {
		return compute.BGPState{}, fmt.Errorf("read %s's RIB: %w", pod, err)
	}
	have := localPrefixes(rib)
	for _, p := range sp.Advertise {
		if !have[p] {
			if _, err := b.gobgp(ctx, pod, "global", "rib", "add", "-a", "ipv4", p, "nexthop", sp.BGPAddr()); err != nil {
				return compute.BGPState{}, fmt.Errorf("advertise %s from %s: %w", p, pod, err)
			}
		}
		delete(have, p)
	}
	for p := range have {
		_, _ = b.gobgp(ctx, pod, "global", "rib", "del", "-a", "ipv4", p)
	}
	nj, err := b.gobgp(ctx, pod, "neighbor", "-j")
	if err != nil {
		return compute.BGPState{}, fmt.Errorf("read %s's sessions: %w", pod, err)
	}
	ns := parseNeighbors(nj)
	var logs string
	for i, n := range ns {
		if n.State != 6 {
			if strings.Contains(sp.Config, "auth-password") {
				if logs == "" {
					logs, _ = b.svc.vms.kubectl(ctx, "logs", pod, "-c", "bgp", "--tail", "200")
				}
				ns[i].MD5Failed = md5Failed(logs, n.Address)
			}
			continue
		}
		adj, err := b.gobgp(ctx, pod, "neighbor", n.Address, "adj-in", "-a", "ipv4", "-j")
		if err != nil {
			return compute.BGPState{}, fmt.Errorf("read what %s advertised: %w", n.Address, err)
		}
		ns[i].Learned = parseRoutes(adj)
		// What the session sends the peer, after the export policy
		// (listBgpRoutes' ADVERTISED routes, #2383 round 4).
		out, err := b.gobgp(ctx, pod, "neighbor", n.Address, "adj-out", "-a", "ipv4", "-j")
		if err != nil {
			return compute.BGPState{}, fmt.Errorf("read what %s is advertised: %w", n.Address, err)
		}
		ns[i].Advertised = parseRoutes(out)
	}
	return compute.BGPState{Neighbors: ns}, nil
}

// md5Failed is whether gobgpd's log says it could not set address's MD5
// key.
func md5Failed(logs, address string) bool {
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, `"failed to set md5"`) && strings.Contains(l, `"Key":"`+address+`"`) {
			return true
		}
	}
	return false
}

// gobgpPath is one path of `gobgp ... rib -j` or `adj-in -j`.
type gobgpPath struct {
	Neighbor string `json:"neighbor-ip"`
	Attrs    []struct {
		Type        int      `json:"type"`
		Value       *int     `json:"value"`
		NextHop     string   `json:"nexthop"`
		Metric      *int64   `json:"metric"`
		Communities []uint32 `json:"communities"`
		ASPaths     []struct {
			ASNs []uint32 `json:"asns"`
		} `json:"as_paths"`
	} `json:"attrs"`
}

// localPrefixes are the prefixes of a RIB that gobgpd was given (no peer
// advertised them).
func localPrefixes(ribJSON string) map[string]bool {
	var rib map[string][]gobgpPath
	_ = json.Unmarshal([]byte(ribJSON), &rib)
	out := map[string]bool{}
	for p, paths := range rib {
		for _, x := range paths {
			if x.Neighbor == "" || x.Neighbor == "<nil>" {
				out[p] = true
			}
		}
	}
	return out
}

// parseRoutes are the routes of `gobgp neighbor ADDR adj-in -j`.
func parseRoutes(adjJSON string) []compute.BGPRoute {
	var rib map[string][]gobgpPath
	_ = json.Unmarshal([]byte(adjJSON), &rib)
	var out []compute.BGPRoute
	for p, paths := range rib {
		for _, x := range paths {
			r := compute.BGPRoute{Prefix: p, MED: -1, Origin: -1}
			for _, a := range x.Attrs {
				switch a.Type {
				case 1:
					if a.Value != nil {
						r.Origin = *a.Value
					}
				case 2:
					for _, seg := range a.ASPaths {
						r.ASPath = append(r.ASPath, seg.ASNs...)
					}
				case 3:
					r.NextHop = a.NextHop
				case 4:
					if a.Metric != nil {
						r.MED = *a.Metric
					}
				case 8:
					r.Communities = append(r.Communities, a.Communities...)
				}
			}
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Prefix != out[j].Prefix {
			return out[i].Prefix < out[j].Prefix
		}
		return out[i].NextHop < out[j].NextHop
	})
	return out
}

// parseNeighbors are the sessions of `gobgp neighbor -j`.
func parseNeighbors(neighborJSON string) []compute.BGPNeighbor {
	var list []struct {
		State struct {
			Address string `json:"neighbor_address"`
			Session int    `json:"session_state"`
		} `json:"state"`
		Conf struct {
			Address string `json:"neighbor_address"`
		} `json:"conf"`
		Timers struct {
			State struct {
				Uptime struct {
					Seconds int64 `json:"seconds"`
				} `json:"uptime"`
			} `json:"state"`
		} `json:"timers"`
	}
	_ = json.Unmarshal([]byte(neighborJSON), &list)
	var out []compute.BGPNeighbor
	for _, n := range list {
		a := n.Conf.Address
		if a == "" {
			a = n.State.Address
		}
		nb := compute.BGPNeighbor{Address: a, State: n.State.Session}
		if nb.State == 0 {
			nb.State = 1
		}
		if nb.State == 6 && n.Timers.State.Uptime.Seconds > 0 {
			nb.Up = time.Unix(n.Timers.State.Uptime.Seconds, 0)
		}
		out = append(out, nb)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out
}

// endpointDial connects, from inside tunnel's endpoint pod and from
// source (an address the endpoint holds on its loopback), to addr: Cloud
// DNS's query to a forwarding target on an on-premises network, which
// leaves through vpn0 and the tunnel (#2383, round 2, vpnipsec.go). The
// connection carries DNS messages framed as over TCP (RFC 1035 4.2.2);
// each goes to the target as a UDP datagram, as Cloud DNS forwards, so a
// target whose answer cannot come back still sees the query (a TCP
// handshake would not complete).
func (s *computeService) endpointDial(ctx context.Context, tunnel, source, addr string) (net.Conn, error) {
	api, vms := s.API(), s.vms
	if api == nil || vms == nil {
		return nil, errors.New("no VMs run here")
	}
	pod := ""
	for _, sp := range api.BGPSpeakers() {
		if sp.Key == tunnel {
			pod = bgpPodName(sp)
		}
	}
	if pod == "" {
		return nil, fmt.Errorf("the tunnel %s has no endpoint", tunnel)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	bg, cancel := context.WithCancel(ctx)
	in, out, wait, err := k8s.New(vms.cfg.KubeconfigPath(), "", vms.ns()).Duplex(bg, "exec", "-i", pod, "-c", "vpc",
		"--", "perl", "-e", dnsUDPRelayFromScript, host, port, source)
	if err != nil {
		cancel()
		return nil, err
	}
	go func() { _ = wait() }()
	return &execConn{in: in, out: out, cancel: cancel, remote: addr}, nil
}

// dnsUDPRelayFromScript reads DNS messages framed with their 2-byte
// length from stdin, sends each to ARGV[0]:ARGV[1] over UDP from the
// address ARGV[2], and writes the datagrams that come back, framed, to
// stdout; it ends when stdin does.
const dnsUDPRelayFromScript = `use IO::Socket::INET; use IO::Select; binmode STDIN; binmode STDOUT; $|=1;
my $s=IO::Socket::INET->new(PeerAddr=>$ARGV[0],PeerPort=>$ARGV[1],LocalAddr=>$ARGV[2],Proto=>"udp") or die "socket: $!";
my $sel=IO::Select->new(\*STDIN,$s); my $buf="";
while(my @r=$sel->can_read){for my $h(@r){
 if($h==$s){my $d; defined(recv($s,$d,65535,0)) or next; syswrite(STDOUT,pack("n",length $d).$d) or exit 0; next}
 my $d; my $n=sysread(STDIN,$d,65536); exit 0 if !$n; $buf.=$d;
 while(length($buf)>=2){my $l=unpack("n",$buf); last if length($buf)<2+$l; send($s,substr($buf,2,$l),0); $buf=substr($buf,2+$l)}}}`
