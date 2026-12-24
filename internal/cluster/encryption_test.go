package cluster

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestLoadOrCreateEncryptionKey (#3385): the key is 32 random bytes,
// owner-only, made once, and adopted from the node when the state has none.
func TestLoadOrCreateEncryptionKey(t *testing.T) {
	dir := t.TempDir()
	k, err := LoadOrCreateEncryptionKey(dir, "")
	if err != nil || !validKey(k) {
		t.Fatalf("new key = %q, %v", k, err)
	}
	path := filepath.Join(dir, EncryptionKeyFileName)
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %v, %v; want 0600", fi, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := LoadOrCreateEncryptionKey(dir, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil || again != k {
		t.Fatalf("second load = %q, %v; want the kept key", again, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("a loaded key file is left %v; want 0600", fi.Mode().Perm())
	}
	adopt := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	if got, err := LoadOrCreateEncryptionKey(t.TempDir(), adopt); err != nil || got != adopt {
		t.Errorf("adopted = %q, %v; want the node's key", got, err)
	}
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, EncryptionKeyFileName), []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateEncryptionKey(bad, ""); err == nil {
		t.Error("a malformed key file was accepted")
	}
}

func TestEncryptionConfigRoundTrip(t *testing.T) {
	a := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	b := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("b", 32)))
	cfg := encryptionConfig([]string{a, b})
	for _, want := range []string{"kind: EncryptionConfiguration", "- secrets", "- secretbox:", "name: key1", "name: key2", "- identity: {}"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config lacks %q:\n%s", want, cfg)
		}
	}
	if strings.Index(cfg, "secretbox") > strings.Index(cfg, "identity") {
		t.Error("identity is not last: new Secrets would be written unencrypted")
	}
	if got := configKeys(cfg); len(got) != 2 || got[0] != a || got[1] != b {
		t.Errorf("configKeys = %v", got)
	}
	if p := configPath(cfg); !strings.HasPrefix(p, "/etc/kubernetes/pki/cloudburrow-encryption-") || p == configPath(encryptionConfig([]string{b})) {
		t.Errorf("configPath = %q; want a per-content name in /etc/kubernetes/pki", p)
	}
}

func TestPlaintextKeys(t *testing.T) {
	kvs := []etcdKV{
		{Key: []byte("/registry/secrets/ns/plain"), Value: []byte("k8s\x00\n\x0c\n\x02v1\x12\x06Secret")},
		{Key: []byte("/registry/secrets/ns/sealed"), Value: []byte(encryptedPrefix + "key1:...")},
		{Key: []byte("/registry/secrets/a/b"), Value: []byte("k8s\x00")},
		{Key: []byte("/registry/secrets/odd"), Value: []byte("x")},
	}
	if got := plaintextKeys(kvs); strings.Join(got, ",") != "a/b,ns/plain" {
		t.Errorf("plaintextKeys = %v", got)
	}
}

func TestSecretsList(t *testing.T) {
	get := `{"items":[{"metadata":{"namespace":"ns","name":"plain"},"data":{"k":"dg=="}},{"metadata":{"namespace":"ns","name":"other"}}]}`
	b, err := secretsList(get, []string{"ns/plain", "ns/gone"})
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Kind  string            `json:"kind"`
		Items []json.RawMessage `json:"items"`
	}
	if json.Unmarshal(b, &list) != nil || list.Kind != "List" || len(list.Items) != 1 || !strings.Contains(string(list.Items[0]), `"plain"`) {
		t.Errorf("secretsList = %s", b)
	}
	if b, err := secretsList(get, []string{"ns/gone"}); b != nil || err != nil {
		t.Errorf("nothing listed = %s, %v; want nil", b, err)
	}
}

func TestWithheldKeepsOutputOutOfErrors(t *testing.T) {
	out := `{"kvs":[{"value":"c2VjcmV0"}]}`
	err := withheld(out, errors.New("kubectl exec: exit status 1: "+out))
	if strings.Contains(err.Error(), "c2VjcmV0") || !strings.Contains(err.Error(), "exit status 1") {
		t.Errorf("withheld = %v", err)
	}
	if err := withheld("", errors.New("boom: stderr")); err.Error() != "boom: stderr" {
		t.Errorf("withheld changed an error without output: %v", err)
	}
}

// encFake is a node and its etcd: the API server's manifest, which
// RunInput's apply rewrites, and the Secrets etcd holds, which a replace
// encrypts.
type encFake struct {
	mu        sync.Mutex
	node      string
	active    string // the configuration the manifest names
	running   string // the path the running API server was started with
	restartIn int    // polls until the API server runs the new flag
	etcd      map[string]bool
	replaced  int
	stdin     []string
	commands  []string
}

func (f *encFake) Run(_ context.Context, name string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := name + " " + strings.Join(args, " ")
	f.commands = append(f.commands, cmd)
	switch {
	case strings.HasPrefix(cmd, "kind get nodes"):
		return f.node + "\n", nil
	case strings.Contains(cmd, activeConfigScript):
		return f.active, nil
	case strings.Contains(cmd, runningScript):
		if f.restartIn > 0 {
			f.restartIn--
			return "", nil
		}
		return "kube-apiserver --advertise-address=172.18.0.2 --encryption-provider-config=" + f.running + " --etcd-servers=x\n", nil
	case strings.Contains(cmd, "get --raw /readyz"):
		return "ok", nil
	case strings.Contains(cmd, "etcdctl"):
		var kvs []map[string]any
		for k, enc := range f.etcd {
			v := "k8s\x00plain"
			if enc {
				v = encryptedPrefix + "key1:x"
			}
			kvs = append(kvs, map[string]any{"key": []byte("/registry/secrets/" + k), "value": []byte(v)})
		}
		b, _ := json.Marshal(map[string]any{"kvs": kvs})
		return string(b), nil
	case strings.Contains(cmd, "get secrets --all-namespaces -o json"):
		var items []map[string]any
		for k := range f.etcd {
			ns, n, _ := strings.Cut(k, "/")
			items = append(items, map[string]any{"metadata": map[string]any{"namespace": ns, "name": n}})
		}
		b, _ := json.Marshal(map[string]any{"items": items})
		return string(b), nil
	}
	return "", errors.New("unexpected command " + cmd)
}

func (f *encFake) RunInput(_ context.Context, stdin []byte, name string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := name + " " + strings.Join(args, " ")
	f.commands = append(f.commands, cmd)
	f.stdin = append(f.stdin, string(stdin))
	switch {
	case strings.Contains(cmd, applyConfigScript):
		path := args[len(args)-1]
		if f.running == path {
			return "", nil
		}
		f.active, f.running = string(stdin), path
		f.restartIn = 2
		return "changed\n", nil
	case strings.HasSuffix(cmd, "replace -f -"):
		var list struct {
			Items []struct {
				Metadata struct{ Namespace, Name string } `json:"metadata"`
			} `json:"items"`
		}
		if err := json.Unmarshal(stdin, &list); err != nil {
			return "", err
		}
		for _, it := range list.Items {
			f.etcd[it.Metadata.Namespace+"/"+it.Metadata.Name] = true
			f.replaced++
		}
		return "", nil
	}
	return "", errors.New("unexpected input command " + cmd)
}

// TestEncryptSecretsUpgradesACluster: a cluster an earlier version made
// (no configuration, Secrets in plain form) is configured, waited for and
// rewritten; the key reaches the node only on stdin; a second run changes
// nothing.
func TestEncryptSecretsUpgradesACluster(t *testing.T) {
	f := &encFake{node: "cloudburrow-enc-control-plane", etcd: map[string]bool{"default/cb-secret-1": false, "kube-system/bootstrap": false, "ns/done": true}}
	c := newTestCluster(t, f, "cloudburrow-enc")
	dir := t.TempDir()
	msg, err := c.EncryptSecrets(context.Background(), dir, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "encrypted at rest") || !strings.Contains(msg, "2 stored before") {
		t.Errorf("message = %q", msg)
	}
	for k, enc := range f.etcd {
		if !enc {
			t.Errorf("%s still stored unencrypted", k)
		}
	}
	key, err := LoadOrCreateEncryptionKey(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := configKeys(f.active); len(got) != 1 || got[0] != key {
		t.Errorf("node configuration keys = %v; want the state's key", got)
	}
	for _, cmd := range f.commands {
		if strings.Contains(cmd, key) {
			t.Errorf("the key is on a command line: %.80s", cmd)
		}
	}
	// Again: nothing to do, no restart.
	before := f.replaced
	msg, err = c.EncryptSecrets(context.Background(), dir, time.Minute)
	if err != nil || msg != "" || f.replaced != before {
		t.Errorf("second run = %q, %v (replaced %d more)", msg, err, f.replaced-before)
	}
}

// TestEncryptSecretsKeepsTheNodesKey: a node's key the state directory
// lacks is adopted, and one that differs is kept for decryption, after the
// state's.
func TestEncryptSecretsKeepsTheNodesKey(t *testing.T) {
	nodeKey := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("n", 32)))
	f := &encFake{node: "cloudburrow-enc-control-plane", active: encryptionConfig([]string{nodeKey}), etcd: map[string]bool{}}
	c := newTestCluster(t, f, "cloudburrow-enc")
	dir := t.TempDir()
	if _, err := c.EncryptSecrets(context.Background(), dir, time.Minute); err != nil {
		t.Fatal(err)
	}
	if k, _ := LoadOrCreateEncryptionKey(dir, ""); k != nodeKey {
		t.Errorf("state key = %q; want the node's adopted", k)
	}
	other := t.TempDir()
	stateKey, _ := LoadOrCreateEncryptionKey(other, "")
	if _, err := c.EncryptSecrets(context.Background(), other, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := configKeys(f.active); len(got) != 2 || got[0] != stateKey || got[1] != nodeKey {
		t.Errorf("keys = %v; want the state's first, the node's kept", got)
	}
}
