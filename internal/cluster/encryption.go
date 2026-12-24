package cluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
)

// Secrets are encrypted at rest in the cluster's etcd (#3385).
//
// Secret Manager keeps each version's payload in a Kubernetes Secret (so a
// Cloud Run revision can reference it), and kind's etcd stores a Secret as
// it is given, base64 and no more, so anyone who could read the node's
// etcd read every payload. The API server is given an
// EncryptionConfiguration for secrets with the secretbox provider
// (XSalsa20-Poly1305, https://kubernetes.io/docs/tasks/administer-cluster/encrypt-data/,
// read 2026-12-23), whose key is generated per instance and kept owner-only
// (0600) in the instance's state directory, beside the credentials key.
// Every Secret is then rewritten through the API server, so none stays in
// etcd in identity encoding, and the raw values in etcd are checked to
// start with "k8s:enc:secretbox:v1:".
//
// It is applied to a running cluster, a new one or one an earlier version
// made (an upgrade): the configuration file is written into the node's
// /etc/kubernetes/pki, which kubeadm already mounts into the API server's
// static pod, and the flag is added to its manifest, which the kubelet
// then restarts it with. The file's name carries the hash of its contents,
// so a changed configuration changes the flag and restarts the API server
// too. A key the node holds that the state directory does not (a state
// directory restored without it) is kept as a second key, so what it
// encrypted still decrypts, and every Secret is rewritten with the
// instance's key.

// EncryptionKeyFileName is the etcd encryption key's file in the
// instance's state directory.
const EncryptionKeyFileName = "etcd-encryption-key"

// encryptedPrefix starts every value the secretbox provider wrote in etcd.
const encryptedPrefix = "k8s:enc:secretbox:v1:"

// encryptionDir is where the configuration lives on the node: mounted
// read-only into the API server by kubeadm.
const encryptionDir = "/etc/kubernetes/pki"

// EncryptionTimeout bounds the API server's restart and the rewrite.
const EncryptionTimeout = 4 * time.Minute

// LoadOrCreateEncryptionKey returns the instance's etcd encryption key
// (32 random bytes, base64), creating it owner-only in dir on first use.
// adopt, when not empty and no key is kept yet, is kept instead: the key a
// node already holds.
func LoadOrCreateEncryptionKey(dir, adopt string) (string, error) {
	path := filepath.Join(dir, EncryptionKeyFileName)
	if b, err := os.ReadFile(path); err == nil {
		key := strings.TrimSpace(string(b))
		if !validKey(key) {
			return "", fmt.Errorf("%s does not hold a 32-byte base64 key", path)
		}
		// Owner-only, whatever made it otherwise.
		if err := os.Chmod(path, 0o600); err != nil {
			return "", err
		}
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	key := adopt
	if !validKey(key) {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		key = base64.StdEncoding.EncodeToString(raw)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, werr := f.WriteString(key + "\n")
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(path)
		return "", werr
	}
	return key, nil
}

func validKey(k string) bool {
	b, err := base64.StdEncoding.DecodeString(k)
	return err == nil && len(b) == 32
}

// encryptionConfig is the EncryptionConfiguration for keys, the first
// encrypting, every one decrypting, and identity last, so a Secret written
// before encryption still reads.
func encryptionConfig(keys []string) string {
	var b strings.Builder
	b.WriteString("# Written by CloudBurrow (#3385): Secrets are encrypted at rest.\n")
	b.WriteString("apiVersion: apiserver.config.k8s.io/v1\nkind: EncryptionConfiguration\nresources:\n  - resources:\n      - secrets\n    providers:\n      - secretbox:\n          keys:\n")
	for i, k := range keys {
		fmt.Fprintf(&b, "            - name: key%d\n              secret: %s\n", i+1, k)
	}
	b.WriteString("      - identity: {}\n")
	return b.String()
}

// configKeys are the secretbox keys of a configuration encryptionConfig
// wrote, in order.
var configKey = regexp.MustCompile(`(?m)^\s*secret:\s*(\S+)\s*$`)

func configKeys(cfg string) []string {
	var out []string
	for _, m := range configKey.FindAllStringSubmatch(cfg, -1) {
		if validKey(m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// configPath is the node path of a configuration, named by its hash.
func configPath(cfg string) string {
	sum := sha256.Sum256([]byte(cfg))
	return encryptionDir + "/cloudburrow-encryption-" + hex.EncodeToString(sum[:])[:16] + ".yaml"
}

// inputRunner is a Runner that can also feed a command's standard input:
// the configuration, which holds the key, never goes on a command line,
// where any local user could read it from the process list.
type inputRunner interface {
	RunInput(ctx context.Context, stdin []byte, name string, args ...string) (string, error)
}

func (execRunner) RunInput(ctx context.Context, stdin []byte, name string, args ...string) (string, error) {
	cmd := hostdocker.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errOut.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		return out.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, msg)
	}
	return out.String(), nil
}

// activeConfigScript prints the configuration the API server's manifest
// names, if any.
const activeConfigScript = `m=/etc/kubernetes/manifests/kube-apiserver.yaml
[ -f "$m" ] || exit 0
p=$(sed -n 's/^ *- --encryption-provider-config=//p' "$m" | head -n 1)
[ -n "$p" ] && [ -f "$p" ] && cat "$p"
exit 0`

// applyConfigScript writes the configuration on stdin to $1 and points the
// API server's manifest at it, rewritten beside and renamed over so the
// kubelet never reads half of one. It prints "changed" when the manifest
// changed, which restarts the API server, and removes the configurations
// it no longer names.
const applyConfigScript = `set -e
m=/etc/kubernetes/manifests/kube-apiserver.yaml
p="$1"
[ -f "$m" ] || { echo no-apiserver; exit 0; }
umask 077
cat > "$p.new"
mv "$p.new" "$p"
chmod 600 "$p"
t=/etc/kubernetes/kube-apiserver.yaml.cloudburrow
if grep -q -- '^ *- --encryption-provider-config=' "$m"; then
  if ! grep -q -- "^ *- --encryption-provider-config=$p\$" "$m"; then
    sed "s|^\( *\)- --encryption-provider-config=.*|\1- --encryption-provider-config=$p|" "$m" > "$t"
    mv "$t" "$m"
    echo changed
  fi
else
  awk -v p="$p" '{print} /^ *- kube-apiserver$/ {i=$0; sub(/-.*/, "", i); print i "- --encryption-provider-config=" p}' "$m" > "$t"
  grep -q -- "--encryption-provider-config=$p" "$t" || { rm -f "$t"; echo "the API server's manifest has no kube-apiserver command" >&2; exit 1; }
  mv "$t" "$m"
  echo changed
fi
for f in ` + encryptionDir + `/cloudburrow-encryption-*.yaml; do
  [ "$f" = "$p" ] || rm -f "$f"
done`

// runningScript prints the command line of every kube-apiserver process on
// the node, one per line.
const runningScript = `for d in /proc/[0-9]*; do
  c=$(tr '\0' ' ' < "$d/cmdline" 2>/dev/null) || continue
  case "$c" in kube-apiserver\ *) echo "$c";; esac
done
exit 0`

// EncryptSecrets encrypts the cluster's Secrets at rest with the key kept in
// stateDir: it configures every control-plane node's API server, waits for
// it to run so, and rewrites every Secret still stored unencrypted. It
// reports what it did, "" when there was nothing to do.
func (c *Cluster) EncryptSecrets(ctx context.Context, stateDir string, timeout time.Duration) (string, error) {
	in, ok := c.runner.(inputRunner)
	if !ok {
		return "", errors.New("encrypt Secrets: the command runner cannot feed standard input")
	}
	nodes, err := c.nodes(ctx)
	if err != nil {
		return "", err
	}
	// The keys the nodes' API servers decrypt with now.
	var held []string
	for _, n := range nodes {
		out, err := c.runner.Run(ctx, "docker", "exec", n, "sh", "-c", activeConfigScript)
		if err != nil {
			return "", fmt.Errorf("node %s: read the encryption configuration: %w", n, withheld(out, err))
		}
		for _, k := range configKeys(out) {
			if !slices.Contains(held, k) {
				held = append(held, k)
			}
		}
	}
	adopt := ""
	if len(held) > 0 {
		adopt = held[0]
	}
	key, err := LoadOrCreateEncryptionKey(stateDir, adopt)
	if err != nil {
		return "", fmt.Errorf("etcd encryption key: %w", err)
	}
	keys := []string{key}
	for _, k := range held {
		if k != key {
			keys = append(keys, k)
		}
	}
	cfg := encryptionConfig(keys)
	path := configPath(cfg)
	restarted := false
	var apiservers []string
	for _, n := range nodes {
		out, err := in.RunInput(ctx, []byte(cfg), "docker", "exec", "-i", n, "sh", "-c", applyConfigScript, "sh", path)
		if err != nil {
			return "", fmt.Errorf("node %s: configure Secret encryption: %w", n, err)
		}
		if strings.Contains(out, "no-apiserver") {
			continue
		}
		apiservers = append(apiservers, n)
		if strings.Contains(out, "changed") {
			restarted = true
		}
	}
	if len(apiservers) == 0 {
		return "", errors.New("encrypt Secrets: no node runs the API server")
	}
	deadline := time.Now().Add(timeout)
	if restarted {
		if err := c.waitAPIServerFlag(ctx, apiservers, path, deadline); err != nil {
			return "", err
		}
	}
	n, err := c.rewritePlaintextSecrets(ctx, apiservers[0], deadline)
	if err != nil {
		return "", err
	}
	switch {
	case restarted && n > 0:
		return fmt.Sprintf("Secrets are encrypted at rest (secretbox); %d stored before were rewritten encrypted", n), nil
	case restarted:
		return "Secrets are encrypted at rest (secretbox)", nil
	case n > 0:
		return fmt.Sprintf("%d Secrets stored unencrypted were rewritten encrypted", n), nil
	}
	return "", nil
}

// waitAPIServerFlag waits until each node's API server runs with the
// configuration at path, and the API answers.
func (c *Cluster) waitAPIServerFlag(ctx context.Context, nodes []string, path string, deadline time.Time) error {
	want := "--encryption-provider-config=" + path
	for _, n := range nodes {
		for {
			out, err := c.runner.Run(ctx, "docker", "exec", n, "sh", "-c", runningScript)
			if err == nil {
				lines := strings.Split(strings.TrimSpace(out), "\n")
				ok := strings.TrimSpace(out) != ""
				for _, l := range lines {
					if !strings.Contains(l+" ", want+" ") {
						ok = false
					}
				}
				if ok {
					break
				}
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("node %s: the API server did not restart with Secret encryption within the timeout", n)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
	left := time.Until(deadline)
	if left < 10*time.Second {
		left = 10 * time.Second
	}
	return c.WaitReady(ctx, left)
}

// etcdKV is one key-value pair of `etcdctl get -w json`.
type etcdKV struct {
	Key   []byte `json:"key"`
	Value []byte `json:"value"`
}

// plaintextSecrets are the namespace/name of every Secret etcd holds
// without secretbox encryption, read from the node's etcd itself.
func (c *Cluster) plaintextSecrets(ctx context.Context, node string) ([]string, error) {
	out, err := c.runner.Run(ctx, "kubectl", "--kubeconfig", c.opts.Kubeconfig, "-n", "kube-system", "exec", "etcd-"+node, "--",
		"etcdctl", "--endpoints=https://127.0.0.1:2379", "--cacert=/etc/kubernetes/pki/etcd/ca.crt",
		"--cert=/etc/kubernetes/pki/etcd/server.crt", "--key=/etc/kubernetes/pki/etcd/server.key",
		"get", "/registry/secrets/", "--prefix", "-w", "json")
	if err != nil {
		return nil, fmt.Errorf("read Secrets from etcd: %w", withheld(out, err))
	}
	var resp struct {
		KVs []etcdKV `json:"kvs"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, errors.New("read Secrets from etcd: etcdctl's answer is not JSON")
	}
	return plaintextKeys(resp.KVs), nil
}

// plaintextKeys are the namespace/name of the Secrets among kvs not stored
// encrypted.
func plaintextKeys(kvs []etcdKV) []string {
	var out []string
	for _, kv := range kvs {
		if bytes.HasPrefix(kv.Value, []byte(encryptedPrefix)) {
			continue
		}
		rest, ok := strings.CutPrefix(string(kv.Key), "/registry/secrets/")
		if !ok || strings.Count(rest, "/") != 1 {
			continue
		}
		out = append(out, rest)
	}
	slices.Sort(out)
	return out
}

// rewritePlaintextSecrets rewrites, through the API server, every Secret
// etcd holds unencrypted, until none is left or the deadline passes, and
// reports how many it rewrote.
func (c *Cluster) rewritePlaintextSecrets(ctx context.Context, node string, deadline time.Time) (int, error) {
	in := c.runner.(inputRunner)
	rewritten := map[string]bool{}
	for {
		left, err := c.plaintextSecrets(ctx, node)
		if err == nil && len(left) == 0 {
			return len(rewritten), nil
		}
		if err == nil {
			// One replace of them all: the API server encrypts what it
			// stores, and an object it reads unencrypted it writes again
			// even when nothing in it changed.
			out, gerr := c.runner.Run(ctx, "kubectl", "--kubeconfig", c.opts.Kubeconfig, "get", "secrets", "--all-namespaces", "-o", "json")
			if gerr == nil {
				list, lerr := secretsList(out, left)
				if lerr == nil && list != nil {
					_, err = in.RunInput(ctx, list, "kubectl", "--kubeconfig", c.opts.Kubeconfig, "replace", "-f", "-")
					for _, k := range left {
						rewritten[k] = true
					}
				} else if lerr != nil {
					err = errors.New("kubectl get secrets: its answer is not a JSON list")
				}
			} else {
				err = withheld(out, gerr)
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				return len(rewritten), fmt.Errorf("rewrite Secrets encrypted: %w", err)
			}
			return len(rewritten), fmt.Errorf("rewrite Secrets encrypted: %d still stored unencrypted", len(left))
		}
		select {
		case <-ctx.Done():
			return len(rewritten), ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// withheld is err without out in its message: the runner quotes a failed
// command's output when it wrote nothing to stderr, and the output of these
// commands holds Secrets and keys, which must never reach a log.
func withheld(out string, err error) error {
	if err == nil {
		return nil
	}
	o := strings.TrimSpace(out)
	if o == "" || !strings.Contains(err.Error(), o) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), o, "(output withheld: it holds Secrets)"))
}

// secretsList is a List of the Secrets of `kubectl get secrets -o json`
// named in keys (namespace/name), nil when none is listed any more.
func secretsList(getJSON string, keys []string) ([]byte, error) {
	var all struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(getJSON), &all); err != nil {
		return nil, err
	}
	var items []json.RawMessage
	for _, raw := range all.Items {
		var meta struct {
			Metadata struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"metadata"`
		}
		if json.Unmarshal(raw, &meta) != nil {
			continue
		}
		if slices.Contains(keys, meta.Metadata.Namespace+"/"+meta.Metadata.Name) {
			items = append(items, raw)
		}
	}
	if len(items) == 0 {
		return nil, nil
	}
	return json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
}
