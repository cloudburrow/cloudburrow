package repo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Google's google-compute-engine-*-stable repositories list only the guest
// agent's newest version, so a pin installed through the index broke every
// debian-12 VM image build once Google published the next one (#2254). The
// VM image Dockerfiles fetch each pinned file by its own URL and check its
// SHA-256, and dependencies.json's computeGuest.guestAgent.pinnedFiles,
// which tools/depcheck checks daily against the repositories, records the
// same files: this keeps the two the same, both ways.
func TestGuestAgentPinsMatchTheDockerfiles(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "dependencies.json"))
	if err != nil {
		t.Fatal(err)
	}
	var deps struct {
		Components struct {
			ComputeGuest struct {
				GuestAgent struct {
					UpdateFeed  string `json:"updateFeed"`
					PinnedFiles map[string]struct {
						Dockerfile, Package, Version, URL, SHA256, Index string
					} `json:"pinnedFiles"`
				} `json:"guestAgent"`
			} `json:"computeGuest"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &deps); err != nil {
		t.Fatal(err)
	}
	ga := deps.Components.ComputeGuest.GuestAgent
	if ga.UpdateFeed != "google-package-index" {
		t.Errorf("computeGuest.guestAgent.updateFeed = %q, want google-package-index (tools/depcheck's pinned-file check)", ga.UpdateFeed)
	}
	want := map[string]bool{"debian12-amd64": true, "debian12-arm64": true, "rocky9-x86_64": true, "rocky9-aarch64": true}
	for k := range want {
		if _, ok := ga.PinnedFiles[k]; !ok {
			t.Errorf("computeGuest.guestAgent.pinnedFiles has no %s", k)
		}
	}
	argRE := regexp.MustCompile(`(?m)^ARG (GUEST_AGENT_[A-Z0-9_]+)=(\S+)$`)
	args := map[string]map[string]string{}
	for _, df := range []string{"internal/service/compute/guest/Dockerfile.debian", "internal/service/compute/guest/Dockerfile.rocky"} {
		b, err := os.ReadFile(filepath.Join(root, df))
		if err != nil {
			t.Fatal(err)
		}
		args[df] = map[string]string{}
		for _, m := range argRE.FindAllStringSubmatch(string(b), -1) {
			args[df][m[1]] = m[2]
		}
	}
	used := map[string]bool{}
	for k, f := range ga.PinnedFiles {
		if !want[k] {
			t.Errorf("computeGuest.guestAgent.pinnedFiles has %s, which no VM image builds", k)
			continue
		}
		family, arch, _ := strings.Cut(k, "-")
		a := args[f.Dockerfile]
		if a == nil {
			t.Errorf("%s: dockerfile %q is not a VM image Dockerfile", k, f.Dockerfile)
			continue
		}
		if f.Package != "google-guest-agent" || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(f.SHA256) {
			t.Errorf("%s: package %q sha256 %q, want google-guest-agent and 64 hex digits", k, f.Package, f.SHA256)
		}
		sumArg := "GUEST_AGENT_SHA256_" + strings.ToUpper(arch)
		used[f.Dockerfile+" "+sumArg] = true
		if a[sumArg] != f.SHA256 {
			t.Errorf("%s: %s has %s=%q; dependencies.json has %q", k, f.Dockerfile, sumArg, a[sumArg], f.SHA256)
		}
		var wantURL, wantIndex string
		switch family {
		case "debian12":
			md5Arg := "GUEST_AGENT_MD5_" + strings.ToUpper(arch)
			used[f.Dockerfile+" "+md5Arg] = true
			if a["GUEST_AGENT_VERSION"] != f.Version {
				t.Errorf("%s: %s has GUEST_AGENT_VERSION=%q; dependencies.json has %q", k, f.Dockerfile, a["GUEST_AGENT_VERSION"], f.Version)
			}
			wantURL = "https://packages.cloud.google.com/apt/pool/google-compute-engine-bookworm-stable/google-guest-agent_" +
				a["GUEST_AGENT_VERSION"] + "_" + arch + "_" + a[md5Arg] + ".deb"
			wantIndex = "https://packages.cloud.google.com/apt/dists/google-compute-engine-bookworm-stable/main/binary-" + arch + "/Packages"
		case "rocky9":
			_, rpmVersion, _ := strings.Cut(f.Version, ":")
			if a["GUEST_AGENT_RPM_VERSION"] != rpmVersion {
				t.Errorf("%s: %s has GUEST_AGENT_RPM_VERSION=%q; dependencies.json has %q", k, f.Dockerfile, a["GUEST_AGENT_RPM_VERSION"], f.Version)
			}
			repo := "https://packages.cloud.google.com/yum/repos/google-compute-engine-el9-" + arch + "-stable"
			wantURL = repo + "/Packages/" + a[sumArg] + "-google-guest-agent-" + a["GUEST_AGENT_RPM_VERSION"] + "." + arch + ".rpm"
			wantIndex = repo + "/repodata/repomd.xml"
		}
		if f.URL != wantURL {
			t.Errorf("%s: dependencies.json url %q; the Dockerfile fetches %q", k, f.URL, wantURL)
		}
		if f.Index != wantIndex {
			t.Errorf("%s: dependencies.json index %q, want %q", k, f.Index, wantIndex)
		}
	}
	for df, a := range args {
		for name := range a {
			if (strings.HasPrefix(name, "GUEST_AGENT_SHA256_") || strings.HasPrefix(name, "GUEST_AGENT_MD5_")) && !used[df+" "+name] {
				t.Errorf("%s pins %s, which no dependencies.json pinnedFiles entry records", df, name)
			}
		}
	}
}
