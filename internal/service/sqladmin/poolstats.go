package sqladmin

// The managed connection pooler's figures (#2163), which Cloud Monitoring's
// per_database/conn_pool metrics are read from: internal/poolstats reads
// PgBouncer's SHOW POOLS and SHOW STATS on its own pgbouncer database, as
// components.PoolerStatsUser.

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/cloudburrow/cloudburrow/internal/poolstats"
)

// PoolDatabase is one database's pools now.
type PoolDatabase = poolstats.Database

// ErrNoPooler is PoolStats on an instance whose pooler is not running.
var ErrNoPooler = errors.New("the instance runs no managed connection pooler")

// PoolStats reads the pooler's pools and stats by database.
func (p *Postgres) PoolStats(ctx context.Context) ([]PoolDatabase, error) {
	addr := p.PoolerAddr()
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return nil, ErrNoPooler
	}
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	out, err := poolstats.Read(ctx, addr)
	var u poolstats.ErrUnreachable
	if errors.As(err, &u) {
		return nil, Errorf(http.StatusServiceUnavailable, "cannot reach the connection pooler: %v", u.Err)
	}
	return out, err
}

// PoolerStats are instance name's pooler figures, by database.
func (s *Server) PoolerStats(ctx context.Context, project, name string) ([]PoolDatabase, error) {
	if _, err := s.insightsOf(project, name); err != nil {
		return nil, err
	}
	pg, ok := s.engine(name).(*Postgres)
	if !ok {
		return nil, ErrNoPooler
	}
	return pg.PoolStats(ctx)
}
