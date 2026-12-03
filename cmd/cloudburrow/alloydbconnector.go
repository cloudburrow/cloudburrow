package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// The AlloyDB connectors' listener address, kept in the instance's state
// directory for `env`, a separate process (#2191), as Cloud SQL's is
// (#1571).
type alloyDBConnectorState struct {
	Address string `json:"address"`
}

func alloyDBConnectorStatePath(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), "alloydb-connector.json")
}

// recordAlloyDBConnector records addr when it is not port 5433, and
// removes the record when it is (or there is no listener).
func recordAlloyDBConnector(cfg config.Config, addr string) {
	path := alloyDBConnectorStatePath(cfg)
	if _, port, err := net.SplitHostPort(addr); err != nil || port == strconv.Itoa(alloydb.ConnectorPort) {
		_ = os.Remove(path)
		return
	}
	if err := os.MkdirAll(cfg.InstanceDir(), 0o700); err != nil {
		return
	}
	b, _ := json.MarshalIndent(alloyDBConnectorState{Address: addr}, "", "  ")
	_ = os.WriteFile(path, append(b, '\n'), 0o600)
}

// recordedAlloyDBConnector is the moved listener's address, or "".
func recordedAlloyDBConnector(cfg config.Config) string {
	b, err := os.ReadFile(alloyDBConnectorStatePath(cfg))
	if err != nil {
		return ""
	}
	var s alloyDBConnectorState
	if json.Unmarshal(b, &s) != nil {
		return ""
	}
	return s.Address
}

// alloyDBConnectorEndpoint is the connectors' listener when it is not at
// port 5433, for `env` (#2386): --alloydb-connector when passed to `env`
// too; else the address `up` recorded; else, with no record (the
// instance is not running, or bound its configured address), the
// configured one, AlloyDBConnectorAddr. "" at port 5433.
func alloyDBConnectorEndpoint(cfg config.Config) string {
	a := cfg.AlloyDBConnector
	if a == "" {
		a = recordedAlloyDBConnector(cfg)
	}
	if a == "" {
		a = cfg.AlloyDBConnectorAddr()
	}
	if _, port, err := net.SplitHostPort(a); err != nil || port == strconv.Itoa(alloydb.ConnectorPort) {
		return ""
	}
	return a
}
