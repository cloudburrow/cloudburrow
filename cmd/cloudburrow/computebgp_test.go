package main

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// gobgp v3.37.0's output, as `gobgp neighbor -j`, `gobgp neighbor ADDR
// adj-in -a ipv4 -j` and `gobgp global rib -a ipv4 -j` printed it for an
// established session (trimmed of capabilities).
const (
	gobgpNeighborJSON = `[{"conf":{"local_asn":64512,"neighbor_address":"172.29.77.11","peer_asn":65001,"type":1},"state":{"local_asn":64512,"neighbor_address":"172.29.77.11","peer_asn":65001,"type":1,"session_state":6,"router_id":"172.29.77.11"},"timers":{"config":{"connect_retry":120,"hold_time":60,"keepalive_interval":20},"state":{"keepalive_interval":20,"negotiated_hold_time":60,"uptime":{"seconds":1795364266},"downtime":{"seconds":1795364266}}}},{"conf":{"neighbor_address":"172.29.77.12","peer_asn":65002},"state":{"session_state":3},"timers":{"state":{}}}]`
	gobgpAdjInJSON    = `{"192.168.77.0/24":[{"nlri":{"prefix":"192.168.77.0/24"},"age":1795364270,"best":false,"attrs":[{"type":1,"value":2},{"type":2,"as_paths":[{"segment_type":2,"num":1,"asns":[65001]}]},{"type":3,"nexthop":"172.29.77.11"},{"type":4,"metric":50}],"stale":false,"source-id":"172.29.77.11","neighbor-ip":"172.29.77.11"}]}`
	gobgpRIBJSON      = `{"10.128.0.0/20":[{"nlri":{"prefix":"10.128.0.0/20"},"age":1795364270,"best":true,"attrs":[{"type":1,"value":2},{"type":3,"nexthop":"172.29.77.10"}],"stale":false}],"192.168.77.0/24":[{"nlri":{"prefix":"192.168.77.0/24"},"best":true,"attrs":[{"type":3,"nexthop":"172.29.77.11"}],"source-id":"172.29.77.11","neighbor-ip":"172.29.77.11"}]}`
)

func TestGoBGPOutputParsed(t *testing.T) {
	ns := parseNeighbors(gobgpNeighborJSON)
	if len(ns) != 2 || ns[0].Address != "172.29.77.11" || ns[0].State != 6 || ns[0].Up.Unix() != 1795364266 ||
		ns[1].State != 3 || !ns[1].Up.IsZero() {
		t.Fatalf("neighbors: %+v", ns)
	}
	rs := parseRoutes(gobgpAdjInJSON)
	if len(rs) != 1 || rs[0].Prefix != "192.168.77.0/24" || rs[0].NextHop != "172.29.77.11" || rs[0].MED != 50 ||
		len(rs[0].ASPath) != 1 || rs[0].ASPath[0] != 65001 {
		t.Fatalf("routes: %+v", rs)
	}
	if rs[0].Origin != 2 {
		t.Fatalf("origin: %+v", rs)
	}
	// Communities (type 8), as gobgp v3 prints them (#2383, round 4).
	if rs := parseRoutes(`{"10.9.0.0/16":[{"attrs":[{"type":1,"value":0},{"type":8,"communities":[4259840100]},{"type":3,"nexthop":"10.1.1.1"}]}]}`); rs[0].Origin != 0 ||
		len(rs[0].Communities) != 1 || rs[0].Communities[0] != 65000<<16|100 {
		t.Fatalf("communities: %+v", rs)
	}
	if rs := parseRoutes(`{"10.0.0.0/8":[{"attrs":[{"type":3,"nexthop":"10.1.1.1"}]}]}`); rs[0].MED != -1 || rs[0].Origin != -1 {
		t.Fatalf("no MED: %+v", rs)
	}
	if !md5Failed(`{"Err":"protocol not available","Key":"172.29.77.11","Topic":"Peer","level":"warning","msg":"failed to set md5"}`, "172.29.77.11") {
		t.Fatal("an MD5 failure not seen")
	}
	if lp := localPrefixes(gobgpRIBJSON); len(lp) != 1 || !lp["10.128.0.0/20"] {
		t.Fatalf("local prefixes: %v", lp)
	}
}

// TestBGPSpeakerPod: the pod joins the segment with the VM image's vpc
// agent and runs gobgpd beside it from the Secret, named for the
// configuration so a change makes a new pod.
func TestBGPSpeakerPod(t *testing.T) {
	sp := compute.BGPSpeaker{Key: "projects/p/regions/r/routers/r1/if0", Token: "bgp0123456789abcdef01234567", IP: "10.128.0.250", Config: "[global.config]\n"}
	name := bgpPodName(sp)
	if !strings.HasPrefix(name, "cb-bgp-0123456789-") || len(name) > 63 {
		t.Fatalf("pod name %q", name)
	}
	sp2 := sp
	sp2.Config += "x"
	if bgpPodName(sp2) == name {
		t.Fatal("a new configuration keeps the pod")
	}
	var pod struct {
		Spec struct {
			Containers []struct {
				Name, Image string
				Command     []string
				Args        []string
				Env         []map[string]string
			}
			Volumes []struct {
				Secret struct {
					SecretName string `json:"secretName"`
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(bgpPodManifest("ns", name, sp, "vm:1", gobgpImageRef(), "http://h/cloudburrow/guest/"+sp.Token)), &pod); err != nil {
		t.Fatal(err)
	}
	c := pod.Spec.Containers
	if len(c) != 2 || c[0].Command[0] != "/usr/lib/cloudburrow/vpc" || c[0].Env[1]["value"] != sp.IP ||
		c[1].Image != gobgpImageRef() || strings.Join(c[1].Args, " ") != "-f /etc/gobgp/gobgpd.toml -t toml --api-hosts 127.0.0.1:50051" ||
		pod.Spec.Volumes[0].Secret.SecretName != name {
		t.Fatalf("pod: %+v", pod.Spec)
	}
	if !strings.Contains(bgpSecretManifest("ns", name, sp), `"gobgpd.toml":"[global.config]\n"`) {
		t.Fatal("secret lacks the configuration")
	}
	if !strings.Contains(gobgpDockerfile, "@sha256:") || !strings.Contains(gobgpDockerfile, "cmd/gobgp@v3.37.0") ||
		!strings.Contains(gobgpDockerfile, "go mod download github.com/osrg/gobgp/v3@v3.37.0") {
		t.Fatal("the GoBGP build is not pinned")
	}
}

// TestGoBGPPatches: gobgpd is built from v3.37.0 with CloudBurrow's
// patches applied, which are in the image's build context and its tag.
// 0001 makes a session in its routine idle hold take a peer's connection
// (main run 47643502032, gke 2/26 and vpcvms 13/17: Cloud Router's and
// the site's gobgpd each closed the other's connections in Idle for 5
// minutes, in antiphase).
func TestGoBGPPatches(t *testing.T) {
	ctx := gobgpBuildContext()
	p := string(ctx["gobgp-patches/0001-accept-a-connection-in-idle-hold.patch"])
	if !strings.Contains(p, "\n--- a/pkg/server/fsm.go\n+++ b/pkg/server/fsm.go\n") ||
		!strings.Contains(p, "return bgp.BGP_FSM_ACTIVE, newfsmStateReason(fsmNewConnection, nil, nil)") ||
		!strings.Contains(p, "fsm.idleHoldTime <= holdtimeIdle") {
		t.Fatalf("the idle hold patch: %q", p)
	}
	if len(ctx["cbvpnd/internal/ipsec/daemon.go"]) == 0 {
		t.Fatal("cbvpnd's sources are not in the build context")
	}
	if !strings.Contains(string(ctx["gobgp-patches/apply/main.go"]), "func applyPatch(") || ctx["gobgp-patches/apply/main_test.go"] != nil {
		t.Fatal("the patches' applier is not in the build context, or its test is")
	}
	if !strings.Contains(gobgpDockerfile, "COPY gobgp-patches /patches") ||
		!strings.Contains(gobgpDockerfile, "go run /patches/apply/main.go -dir /gobgp /patches/*.patch") ||
		!strings.Contains(gobgpDockerfile, "go build -ldflags=-s -o /go/bin/gobgpd ./cmd/gobgpd") {
		t.Fatalf("the Dockerfile does not build a patched gobgpd: %s", gobgpDockerfile)
	}
	// The tag follows the patches.
	ref := gobgpImageRef()
	saved := gobgpPatchFiles
	gobgpPatchFiles = fstest.MapFS{}
	defer func() { gobgpPatchFiles = saved }()
	if gobgpImageRef() == ref {
		t.Fatal("the image's tag does not hash the patches")
	}
}

// A speaker whose peers are advertised other prefixes keeps its pod: the
// prefix sets' entries change in the running gobgpd (PR #2456's run
// 47207823942, vpcvms 5 and 10: a new pod left the on-premises site's
// session IDLE).
func TestBGPSpeakerPodKeepsItsSessionsAcrossAdvertisements(t *testing.T) {
	cfg := func(prefixes ...string) string {
		var b strings.Builder
		b.WriteString("[global.config]\n  as = 64512\n  router-id = \"169.254.88.1\"\n")
		b.WriteString("[[neighbors]]\n  [neighbors.config]\n    neighbor-address = \"169.254.88.2\"\n    peer-as = 65088\n")
		b.WriteString("[[defined-sets.neighbor-sets]]\n  neighbor-set-name = \"peer0\"\n  neighbor-info-list = [\"169.254.88.2/32\"]\n")
		b.WriteString("[[defined-sets.prefix-sets]]\n  prefix-set-name = \"peer0\"\n")
		for _, p := range prefixes {
			b.WriteString("  [[defined-sets.prefix-sets.prefix-list]]\n    ip-prefix = \"" + p + "\"\n    masklength-range = \"" + p[strings.Index(p, "/")+1:] + ".." + p[strings.Index(p, "/")+1:] + "\"\n")
		}
		b.WriteString("[[policy-definitions]]\n  name = \"advertise\"\n  [[policy-definitions.statements]]\n    name = \"peer0\"\n")
		return b.String()
	}
	sp := compute.BGPSpeaker{Token: "bgp0123456789abcdef01234567", IP: "10.88.1.250", Config: cfg("10.88.1.0/24")}
	sp2 := sp
	sp2.Config = cfg("10.88.1.0/24", "35.199.192.0/19")
	if bgpPodName(sp) != bgpPodName(sp2) {
		t.Fatal("a new advertisement makes a new pod")
	}
	if sc := bgpSessionConfig(sp2.Config); strings.Contains(sc, "ip-prefix") || !strings.Contains(sc, "prefix-set-name = \"peer0\"") || !strings.Contains(sc, "[[policy-definitions]]") {
		t.Fatalf("the sessions' configuration:\n%s", sc)
	}
	sets := bgpPrefixSets(sp2.Config)
	if len(sets) != 1 || sets["peer0"]["35.199.192.0/19"] != "19..19" || sets["peer0"]["10.88.1.0/24"] != "24..24" {
		t.Fatalf("prefix sets: %v", sets)
	}
	if n := bgpSetNeighbors(sp2.Config); n["peer0"] != "169.254.88.2" {
		t.Fatalf("set neighbors: %v", n)
	}
	have := parsePrefixSets(`[{"defined_type":0,"name":"peer0","prefixes":[{"ip_prefix":"10.88.1.0/24","mask_length_min":24,"mask_length_max":24}]}]`)
	if have["peer0"]["10.88.1.0/24"] != "24..24" {
		t.Fatalf("gobgp's prefix sets: %v", have)
	}
	// A new peer is a new session: a new pod.
	sp3 := sp
	sp3.Config = strings.Replace(sp.Config, "[[defined-sets", "[[neighbors]]\n  [neighbors.config]\n    neighbor-address = \"169.254.88.6\"\n[[defined-sets", 1)
	if bgpPodName(sp3) == bgpPodName(sp) {
		t.Fatal("a new peer keeps the pod")
	}
}
