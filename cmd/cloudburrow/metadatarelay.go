package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// metadataRelayDir holds each kind cluster's node relay token (#3388),
// owner-only, for up to copy to the cluster's nodes.
func metadataRelayDir(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), "metadata-relay")
}

// kindNameRE is a kind cluster's name.
var kindNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

// metadataRelayTokenFile writes the node relay token of the kind cluster
// named cluster (metadata.Credentials.NodeRelayToken) to a file of its
// own, 0600 in a 0700 directory of the state directory, and returns its
// path: cluster.ServeMetadataOnNode copies it to each node, so the token
// is never on a command line.
func metadataRelayTokenFile(cfg config.Config, creds *metadata.Credentials, cluster string) (string, error) {
	if !kindNameRE.MatchString(cluster) {
		return "", fmt.Errorf("the cluster name %q", cluster)
	}
	dir := metadataRelayDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	path := filepath.Join(dir, cluster+".token")
	if err := os.WriteFile(path, []byte(creds.NodeRelayToken(cluster)+"\n"), 0o600); err != nil {
		return "", err
	}
	return path, os.Chmod(path, 0o600)
}
