package metadata

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
)

// Account hosts of releases before #3388.
//
// Until #3388 a workload's account host label was an unkeyed hash of its
// account's email (LegacyAccountHostLabel), which anyone could compute,
// and the metadata server minted that account's token to any caller that
// sent it as Host. The server no longer answers it as Host. A workload
// deployed then still carries it (a Cloud Run revision's pods keep the
// GCE_METADATA_HOST they were deployed with, and a revision is never
// changed in place), so `up` points its alias Service at the node relay
// (the pods' channel, podchannel.go), and registers the label here: a pod
// that reaches the server through its node's relay, and whose containers
// carry the label, is told that account (the PodResolver up builds asks
// LegacyAccountHost). A caller on this machine that sends the label is
// still minted nothing: the label is only ever looked up for a pod the
// relay vouched for.

// LegacyAccountHostLabel is email's account host label as releases before
// #3388 derived it.
func LegacyAccountHostLabel(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(email)))
	return AccountHostPrefix + hex.EncodeToString(sum[:])[:16]
}

var legacyHosts = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

// RegisterLegacyAccountHost records label, an alias of an earlier release,
// as email's, when it is email's legacy label, and reports whether it was.
func RegisterLegacyAccountHost(label, email string) bool {
	if email == "" || LegacyAccountHostLabel(email) != label {
		return false
	}
	legacyHosts.Lock()
	legacyHosts.m[label] = email
	legacyHosts.Unlock()
	return true
}

// LegacyAccountHost is the account RegisterLegacyAccountHost recorded
// label for: for a pod's channel only, never a request's Host.
func LegacyAccountHost(label string) (string, bool) {
	legacyHosts.Lock()
	defer legacyHosts.Unlock()
	email, ok := legacyHosts.m[label]
	return email, ok
}
