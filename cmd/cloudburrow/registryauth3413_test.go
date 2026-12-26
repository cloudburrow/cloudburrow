package main

import (
	"fmt"
	"strings"
	"testing"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/registry"
)

// TestRegistryNodePullKey (#3413): a cluster node's pull through the
// mirror is the cluster's own only with the node pull key, which `up`
// derives from the instance's key (the same at every start, another for
// another instance) and writes into every node's hosts.toml as a header
// of the registry's host; with no credentials there is no key, and the
// hosts.toml names none.
func TestRegistryNodePullKey(t *testing.T) {
	defer registry.UseNodePullKey("")
	defer runadapter.UseRegistryAuth(nil)
	defer runadapter.UseAnonymousHolds(nil)
	a, err := metadata.LoadOrCreate(t.TempDir(), "node-pull-a", "http://127.0.0.1:1/token")
	if err != nil {
		t.Fatal(err)
	}
	b, err := metadata.LoadOrCreate(t.TempDir(), "node-pull-b", "http://127.0.0.1:1/token")
	if err != nil {
		t.Fatal(err)
	}
	ka, kb := registryNodePullKey(a), registryNodePullKey(b)
	if ka == "" || ka != registryNodePullKey(a) || ka == kb {
		t.Fatalf("node pull keys: a %q (again %q), b %q; want a stable key per instance", ka, registryNodePullKey(a), kb)
	}
	if registryNodePullKey(nil) != "" {
		t.Error("a key without credentials")
	}
	useRegistryAuth(nil, a)
	if registry.NodePullKey() != ka {
		t.Fatalf("useRegistryAuth set the node pull key %q; want the instance's", registry.NodePullKey())
	}
	const addr = "172.18.0.1:20400"
	hosts := registryMirrorHosts(addr)
	for _, want := range []string{
		`server = "http://` + addr + `"`,
		`[host."http://` + addr + `"]`,
		`capabilities = ["pull", "resolve"]`,
		`[host."http://` + addr + `".header]`,
		fmt.Sprintf("%s = [%q]", registry.NodePullHeader, ka),
	} {
		if !strings.Contains(hosts, want) {
			t.Errorf("hosts.toml lacks %q:\n%s", want, hosts)
		}
	}
	// The script that writes it quotes it in single quotes.
	if strings.Contains(hosts, "'") {
		t.Errorf("hosts.toml has a single quote: %s", hosts)
	}
	registry.UseNodePullKey("")
	if strings.Contains(registryMirrorHosts(addr), "header") {
		t.Error("a header without a node pull key")
	}
	// The mirror hosts give each Artifact Registry location the same.
	registry.UseNodePullKey(ka)
	if got := mirrorHosts("172.18.0.1:20500", false, addr)["us-central1-docker.pkg.dev"]; !strings.Contains(got, ka) {
		t.Errorf("Artifact Registry's hosts.toml through the image mirror lacks the key: %s", got)
	}
}
