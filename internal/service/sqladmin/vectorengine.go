package sqladmin

import (
	"context"

	"github.com/cloudburrow/cloudburrow/internal/mysqlvector"
)

// Cloud SQL for MySQL's vector syntax and the DDL a vector index refuses
// (#2453, #2464) are served on every path to the server by the vector
// front in the server's pod (internal/mysqlvector, #2545), which the
// instance's Service, and so the connectors, the Auth Proxy, Cloud SQL
// Studio, the console's terminal, private IP and direct connections,
// reaches. The engine's own calls below are CloudBurrow's management of
// the same metadata, from the host.

// EnsureVectorTriggers gives every table with a vector index (#2470) its
// MUTATIONS triggers, and drops the triggers no index has (#2475).
func (m *MySQL) EnsureVectorTriggers(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	db, err := m.db()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := mysqlvector.EnsureTriggers(ctx, db); err != nil {
		return myError(err)
	}
	return nil
}
