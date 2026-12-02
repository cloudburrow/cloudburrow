package main

import (
	"testing"
	"time"

	auditpb "google.golang.org/genproto/googleapis/cloud/audit"
	ltype "google.golang.org/genproto/googleapis/logging/type"

	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// TestSQLAdminAuditEntry (#2345): read pool autoscaling's entry is a
// system event audit log entry of cloudsql.googleapis.com, method
// cloudsql.instances.readPoolAutoScale, on the pool's cloudsql_database,
// with the old and new node counts.
func TestSQLAdminAuditEntry(t *testing.T) {
	at := time.Date(2026, 12, 2, 3, 4, 5, 0, time.UTC)
	e, err := sqlAdminAuditEntry(sqladmin.AuditEvent{Project: "p", Instance: "rp", Region: "us-central1",
		Method: "cloudsql.instances.readPoolAutoScale", Time: at, OldNodeCount: 1, NewNodeCount: 3})
	if err != nil {
		t.Fatal(err)
	}
	if e.LogName != "projects/p/logs/cloudaudit.googleapis.com%2Fsystem_event" || e.Resource.Type != "cloudsql_database" ||
		e.Resource.Labels["database_id"] != "p:rp" || e.Resource.Labels["region"] != "us-central1" ||
		e.Severity != ltype.LogSeverity_NOTICE || !e.Timestamp.AsTime().Equal(at) || e.InsertId == "" {
		t.Fatalf("entry: %+v", e)
	}
	var a auditpb.AuditLog
	if err := e.GetProtoPayload().UnmarshalTo(&a); err != nil {
		t.Fatal(err)
	}
	md := a.Metadata.AsMap()
	if a.ServiceName != "cloudsql.googleapis.com" || a.MethodName != "cloudsql.instances.readPoolAutoScale" ||
		a.ResourceName != "projects/p/instances/rp" || md["oldNodeCount"] != float64(1) || md["newNodeCount"] != float64(3) {
		t.Errorf("payload: %+v", &a)
	}
}
