package sqladmin

// Cloud SQL's system event audit log entries (#2345): read pool
// autoscaling writes "the system event audit log message associated with
// method cloudsql.instances.readPoolAutoScale, which contains the old and
// new node count" (docs.cloud.google.com/sql/docs/postgres/read-pool-autoscaling,
// read 2026-12-02). The server hands each to the sink the CLI sets, which
// writes it to the instance's Cloud Logging
// (cmd/cloudburrow/sqladminaudit.go).

import "time"

// methodReadPoolAutoScale is the audit log method of an autoscaling change.
const methodReadPoolAutoScale = "cloudsql.instances.readPoolAutoScale"

// AuditEvent is one system event audit log entry of the Cloud SQL Admin API.
type AuditEvent struct {
	Project, Instance, Region string
	// Method is the entry's methodName, cloudsql.instances.readPoolAutoScale.
	Method string
	Time   time.Time
	// OldNodeCount and NewNodeCount are a read pool's node count before
	// and after an autoscaling change.
	OldNodeCount, NewNodeCount int
}

// SetAuditSink sets where the server's system event audit log entries go;
// without one they are not written.
func (s *Server) SetAuditSink(f func(AuditEvent)) {
	s.asMu.Lock()
	defer s.asMu.Unlock()
	s.auditSink = f
}

func (s *Server) audit(e AuditEvent) {
	s.asMu.Lock()
	f := s.auditSink
	s.asMu.Unlock()
	if f != nil {
		f(e)
	}
}
