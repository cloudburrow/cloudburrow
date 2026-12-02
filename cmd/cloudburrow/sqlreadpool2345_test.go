package main

import (
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// A SQL Server read pool node's pods carry its pool's label (#2345), so
// the pool's read endpoint selects them as it does any other engine's
// nodes; a SQL Server instance that is no node's has none.
func TestSQLServerPoolNodeLabel(t *testing.T) {
	p := &sqlProvisioner{}
	node := sqladmin.Spec{Name: "rp", Server: "rp-node-01", PoolServer: "rp", DatabaseVersion: "SQLSERVER_2022_ENTERPRISE",
		MasterInstanceName: "pri"}
	if got := p.backend(node).PodLabels[components.SQLReadPoolLabel]; got != "rp" {
		t.Errorf("a SQL Server pool node's pods are labelled %q, want rp", got)
	}
	if got := p.backend(node).Name; got != components.SQLInstancePrefix+"rp-node-01" {
		t.Errorf("the node's server is %q", got)
	}
	plain := sqladmin.Spec{Name: "ms", DatabaseVersion: "SQLSERVER_2022_ENTERPRISE"}
	if l := p.backend(plain).PodLabels; len(l) != 0 {
		t.Errorf("a SQL Server instance has pool labels %v", l)
	}
}
