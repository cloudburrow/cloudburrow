package metadata

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// The metadata server's own secret (#3388).
//
// On Google, the metadata server answers only on the VM, or for the pod
// whose node it runs on, and names that VM's or that pod's service account.
// Here it listens on this machine, where every local process and every
// other macOS user reaches it, and every pod of the instance's clusters
// reaches it too, through Docker. So a token is minted only to a caller
// that shows something the instance alone hands out:
//
//   - a workload's account host (AccountHostLabel): a label derived from
//     the account's email with the instance's key, which the instance
//     gives that account's workloads (a Cloud Run revision, a Cloud Build
//     step, a Managed Kafka Connect worker, a Dataflow job) and nobody
//     else; a label cannot be derived from an email without the key;
//   - a pod, through its node's relay (podchannel.go), whose connections
//     carry the node's relay token (NodeRelayToken) and the pod's
//     address.
//
// The key is HostKeyFileName in the state directory, owner-only (0600),
// beside the ADC fixture's key, which already lets its reader sign as the
// instance's account: a process that can read the state directory is no
// less trusted after this than before.

// HostKeyFileName is the metadata server's key, in the state directory.
const HostKeyFileName = "metadata-key"

// hostKeyBytes is the key's length.
const hostKeyBytes = 32

// loadOrCreateHostKey reads the key in dir, making it on first use.
func loadOrCreateHostKey(dir string) ([]byte, error) {
	path := filepath.Join(dir, HostKeyFileName)
	if b, err := os.ReadFile(path); err == nil {
		k, err := hex.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(k) != hostKeyBytes {
			return nil, fmt.Errorf("read %s: not a %d-byte hex key", path, hostKeyBytes)
		}
		// An older or hand-made file keeps its key, owner-only.
		_ = os.Chmod(path, 0o600)
		return k, nil
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	k := randomHostKey()
	if err := os.WriteFile(path, []byte(hex.EncodeToString(k)+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	return k, nil
}

func randomHostKey() []byte {
	k := make([]byte, hostKeyBytes)
	if _, err := rand.Read(k); err != nil {
		panic("metadata: no randomness for the host key: " + err.Error())
	}
	return k
}

// accountHostKey is the key AccountHostLabel derives labels with: the
// instance's once LoadOrCreate has read it, a random one before (a
// process that never loads an instance's credentials issues labels no
// other process answers).
var accountHostKey = struct {
	sync.RWMutex
	k []byte
}{k: randomHostKey()}

// setAccountHostKey makes k the key account host labels are derived with.
func setAccountHostKey(k []byte) {
	accountHostKey.Lock()
	accountHostKey.k = append([]byte(nil), k...)
	accountHostKey.Unlock()
}

// keyedHex is the hex HMAC-SHA256 of msg under k.
func keyedHex(k []byte, msg string) string {
	m := hmac.New(sha256.New, k)
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

// accountLabelHex is how many hex digits of the HMAC a label keeps: 128
// bits, in a DNS label of 47 characters with AccountHostPrefix.
const accountLabelHex = 32

// AccountHostLabel is the first label of email's workload metadata host
// (#1388): AccountHostPrefix and an HMAC of the email under the instance's
// metadata key (#3388), a DNS label however long the email is. Only the
// instance can derive it, so a caller that presents it was handed it by
// the instance, for a workload of that account.
func AccountHostLabel(email string) string {
	accountHostKey.RLock()
	k := accountHostKey.k
	accountHostKey.RUnlock()
	return accountHostLabel(k, email)
}

// AccountHostLabel is email's account host label under c's key: the one
// the instance's metadata server answers (Server.LabelAccount).
func (c *Credentials) AccountHostLabel(email string) string {
	return accountHostLabel(c.hostKey(), email)
}

func accountHostLabel(k []byte, email string) string {
	return AccountHostPrefix + keyedHex(k, "account-host\x00"+strings.ToLower(email))[:accountLabelHex]
}

// registeredHosts are the account host labels issued with
// RegisterAccountHost, by label, for every Server of this process.
var registeredHosts = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

// RegisterAccountHost is AccountHostLabel(email), which this process's
// metadata servers then answer as email: for a workload whose maker keeps
// no resolver of its own (a Dataflow job's containers, #3388).
func RegisterAccountHost(email string) string {
	label := AccountHostLabel(email)
	registeredHosts.Lock()
	registeredHosts.m[label] = email
	registeredHosts.Unlock()
	return label
}

// registeredAccount is the account RegisterAccountHost issued label for.
func registeredAccount(label string) (string, bool) {
	registeredHosts.Lock()
	defer registeredHosts.Unlock()
	email, ok := registeredHosts.m[label]
	return email, ok
}

// NodeRelayToken is the token a node of the kind cluster named cluster
// sends at the start of each connection its metadata relay opens to this
// server (podchannel.go): the cluster's name and an HMAC of it under the
// instance's metadata key.
func (c *Credentials) NodeRelayToken(cluster string) string {
	return cluster + ":" + keyedHex(c.hostKey(), "node-relay\x00"+cluster)
}

// relayCluster is the cluster a node relay token names, when the
// instance's key made it.
func (c *Credentials) relayCluster(tok string) (string, bool) {
	cluster, mac, ok := strings.Cut(tok, ":")
	if !ok || cluster == "" || mac == "" {
		return "", false
	}
	want := keyedHex(c.hostKey(), "node-relay\x00"+cluster)
	if !hmac.Equal([]byte(mac), []byte(want)) {
		return "", false
	}
	return cluster, true
}

// hostKey is c's metadata key, a random one for credentials built
// without LoadOrCreate.
func (c *Credentials) hostKey() []byte {
	c.hostKeyOnce.Do(func() {
		if c.hostKeyBytes == nil {
			c.hostKeyBytes = randomHostKey()
		}
	})
	return c.hostKeyBytes
}
